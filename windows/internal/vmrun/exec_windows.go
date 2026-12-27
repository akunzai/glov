package vmrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/Microsoft/go-winio"
	"github.com/Microsoft/go-winio/pkg/guid"
	"golang.org/x/sys/windows"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/broker"
	"github.com/akunzai/glov/windows/internal/guest"
	"github.com/akunzai/glov/windows/internal/rpc"
	"github.com/akunzai/glov/windows/internal/winsec"
)

// guest is the running VM id's Guest Service connection and guestInfo.run.
func (m *Manager) guest(id string) (*rpc.Client, string, error) {
	r, ok := m.get(id)
	if !ok {
		return nil, "", ErrNotRunning
	}
	return r.session.guest()
}

func (m *Manager) jobsOf(id string) (*jobs, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return nil, ErrNoJob
	}
	return j, nil
}

// ExecStart starts p in the VM's guest and returns the job's ID.
func (m *Manager) ExecStart(ctx context.Context, id string, p ExecParams) (string, error) {
	job, _, err := m.execStart(ctx, id, p, nil)
	return job, err
}

// ExecSpool is ExecStart with all output kept in spool, which ExecEnd closes;
// on an error the caller does. The command ends with the connection to the Guest
// Service, unless leased is false: that service is too old.
func (m *Manager) ExecSpool(ctx context.Context, id string, p ExecParams, spool Spool) (job string, leased bool, err error) {
	r, ok := m.get(id)
	if !ok {
		return "", false, ErrNotRunning
	}
	p.Lease = r.session.currentLease()
	// A command that wrote too much is stopped at once, however slowly its
	// output is read.
	spool.full = func(job string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		m.ExecKill(ctx, id, job) // ExecEnd tries again
	}
	return m.execStart(ctx, id, p, &spool)
}

func (m *Manager) execStart(ctx context.Context, id string, p ExecParams, spool *Spool) (job string, leased bool, err error) {
	c, run, err := m.guest(id)
	if err != nil {
		return "", false, err
	}
	j, err := m.jobsOf(id)
	if err != nil {
		return "", false, err
	}
	defer j.begin()()
	var res struct {
		PID    int  `json:"pid"`
		Leased bool `json:"leased"`
	}
	if err := c.Call(ctx, "exec.start", p, &res); err != nil {
		return "", false, err
	}
	return j.started(res.PID, run, p.Maintenance, spool), res.Leased, nil
}

// ExecEnd ends a job of ExecSpool if it still runs, and forgets it. While the
// Guest Service does not answer it waits for it, until ctx ends.
func (m *Manager) ExecEnd(ctx context.Context, id, job string) error {
	j, err := m.jobsOf(id)
	if err != nil {
		return err
	}
	defer j.end(job)
	for {
		if _, err := j.pid(job); err != nil {
			return nil // it has ended
		}
		err := m.ExecKill(ctx, id, job)
		if pe, ok := errors.AsType[*proto.Error](err); ok && pe.Code == proto.CodeNotFound {
			j.forget(job)
			return nil
		} else if ok || err == nil || errors.Is(err, ErrNotRunning) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(redialWait):
		}
	}
}

// ExecRead returns a job's output from cursor on, at most max bytes.
func (m *Manager) ExecRead(id, job string, cursor, max int) (Read, error) {
	j, err := m.jobsOf(id)
	if err != nil {
		return Read{}, err
	}
	return j.read(job, cursor, max)
}

// ExecKill ends a running job's process tree.
func (m *Manager) ExecKill(ctx context.Context, id, job string) error {
	j, err := m.jobsOf(id)
	if err != nil {
		return err
	}
	pid, err := j.pid(job)
	if err != nil {
		return err
	}
	c, _, err := m.guest(id)
	if err != nil {
		return err
	}
	return c.Call(ctx, "exec.kill", map[string]int{"pid": pid}, nil)
}

// GuestCall passes one of FileMethods or SyncMethods, or guest.stats for
// vm.stats, or secrets.sync for a harness's tmpfs secrets, or display.set for
// screen.fit, to the VM's Guest Service.
func (m *Manager) GuestCall(ctx context.Context, id, method string, params, result any) error {
	if !FileMethods[method] && !SyncMethods[method] && method != "guest.stats" && method != "secrets.sync" && method != "display.set" {
		return errors.New("not a Guest Service method glovd passes on: " + method)
	}
	c, _, err := m.guest(id)
	if err != nil {
		return err
	}
	return c.Call(ctx, method, params, result)
}

// DialSSH connects to the running VM id's SSH relay, which pipes the
// connection to the guest's sshd.
func (m *Manager) DialSSH(ctx context.Context, id string) (io.ReadWriteCloser, error) {
	return m.Dial(ctx, id, guest.SSHPort)
}

// Dial connects to vsock port on the running VM id, giving up after 10 s.
func (m *Manager) Dial(ctx context.Context, id string, port uint32) (net.Conn, error) {
	if !m.Running(id) {
		return nil, ErrNotRunning
	}
	vmID, err := guid.FromString(id)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return guest.DialPort(ctx, vmID, port)
}

// displayWait is how long DialDisplay looks for the pipe of a VM that runs:
// one that just started has none yet, and one that is stopping none any more.
const displayWait = 2 * time.Second

// DialDisplay connects to the RDP server of the running VM id's display.
func (m *Manager) DialDisplay(ctx context.Context, id string) (net.Conn, error) {
	for start := time.Now(); ; {
		if !m.Running(id) {
			return nil, ErrNotRunning
		}
		c, err := dialDisplay(ctx, broker.DisplayPipe(id), winsec.SYSTEM)
		if !errors.Is(err, ErrNoDisplay) || time.Since(start) >= displayWait {
			return c, err
		}
		select {
		case <-time.After(100 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// dialDisplay connects to the pipe at path, which must be wantOwner's: any
// user can make a pipe of that name while the VM is off, but only Windows
// one that SYSTEM owns, as it does for a VM's worker process. The server
// learns nothing about who connects.
func dialDisplay(ctx context.Context, path, wantOwner string) (net.Conn, error) {
	c, err := winio.DialPipeContext(ctx, path)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return nil, ErrNoDisplay
	}
	if err != nil {
		return nil, fmt.Errorf("connect to the VM's display: %w", err)
	}
	owner, err := winsec.PipeOwner(c)
	if err == nil && owner != wantOwner {
		err = fmt.Errorf("%s is owned by %s, not %s: another program holds the VM's display pipe", path, owner, wantOwner)
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}
