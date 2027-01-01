package broker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime"
	"sync"
	"time"

	"github.com/Microsoft/go-winio/pkg/guid"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/hcs"
)

// System is a compute system the broker holds open; *hcs.System through
// HCSSystems is the real one.
type System interface {
	Start() error
	Shutdown() error
	Terminate() error
	State() (string, error)
	Stats() (Stats, error)
	Close()
}

// Systems creates and opens compute systems.
type Systems interface {
	Create(id string, vm VM) (System, error)
	// Open opens the system with ID id. Its error is ErrNoSystem if HCS
	// has none, and another if it could not say.
	Open(id string) (System, error)
}

// ErrNoSystem is Open's answer for an ID that HCS has no system for.
var ErrNoSystem = errors.New("no such compute system")

// VM is a compute system to create: an hcs.LinuxVM or hcs.WindowsVM.
type VM interface{ Document() map[string]any }

// Networks gives Windows VMs their network adapters.
type Networks interface {
	// Attach makes an adapter for sid's VM id, in place of any it had, on
	// a network only sid's VMs are on.
	Attach(id, sid string) (hcs.Adapter, error)
	// Detach removes VM id's adapter, if it has one.
	Detach(id string)
}

// Caller is who is on a connection.
type Caller struct {
	SID string
	// Session is the caller's Remote Desktop session (TokenSessionId), the
	// one WTS_SESSION_LOGOFF names at sign-out; not a logon session LUID.
	Session uint32
	// OpenDisk checks that path, under the folder storage or else the
	// caller's glov home, is a disk the caller may boot, opening it as the
	// caller, and keeps it and its folders from being renamed or replaced
	// until release runs. real is the path HCS opens it by.
	OpenDisk func(storage, path string) (real string, release func(), err error)
	// OpenMedia is OpenDisk for an install image, always in the glov home.
	OpenMedia func(path string) (real string, release func(), err error)
}

// DefaultStopTimeout bounds a guest's own shutdown when the broker stops
// VMs (sign-out, host shutdown), as glovd's vm stop does.
const DefaultStopTimeout = 60 * time.Second

// Server serves the broker's methods.
type Server struct {
	Owners   *Owners
	HCS      Systems
	Networks Networks
	// Certificate is what Windows VMs' displays need of the host.
	Certificate interface{ Ensure() error }
	Version     string
	// StopTimeout is DefaultStopTimeout, shortened by tests.
	StopTimeout time.Duration

	// vmLocks are held by VM ID for what makes or ends the VM's compute
	// system and adapter: one run's cleanup must not reach the next.
	vmLocksMu sync.Mutex
	vmLocks   map[string]*vmLock

	mu       sync.Mutex
	held     map[string]System // by ID: VMs started to keep running, or found running
	sessions map[uint32]string // Remote Desktop session -> SID of a user who called from it
	// SignedIn reports whether sid is signed in to a session other than
	// except; nil counts only the sessions callers came from.
	SignedIn func(sid string, except uint32) bool
	// Left reports whether the user sid is no longer signed in to session;
	// false when that cannot be told.
	Left func(session uint32, sid string) bool
}

// Methods returns the handlers for one connection from c. The returned
// end runs when the connection ends: it turns off the VMs started on it
// without KeepRunning.
func (s *Server) Methods(c Caller) (methods *proto.Server, end func()) {
	s.mu.Lock()
	if s.sessions == nil {
		s.sessions = map[uint32]string{}
	}
	s.sessions[c.Session] = c.SID
	s.mu.Unlock()

	conn := newConnVMs()
	m := proto.NewServer()
	m.Handle(MethodHello, func(Hello) (Hello, error) {
		return Hello{Protocol: Protocol, Revision: Revision, Version: s.Version}, nil
	})
	m.Handle(MethodNewID, func(struct{}) (IDParams, error) {
		// Any signed-in user may call; keep one from growing the file
		// without end.
		if ids, err := s.Owners.IDs(c.SID); err != nil {
			return IDParams{}, err
		} else if len(ids) >= MaxIDs {
			return IDParams{}, proto.Errorf(proto.CodeInvalidParams, "you hold %d VM IDs already; delete VMs first", len(ids))
		}
		id, err := guid.NewV4()
		if err != nil {
			return IDParams{}, err
		}
		if err := s.Owners.Add(id.String(), c.SID); err != nil {
			return IDParams{}, err
		}
		slog.Info("VM ID handed out", "id", id.String(), "user", c.SID)
		return IDParams{ID: id.String()}, nil
	})
	m.HandleAsync(MethodReleaseID, func(p IDParams) (struct{}, error) {
		if err := s.own(c, p.ID); err != nil {
			return struct{}{}, err
		}
		defer s.lock(p.ID)()
		sys, err := s.system(conn, p.ID)
		if err != nil {
			return struct{}{}, err
		}
		if sys != nil {
			state, err := s.state(p.ID, sys)
			if err != nil {
				return struct{}{}, err
			}
			if state == Running {
				return struct{}{}, proto.Errorf(proto.CodeInvalidParams, "VM %s is running", p.ID)
			}
			s.forget(conn, p.ID, sys)
		}
		s.Networks.Detach(p.ID)
		return struct{}{}, s.Owners.Remove(p.ID)
	})
	m.HandleAsync(MethodCreate, func(p CreateParams) (struct{}, error) {
		return struct{}{}, s.create(conn, c, p)
	})
	m.HandleAsync(MethodStart, func(p IDParams) (struct{}, error) {
		return struct{}{}, s.start(conn, c, p.ID)
	})
	m.Handle(MethodState, func(p IDParams) (State, error) {
		if err := s.own(c, p.ID); err != nil {
			return State{}, err
		}
		sys, err := s.system(conn, p.ID)
		if err != nil {
			return State{}, err
		}
		if sys == nil {
			// It may have stopped while no broker ran. This handler holds
			// up the connection's other calls, so it does not wait for one
			// that is making or ending the VM.
			if unlock := s.tryLock(p.ID); unlock != nil {
				s.Networks.Detach(p.ID)
				unlock()
			}
			return State{}, nil
		}
		state, err := s.state(p.ID, sys)
		return State{State: state}, err
	})
	m.HandleAsync(MethodShutdown, func(p IDParams) (struct{}, error) {
		sys, err := s.runningSystem(conn, c, p.ID)
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, sys.Shutdown()
	})
	m.HandleAsync(MethodTerminate, func(p IDParams) (struct{}, error) {
		if err := s.own(c, p.ID); err != nil {
			return struct{}{}, err
		}
		defer s.lock(p.ID)()
		sys, err := s.system(conn, p.ID)
		if err != nil {
			return struct{}{}, err
		}
		if sys != nil {
			s.forget(conn, p.ID, sys)
		} else {
			s.Networks.Detach(p.ID)
		}
		return struct{}{}, nil
	})
	m.Handle(MethodStats, func(p IDParams) (Stats, error) {
		sys, err := s.runningSystem(conn, c, p.ID)
		if err != nil {
			return Stats{}, err
		}
		return sys.Stats()
	})
	return m, func() { s.end(conn, c) }
}

// end cleans up after a connection, as Methods says.
func (s *Server) end(conn *connVMs, c Caller) {
	conn.mu.Lock()
	vms, pending := conn.vms, conn.created
	conn.vms, conn.created = map[string]System{}, map[string]created{}
	conn.ended = true
	conn.mu.Unlock()
	for id, cr := range pending {
		cr.release()
		if _, ok := vms[id]; !ok {
			slog.Info("removing a VM created but not started", "id", id, "user", c.SID)
			unlock := s.lock(id)
			s.forget(conn, id, cr.sys)
			unlock()
		}
	}
	for id, sys := range vms {
		slog.Info("turning off a VM whose connection ended", "id", id, "user", c.SID)
		unlock := s.lock(id)
		s.forget(conn, id, sys)
		unlock()
	}
}

// vmLock is a VM ID's lock while refs hold it or wait for it.
type vmLock struct {
	sync.Mutex
	refs int
}

// lock takes the lock of VM id, which exists only while it is used: users
// can have any number of IDs one after the other.
func (s *Server) lock(id string) (unlock func()) {
	s.vmLocksMu.Lock()
	l := s.vmLocks[id]
	if l == nil {
		l = s.newVMLock(id)
	}
	l.refs++
	s.vmLocksMu.Unlock()
	l.Lock()
	return func() { s.unlock(id, l) }
}

// tryLock is lock if nobody has the lock of VM id, or else nil.
func (s *Server) tryLock(id string) (unlock func()) {
	s.vmLocksMu.Lock()
	defer s.vmLocksMu.Unlock()
	if s.vmLocks[id] != nil {
		return nil
	}
	l := s.newVMLock(id)
	l.refs++
	l.Lock()
	return func() { s.unlock(id, l) }
}

// newVMLock adds VM id's lock; s.vmLocksMu is held.
func (s *Server) newVMLock(id string) *vmLock {
	if s.vmLocks == nil {
		s.vmLocks = map[string]*vmLock{}
	}
	l := new(vmLock)
	s.vmLocks[id] = l
	return l
}

func (s *Server) unlock(id string, l *vmLock) {
	l.Unlock()
	s.vmLocksMu.Lock()
	defer s.vmLocksMu.Unlock()
	if l.refs--; l.refs == 0 {
		delete(s.vmLocks, id)
	}
}

// connVMs are one connection's VMs: those created on it without
// KeepRunning, and those created on it and not started yet.
type connVMs struct {
	mu      sync.Mutex
	vms     map[string]System
	created map[string]created
	ended   bool // a create still running then has nobody to start its VM
}

// created is a VM created and not started yet, with its disks pinned.
type created struct {
	sys     System
	release func()
}

func newConnVMs() *connVMs {
	return &connVMs{vms: map[string]System{}, created: map[string]created{}}
}

func (s *Server) own(c Caller, id string) error {
	// One spelling per ID, as id.new hands it out: the broker's maps are
	// keyed by it.
	if g, err := guid.FromString(id); err != nil || g.String() != id {
		return proto.Errorf(proto.CodeInvalidParams, "VM ID %q: not as id.new spells it", id)
	}
	if err := s.Owners.Check(id, c.SID); err != nil {
		if errors.Is(err, ErrNotOwner) {
			return proto.Errorf(proto.CodeInvalidParams, "VM %s: %v", id, err)
		}
		return err
	}
	return nil
}

// system returns the system with ID id: one started on conn, one the
// broker holds, or else one HCS has, which the broker then holds. It
// returns nil if HCS has none, and an error if HCS cannot say: a running VM
// must not pass for a stopped one.
func (s *Server) system(conn *connVMs, id string) (System, error) {
	conn.mu.Lock()
	sys, ok := conn.vms[id]
	conn.mu.Unlock()
	if ok {
		return sys, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if sys, ok := s.held[id]; ok {
		return sys, nil
	}
	sys, err := s.HCS.Open(id)
	if errors.Is(err, ErrNoSystem) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("look for VM %s: %w", id, err)
	}
	s.hold(id, sys)
	return sys, nil
}

// state is the state of VM id's system sys, or "" once HCS has none. A
// failed query alone says nothing: a stopped system HCS has cleaned up fails
// it, and so may a running one, which must not be turned off for it.
func (s *Server) state(id string, sys System) (string, error) {
	state, err := sys.State()
	if err == nil {
		return state, nil
	}
	again, openErr := s.HCS.Open(id)
	if errors.Is(openErr, ErrNoSystem) {
		return "", nil
	}
	if openErr != nil {
		return "", fmt.Errorf("state of VM %s: %w", id, errors.Join(err, openErr))
	}
	defer again.Close()
	if state, err = again.State(); err != nil {
		return "", fmt.Errorf("state of VM %s: %w", id, err)
	}
	return state, nil
}

// hold keeps sys as the system with ID id; s.mu is held.
func (s *Server) hold(id string, sys System) {
	if s.held == nil {
		s.held = map[string]System{}
	}
	s.held[id] = sys
}

// forget turns sys off and closes it, removes its network adapter, and drops
// it from conn and the held systems. The caller holds the VM's lock.
func (s *Server) forget(conn *connVMs, id string, sys System) {
	if sys.Terminate() != nil {
		// Off already, or a handle that no longer works.
		if again, err := s.HCS.Open(id); err == nil {
			again.Terminate()
			again.Close()
		}
	}
	s.Networks.Detach(id)
	conn.mu.Lock()
	if conn.vms[id] == sys {
		delete(conn.vms, id)
	}
	cr, pending := conn.created[id]
	if pending && cr.sys == sys {
		delete(conn.created, id)
	}
	conn.mu.Unlock()
	if pending && cr.sys == sys {
		cr.release() // the pins of a VM created but never started
	}
	s.mu.Lock()
	if s.held[id] == sys {
		delete(s.held, id)
	}
	s.mu.Unlock()
	sys.Close()
}

func (s *Server) runningSystem(conn *connVMs, c Caller, id string) (System, error) {
	if err := s.own(c, id); err != nil {
		return nil, err
	}
	sys, err := s.system(conn, id)
	if err != nil {
		return nil, err
	}
	if sys == nil {
		return nil, proto.Errorf(proto.CodeInvalidParams, "VM %s is not running", id)
	}
	return sys, nil
}

// MaxMedia is how many install images a Windows VM takes: Windows' own and
// the one with its answer file.
const MaxMedia = 2

func (s *Server) create(conn *connVMs, c Caller, p CreateParams) error {
	if err := s.own(c, p.ID); err != nil {
		return err
	}
	if _, err := guid.FromString(p.ID); err != nil {
		return proto.Errorf(proto.CodeInvalidParams, "VM ID %q: %v", p.ID, err)
	}
	switch {
	case p.CPUs < 1 || p.CPUs > runtime.NumCPU():
		return proto.Errorf(proto.CodeInvalidParams, "cpus must be 1 to %d", runtime.NumCPU())
	case p.MemoryMiB < 256 || p.MemoryMiB > 1<<20:
		return proto.Errorf(proto.CodeInvalidParams, "memory must be 256 MiB to 1 TiB")
	case p.Disk == "":
		return proto.Errorf(proto.CodeInvalidParams, "no disk")
	case p.OS != "" && p.OS != Windows:
		return proto.Errorf(proto.CodeInvalidParams, "os %q: want none or %q", p.OS, Windows)
	case p.OS == "" && len(p.Media) > 0:
		return proto.Errorf(proto.CodeInvalidParams, "only a Windows VM takes install media")
	case p.OS == Windows && (p.Seed != "" || len(p.Media) > MaxMedia):
		return proto.Errorf(proto.CodeInvalidParams, "a Windows VM takes no seed disk and at most %d install images", MaxMedia)
	}
	defer s.lock(p.ID)()
	// An id.release may have had the lock.
	if err := s.own(c, p.ID); err != nil {
		return err
	}
	// A system left from an earlier run holds the ID: a running one is the
	// caller's to adopt, a stopped one goes.
	sys, err := s.system(conn, p.ID)
	if err != nil {
		return err
	}
	if sys != nil {
		state, err := s.state(p.ID, sys)
		if err != nil {
			return err
		}
		if state == Running {
			return &proto.Error{Code: CodeAlreadyRunning, Message: fmt.Sprintf("VM %s is already running", p.ID)}
		}
		s.forget(conn, p.ID, sys)
	}
	var releases []func()
	release := func() {
		for _, r := range releases {
			r()
		}
	}
	pin := func(real string, r func(), err error) (string, error) {
		if err != nil {
			release()
			return "", proto.Errorf(proto.CodeInvalidParams, "%v", err)
		}
		releases = append(releases, r)
		return real, nil
	}
	disk, err := pin(c.OpenDisk(p.Storage, p.Disk))
	if err != nil {
		return err
	}
	seed := ""
	if p.Seed != "" {
		if seed, err = pin(c.OpenDisk("", p.Seed)); err != nil {
			return err
		}
	}
	var media []string
	for _, iso := range p.Media {
		real, err := pin(c.OpenMedia(iso))
		if err != nil {
			return err
		}
		media = append(media, real)
	}
	owner := OwnerPrefix + c.SID
	var vm VM = hcs.LinuxVM{
		Owner: owner, User: c.SID, CPUs: p.CPUs, MemoryMiB: p.MemoryMiB,
		Disk: disk, Seed: seed, Console: ConsolePipe(p.ID), KeepRunning: p.KeepRunning, SecureBoot: p.SecureBoot,
	}
	if p.OS == Windows {
		if err := s.Certificate.Ensure(); err != nil {
			release()
			return fmt.Errorf("prepare the VM's display: %w", err)
		}
		adapter, err := s.Networks.Attach(p.ID, c.SID)
		if err != nil {
			release()
			return fmt.Errorf("give the VM a network: %w", err)
		}
		vm = hcs.WindowsVM{
			Owner: owner, User: c.SID, CPUs: p.CPUs, MemoryMiB: p.MemoryMiB,
			Disk: disk, Media: media, Adapter: adapter, Display: DisplayPipe(p.ID), KeepRunning: p.KeepRunning,
		}
	}
	sys, err = s.HCS.Create(p.ID, vm)
	if err != nil {
		s.Networks.Detach(p.ID)
		release()
		return fmt.Errorf("create the VM: %w", err)
	}
	conn.mu.Lock()
	if conn.ended {
		conn.mu.Unlock()
		release()
		s.forget(conn, p.ID, sys)
		return errors.New("the connection ended while the VM was being created")
	}
	conn.created[p.ID] = created{sys: sys, release: release}
	if !p.KeepRunning {
		conn.vms[p.ID] = sys
	}
	conn.mu.Unlock()
	if p.KeepRunning {
		s.mu.Lock()
		s.hold(p.ID, sys)
		s.mu.Unlock()
	}
	return nil
}

func (s *Server) start(conn *connVMs, c Caller, id string) error {
	if err := s.own(c, id); err != nil {
		return err
	}
	conn.mu.Lock()
	cr, ok := conn.created[id]
	delete(conn.created, id)
	conn.mu.Unlock()
	if !ok {
		return proto.Errorf(proto.CodeInvalidParams, "VM %s was not created on this connection", id)
	}
	// HCS opens the disks now; then they need no pinning.
	err := cr.sys.Start()
	cr.release()
	if err != nil {
		defer s.lock(id)()
		s.forget(conn, id, cr.sys)
		return fmt.Errorf("start the VM: %w", err)
	}
	slog.Info("VM started", "id", id, "user", c.SID)
	return nil
}

// signOutWait is how long Windows may take to end a session it said is being
// signed out.
const signOutWait = 2 * time.Minute

// LoggedOff is SignedOut for the sessions that end around now. Which one a
// notice of Windows is about stands in memory that is its own only while the
// handler runs, and x/sys calls us after that: so each session is looked at.
// https://learn.microsoft.com/windows/win32/api/winsvc/nc-winsvc-lphandler_function_ex
func (s *Server) LoggedOff(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, signOutWait)
	defer cancel()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		s.mu.Lock()
		sessions := maps.Clone(s.sessions)
		s.mu.Unlock()
		for session, sid := range sessions {
			if s.Left(session, sid) {
				// Not ctx: a guest may take longer to shut down.
				go s.SignedOut(context.WithoutCancel(ctx), session)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// SignedOut stops the VMs of the user who called from session, unless
// they are still signed in to another session: glov there starts glovd
// again.
func (s *Server) SignedOut(ctx context.Context, session uint32) {
	s.mu.Lock()
	sid, ok := s.sessions[session]
	delete(s.sessions, session)
	for _, other := range s.sessions {
		if other == sid {
			ok = false
		}
	}
	s.mu.Unlock()
	if !ok || (s.SignedIn != nil && s.SignedIn(sid, session)) {
		return
	}
	slog.Info("user signed out; stopping their VMs", "user", sid, "session", session)
	s.Stop(ctx, sid)
}

// Stop shuts down the running VMs handed to sid, or every user's for sid
// "", all at once: through the guest, then by turning each off after
// StopTimeout. It returns when they have stopped or ctx ends.
func (s *Server) Stop(ctx context.Context, sid string) {
	ids, err := s.Owners.IDs(sid)
	if err != nil {
		slog.Warn("listing VM IDs", "err", err)
		return
	}
	timeout := s.StopTimeout
	if timeout == 0 {
		timeout = DefaultStopTimeout
	}
	none := newConnVMs()
	var wg sync.WaitGroup
	for _, id := range ids {
		sys, err := s.system(none, id)
		if err != nil {
			slog.Warn("VM not stopped", "id", id, "err", err)
		}
		if sys == nil {
			continue
		}
		// One whose state HCS cannot say is stopped as a running one.
		if state, err := s.state(id, sys); err == nil && state != Running {
			continue
		}
		wg.Go(func() {
			s.stopOne(ctx, id, sys, timeout)
			defer s.lock(id)()
			s.forget(none, id, sys)
			slog.Info("VM stopped", "id", id)
		})
	}
	wg.Wait()
}

// stopOne asks sys's guest to power off and waits up to timeout for it.
func (s *Server) stopOne(ctx context.Context, id string, sys System, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// HCS can leave the shutdown operation pending for good; forget then
	// terminates the system, which ends it.
	go sys.Shutdown()
	for {
		if state, err := s.state(id, sys); err == nil && state != Running {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}
