package daemon

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/peer"
	"github.com/akunzai/glov/windows/internal/recordlog"
	"github.com/akunzai/glov/windows/internal/rpc"
	"github.com/akunzai/glov/windows/internal/store"
	"github.com/akunzai/glov/windows/internal/vmrun"
)

// peerRunner is a fakeRunner whose guests have files and run commands.
type peerRunner struct {
	*fakeRunner
	pmu   sync.Mutex
	dirs  map[string]bool
	calls []guestCalled
	// read is what sync.read finds.
	read []byte
	// noUser: nobody is signed in.
	noUser bool
	// oldService: its Guest Service knows no leases.
	oldService bool
	// script writes a command's output to w; it holds until killed when it
	// returns nil.
	script func(argv []string, w io.Writer) *int
	killed int
	pid    int
	// session is the host's to win11's Guest Service, which guestService
	// plays; guest is that service's end of the connection.
	session *vmrun.Session
	guest   net.Conn
}

type guestCalled struct {
	method string
	params map[string]any
}

func (r *peerRunner) requests(method string) []map[string]any {
	r.pmu.Lock()
	defer r.pmu.Unlock()
	var got []map[string]any
	for _, c := range r.calls {
		if c.method == method {
			got = append(got, c.params)
		}
	}
	return got
}

func (r *peerRunner) called(method string, params any) {
	b, _ := json.Marshal(params)
	var p map[string]any
	json.Unmarshal(b, &p)
	r.pmu.Lock()
	defer r.pmu.Unlock()
	r.calls = append(r.calls, guestCalled{method, p})
}

func (r *peerRunner) GuestCall(ctx context.Context, id, method string, params, result any) error {
	if !r.Running(id) {
		return vmrun.ErrNotRunning
	}
	if method == "file.write" { // a Guest Service being staged
		return r.fakeRunner.GuestCall(ctx, id, method, params, result)
	}
	r.called(method, params)
	r.pmu.Lock()
	defer r.pmu.Unlock()
	answer := `{}`
	switch method {
	case "file.stat":
		dir := r.dirs[params.(map[string]any)["path"].(string)]
		answer = fmt.Sprintf(`{"exists":%v,"isDir":%v}`, dir, dir)
	case "sync.manifest":
		answer = `{"entries":[{"path":"a","size":1,"hash":""}],"total":1,"hashed":0}`
	case "sync.apply":
		answer = `{"failures":[]}`
	case "sync.read":
		off := int(params.(map[string]any)["offset"].(int64))
		b, _ := json.Marshal(map[string]any{"data": r.read[off:min(len(r.read), off+512<<10)], "size": len(r.read), "key": "k"})
		answer = string(b)
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal([]byte(answer), result)
}

func (r *peerRunner) StartCommand(_ string, p vmrun.ExecParams, dir string, maxOutput int) (*vmrun.Command, error) {
	return r.session.StartCommand(p, dir, maxOutput)
}

func (r *peerRunner) Stop(ctx context.Context, id string, force bool) error {
	err := r.fakeRunner.Stop(ctx, id, force)
	r.session.Stopped()
	return err
}

// restartGuest ends the connection to the Guest Service, which then answers
// again.
func (r *peerRunner) restartGuest() {
	r.pmu.Lock()
	defer r.pmu.Unlock()
	r.guest.Close()
}

// dialGuest connects to a new guestService.
func (r *peerRunner) dialGuest(_ context.Context, notify rpc.NotifyFunc) (*rpc.Client, error) {
	host, guest := net.Pipe()
	r.pmu.Lock()
	defer r.pmu.Unlock()
	r.guest = guest
	go r.guestService(proto.NewConn(guest))
	return rpc.New(host, notify), nil
}

// guestOutput writes a command's output.
type guestOutput struct {
	c   *proto.Conn
	pid int
}

func (o guestOutput) Write(b []byte) (int, error) {
	return len(b), o.c.Notify("exec.output", map[string]any{"pid": o.pid, "data": b})
}

// guestStarted is exec.start's answer; begin runs the command once it is sent.
type guestStarted struct {
	PID    int  `json:"pid"`
	Leased bool `json:"leased"`
	begin  func()
}

func (s guestStarted) Sent(bool) { go s.begin() }

func (r *peerRunner) guestService(c *proto.Conn) {
	s := proto.NewServer()
	running := map[int]bool{}
	s.Handle("guest.info", func(struct{}) (map[string]string, error) {
		return map[string]string{"version": "1", "os": api.Windows, "bootId": "b", "serviceId": "s"}, nil
	})
	s.Handle("exec.start", func(p vmrun.ExecParams) (guestStarted, error) {
		r.called("exec.start", p)
		r.pmu.Lock()
		defer r.pmu.Unlock()
		if r.noUser {
			return guestStarted{}, proto.Errorf(proto.CodeNoUser, "no user is signed in")
		}
		r.pid++
		pid, script := r.pid, r.script
		running[pid] = true
		return guestStarted{pid, !r.oldService, func() {
			code := new(int)
			if script != nil {
				code = script(p.Argv, guestOutput{c, pid})
			}
			if code == nil {
				return
			}
			r.pmu.Lock()
			delete(running, pid)
			r.pmu.Unlock()
			c.Notify("exec.exit", map[string]int{"pid": pid, "code": *code})
		}}, nil
	})
	s.Handle("exec.kill", func(p struct {
		PID int `json:"pid"`
	}) (struct{}, error) {
		r.pmu.Lock()
		defer r.pmu.Unlock()
		if !running[p.PID] {
			return struct{}{}, proto.Errorf(proto.CodeNotFound, "no such process")
		}
		delete(running, p.PID)
		r.killed++
		go c.Notify("exec.exit", map[string]int{"pid": p.PID, "code": 1})
		return struct{}{}, nil
	})
	s.Serve(context.Background(), c)
}

func (r *peerRunner) kills() int {
	r.pmu.Lock()
	defer r.pmu.Unlock()
	return r.killed
}

// hold is a command that runs until it is stopped.
func hold([]string, io.Writer) *int { return nil }

// connListener hands out the connections put in it.
type connListener struct {
	conns chan net.Conn
	done  chan struct{}
}

func (l *connListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *connListener) Close() error   { close(l.done); return nil }
func (l *connListener) Addr() net.Addr { return nil }

const peerRoot = `C:\glov-peer\box\app`

// peerFixture has isolated VMs box and elsewhere, and the Windows VM win11.
type peerFixture struct {
	t    *testing.T
	d    *Daemon
	r    *peerRunner
	call func(method string, params, result any) error
	ln   map[string]*connListener
}

func newPeerFixture(t *testing.T) *peerFixture {
	p := &peerFixture{t: t, ln: map[string]*connListener{}}
	f, call := lifecycle(t, func(d *Daemon) {
		p.d = d
		p.r = &peerRunner{fakeRunner: d.VMs.(*fakeRunner), dirs: map[string]bool{peerRoot: true}}
		d.VMs = p.r
		for i, rec := range []store.Record{
			{Name: "box", Provisioned: true, Isolated: true, Egress: &store.Egress{Allow: []string{}}},
			{Name: "elsewhere", Provisioned: true, Isolated: true, Egress: &store.Egress{Allow: []string{}}},
			{Name: "win11", OS: api.Windows, Provisioned: true},
		} {
			rec.Owner, rec.ID = testOwner, fmt.Sprintf("af1c2a9e-0c5d-4b8e-9a3f-1d2e3f4a5b%02d", i)
			if err := d.Store.Create(rec); err != nil {
				t.Fatal(err)
			}
		}
	})
	p.call = call
	p.r.session = vmrun.NewSession("win11", p.r.dialGuest)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go p.r.session.Run(ctx)
	// After the callers' connections closed, before the directory goes and
	// the Guest Service.
	t.Cleanup(func() { p.sessions(0) })
	for _, vm := range []string{"box", "elsewhere", "win11"} {
		p.must(call(api.MethodVMStart, api.VMParams{VM: vm}, nil))
	}
	for _, s := range f.started {
		if s.Peers == nil {
			continue
		}
		l := &connListener{make(chan net.Conn), make(chan struct{})}
		p.ln[s.Name] = l
		go s.Peers(l)
		t.Cleanup(func() { l.Close() })
	}
	p.peers(api.MethodPeerAllow)
	p.eventually(func() bool { return p.r.session.Status().ConnectionID != nil })
	return p
}

func (p *peerFixture) must(err error) {
	p.t.Helper()
	if err != nil {
		p.t.Fatal(err)
	}
}

func (p *peerFixture) peers(method string) []api.PeerGrant {
	p.t.Helper()
	var res api.Peers
	p.must(p.call(method, api.PeerParams{VM: "box", Peer: "win11"}, &res))
	return res.Grants
}

func (p *peerFixture) edit(vm string, edit func(*store.Record)) {
	p.t.Helper()
	r, err := p.d.Store.Load(testOwner, vm)
	p.must(err)
	edit(&r)
	p.must(p.d.Store.Save(r))
}

// log is vm's records, once there are n: each is written just after its
// operation ended.
func (p *peerFixture) log(n int, vm string) []peer.Record {
	p.t.Helper()
	var page recordlog.Page[peer.Record]
	p.eventually(func() bool {
		p.must(p.call(api.MethodPeerLog, api.PeerLogParams{VM: vm}, &page))
		return len(page.Records) >= n
	})
	return page.Records
}

// sessions waits until n are left.
func (p *peerFixture) sessions(n int) {
	p.t.Helper()
	p.eventually(func() bool {
		p.d.peers.mu.Lock()
		defer p.d.peers.mu.Unlock()
		return len(p.d.peers.sessions) == n
	})
}

func (p *peerFixture) eventually(done func() bool) {
	p.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			p.t.Fatal("it did not happen")
		}
	}
}

// peerCaller is the guest's end: frames written by hand, as a hostile guest
// may.
type peerCaller struct {
	t *testing.T
	c net.Conn
}

func (p *peerFixture) caller(vm string) *peerCaller {
	p.t.Helper()
	a, b := net.Pipe()
	p.ln[vm].conns <- b
	p.t.Cleanup(func() { a.Close() })
	a.SetDeadline(time.Now().Add(20 * time.Second))
	return &peerCaller{p.t, a}
}

func (c *peerCaller) send(method string, params any) error {
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		c.t.Fatal(err)
	}
	return proto.WriteFrame(c.c, b)
}

type peerFrame struct {
	Method string         `json:"method"`
	Params jsontext.Value `json:"params"`
	Result jsontext.Value `json:"result"`
	Error  *proto.Error   `json:"error"`
}

func (c *peerCaller) next() (m peerFrame, ok bool) {
	c.t.Helper()
	b, err := proto.ReadFrame(c.c)
	if err != nil {
		return m, false
	}
	if err := json.Unmarshal(b, &m); err != nil {
		c.t.Fatal(err)
	}
	return m, true
}

func (c *peerCaller) call(method string, params any) peerFrame {
	c.t.Helper()
	if err := c.send(method, params); err != nil {
		c.t.Fatal(err)
	}
	m, ok := c.next()
	if !ok {
		c.t.Fatalf("%s: the connection ended", method)
	}
	return m
}

func (c *peerCaller) ok(method string, params any) string {
	c.t.Helper()
	m := c.call(method, params)
	if m.Error != nil {
		c.t.Fatalf("%s: %v", method, m.Error)
	}
	return string(m.Result)
}

func (c *peerCaller) failure(method string, params any) string {
	c.t.Helper()
	m := c.call(method, params)
	if m.Error == nil {
		c.t.Fatalf("%s was not refused: %s", method, m.Result)
	}
	return m.Error.Message
}

type obj = map[string]any

var app = obj{"vm": "win11", "project": "app"}

func execOf(argv ...string) obj { return obj{"vm": "win11", "project": "app", "argv": argv} }

func writeOp(path, text string) obj {
	return obj{"op": "write", "path": path, "offset": 0, "data": []byte(text), "end": true, "hash": "x"}
}

func want(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

func wantIn(t *testing.T, what, got, part string) {
	t.Helper()
	if !strings.Contains(got, part) {
		t.Errorf("%s = %q, want it to say %q", what, got, part)
	}
}

func errText(err error) string {
	if err == nil {
		return "no error"
	}
	return err.Error()
}

func TestAnOwnerAllowsListsAndRemovesOnePair(t *testing.T) {
	p := newPeerFixture(t)
	var res api.Peers
	p.must(p.call(api.MethodPeerAllow, api.PeerParams{VM: "bo", Peer: "win"}, &res))
	if !slices.Equal(res.Grants, []api.PeerGrant{{VM: "box", Peer: "win11", State: "running"}}) {
		t.Errorf("grants = %+v", res.Grants)
	}
	if g := p.peers(api.MethodPeerRemove); len(g) != 0 {
		t.Errorf("after removing: %+v", g)
	}
	wantIn(t, "removing twice", errText(p.call(api.MethodPeerRemove, api.PeerParams{VM: "box", Peer: "win11"}, nil)), "VM box has no grant for win11")
	for _, c := range []struct{ vm, peer, says string }{
		{"win11", "win11", "not an isolated Linux VM"}, {"box", "elsewhere", "not a Windows VM"},
		{"box", "", "name the isolated VM"}, {"box", "other", "no VM named"},
	} {
		wantIn(t, "allow "+c.vm+" "+c.peer, errText(p.call(api.MethodPeerAllow, api.PeerParams{VM: c.vm, Peer: c.peer}, nil)), c.says)
	}
}

func TestAGrantEndsWithTheWindowsVM(t *testing.T) {
	p := newPeerFixture(t)
	p.must(p.call(api.MethodVMDelete, api.DeleteParams{VM: "win11", Force: true}, nil))
	if r, err := p.d.Store.Load(testOwner, "box"); err != nil || len(r.Peers) != 0 {
		t.Errorf("peers = %+v, %v", r.Peers, err)
	}
}

func TestALaterVMOfTheSameNameIsNotAllowed(t *testing.T) {
	p := newPeerFixture(t)
	p.edit("win11", func(r *store.Record) { r.ID = devID })
	wantIn(t, "sync", p.caller("box").failure("peer.sync", app), "is not allowed to use VM win11")
	want(t, "peer.list", p.caller("box").ok("peer.list", obj{}), `{"peers":[]}`)
	if g := p.peers(api.MethodPeerList); len(g) != 1 || g[0].State != api.PeerGone {
		t.Errorf("grants = %+v", g)
	}
	if g := p.peers(api.MethodPeerRemove); len(g) != 0 {
		t.Errorf("after removing: %+v", g)
	}
}

func TestAVMWithoutAGrantIsToldWhatItsOwnerRuns(t *testing.T) {
	p := newPeerFixture(t)
	for _, method := range []string{"peer.sync", "peer.copy", "peer.exec"} {
		// Names it sends for itself change nothing.
		params := execOf("whoami")
		params["from"], params["caller"] = "box", "box"
		want(t, method, p.caller("elsewhere").failure(method, params),
			"VM elsewhere is not allowed to use VM win11: its owner can allow it, on the host, with: glov peer allow elsewhere win11")
	}
	// The same words for a VM that does not exist, or is another user's.
	for _, vm := range []string{"nope", "other"} {
		want(t, vm, p.caller("box").failure("peer.sync", obj{"vm": vm, "project": "app"}),
			"VM box is not allowed to use VM "+vm+": its owner can allow it, on the host, with: glov peer allow box "+vm)
	}
	want(t, "peer.list", p.caller("elsewhere").ok("peer.list", obj{}), `{"peers":[]}`)
	want(t, "peer.list", p.caller("box").ok("peer.list", obj{}), `{"peers":[{"vm":"win11","state":"running"}]}`)
	if len(p.r.requests("exec.start"))+len(p.r.requests("sync.manifest")) > 0 {
		t.Error("the guest was asked")
	}
	for _, r := range p.log(3, "elsewhere") {
		wantIn(t, "problem", r.Problem, "not allowed")
	}
}

func TestNoDaemonMethodIsReachable(t *testing.T) {
	p := newPeerFixture(t)
	for _, method := range []string{api.MethodVMList, api.MethodVMStart, api.MethodVMStop, api.MethodExecStart, api.MethodGuestCall, api.MethodPeerAllow, api.MethodEgressAllow, "sync.apply"} {
		if m := p.caller("box").call(method, obj{"vm": "win11", "peer": "win11"}); m.Error == nil || m.Error.Code != proto.CodeNoMethod {
			t.Errorf("%s = %+v", method, m)
		}
	}
	// Nor one operation's methods in another.
	c := p.caller("box")
	c.ok("peer.copy", app)
	want(t, "sync.apply", c.failure("sync.apply", obj{"ops": []any{}, "commit": true}), "not available in a copy")
	want(t, "exec.start", c.failure("exec.start", obj{"argv": []string{"cmd"}}), "not available in a copy")
}

func TestAPeerIsNeitherStartedNorWaitedFor(t *testing.T) {
	p := newPeerFixture(t)
	p.r.guestSilent = true
	wantIn(t, "silent", p.caller("box").failure("peer.exec", execOf("x")), "VM win11 is not ready yet")
	p.edit("win11", func(r *store.Record) { r.Install = &store.Install{} })
	wantIn(t, "installing", p.caller("box").failure("peer.exec", execOf("x")), "is not finished")
	p.edit("win11", func(r *store.Record) { r.Install = nil })
	p.must(p.call(api.MethodVMStop, api.StopParams{VM: "win11", Force: true}, nil))
	want(t, "stopped", p.caller("box").failure("peer.exec", execOf("x")), "VM win11 is not running: its owner can start it, on the host, with: glov vm start win11")
}

func TestNothingLeavesTheProjectsFolder(t *testing.T) {
	p := newPeerFixture(t)
	for _, project := range []string{"", "..", ".", ".git", "a/b", `a\b`, "a:b", "con", "NUL.x", "x.", "\u212a", strings.Repeat("a", 65)} {
		if validProject(project) {
			t.Errorf("project %q is valid", project)
		}
	}
	if !validProject("My.App_1-x") {
		t.Error("My.App_1-x is not valid")
	}
	wantIn(t, "project", p.caller("box").failure("peer.sync", obj{"vm": "win11", "project": ".."}), "project name")
	bad := []string{"..", "../x", "a/../../x", `..\x`, `C:\x`, "/x", "a//b", "a:stream", "./x", "a/..", "a\nb"}
	c, copies := p.caller("box"), p.caller("box")
	c.ok("peer.sync", app)
	copies.ok("peer.copy", obj{"vm": "win11", "project": "lib"})
	for _, path := range bad {
		for _, op := range []string{"write", "delete", "rmdir", "mkdir"} {
			wantIn(t, op+" "+path, c.failure("sync.apply", obj{"ops": []obj{{"op": op, "path": path}}, "commit": false}), "must stay below")
		}
		wantIn(t, "list "+path, c.failure("sync.manifest", obj{"subdir": path}), "must stay below")
		wantIn(t, "read "+path, copies.failure("sync.read", obj{"path": path, "offset": 0}), "must stay below")
		run := execOf("x")
		run["cwd"] = path
		wantIn(t, "cwd "+path, p.caller("box").failure("peer.exec", run), "must stay below")
	}
	if len(p.r.requests("sync.read"))+len(p.r.requests("sync.apply"))+len(p.r.requests("exec.start")) > 0 {
		t.Error("the guest was asked")
	}
}

func TestBrokenFramesEndTheConnection(t *testing.T) {
	p := newPeerFixture(t)
	frame := func(b []byte) []byte { return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...) }
	deep := strings.Repeat("[", 400_000)
	var wide []byte
	for _, u := range utf16.Encode([]rune(`{"method":"peer.list","id":1}`)) {
		wide = binary.LittleEndian.AppendUint16(wide, u)
	}
	for name, b := range map[string][]byte{
		"too long": {0xff, 0xff, 0xff, 0xff}, "no JSON": frame([]byte("{]")), "a list": frame([]byte("[]")), "UTF-16": frame(wide),
		"no id": frame([]byte(`{"method":"peer.list"}`)),
		"deep":  frame([]byte(`{"method":"peer.list","id":` + deep + strings.ReplaceAll(deep, "[", "]") + "}")),
	} {
		c := p.caller("box")
		c.c.Write(b)
		if m, ok := c.next(); ok {
			t.Errorf("%s: answered %+v", name, m)
		}
	}
}

func TestPeerConnectionsAndCommandsAreLimited(t *testing.T) {
	p := newPeerFixture(t)
	p.r.script = hold
	for range maxPeerCommands {
		p.caller("box").ok("peer.exec", execOf("x"))
	}
	c := p.caller("box")
	wantIn(t, "one command more", c.failure("peer.exec", execOf("x")), "already runs 8 commands")
	c.c.Close()
	p.sessions(maxPeerCommands)
	for range maxPeerConns - maxPeerCommands {
		p.caller("box")
	}
	if _, ok := p.caller("box").next(); ok {
		t.Error("one connection too many is not closed")
	}
	// Another VM has its own.
	p.caller("elsewhere").ok("peer.list", obj{})
}

func TestRefusalsCannotPushTheRestOutOfTheLog(t *testing.T) {
	p := newPeerFixture(t)
	long := p.caller("elsewhere")
	long.failure("peer.sync", obj{"vm": strings.Repeat("a", 256), "project": "app"})
	long.c.Close()
	for range maxPeerRefusals + 10 {
		c := p.caller("elsewhere")
		c.failure("peer.sync", app)
		c.c.Close()
		p.sessions(0) // so that the records are in order
	}
	got := p.log(maxPeerRefusals, "elsewhere")
	if len(got) != maxPeerRefusals || !strings.HasSuffix(got[len(got)-1].Problem, "not logged for a minute") {
		t.Errorf("%d records, the last %+v", len(got), got[len(got)-1])
	}
}

func TestASyncWritesBelowItsOwnFolderOnly(t *testing.T) {
	p := newPeerFixture(t)
	c := p.caller("box")
	want(t, "peer.sync", c.ok("peer.sync", app), `{"path":"C:\\glov-peer\\box\\app"}`)
	c.ok("sync.manifest", obj{"offset": 0, "root": `C:\Windows`, "id": "proj"})
	m := p.r.requests("sync.manifest")[0]
	if m["root"] != peerRoot || m["id"] != "peer-3-box-app" || m["recorded"] != true {
		t.Errorf("manifest = %v", m)
	}
	if e := fmt.Sprint(m["exclude"]); !strings.Contains(e, `pattern:^(?:.*/)?\.git$`) {
		t.Errorf("exclude = %s", e)
	}
	op := writeOp("src/a.cs", "hello")
	op["expect"] = ""
	want(t, "sync.apply", c.ok("sync.apply", obj{"ops": []obj{op}, "commit": true, "root": `C:\Windows`, "owner": "x"}), `{"failures":[]}`)
	a := p.r.requests("sync.apply")[0]
	if a["root"] != peerRoot || a["owner"] != nil || strings.Contains(fmt.Sprint(a["ops"]), "expect") {
		t.Errorf("apply = %v", a)
	}
	for _, project := range []string{"app", "App"} {
		want(t, "a second sync", p.caller("box").failure("peer.sync", obj{"vm": "win11", "project": project}),
			"a sync or copy of project "+project+" is already running on VM win11")
	}
	busy, _, done := p.d.work.update("win11", noJobs)
	done()
	want(t, "a Guest Service update", strings.Join(busy, ", "), "sync of box's project app")
	c.c.Close()
	// The refused ones may be written after it.
	records := p.log(3, "box")
	r := records[slices.IndexFunc(records, func(r peer.Record) bool { return r.Project == "app" && r.Bytes > 0 })]
	if r.Action != peer.Sync || r.Bytes != 5 || r.Peer != "win11" || r.Command != "" || r.Problem != "" {
		t.Errorf("record = %+v", r)
	}
}

func TestASyncCutShortDropsHalfWrittenFilesAndSaysSo(t *testing.T) {
	p := newPeerFixture(t)
	c := p.caller("box")
	c.ok("peer.sync", app)
	c.ok("sync.apply", obj{"ops": []obj{{"op": "write", "path": "a", "offset": 0, "data": "eA=="}}, "commit": false})
	c.c.Close()
	want(t, "problem", p.log(1, "box")[0].Problem, "glov-peer ended before the sync was complete")
	if a := p.r.requests("sync.apply"); len(p.r.requests("sync.cancel")) != 1 || len(a) != 2 || a[1]["commit"] != true {
		t.Errorf("applied %v", a)
	}
	p.caller("box").ok("peer.sync", app) // the project is free again
}

func TestACopyReadsAFile(t *testing.T) {
	p := newPeerFixture(t)
	p.r.read = bytes.Repeat([]byte{0xff}, 600_000)
	c := p.caller("box")
	c.ok("peer.copy", app)
	n := 0
	for _, off := range []int{0, 512 << 10} {
		var chunk struct {
			Data []byte `json:"data"`
		}
		p.must(json.Unmarshal([]byte(c.ok("sync.read", obj{"path": "d/rom", "offset": off})), &chunk, json.RejectUnknownMembers(false)))
		n += len(chunk.Data)
	}
	c.c.Close()
	if r := p.log(1, "box")[0]; n != 600_000 || r.Bytes != 600_000 || r.Problem != "" {
		t.Errorf("read %d bytes, record %+v", n, r)
	}
}

func TestAPeerCommandRunsAsTheUserWithItsOutputAndExitCode(t *testing.T) {
	p := newPeerFixture(t)
	p.r.script = func(_ []string, w io.Writer) *int {
		io.WriteString(w, "one\r\n")
		time.Sleep(100 * time.Millisecond)
		io.WriteString(w, "two")
		code := 3
		return &code
	}
	p.r.dirs[peerRoot+`\src\t`] = true
	run := execOf("dotnet", "test")
	run["cwd"], run["as"], run["env"] = "src/t", "system", obj{"A": "b"}
	c := p.caller("box")
	want(t, "peer.exec", c.ok("peer.exec", run), "{}")
	var out []byte
	for {
		m, ok := c.next()
		if !ok {
			t.Fatal("no exec.exit")
		}
		if m.Method == "exec.exit" {
			want(t, "exec.exit", string(m.Params), `{"code":3}`)
			break
		}
		var o struct {
			Data []byte `json:"data"`
		}
		p.must(json.Unmarshal(m.Params, &o))
		out = append(out, o.Data...)
	}
	c.c.Close()
	want(t, "output", string(out), "one\r\ntwo")
	s := p.r.requests("exec.start")[0]
	if s["as"] != "user" || s["cwd"] != peerRoot+`\src\t` || s["env"] != nil {
		t.Errorf("started %v", s)
	}
	if r := p.log(1, "box")[0]; r.Command != "dotnet test" || r.Code == nil || *r.Code != 3 || r.Bytes != 8 || r.Problem != "" {
		t.Errorf("record = %+v", r)
	}
	p.eventually(func() bool {
		left, _ := os.ReadDir(filepath.Join(p.d.Store.Root, peerOutputDir))
		return len(left) == 0
	})
}

func TestAPeerCommandOnAnOldGuestServiceSaysItMayRunOn(t *testing.T) {
	p := newPeerFixture(t)
	p.r.oldService = true
	if got := p.caller("box").ok("peer.exec", execOf("x")); !strings.Contains(got, "glov vm guest update win11") {
		t.Errorf("peer.exec answered %s", got)
	}
}

func TestARelativeProgramIsTheProjectsOwn(t *testing.T) {
	p := newPeerFixture(t)
	for i, c := range [][2]string{{`bin\x.exe`, peerRoot + `\bin\x.exe`}, {"bin/x.exe", peerRoot + `\bin\x.exe`}, {"dotnet", "dotnet"}, {`C:\x.exe`, `C:\x.exe`}, {`\x.exe`, `\x.exe`}} {
		p.caller("box").ok("peer.exec", execOf(c[0], "a/b"))
		want(t, c[0], fmt.Sprint(p.r.requests("exec.start")[i]["argv"]), "["+c[1]+" a/b]")
	}
}

func TestAPeerCommandNeedsASyncAndASignedInUser(t *testing.T) {
	p := newPeerFixture(t)
	want(t, "no sync", p.caller("box").failure("peer.exec", obj{"vm": "win11", "project": "new", "argv": []string{"x"}}),
		`there is no folder C:\glov-peer\box\new on VM win11: run glov-peer sync win11 first`)
	want(t, "no command", p.caller("box").failure("peer.exec", app), "give a command")
	p.r.noUser = true
	if m := p.caller("box").call("peer.exec", execOf("x")); m.Error == nil || m.Error.Code != proto.CodeNoUser {
		t.Errorf("nobody signed in = %+v", m)
	}
}

func TestLeavingStopsThePeerCommand(t *testing.T) {
	p := newPeerFixture(t)
	p.r.script = hold
	c := p.caller("box")
	c.ok("peer.exec", execOf("sleep"))
	c.c.Close()
	want(t, "problem", p.log(1, "box")[0].Problem, "stopped: glov-peer ended")
	if p.r.kills() != 1 {
		t.Errorf("%d kills", p.r.kills())
	}
}

func TestRemovingTheGrantStopsWhatRunsAtOnce(t *testing.T) {
	p := newPeerFixture(t)
	p.r.script = func(_ []string, w io.Writer) *int {
		w.Write(make([]byte, 4<<20)) // to a guest that reads none of it
		return nil
	}
	command, sync := p.caller("box"), p.caller("box")
	command.ok("peer.exec", execOf("flood"))
	sync.ok("peer.sync", obj{"vm": "win11", "project": "lib"})
	time.Sleep(100 * time.Millisecond) // until the output blocks
	p.peers(api.MethodPeerRemove)
	if p.r.kills() != 1 {
		t.Errorf("%d kills by the time remove answered", p.r.kills())
	}
	sync.send("sync.apply", obj{"ops": []obj{writeOp("late", "x")}, "commit": true})
	if _, ok := sync.next(); ok {
		t.Error("the sync goes on")
	}
	for _, r := range p.log(2, "box") {
		want(t, r.Action, r.Problem, "stopped: the grant was removed")
	}
	wantIn(t, "after", p.caller("box").failure("peer.exec", execOf("x")), "not allowed")
}

func TestAnEditOfVMJSONEndsWhatIsUnderWay(t *testing.T) {
	p := newPeerFixture(t)
	p.r.script = hold
	command, sync := p.caller("box"), p.caller("box")
	command.ok("peer.exec", execOf("sleep"))
	sync.ok("peer.sync", obj{"vm": "win11", "project": "lib"})
	p.edit("box", func(r *store.Record) { r.Peers = nil })
	sync.send("sync.apply", obj{"ops": []obj{writeOp("late", "x")}, "commit": true})
	sync.c.Close()
	m, _ := command.next()
	want(t, "exec.exit", string(m.Params), `{"error":"stopped: VM box may no longer use VM win11"}`)
	for _, a := range p.r.requests("sync.apply") {
		if ops := a["ops"].([]any); len(ops) > 0 {
			t.Errorf("applied %v", ops)
		}
	}
}

func TestAPeerCommandThatWritesTooMuchIsStopped(t *testing.T) {
	p := newPeerFixture(t)
	p.d.peers.maxOutput = 1 << 20
	p.r.script = func(_ []string, w io.Writer) *int {
		for range 30 {
			w.Write(make([]byte, 60_000))
		}
		return nil
	}
	c := p.caller("box")
	c.ok("peer.exec", execOf("flood"))
	var last peerFrame
	for m, ok := c.next(); ok; m, ok = c.next() {
		last = m
		if m.Method == "exec.exit" {
			break
		}
	}
	want(t, "exec.exit", string(last.Params), `{"error":"stopped: the command wrote more than 1 MiB"}`)
	c.c.Close()
	p.log(1, "box")
	if p.r.kills() != 1 {
		t.Errorf("%d kills", p.r.kills())
	}
}

func TestAStoppedVMEndsThePeerCommand(t *testing.T) {
	p := newPeerFixture(t)
	p.r.script = hold
	c := p.caller("box")
	c.ok("peer.exec", execOf("sleep"))
	p.must(p.r.Stop(t.Context(), "af1c2a9e-0c5d-4b8e-9a3f-1d2e3f4a5b02", true))
	m, _ := c.next()
	want(t, "exec.exit", string(m.Params), `{"error":"lost the command: the VM or its Guest Service stopped"}`)
}

func TestARestartedGuestServiceEndsThePeerCommand(t *testing.T) {
	p := newPeerFixture(t)
	p.r.script = hold
	c := p.caller("box")
	c.ok("peer.exec", execOf("Restart-Service"))
	p.r.restartGuest()
	m, _ := c.next()
	want(t, "exec.exit", string(m.Params), `{"error":"lost the command: the VM or its Guest Service stopped"}`)
}

func TestNoPeerWorkStartsDuringAGuestServiceUpdate(t *testing.T) {
	p := newPeerFixture(t)
	_, _, done := p.d.work.update("win11", noJobs)
	for method, params := range map[string]obj{"peer.exec": execOf("x"), "peer.sync": app} {
		wantIn(t, method, p.caller("box").failure(method, params), "is being updated")
	}
	done()
	p.caller("box").ok("peer.sync", app)
}

func TestAGuestServiceUpdateStopsPeerCommandsFirst(t *testing.T) {
	p := newPeerFixture(t)
	p.r.script = hold
	c := p.caller("box")
	c.ok("peer.exec", execOf("sleep"))
	busy, _, done := p.d.work.update("win11", noJobs)
	defer done()
	want(t, "busy", strings.Join(busy, ", "), "a command of box")
	p.d.work.cutOff("other")
	if n := p.r.kills(); n != 0 {
		t.Fatalf("%d kills for another VM's update", n)
	}
	p.d.work.cutOff("win11")
	if n := p.r.kills(); n != 1 {
		t.Errorf("%d kills when cutOff returned", n)
	}
}

func TestAForcedUpdateStopsPeerCommandsAndRefusesNewOnesUntilItEnds(t *testing.T) {
	p := newPeerFixture(t)
	installed, killed := "old guest", -1
	var during error
	files := fakeGuestFiles(p.r.fakeRunner, &installed)
	p.r.mu.Lock()
	p.r.execOut = func(argv []string) (string, int) {
		if argv[0] == "schtasks" && argv[1] == "/run" {
			killed = p.r.kills()
			_, during = p.d.work.start("win11", "an exec start", nil)
		}
		return files(argv)
	}
	p.r.mu.Unlock()
	// One that ended by itself leaves nothing behind.
	ended := p.caller("box")
	ended.ok("peer.exec", execOf("true"))
	ended.next()
	p.eventually(func() bool {
		busy, _, done := p.d.work.update("win11", noJobs)
		done()
		return len(busy) == 0
	})
	p.r.pmu.Lock()
	p.r.killed, p.r.script = 0, hold
	p.r.pmu.Unlock()

	c := p.caller("box")
	c.ok("peer.exec", execOf("sleep"))
	update := api.GuestUpdateParams{VM: "win11", Timeout: 5}
	if err := p.call(api.MethodGuestUpdate, update, nil); err == nil || !strings.Contains(err.Error(), "busy (a command of box)") {
		t.Fatalf("update while busy = %v", err)
	}
	update.Force = true
	p.must(p.call(api.MethodGuestUpdate, update, nil))
	if installed != newGuest || killed != 1 {
		t.Errorf("installed %q after %d kills", installed, killed)
	}
	if during == nil {
		t.Error("work started during the install")
	}
	p.caller("box").ok("peer.sync", app)
}

func TestRemovingAGrantDoesNotWaitForTheVMsLockToStopACommand(t *testing.T) {
	p := newPeerFixture(t)
	p.r.script = hold
	c := p.caller("box")
	c.ok("peer.exec", execOf("sleep"))
	unlock := p.d.lock("box")
	removed := make(chan error, 1)
	go func() {
		removed <- p.call(api.MethodPeerRemove, api.PeerParams{VM: "box", Peer: "win11"}, nil)
	}()
	p.eventually(func() bool { return p.r.kills() == 1 })
	wantIn(t, "meanwhile", p.caller("box").failure("peer.exec", execOf("x")), "not allowed")
	unlock()
	p.must(<-removed)
	if g := p.peers(api.MethodPeerList); len(g) != 0 {
		t.Errorf("grants = %+v", g)
	}
}

func TestAnErrorKeepsTheGuestsWords(t *testing.T) {
	want(t, "message", peerMessage(fmt.Errorf("x: %w", proto.Errorf(3, "denied"))), "denied")
	want(t, "message", peerMessage(errors.New("a\xffb")), "a\uFFFDb")
}
