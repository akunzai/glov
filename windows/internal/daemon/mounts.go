package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/share"
	"github.com/akunzai/glov/windows/internal/store"
)

const (
	// maxMountConns bounds one VM's connections to vmrun.MountPort, those
	// that have not named a share yet included.
	maxMountConns = 64
	// mountHello bounds how long a connection may take to name its share.
	mountHello = 10 * time.Second
)

// mountTable is the connections that serve mounted shares, one per share, and
// why a guest could not mount one. The zero value is ready to use.
type mountTable struct {
	mu       sync.Mutex
	conns    map[syncKey]*mountConn
	problems map[syncKey]string
}

type mountConn struct {
	c     net.Conn
	since time.Time
}

// take makes c the connection of k. An older one is closed: a guest that
// connects again has given it up.
func (t *mountTable) take(k syncKey, c net.Conn) *mountConn {
	t.mu.Lock()
	defer t.mu.Unlock()
	if old := t.conns[k]; old != nil {
		old.c.Close()
	}
	if t.conns == nil {
		t.conns = map[syncKey]*mountConn{}
	}
	m := &mountConn{c, time.Now()}
	t.conns[k] = m
	return m
}

func (t *mountTable) release(k syncKey, m *mountConn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.conns[k] == m {
		delete(t.conns, k)
	}
}

// cut ends the connection of k, if there is one.
func (t *mountTable) cut(k syncKey) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if m := t.conns[k]; m != nil {
		m.c.Close()
	}
	delete(t.problems, k)
}

// failed records what vm's guest could not mount, by share.
func (t *mountTable) failed(vm string, problems map[string]string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	maps.DeleteFunc(t.problems, func(k syncKey, _ string) bool { return k.vm == vm })
	if t.problems == nil {
		t.problems = map[syncKey]string{}
	}
	for name, p := range problems {
		t.problems[syncKey{vm, name}] = p
	}
}

// serveMounts answers the guest of owner's vm on vmrun.MountPort until l
// closes. Any process in the guest may connect; the first line names one of the
// VM's own mounted shares.
func (d *Daemon) serveMounts(owner, vm string, l net.Listener) {
	slots := make(chan struct{}, maxMountConns)
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
		default:
			c.Close()
			continue
		}
		go func() {
			defer func() { <-slots }()
			defer c.Close()
			if err := d.serveMount(owner, vm, c); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				slog.Warn("mounted share connection", "vm", vm, "err", err)
			}
		}()
	}
}

func (d *Daemon) serveMount(owner, vm string, c net.Conn) error {
	c.SetReadDeadline(time.Now().Add(mountHello))
	name, uid, err := readMountHello(c)
	if err != nil {
		return err
	}
	c.SetReadDeadline(time.Time{})
	if share.ValidName(name) != nil {
		return errors.New("no such share")
	}
	k := syncKey{vm, name}
	// Taken before the record is read, so that a share removed meanwhile is
	// either not found or cut off.
	m := d.mounts.take(k, c)
	defer d.mounts.release(k, m)
	r, err := d.Store.Load(owner, vm)
	if err != nil {
		return err
	}
	s, err := share.Find(r.Shares, name)
	if err != nil || !s.Mount {
		return fmt.Errorf("the guest asked for %s, which is no mounted share of its VM", name)
	}
	if err := d.usable(r.Name, s); err != nil {
		return err
	}
	slog.Info("mounted share connected", "vm", vm, "share", name)
	return d.ServeMount(c, s, uid)
}

// readMountHello reads "glov-mount 1 <uid> <share>\n", and not a byte more.
func readMountHello(r io.Reader) (name string, uid uint32, err error) {
	var line []byte
	for b := []byte{0}; ; line = append(line, b[0]) {
		if _, err := io.ReadFull(r, b); err != nil {
			return "", 0, err
		}
		if b[0] == '\n' {
			break
		}
		if len(line) == 128 {
			return "", 0, errors.New("a mount connection without a first line")
		}
	}
	f := strings.Split(string(line), " ")
	if len(f) != 4 || f[0] != "glov-mount" || f[1] != "1" {
		return "", 0, errors.New("a mount connection of another protocol")
	}
	n, err := strconv.ParseUint(f[2], 10, 32)
	if err != nil {
		return "", 0, errors.New("a mount connection without a user ID")
	}
	return f[3], uint32(n), nil
}

// guestMount is one share of mount.sync's.
type guestMount struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly,omitzero"`
}

// applyMounts makes the guest mount exactly r's mounted shares. A VM without
// any is asked too: one may have been removed while it was off.
func (d *Daemon) applyMounts(ctx context.Context, r store.Record) error {
	list := []guestMount{}
	for _, s := range r.Shares {
		if s.Mount {
			list = append(list, guestMount{s.Name, s.GuestPath(), s.Mode == share.RO})
		}
	}
	var res struct {
		Problems map[string]string `json:"problems"`
	}
	err := d.VMs.GuestCall(ctx, r.ID, "mount.sync", map[string]any{"shares": list}, &res)
	if err != nil && len(list) == 0 && isTooOld(err) {
		return nil
	}
	if err != nil {
		// Without the guest's own answer the next session settles it.
		_, answered := errors.AsType[*proto.Error](err)
		err = tooOld(r, "mounted shares", err)
		res.Problems = map[string]string{}
		for _, s := range list {
			if answered {
				res.Problems[s.Name] = err.Error()
			}
		}
		d.mounts.failed(r.Name, res.Problems)
		return fmt.Errorf("cannot mount shares: %w", err)
	}
	d.mounts.failed(r.Name, res.Problems)
	if len(res.Problems) > 0 {
		var all []string
		for name, p := range res.Problems {
			all = append(all, name+": "+p)
		}
		return fmt.Errorf("cannot mount shares: %s", strings.Join(all, "; "))
	}
	return nil
}

// shareInfo is s of r's VM, with how its mount is.
func (d *Daemon) shareInfo(r store.Record, s share.Share) api.ShareInfo {
	info := api.NewShareInfo(s)
	if !s.Mount || !d.VMs.Running(r.ID) {
		return info
	}
	k := syncKey{r.Name, s.Name}
	d.mounts.mu.Lock()
	defer d.mounts.mu.Unlock()
	switch m, problem := d.mounts.conns[k], d.mounts.problems[k]; {
	case problem != "":
		info.MountState, info.MountProblem = api.MountFailed, problem
	case m != nil:
		info.MountState, info.MountedSeconds = api.Mounted, time.Since(m.since).Seconds()
	default:
		info.MountState = api.Mounting
	}
	return info
}

// waitMounts waits a moment for those of r's shares that the guest is about
// to mount, so that what runs next in the guest finds them.
func (d *Daemon) waitMounts(ctx context.Context, r store.Record, shares ...share.Share) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		waiting := false
		for _, s := range shares {
			waiting = waiting || d.shareInfo(r, s).MountState == api.Mounting
		}
		if !waiting {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}
