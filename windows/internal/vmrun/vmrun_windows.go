// Package vmrun runs provisioned VMs through glov-broker and keeps a
// session with each one's Guest Service. A VM outlives glovd: the broker
// keeps it running when glovd's connection ends, and Adopt finds it again
// by its ID.
package vmrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Microsoft/go-winio"
	"github.com/Microsoft/go-winio/pkg/guid"
	"golang.org/x/sys/windows"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/broker"
	"github.com/akunzai/glov/windows/internal/egress"
	"github.com/akunzai/glov/windows/internal/guest"
	"github.com/akunzai/glov/windows/internal/hcs"
	"github.com/akunzai/glov/windows/internal/rpc"
)

// pollInterval is how often a running VM's state is checked.
const pollInterval = time.Second

// Host is what Manager asks of glov-broker; *broker.Conn is the real one.
type Host interface {
	NewID(ctx context.Context) (string, error)
	ReleaseID(ctx context.Context, id string) error
	Create(ctx context.Context, p broker.CreateParams) error
	Start(ctx context.Context, id string) error
	State(ctx context.Context, id string) (string, error)
	Shutdown(ctx context.Context, id string) error
	Terminate(ctx context.Context, id string) error
	Stats(ctx context.Context, id string) (broker.Stats, error)
	// CheckWindows fails if the broker is too old to make Windows VMs.
	CheckWindows(ctx context.Context) error
	// CheckStorage fails if the broker is too old for Spec.Storage.
	CheckStorage(ctx context.Context) error
}

// Manager tracks the VMs glovd runs.
type Manager struct {
	host Host
	mu   sync.Mutex
	vms  map[string]*running // by ID
	jobs map[string]*jobs    // by ID, kept after a VM stops so its jobs can be read
	// stopTimeout is StopTimeout, shortened by tests.
	stopTimeout time.Duration
}

// NewManager returns a Manager with no VMs, which runs them through host.
func NewManager(host Host) *Manager {
	return &Manager{host: host, vms: map[string]*running{}, jobs: map[string]*jobs{}, stopTimeout: StopTimeout}
}

// system is what Stop and Usage ask of a running VM's compute system;
// brokerVM is the real one.
type system interface {
	Shutdown() error
	Terminate() error
	Stats() (broker.Stats, error)
}

// brokerVM is a VM's compute system, through glov-broker.
type brokerVM struct {
	host Host
	id   string
}

// callTimeout bounds a broker call that does not wait on the guest.
const callTimeout = 30 * time.Second

func callContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), callTimeout)
}

// Shutdown returns once the guest has taken the request, which can take
// long; Stop bounds it.
func (v brokerVM) Shutdown() error { return v.host.Shutdown(context.Background(), v.id) }

func (v brokerVM) Terminate() error {
	ctx, cancel := callContext()
	defer cancel()
	return v.host.Terminate(ctx, v.id)
}

func (v brokerVM) Stats() (broker.Stats, error) {
	ctx, cancel := callContext()
	defer cancel()
	return v.host.Stats(ctx, v.id)
}

func (v brokerVM) State() (string, error) {
	ctx, cancel := callContext()
	defer cancel()
	return v.host.State(ctx, v.id)
}

// NewID asks the broker for a new VM's ID.
func (m *Manager) NewID(ctx context.Context) (string, error) { return m.host.NewID(ctx) }

// CheckWindows fails if glov-broker is too old to make Windows VMs.
func (m *Manager) CheckWindows(ctx context.Context) error { return m.host.CheckWindows(ctx) }

// CheckStorage fails if glov-broker is too old for Spec.Storage.
func (m *Manager) CheckStorage(ctx context.Context) error { return m.host.CheckStorage(ctx) }

type running struct {
	spec    Spec
	sys     system
	session *Session
	exited  chan struct{} // closed once HCS no longer runs the VM
	stopped chan struct{} // closed once glovd has cleaned up after it
	cancel  context.CancelFunc
}

// Start boots the VM. It returns once HCS has started it; the Guest Service
// comes up seconds later (WaitGuest).
func (m *Manager) Start(spec Spec) error {
	id, err := guid.FromString(spec.ID)
	if err != nil {
		return fmt.Errorf("VM ID: %w", err)
	}
	isWindows := spec.OS == api.Windows
	if !isWindows && spec.Egress == nil {
		return fmt.Errorf("VM %s has no egress proxy: every Linux VM on Windows is isolated", spec.Name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.vms[spec.ID]; ok {
		return fmt.Errorf("VM %s is already running", spec.Name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	sys := brokerVM{m.host, spec.ID}
	started := false
	defer func() {
		if !started {
			revokeMedia(spec)
		}
	}()
	// The VM's worker process opens its disks as the VM's own account.
	// glovd may have reset the data directory's ACLs since, so grant
	// again on every start. The grant is glovd's, made as the user, so it
	// reaches only files the user may change.
	for _, p := range slices.Concat([]string{spec.Disk}, spec.Snapshots, []string{spec.Template, spec.BaseDisk}, spec.Media) {
		if p == "" {
			continue
		}
		if err := hcs.GrantVmAccess(spec.ID, p); err != nil {
			return fmt.Errorf("grant the VM %s: %w", p, err)
		}
	}
	closeConsole := func() {} // a Windows VM has no serial console
	params := broker.CreateParams{ID: spec.ID, CPUs: spec.CPUs, MemoryMiB: spec.MemoryMiB, Disk: spec.Disk, Storage: spec.Storage}
	if isWindows {
		params.OS, params.Media, params.KeepRunning = broker.Windows, spec.Media, len(spec.Media) == 0
	} else {
		params.SecureBoot, params.KeepRunning = spec.SecureBoot, true
		ln, err := broker.ListenConsole(spec.ID)
		if err != nil {
			return fmt.Errorf("console pipe: %w", err)
		}
		closeConsole = func() { ln.Close() }
		// Accepting before Create: the VM's worker connects to COM1 once, as
		// the system is created, and a pipe not yet accepting answers busy.
		go logConsole(ln, filepath.Join(spec.Dir, ConsoleLog))
	}
	err = m.host.Create(ctx, params)
	if errors.Is(err, broker.ErrAlreadyRunning) {
		// Running unseen, as after glovd restarted: adopted rather than
		// started twice.
		closeConsole()
		m.adopt(spec, id, sys)
		return fmt.Errorf("VM %s is already running", spec.Name)
	}
	if err != nil {
		closeConsole()
		return fmt.Errorf("create the VM: %w", err)
	}
	// The guest's ports can be bound only once the system exists, and must be
	// before the guest boots.
	ports, err := listenPorts(spec, id)
	if err != nil {
		closePorts(ports)
		sys.Terminate()
		closeConsole()
		return err
	}
	if err := m.host.Start(ctx, spec.ID); err != nil {
		closePorts(ports)
		sys.Terminate()
		closeConsole()
		return fmt.Errorf("start the VM: %w", err)
	}
	started = true
	m.track(spec, id, sys, ports)
	// The pipe's name stays taken while its listener is open, and the next
	// start needs it: a worker that never connected must not hold it.
	r := m.vms[spec.ID]
	go func() { <-r.exited; closeConsole() }()
	slog.Info("VM started", "vm", spec.Name)
	return nil
}

// revokeMedia undoes Start's grants on the install media: Windows' own is
// shared by every install.
func revokeMedia(spec Spec) {
	for _, p := range spec.Media {
		if err := hcs.RevokeVmAccess(spec.ID, p); err != nil {
			slog.Warn("revoke the VM's access", "vm", spec.Name, "path", p, "err", err)
		}
	}
}

// hostPort is a host port one VM's guest can connect to.
type hostPort struct {
	ln    net.Listener
	serve func(net.Listener)
}

func closePorts(ports []hostPort) {
	for _, p := range ports {
		p.ln.Close()
	}
}

// listenPorts binds the only host ports the isolated guest of spec's VM can
// reach, and returns those it could with an error for the others. Only that
// VM can connect to them: the listeners name its ID.
func listenPorts(spec Spec, id guid.GUID) ([]hostPort, error) {
	var ports []hostPort
	var errs []error
	listen := func(what string, port uint32, serve func(net.Listener)) {
		l, err := winio.ListenHvsock(&winio.HvsockAddr{VMID: id, ServiceID: winio.VsockServiceID(port)})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", what, err))
			return
		}
		ports = append(ports, hostPort{l, serve})
	}
	if spec.Egress != nil {
		listen("egress proxy", egress.Port, spec.Egress.Serve)
	}
	if spec.Peers != nil {
		listen("peer VMs", PeerPort, spec.Peers)
	}
	if spec.Mounts != nil {
		listen("mounted shares", MountPort, spec.Mounts)
	}
	return ports, errors.Join(errs...)
}

// adopt tracks spec's running system sys; m.mu is held. A Windows VM has
// no host ports, nor has a Linux VM made before every one was isolated,
// which keeps running without them until it stops.
func (m *Manager) adopt(spec Spec, id guid.GUID, sys brokerVM) {
	ports, err := listenPorts(spec, id)
	if err != nil {
		slog.Warn("VM found running without some of its host ports", "vm", spec.Name, "err", err)
	}
	m.track(spec, id, sys, ports)
}

// Adopt tracks spec's VM if it is running, as after glovd restarts.
func (m *Manager) Adopt(spec Spec) {
	id, err := guid.FromString(spec.ID)
	if err != nil {
		return
	}
	sys := brokerVM{m.host, spec.ID}
	state, err := sys.State()
	if err != nil {
		slog.Warn("VM not adopted", "vm", spec.Name, "err", err)
		return
	}
	if state == "" {
		return
	}
	if state != broker.Running {
		sys.Terminate()
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.vms[spec.ID]; ok {
		return
	}
	m.adopt(spec, id, sys)
	slog.Info("VM found running", "vm", spec.Name)
}

// track starts watching a running system and serving ports, which it closes
// once the VM stops; m.mu is held.
func (m *Manager) track(spec Spec, id guid.GUID, sys brokerVM, ports []hostPort) {
	ctx, cancel := context.WithCancel(context.Background())
	j, ok := m.jobs[spec.ID]
	if !ok {
		j = newJobs()
		m.jobs[spec.ID] = j
	}
	dial := func(ctx context.Context, notify rpc.NotifyFunc) (*rpc.Client, error) {
		return guest.Dial(ctx, id, notify)
	}
	r := &running{spec: spec, sys: sys, session: newSession(spec.Name, j, dial), exited: make(chan struct{}), stopped: make(chan struct{}), cancel: cancel}
	r.session.onReady, r.session.onNotify = spec.OnReady, spec.OnNotify
	m.vms[spec.ID] = r
	go r.session.Run(ctx)
	for _, p := range ports {
		go p.serve(p.ln)
	}
	go func() {
		t := time.NewTicker(pollInterval)
		defer t.Stop()
		unknown := false
	watch:
		for {
			// Only an answer ends the watch, as the VM is turned off after
			// it. A broker restarting for an upgrade fails a call or two,
			// and HCS may fail one; the VM runs on meanwhile.
			state, err := sys.State()
			if err == nil && state != broker.Running {
				break
			}
			if err != nil && !unknown {
				slog.Warn("cannot tell whether the VM still runs; asking again", "vm", spec.Name, "err", err)
			}
			unknown = err != nil
			select {
			case <-ctx.Done():
				break watch
			case <-t.C:
			}
		}
		close(r.exited)
		cancel()
		// HCS calls can hang while the host shuts down; say which.
		slow(spec.Name, "terminating the compute system", func() { sys.Terminate() })
		if spec.OnStopped != nil {
			spec.OnStopped()
		}
		// Only now may the VM start again: the broker goes by its ID, so
		// this Terminate would turn a new run off.
		m.mu.Lock()
		delete(m.vms, spec.ID)
		m.mu.Unlock()
		closePorts(ports)
		revokeMedia(spec)
		r.session.Stopped()
		close(r.stopped)
		slog.Info("VM stopped", "vm", spec.Name)
	}()
}

func (m *Manager) get(id string) (*running, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.vms[id]
	return r, ok
}

// Running reports whether the VM with ID id runs.
func (m *Manager) Running(id string) bool {
	_, ok := m.get(id)
	return ok
}

// AnyRunning reports whether any VM runs, however it was started; a VM drops
// out within pollInterval of stopping by itself.
func (m *Manager) AnyRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.vms) > 0
}

// Info is the VM's state for vm.status: "running" with its Guest Service, or
// "stopped".
func (m *Manager) Info(id string) (string, *api.GuestService) {
	r, ok := m.get(id)
	if !ok {
		return "stopped", nil
	}
	return "running", r.session.Status()
}

// GuestEnds counts the connections to the Guest Service that have ended since
// the VM was started here: a guest that restarts by itself ends one, and one
// that is only slow to answer does not.
func (m *Manager) GuestEnds(id string) int {
	r, ok := m.get(id)
	if !ok {
		return 0
	}
	return r.session.ends()
}

// ExecRunning counts the VM's exec jobs that have not exited, without glovd's
// own (Maintenance) and Commands.
func (m *Manager) ExecRunning(id string) int {
	m.mu.Lock()
	j := m.jobs[id]
	m.mu.Unlock()
	if j == nil {
		return 0
	}
	return j.running()
}

// Stop powers the VM off: through the guest, waiting up to StopTimeout, then
// by turning it off. force turns it off at once, and ends a graceful Stop
// still waiting on the same VM. It returns once glovd has cleaned up after
// the VM, or cleanupGrace after HCS stopped running it.
func (m *Manager) Stop(ctx context.Context, id string, force bool) error {
	r, ok := m.get(id)
	if !ok {
		return ErrNotRunning
	}
	if !force {
		// HCS can leave the shutdown operation pending for good, as on a
		// guest whose integration services are not answering, so
		// StopTimeout bounds the call too. Terminate below does not wait
		// for it: both hold the handle's lock shared, and only Close, once
		// the VM has exited, takes it exclusively.
		shutdown := make(chan error, 1)
		go func() { shutdown <- r.sys.Shutdown() }()
		timeout := time.After(m.stopTimeout)
	wait:
		for {
			select {
			case err := <-shutdown:
				if err != nil {
					slog.Warn("graceful shutdown refused; turning the VM off", "vm", r.spec.Name, "err", err)
					break wait
				}
				shutdown = nil // taken; wait for the VM to exit
			case <-r.exited:
				return r.cleanedUp(ctx)
			case <-timeout:
				slog.Warn("the VM did not stop in time; turning it off", "vm", r.spec.Name, "timeout", m.stopTimeout)
				break wait
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	select {
	case <-r.exited:
	default:
		if err := r.sys.Terminate(); err != nil {
			// The VM may have exited just then; else it runs on, and is
			// still watched.
			select {
			case <-r.exited:
			case <-time.After(2 * pollInterval):
				return fmt.Errorf("cannot turn VM %s off, it still runs: %w", r.spec.Name, err)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	r.cancel()
	select {
	case <-r.exited:
		return r.cleanedUp(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// cleanupGrace bounds how long Stop waits, once the VM has exited, for
// glovd's cleanup after it; that waits on HCS, which can hang while
// the host shuts down.
const cleanupGrace = 10 * time.Second

func (r *running) cleanedUp(ctx context.Context) error {
	select {
	case <-r.stopped:
	case <-time.After(cleanupGrace):
		slog.Warn("the VM stopped but cleaning up after it has not finished", "vm", r.spec.Name, "after", cleanupGrace)
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// slow runs f, warning if it is still running after a few seconds.
func slow(vm, what string, f func()) {
	t := time.AfterFunc(5*time.Second, func() { slog.Warn("still "+what, "vm", vm) })
	defer t.Stop()
	f()
}

// Release revokes the base disk and media grants Start added for spec's VM,
// so a deleted VM leaves nothing behind on the shared images, forgets its
// jobs, and gives its ID back to the broker, whatever of that fails.
func (m *Manager) Release(spec Spec) error {
	revokeMedia(spec)
	m.mu.Lock()
	delete(m.jobs, spec.ID)
	m.mu.Unlock()
	var revoked error
	if spec.BaseDisk != "" {
		revoked = hcs.RevokeVmAccess(spec.ID, spec.BaseDisk)
	}
	ctx, cancel := callContext()
	defer cancel()
	return errors.Join(revoked, m.host.ReleaseID(ctx, spec.ID))
}

// WaitGuest waits until the VM's Guest Service answers.
func (m *Manager) WaitGuest(ctx context.Context, id string) error {
	for {
		r, ok := m.get(id)
		if !ok {
			return ErrNotRunning
		}
		if r.session.ready() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.stopped:
			return ErrNotRunning
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// logConsole copies the VM's serial console to path. HCS connects once per
// boot; a console left from before glovd restarted is not reattached.
func logConsole(ln net.Listener, path string) {
	defer ln.Close()
	c, err := ln.Accept()
	if err != nil {
		return
	}
	defer c.Close()
	f, err := os.Create(path)
	if err != nil {
		slog.Warn("console log", "err", err)
		io.Copy(io.Discard, c)
		return
	}
	defer f.Close()
	// Truncating keeps the old creation time, which tells glov vm console
	// one boot's log from the next.
	now := windows.NsecToFiletime(time.Now().UnixNano())
	if err := windows.SetFileTime(windows.Handle(f.Fd()), &now, nil, nil); err != nil {
		slog.Warn("console log", "err", err)
	}
	// The guest decides what it writes here, outside its disk's size.
	io.CopyN(f, c, consoleLogLimit)
	io.Copy(io.Discard, c)
}

// consoleLogLimit is what one boot's console log may hold.
const consoleLogLimit = 64 << 20
