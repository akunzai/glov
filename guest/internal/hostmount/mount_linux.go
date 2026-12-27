package hostmount

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	osexec "os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/akunzai/glov/guest/internal/transport"
	"github.com/akunzai/glov/guest/proto"
)

// Command is the Guest Service binary's own command that serves one mount.
const Command = "mount-share"

// User owns the files, where the VM has it; root does elsewhere.
const User = "glov"

const fuseDevice = "/dev/fuse"

// Run mounts the host's share name at dir and serves it until ctx ends or
// the mount is gone. It runs as a unit of its own, so that the mount outlives
// the Guest Service, updates included.
func Run(ctx context.Context, name, dir string, ro bool) error {
	// One left by a run that was killed answers nothing.
	for unmountOurs(dir) {
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	fd, err := unix.Open(fuseDevice, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return noFUSE(err)
	}
	// Everyone in the VM may use it, as anyone there can reach the host's
	// port: the VM is the boundary. So the kernel checks no modes.
	opts := fmt.Sprintf("fd=%d,rootmode=40000,user_id=0,group_id=0,allow_other,max_read=%d", fd, maxData)
	flags := uintptr(unix.MS_NOSUID | unix.MS_NODEV)
	if ro {
		flags |= unix.MS_RDONLY
	}
	if err := unix.Mount(source(name), dir, "fuse", flags, opts); err != nil {
		return fmt.Errorf("mount %s: %w", dir, err)
	}
	defer unix.Unmount(dir, unix.MNT_DETACH)
	p := newPump(os.NewFile(uintptr(fd), fuseDevice), func() string { return hello(name) },
		func() (Conn, error) { return transport.DialVsockHostWithin(HostPort, 300*time.Millisecond) })
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- p.serve() }()
	go p.connect(ctx)
	notifyReady()
	select {
	case <-ctx.Done():
		return nil
	case err := <-served:
		return fmt.Errorf("the mount ended: %w", err)
	}
}

func source(name string) string { return "glov:" + name }

// hello is a connection's first line.
func hello(name string) string {
	uid := "0"
	if u, err := user.Lookup(User); err == nil {
		uid = u.Uid
	}
	return "glov-mount 1 " + uid + " " + name
}

func noFUSE(err error) error {
	return fmt.Errorf("this guest's kernel has no FUSE (%w), which a mounted share needs: use a share without --mount", err)
}

// notifyReady tells systemd the mount is there (Type=notify).
func notifyReady() {
	addr := os.Getenv("NOTIFY_SOCKET")
	if addr == "" {
		return
	}
	c, err := net.Dial("unixgram", addr)
	if err != nil {
		slog.Warn("systemd not told", "err", err)
		return
	}
	defer c.Close()
	c.Write([]byte("READY=1"))
}

// unmountOurs detaches a mount of ours that is the topmost at dir.
func unmountOurs(dir string) bool {
	return mounted(dir) != "" && unix.Unmount(dir, unix.MNT_DETACH) == nil
}

// mounted is the source of the mount of ours at dir, or empty.
func mounted(dir string) string {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	return findMount(string(b), dir)
}

// Share is one mount of mount.sync's.
type Share struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// SyncParams are mount.sync's.
type SyncParams struct {
	Shares []Share `json:"shares"`
}

// SyncResult says why each share that is not mounted is not.
type SyncResult struct {
	Problems map[string]string `json:"problems,omitempty"`
}

// Units keeps one systemd unit per mounted share, which are also the record
// of what is mounted: they mount at boot, before the Guest Service answers.
type Units struct {
	dir, exe string
	ctl      func(args ...string) error
	// check refuses a new mount at a path.
	check func(path string) error
	// clean removes what a mount leaves behind.
	clean func(path string)
}

// NewUnits returns the units of this guest, which run the installed exe.
func NewUnits(exe string) *Units {
	return &Units{dir: "/etc/systemd/system", exe: exe, check: checkNew,
		ctl: func(args ...string) error {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			out, err := osexec.CommandContext(ctx, "systemctl", args...).CombinedOutput()
			if err != nil {
				return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
			}
			return nil
		},
		clean: func(path string) {
			for unmountOurs(path) {
			}
			os.Remove(path) // if it is empty
		}}
}

const unitPrefix = "glov-mount-"

// unit is s's, whose first line keeps the path for Sync. Name and path come
// from the host; quote keeps a path from being read as more than one.
func (u *Units) unit(s Share) string {
	args := Command
	if s.ReadOnly {
		args += " --ro"
	}
	return "# " + s.Path + `
[Unit]
Description=glov share ` + s.Name + `
After=local-fs.target systemd-modules-load.service
Before=glov-guest.service
StartLimitIntervalSec=0

[Service]
Type=notify
ExecStart=` + u.exe + " " + args + " " + s.Name + " " + quote(s.Path) + `
Restart=always
RestartSec=1
TimeoutStartSec=20
TimeoutStopSec=5

[Install]
WantedBy=multi-user.target
`
}

// quote makes p one argument of a unit's ExecStart.
func quote(p string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$").Replace(p) + `"`
}

func checkShare(s Share) error {
	for _, c := range s.Name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._-", c)) {
			return fmt.Errorf("share name %q", s.Name)
		}
	}
	if s.Name == "" || s.Name[0] == '-' {
		return fmt.Errorf("share name %q", s.Name)
	}
	if !strings.HasPrefix(s.Path, "/mnt/") || filepath.Clean(s.Path) != s.Path || strings.ContainsFunc(s.Path, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("guest path %q is not a clean path below /mnt", s.Path)
	}
	return nil
}

// checkNew refuses to mount where the kernel cannot, or over files, which the
// mount would hide.
func checkNew(path string) error {
	fd, err := unix.Open(fuseDevice, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return noFUSE(err)
	}
	unix.Close(fd)
	entries, err := os.ReadDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("%s in the guest holds files already, such as an earlier share's copy, which the mount would hide: move or delete them", path)
	}
	return nil
}

// Sync makes the guest's mounts exactly p.Shares.
func (u *Units) Sync(p SyncParams) (SyncResult, error) {
	res := SyncResult{Problems: map[string]string{}}
	want := map[string]Share{} // by file name
	for _, s := range p.Shares {
		if err := checkShare(s); err != nil {
			return res, proto.Errorf(proto.CodeInvalidParams, "%v", err)
		}
		want[unitPrefix+s.Name+".service"] = s
	}
	have, err := filepath.Glob(filepath.Join(u.dir, unitPrefix+"*.service"))
	if err != nil {
		return res, proto.FromOS(err)
	}
	same := map[string]bool{}
	for _, f := range have {
		name := filepath.Base(f)
		text, err := os.ReadFile(f)
		if err != nil {
			return res, proto.FromOS(err)
		}
		if s, ok := want[name]; ok && string(text) == u.unit(s) {
			same[name] = true
			continue
		}
		if err := u.ctl("disable", "--now", name); err != nil {
			slog.Warn("a mounted share's unit", "err", err)
		}
		if err := os.Remove(f); err != nil {
			return res, proto.FromOS(err)
		}
		first, _, _ := strings.Cut(string(text), "\n")
		if path, ok := strings.CutPrefix(first, "# "); ok && checkShare(Share{Name: "x", Path: path}) == nil {
			u.clean(path)
		}
		slog.Info("share unmounted", "unit", name)
	}
	for name, s := range want {
		if !same[name] {
			if err := u.check(s.Path); err != nil {
				res.Problems[s.Name] = err.Error()
				continue
			}
			if err := os.WriteFile(filepath.Join(u.dir, name), []byte(u.unit(s)), 0o644); err != nil {
				return res, proto.FromOS(err)
			}
			if err := u.ctl("daemon-reload"); err != nil {
				return res, proto.FromOS(err)
			}
		}
		// Nothing to do for one that runs.
		if err := u.ctl("enable", "--now", name); err != nil {
			res.Problems[s.Name] = err.Error() + "; journalctl -u " + name + " in the guest says more"
			continue
		}
		if !same[name] {
			slog.Info("share mounted", "share", s.Name, "path", s.Path)
		}
	}
	return res, nil
}
