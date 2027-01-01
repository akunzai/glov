package broker

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/hcs"
	"github.com/akunzai/glov/windows/internal/rpc"
)

// fakeHCS keeps compute systems in memory.
type fakeHCS struct {
	openErr error // Open's answer
	mu      sync.Mutex
	systems map[string]*fakeSystem
}

type fakeSystem struct {
	h          *fakeHCS
	id         string
	vm         VM
	state      string
	terminated bool
	stateErr   error // State's answer
	// ignoreShutdown makes the guest never take the shutdown request.
	ignoreShutdown bool
}

func (h *fakeHCS) Create(id string, vm VM) (System, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.systems == nil {
		h.systems = map[string]*fakeSystem{}
	}
	if _, ok := h.systems[id]; ok {
		return nil, errors.New("exists")
	}
	s := &fakeSystem{h: h, id: id, vm: vm, state: "Created"}
	h.systems[id] = s
	return s, nil
}

func (h *fakeHCS) Open(id string) (System, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.openErr != nil {
		return nil, h.openErr
	}
	s, ok := h.systems[id]
	if !ok {
		return nil, ErrNoSystem
	}
	return s, nil
}

func (h *fakeHCS) state(id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s, ok := h.systems[id]; ok {
		return s.state
	}
	return ""
}

func (s *fakeSystem) set(state string) {
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	s.state = state
}

func (s *fakeSystem) Start() error { s.set(Running); return nil }
func (s *fakeSystem) Shutdown() error {
	if !s.ignoreShutdown {
		s.set("Stopped")
	}
	return nil
}
func (s *fakeSystem) Terminate() error {
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	s.terminated = true
	delete(s.h.systems, s.id)
	return nil
}
func (s *fakeSystem) State() (string, error) {
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	if _, ok := s.h.systems[s.id]; !ok {
		return "", errors.New("gone")
	}
	if s.stateErr != nil {
		return "", s.stateErr
	}
	return s.state, nil
}
func (s *fakeSystem) Stats() (Stats, error) { return Stats{CPUTime100ns: 7}, nil }
func (s *fakeSystem) Close()                {}

// fakeNetworks records which VMs have an adapter.
type fakeNetworks struct {
	mu       sync.Mutex
	attached map[string]string // VM ID -> SID
	// attaching, if set, is told of each Attach, which then waits for it.
	attaching chan struct{}
}

func (n *fakeNetworks) Attach(id, sid string) (hcs.Adapter, error) {
	if n.attaching != nil {
		n.attaching <- struct{}{}
		<-n.attaching
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.attached == nil {
		n.attached = map[string]string{}
	}
	n.attached[id] = sid
	return hcs.Adapter{EndpointID: "ep-" + id, MacAddress: "00-15-5D-00-00-01"}, nil
}

func (n *fakeNetworks) Detach(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.attached, id)
}

func (n *fakeNetworks) of(id string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.attached[id]
}

func opens(path string) (string, func(), error) { return path, func() {}, nil }

// opensDisk is opens for Caller.OpenDisk.
func opensDisk(_, path string) (string, func(), error) { return opens(path) }

func newServer(t *testing.T) (*Server, *fakeHCS) {
	t.Helper()
	h := &fakeHCS{}
	return &Server{Owners: &Owners{Path: filepath.Join(t.TempDir(), "owners.json")}, HCS: h, Networks: &fakeNetworks{}, Certificate: &DisplayCertificate{Host: &fakeCerts{host: longHost}}, Version: "test", StopTimeout: 200 * time.Millisecond}, h
}

// connect serves one connection from sid in session, returning a client
// and a func that ends the connection and waits for the broker's cleanup.
func connect(t *testing.T, s *Server, sid string, session uint32) (*rpc.Client, func()) {
	t.Helper()
	return connectAs(t, s, Caller{SID: sid, Session: session, OpenDisk: opensDisk, OpenMedia: opens})
}

func connectAs(t *testing.T, s *Server, caller Caller) (*rpc.Client, func()) {
	t.Helper()
	a, b := net.Pipe()
	methods, end := s.Methods(caller)
	done := make(chan struct{})
	go func() {
		methods.Serve(context.Background(), proto.NewConn(b))
		end()
		close(done)
	}()
	c := rpc.New(a, nil)
	var once sync.Once
	closeConn := func() {
		once.Do(func() {
			c.Close()
			<-done
		})
	}
	t.Cleanup(closeConn)
	return c, closeConn
}

func call(t *testing.T, c *rpc.Client, method string, params, result any) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return c.Call(ctx, method, params, result)
}

func newID(t *testing.T, c *rpc.Client) string {
	t.Helper()
	var r IDParams
	if err := call(t, c, MethodNewID, nil, &r); err != nil {
		t.Fatal(err)
	}
	return r.ID
}

func boot(t *testing.T, c *rpc.Client, id string, keep bool) {
	t.Helper()
	p := CreateParams{ID: id, CPUs: 1, MemoryMiB: 512, Disk: `C:\vms\a\disk.vhdx`, KeepRunning: keep}
	if err := call(t, c, MethodCreate, p, nil); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := call(t, c, MethodStart, IDParams{ID: id}, nil); err != nil {
		t.Fatalf("start: %v", err)
	}
}

const alice, bob = "S-1-5-21-1-1001", "S-1-5-21-1-1002"

func TestAnotherUserCannotDriveAVM(t *testing.T) {
	s, h := newServer(t)
	a, _ := connect(t, s, alice, 1)
	b, _ := connect(t, s, bob, 2)
	id := newID(t, a)
	boot(t, a, id, true)
	for _, m := range []string{MethodState, MethodShutdown, MethodTerminate, MethodStats, MethodReleaseID, MethodStart} {
		if err := call(t, b, m, IDParams{ID: id}, nil); err == nil {
			t.Errorf("%s by another user succeeded", m)
		}
	}
	if err := call(t, b, MethodCreate, CreateParams{ID: id, CPUs: 1, MemoryMiB: 512, Disk: `C:\x.vhdx`}, nil); err == nil {
		t.Error("create by another user succeeded")
	}
	if got := h.state(id); got != Running {
		t.Fatalf("state after another user's calls = %q, want Running", got)
	}
	if got := h.systems[id].vm.(hcs.LinuxVM); got.User != alice || got.Console != ConsolePipe(id) {
		t.Fatalf("document user %q console %q", got.User, got.Console)
	}
}

func TestAVMWithoutKeepRunningEndsWithItsConnection(t *testing.T) {
	s, h := newServer(t)
	a, closeA := connect(t, s, alice, 1)
	kept, provisioning := newID(t, a), newID(t, a)
	boot(t, a, kept, true)
	boot(t, a, provisioning, false)
	closeA()
	if got := h.state(provisioning); got != "" {
		t.Errorf("provisioning VM after its connection ended: %q, want gone", got)
	}
	if got := h.state(kept); got != Running {
		t.Errorf("kept VM after its connection ended: %q, want Running", got)
	}
	// glovd comes back and finds it.
	a2, _ := connect(t, s, alice, 1)
	var st State
	if err := call(t, a2, MethodState, IDParams{ID: kept}, &st); err != nil || st.State != Running {
		t.Fatalf("state = %+v, %v", st, err)
	}
	err := call(t, a2, MethodCreate, CreateParams{ID: kept, CPUs: 1, MemoryMiB: 512, Disk: `C:\x.vhdx`}, nil)
	if e, ok := errors.AsType[*proto.Error](err); !ok || e.Code != CodeAlreadyRunning {
		t.Fatalf("create of a running VM = %v, want CodeAlreadyRunning", err)
	}
}

func TestACreatedVMNotStartedGoesWithItsConnection(t *testing.T) {
	s, h := newServer(t)
	a, closeA := connect(t, s, alice, 1)
	id := newID(t, a)
	if err := call(t, a, MethodCreate, CreateParams{ID: id, CPUs: 1, MemoryMiB: 512, Disk: `C:\x.vhdx`, KeepRunning: true}, nil); err != nil {
		t.Fatal(err)
	}
	closeA()
	if got := h.state(id); got != "" {
		t.Fatalf("state = %q, want gone", got)
	}
}

func TestReleaseRefusesARunningVMAndForgetsAStoppedOne(t *testing.T) {
	s, _ := newServer(t)
	a, _ := connect(t, s, alice, 1)
	id := newID(t, a)
	boot(t, a, id, true)
	if err := call(t, a, MethodReleaseID, IDParams{ID: id}, nil); err == nil {
		t.Fatal("released a running VM's ID")
	}
	if err := call(t, a, MethodTerminate, IDParams{ID: id}, nil); err != nil {
		t.Fatal(err)
	}
	if err := call(t, a, MethodReleaseID, IDParams{ID: id}, nil); err != nil {
		t.Fatal(err)
	}
	if err := call(t, a, MethodState, IDParams{ID: id}, nil); err == nil {
		t.Fatal("a released ID still answers")
	}
}

func TestALogOffStopsTheVMsOfTheSessionThatEnded(t *testing.T) {
	s, h := newServer(t)
	a, _ := connect(t, s, alice, 1)
	b, _ := connect(t, s, bob, 2)
	ida, idb := newID(t, a), newID(t, b)
	boot(t, a, ida, true)
	boot(t, b, idb, true)
	s.Left = func(session uint32, sid string) bool { return session == 1 && sid == alice }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go s.LoggedOff(ctx)
	for deadline := time.Now().Add(10 * time.Second); h.state(ida) != "" && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if h.state(ida) != "" || h.state(idb) != Running {
		t.Errorf("after alice left: hers %q, bob's %q", h.state(ida), h.state(idb))
	}
}

func TestSignOutStopsTheUsersVMsOnceTheirLastSessionEnds(t *testing.T) {
	s, h := newServer(t)
	a1, _ := connect(t, s, alice, 1)
	connect(t, s, alice, 3)
	b, _ := connect(t, s, bob, 2)
	ida, idb := newID(t, a1), newID(t, b)
	boot(t, a1, ida, true)
	boot(t, b, idb, true)
	h.systems[ida].ignoreShutdown = true // turned off after StopTimeout

	s.SignedOut(context.Background(), 1)
	if got := h.state(ida); got != Running {
		t.Fatalf("after one of two sessions signed out: %q, want Running", got)
	}
	s.SignedOut(context.Background(), 3)
	if got := h.state(ida); got != "" {
		t.Fatalf("after the last session signed out: %q, want gone", got)
	}
	if got := h.state(idb); got != Running {
		t.Fatalf("another user's VM: %q, want Running", got)
	}
}

func TestOwnersSurviveARestart(t *testing.T) {
	s, _ := newServer(t)
	a, _ := connect(t, s, alice, 1)
	id := newID(t, a)
	o := &Owners{Path: s.Owners.Path}
	if err := o.Check(id, alice); err != nil {
		t.Fatal(err)
	}
	if err := o.Check(id, bob); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("Check for another user = %v", err)
	}
	if ids, _ := o.IDs(alice); len(ids) != 1 {
		t.Fatalf("IDs = %v", ids)
	}
}

func TestDiskPath(t *testing.T) {
	root := `C:\Users\a\AppData\Local\glov\vms`
	for path, ok := range map[string]bool{
		root + `\dev\disk.vhdx`:                           true,
		root + `\dev\seed.vhd`:                            true,
		`c:\users\A\appdata\local\glov\vms\dev\disk.VHDX`: true,
		root + `\dev\..\..\other.vhdx`:                    false,
		root + `\dev\disk.txt`:                            false,
		root + `.vhdx`:                                    false,
		`C:\Windows\disk.vhdx`:                            false,
		`\\server\share\glov\vms\disk.vhdx`:               false,
		`dev\disk.vhdx`:                                   false,
	} {
		if err := diskPath(root, path, diskExts); (err == nil) != ok {
			t.Errorf("diskPath(%s) = %v, want ok %v", path, err, ok)
		}
	}
}

func TestCreatingAgainLetsGoOfTheFirstCreatesDisks(t *testing.T) {
	s, _ := newServer(t)
	var mu sync.Mutex
	pinned := 0
	a, closeA := connectAs(t, s, Caller{SID: alice, Session: 1, OpenDisk: func(_, path string) (string, func(), error) {
		mu.Lock()
		defer mu.Unlock()
		pinned++
		return path, func() { mu.Lock(); pinned--; mu.Unlock() }, nil
	}})
	id := newID(t, a)
	for _, keep := range []bool{false, true, true} {
		if err := call(t, a, MethodCreate, CreateParams{ID: id, CPUs: 1, MemoryMiB: 512, Disk: `C:\x.vhdx`, KeepRunning: keep}, nil); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		if pinned != 1 {
			t.Errorf("after create (keep %v): %d disks pinned, want 1", keep, pinned)
		}
		mu.Unlock()
	}
	closeA()
	if pinned != 0 {
		t.Fatalf("after the connection ended: %d disks pinned", pinned)
	}
}

func TestAnIDIsSpelledOneWay(t *testing.T) {
	s, _ := newServer(t)
	a, _ := connect(t, s, alice, 1)
	id := newID(t, a)
	boot(t, a, id, true)
	if err := call(t, a, MethodState, IDParams{ID: strings.ToUpper(id)}, nil); err == nil {
		t.Fatal("an upper-case ID was taken")
	}
}

func TestSignOutKeepsTheVMsOfAUserSignedInElsewhere(t *testing.T) {
	s, h := newServer(t)
	s.SignedIn = func(sid string, except uint32) bool { return sid == alice && except == 1 }
	a, _ := connect(t, s, alice, 1)
	id := newID(t, a)
	boot(t, a, id, true)
	s.SignedOut(context.Background(), 1)
	if got := h.state(id); got != Running {
		t.Fatalf("state = %q, want Running: alice is still signed in to another session", got)
	}
}

func TestHelloReportsProtocolRevisionAndVersion(t *testing.T) {
	s, _ := newServer(t)
	s.Version = "0.5.0+test"
	a, _ := connect(t, s, alice, 1)
	var got Hello
	if err := call(t, a, MethodHello, Hello{Protocol: Protocol, Revision: Revision}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Protocol != Protocol || got.Revision != Revision || got.Version != "0.5.0+test" {
		t.Fatalf("hello = %+v, want protocol %d revision %d version %q", got, Protocol, Revision, "0.5.0+test")
	}
}

func windowsVM(id string) CreateParams {
	return CreateParams{ID: id, OS: Windows, CPUs: 1, MemoryMiB: 4096, Disk: `C:\vms\w\disk.vhdx`,
		Media: []string{`C:\cache\install.iso`, `C:\vms\w\secrets\unattend.iso`}, KeepRunning: true}
}

func TestAWindowsVMHasItsOwnersAdapterWhileItRuns(t *testing.T) {
	s, h := newServer(t)
	n := s.Networks.(*fakeNetworks)
	a, _ := connect(t, s, alice, 1)
	id := newID(t, a)
	run := func() {
		t.Helper()
		if err := call(t, a, MethodCreate, windowsVM(id), nil); err != nil {
			t.Fatal(err)
		}
		if err := call(t, a, MethodStart, IDParams{ID: id}, nil); err != nil {
			t.Fatal(err)
		}
		if got := n.of(id); got != alice {
			t.Fatalf("adapter on the network of %q, want alice's", got)
		}
	}
	run()
	vm := h.systems[id].vm.(hcs.WindowsVM)
	if vm.User != alice || len(vm.Media) != 2 || vm.Adapter.EndpointID != "ep-"+id || !vm.KeepRunning {
		t.Fatalf("VM = %+v", vm)
	}
	if vm.Display != `\\.\pipe\glov-display-`+id || s.Certificate.(*DisplayCertificate).Host.(*fakeCerts).made != 1 {
		t.Errorf("display %q, certificate %+v", vm.Display, s.Certificate)
	}
	if err := call(t, a, MethodTerminate, IDParams{ID: id}, nil); err != nil {
		t.Fatal(err)
	}
	if got := n.of(id); got != "" {
		t.Error("the adapter outlived vm.terminate")
	}
	run()
	// The guest powers off and HCS cleans up; glovd then asks for the state.
	h.systems[id].Terminate()
	s.held = nil
	if err := call(t, a, MethodState, IDParams{ID: id}, nil); err != nil {
		t.Fatal(err)
	}
	if got := n.of(id); got != "" {
		t.Error("the adapter outlived a VM that powered off")
	}
}

func TestALinuxVMHasNoAdapter(t *testing.T) {
	s, _ := newServer(t)
	a, _ := connect(t, s, alice, 1)
	id := newID(t, a)
	boot(t, a, id, true)
	if got := s.Networks.(*fakeNetworks).of(id); got != "" {
		t.Fatal("a Linux VM got a network adapter")
	}
}

func TestAVMCreatedAsItsConnectionEndsIsRemoved(t *testing.T) {
	s, h := newServer(t)
	n := &fakeNetworks{attaching: make(chan struct{})}
	s.Networks = n
	a, _ := connect(t, s, alice, 1)
	id := newID(t, a)
	pins := 0
	open := func(path string) (string, func(), error) { pins++; return path, func() { pins-- }, nil }
	c := Caller{SID: alice, OpenDisk: func(_, path string) (string, func(), error) { return open(path) }, OpenMedia: open}
	conn := newConnVMs()
	created := make(chan error)
	go func() { created <- s.create(conn, c, windowsVM(id)) }()
	<-n.attaching
	s.end(conn, c)
	n.attaching <- struct{}{}
	if err := <-created; err == nil {
		t.Error("create succeeded")
	}
	if h.state(id) != "" || n.of(id) != "" || pins != 0 {
		t.Fatalf("left state %q, adapter %q, %d pins", h.state(id), n.of(id), pins)
	}
}

func TestStateLeavesAVMBeingCreatedAlone(t *testing.T) {
	s, _ := newServer(t)
	a, _ := connect(t, s, alice, 1)
	id := newID(t, a)
	n := s.Networks.(*fakeNetworks)
	n.Attach(id, alice)
	defer s.lock(id)() // as create holds it between Attach and the system
	if err := call(t, a, MethodState, IDParams{ID: id}, nil); err != nil {
		t.Fatal(err)
	}
	if n.of(id) != alice {
		t.Fatal("vm.state took the new run's adapter")
	}
}

func TestAReleasedIDIsNotCreatedByAWaitingCall(t *testing.T) {
	s, h := newServer(t)
	a, _ := connect(t, s, alice, 1)
	id := newID(t, a)
	unlock := s.lock(id)
	created := make(chan error)
	go func() {
		created <- s.create(newConnVMs(), Caller{SID: alice, OpenDisk: opensDisk, OpenMedia: opens}, windowsVM(id))
	}()
	for waiting := false; !waiting; time.Sleep(time.Millisecond) {
		s.vmLocksMu.Lock()
		waiting = s.vmLocks[id].refs == 2
		s.vmLocksMu.Unlock()
	}
	// What id.release does under the lock.
	if err := s.Owners.Remove(id); err != nil {
		t.Fatal(err)
	}
	unlock()
	if err := <-created; err == nil || h.state(id) != "" {
		t.Errorf("create after the release: %v, system %q", err, h.state(id))
	}
}

func TestVMLocksExcludeEachOtherAndGoWhenUnused(t *testing.T) {
	s, _ := newServer(t)
	var wg sync.WaitGroup
	holders := 0 // guarded by the lock alone
	hold := func(unlock func()) {
		if holders++; holders != 1 {
			t.Errorf("%d holders", holders)
		}
		runtime.Gosched()
		holders--
		unlock()
	}
	for range 20 {
		wg.Go(func() {
			for range 200 {
				hold(s.lock("id"))
				if unlock := s.tryLock("id"); unlock != nil {
					hold(unlock)
				}
			}
		})
	}
	wg.Wait()
	a, _ := connect(t, s, alice, 1)
	id := newID(t, a)
	call(t, a, MethodState, IDParams{ID: id}, nil)
	if err := call(t, a, MethodReleaseID, IDParams{ID: id}, nil); err != nil {
		t.Fatal(err)
	}
	if len(s.vmLocks) != 0 {
		t.Errorf("left %d locks", len(s.vmLocks))
	}
}

func TestAnotherUserCannotDetachAnAdapter(t *testing.T) {
	s, _ := newServer(t)
	a, _ := connect(t, s, alice, 1)
	b, _ := connect(t, s, bob, 2)
	id := newID(t, a)
	call(t, a, MethodCreate, windowsVM(id), nil)
	for _, m := range []string{MethodState, MethodTerminate, MethodReleaseID} {
		if err := call(t, b, m, IDParams{ID: id}, nil); err == nil {
			t.Errorf("%s by another user succeeded", m)
		}
	}
	if err := call(t, b, MethodCreate, windowsVM(id), nil); err == nil {
		t.Error("create by another user succeeded")
	}
	if got := s.Networks.(*fakeNetworks).of(id); got != alice {
		t.Fatalf("adapter = %q after another user's calls", got)
	}
}

func TestInstallMediaAreCheckedAsMedia(t *testing.T) {
	s, _ := newServer(t)
	var disks, media []string
	pinned := 0
	open := func(to *[]string) func(string) (string, func(), error) {
		return func(p string) (string, func(), error) {
			if strings.Contains(p, "refused") {
				return "", nil, errors.New("refused")
			}
			*to = append(*to, p)
			pinned++
			return p, func() { pinned-- }, nil
		}
	}
	a, _ := connectAs(t, s, Caller{SID: alice, Session: 1, OpenDisk: func(_, path string) (string, func(), error) { return open(&disks)(path) }, OpenMedia: open(&media)})
	id := newID(t, a)
	p := windowsVM(id)
	if err := call(t, a, MethodCreate, p, nil); err != nil {
		t.Fatal(err)
	}
	if len(disks) != 1 || disks[0] != p.Disk || len(media) != 2 || pinned != 3 {
		t.Fatalf("disks %v, media %v, %d pinned", disks, media, pinned)
	}
	if err := call(t, a, MethodStart, IDParams{ID: id}, nil); err != nil || pinned != 0 {
		t.Fatalf("start = %v with %d still pinned", err, pinned)
	}
	id = newID(t, a)
	for name, edit := range map[string]func(*CreateParams){
		"an unknown OS":             func(p *CreateParams) { p.OS = "beos" },
		"media for a Linux VM":      func(p *CreateParams) { p.OS = "" },
		"a seed for a Windows VM":   func(p *CreateParams) { p.Seed = `C:\vms\w\seed.vhd` },
		"too many images":           func(p *CreateParams) { p.Media = append(p.Media, `C:\x.iso`) },
		"an image the caller lacks": func(p *CreateParams) { p.Media[1] = `C:\refused.iso` },
	} {
		p := windowsVM(id)
		edit(&p)
		if err := call(t, a, MethodCreate, p, nil); err == nil {
			t.Errorf("%s: created", name)
		}
		if pinned != 0 {
			t.Errorf("%s: %d files stay pinned", name, pinned)
		}
	}
}

func TestMediaPath(t *testing.T) {
	home := `C:\Users\a\AppData\Local\glov`
	for path, ok := range map[string]bool{
		home + `\cache\windows\install.ISO`:  true,
		home + `\vms\w\secrets\unattend.iso`: true,
		home + `\vms\w\disk.vhdx`:            false,
		`D:\windows.iso`:                     false,
	} {
		if err := diskPath(home, path, mediaExts); (err == nil) != ok {
			t.Errorf("diskPath(%s) = %v, want ok %v", path, err, ok)
		}
	}
}

func TestHCSGetsThePathsTheCheckFound(t *testing.T) {
	s, h := newServer(t)
	open := func(path string) (string, func(), error) { return "real " + path, func() {}, nil }
	var storages []string
	a, _ := connectAs(t, s, Caller{SID: alice, Session: 1, OpenMedia: open, OpenDisk: func(storage, path string) (string, func(), error) {
		storages = append(storages, storage)
		return open(path)
	}})
	linux, win := newID(t, a), newID(t, a)
	if err := call(t, a, MethodCreate, CreateParams{ID: linux, CPUs: 1, MemoryMiB: 512, Storage: "store", Disk: "disk", Seed: "seed"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := call(t, a, MethodCreate, windowsVM(win), nil); err != nil {
		t.Fatal(err)
	}
	// Only the disk may be outside the glov home.
	if !slices.Equal(storages, []string{"store", "", ""}) {
		t.Errorf("storages = %q", storages)
	}
	if vm := h.systems[linux].vm.(hcs.LinuxVM); vm.Disk != "real disk" || vm.Seed != "real seed" {
		t.Errorf("Linux VM: disk %q, seed %q", vm.Disk, vm.Seed)
	}
	vm := h.systems[win].vm.(hcs.WindowsVM)
	for _, p := range append(vm.Media, vm.Disk) {
		if !strings.HasPrefix(p, "real ") {
			t.Errorf("Windows VM: %q is not the checked path", p)
		}
	}
}

func TestAnOlderBrokerIsNamedBeforeStorage(t *testing.T) {
	old := &Client{Broker: Hello{Protocol: 2, Version: "0.10.0"}}
	for what, err := range map[string]error{"CheckStorage": old.CheckStorage(), "Create": old.Create(t.Context(), CreateParams{ID: vm1, Storage: "x"})} {
		if err == nil || !strings.Contains(err.Error(), "glov host install-broker") {
			t.Errorf("%s with an older broker = %v, want glov host install-broker", what, err)
		}
	}
	if err := (&Client{Broker: Hello{Protocol: Protocol}}).CheckStorage(); err != nil {
		t.Errorf("CheckStorage with this broker = %v", err)
	}
}

func TestAnOlderBrokerIsNamedBeforeAWindowsVM(t *testing.T) {
	old := &Client{Broker: Hello{Protocol: 1, Version: "0.5.0"}}
	for what, err := range map[string]error{"CheckWindows": old.CheckWindows(), "Create": old.Create(t.Context(), windowsVM(vm1))} {
		if err == nil || !strings.Contains(err.Error(), "glov host install-broker") {
			t.Errorf("%s with an older broker = %v, want glov host install-broker", what, err)
		}
	}
	if err := (&Client{Broker: Hello{Protocol: Protocol}}).CheckWindows(); err != nil {
		t.Errorf("CheckWindows with this broker = %v", err)
	}
}

// An answer HCS could not give is not "no such VM": the adapter of a running
// VM would be taken away, or a second VM made.
func TestAnHCSErrorIsNotAStoppedVM(t *testing.T) {
	h := &fakeHCS{openErr: errors.New("the service is busy")}
	s := &Server{HCS: h}
	if sys, err := s.system(newConnVMs(), "id"); err == nil || sys != nil {
		t.Errorf("system = %v, %v", sys, err)
	}
	h.openErr = ErrNoSystem
	if sys, err := s.system(newConnVMs(), "id"); err != nil || sys != nil {
		t.Errorf("system = %v, %v", sys, err)
	}
}

func TestAFailedStateQueryTurnsNoVMOff(t *testing.T) {
	h := &fakeHCS{}
	sys, err := h.Create("id", nil)
	if err != nil {
		t.Fatal(err)
	}
	f := sys.(*fakeSystem)
	f.set(Running)
	f.stateErr = errors.New("the service is busy")
	s := &Server{HCS: h}
	if state, err := s.state("id", sys); err == nil {
		t.Errorf("state = %q, want an error", state)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	f.ignoreShutdown = true
	s.stopOne(ctx, "id", sys, time.Minute)
	if ctx.Err() == nil {
		t.Error("stopOne took a failed query for a stopped VM")
	}
	f.stateErr = nil
	if state, err := s.state("id", sys); err != nil || state != Running {
		t.Errorf("state = %q, %v", state, err)
	}
	f.Terminate()
	if state, err := s.state("id", sys); err != nil || state != "" {
		t.Errorf("state of a VM that is gone = %q, %v", state, err)
	}
}
