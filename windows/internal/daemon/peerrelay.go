package daemon

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/peer"
	"github.com/akunzai/glov/windows/internal/recordlog"
	"github.com/akunzai/glov/windows/internal/store"
	"github.com/akunzai/glov/windows/internal/vmname"
	"github.com/akunzai/glov/windows/internal/vmrun"
)

// The bounds of what one isolated VM may do on others, the macOS daemon's.
const (
	maxPeerConns    = 32
	maxPeerCommands = 8
	// maxPeerTransfer is what one sync or copy may carry.
	maxPeerTransfer = 16 << 30
	// maxPeerOutput is what one command may write.
	maxPeerOutput = 512 << 20
	// maxPeerRefusals of one VM are recorded per minute: a guest must not push
	// what it did out of its log with them.
	maxPeerRefusals  = 20
	peerFirstRequest = 10 * time.Second
	peerIdle         = 10 * time.Minute
	// peerLinger is how long a guest has to read the last message.
	peerLinger = 5 * time.Second
	// peerCleanup bounds what is still done on the other VM once an
	// operation was cut short.
	peerCleanup = 30 * time.Second
)

// peerOutputDir holds the output of the commands that run now, in glovd's
// data directory.
const peerOutputDir = "peer-output"

// peerRelay is the host end of glov-peer (docs/guest-protocol.md "Peer VMs"):
// it lets an isolated VM sync a project to, run commands on and copy files back
// from the Windows VMs its owner allowed (glov peer allow). The guest is
// assumed hostile: the VM is known by the listener the connection came in on,
// never by what it says; the folder on the other VM, the account and the
// methods are chosen here.
type peerRelay struct {
	mu       sync.Mutex
	sessions map[*peerSession]struct{}
	// projects are the project folders a sync or copy works in now.
	projects map[peerProject]string
	refusals map[string]*refusalWindow
	// revoked are the grants being removed, by isolated VM and peer, and
	// updating the VMs whose Guest Service is being updated.
	revoked  map[[2]string]bool
	updating map[string]bool
	// maxOutput is maxPeerOutput unless a test sets it.
	maxOutput int
}

type refusalWindow struct {
	since time.Time
	count int
}

// peerProject is a project's folder on a VM. Windows folds case, so id is in
// lower case.
type peerProject struct{ vm, id string }

// peerSession is one connection, which carries one operation.
type peerSession struct {
	d         *Daemon
	c         net.Conn
	owner, vm string
	ctx       context.Context
	cancel    context.CancelCauseFunc
	done      chan struct{}

	// peer and command are guarded by peerRelay.mu.
	peer    string
	command bool

	// answered: the first request got a result.
	answered bool
	rec      peer.Record
}

// errPeerRemoved ends the operations of a grant that was removed.
var errPeerRemoved = errors.New("stopped: the grant was removed")

// errPeerUpdate ends the commands that glov vm guest update --force cuts off.
var errPeerUpdate = errors.New("stopped: the VM's Guest Service is being updated")

// servePeers answers the connections of owner's isolated VM vm until l closes.
func (d *Daemon) servePeers(owner, vm string, l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		s := &peerSession{d: d, c: c, owner: owner, vm: vm, done: make(chan struct{})}
		s.ctx, s.cancel = context.WithCancelCause(context.Background())
		if !d.peers.open(s) {
			c.Close()
			if last, ok := d.peers.countRefusal(vm); ok {
				slog.Warn("peer connection refused: too many at once"+last, "vm", vm)
			}
			continue
		}
		go func() {
			defer close(s.done)
			defer d.peers.close(s)
			defer s.cancel(nil)
			defer c.Close()
			s.serve()
		}()
	}
}

func (p *peerRelay) open(s *peerSession) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.count(s.vm, func(*peerSession) bool { return true }) >= maxPeerConns {
		return false
	}
	if p.sessions == nil {
		p.sessions = map[*peerSession]struct{}{}
	}
	p.sessions[s] = struct{}{}
	return true
}

// count is how many of vm's sessions are; p.mu is held.
func (p *peerRelay) count(vm string, is func(*peerSession) bool) int {
	n := 0
	for s := range p.sessions {
		if s.vm == vm && is(s) {
			n++
		}
	}
	return n
}

func (p *peerRelay) close(s *peerSession) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.sessions, s)
}

// end ends what vm does on other now, whose grant is gone, and returns once
// its commands were told to stop.
func (p *peerRelay) end(vm, other string) {
	p.endSessions(errPeerRemoved, func(s *peerSession) bool { return s.vm == vm && s.peer == other })
}

// endCommands ends the commands that run on vm, as end does. Its Guest Service
// is about to be replaced, and one that knows no leases would leave them running.
func (p *peerRelay) endCommands(vm string) {
	p.endSessions(errPeerUpdate, func(s *peerSession) bool { return s.command && s.peer == vm })
}

func (p *peerRelay) endSessions(why error, is func(*peerSession) bool) {
	p.mu.Lock()
	var ending []*peerSession
	for s := range p.sessions {
		if is(s) {
			ending = append(ending, s)
		}
	}
	p.mu.Unlock()
	for _, s := range ending {
		s.cancel(why)
		// Closing also ends a write to a guest that reads nothing.
		s.c.Close()
	}
	for _, s := range ending {
		<-s.done
	}
}

// revoke refuses vm the use of other until done is called, once vm.json does.
func (p *peerRelay) revoke(vm, other string) (done func()) {
	return mark(&p.mu, &p.revoked, [2]string{vm, other})
}

func (p *peerRelay) isRevoked(vm, other string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.revoked[[2]string{vm, other}]
}

// refuseWork lets no operation start on vm until done is called.
func (p *peerRelay) refuseWork(vm string) (done func()) { return mark(&p.mu, &p.updating, vm) }

// mark puts k in *set until unmark is called.
func mark[K comparable](mu *sync.Mutex, set *map[K]bool, k K) (unmark func()) {
	mu.Lock()
	defer mu.Unlock()
	if *set == nil {
		*set = map[K]bool{}
	}
	(*set)[k] = true
	return func() {
		mu.Lock()
		defer mu.Unlock()
		delete(*set, k)
	}
}

func errUpdating(vm string) error {
	return fmt.Errorf("the Guest Service of VM %s is being updated: try again in a minute", vm)
}

// countRefusal is what to add to the log line of one more refusal of vm; ok is
// false when this minute has had enough of them.
func (p *peerRelay) countRefusal(vm string) (add string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.refusals[vm]
	if w == nil || time.Since(w.since) > time.Minute {
		if p.refusals == nil {
			p.refusals = map[string]*refusalWindow{}
		}
		w = &refusalWindow{since: time.Now()}
		p.refusals[vm] = w
	}
	w.count++
	if w.count == maxPeerRefusals {
		return "; further refusals are not logged for a minute", true
	}
	return "", w.count < maxPeerRefusals
}

// busy lists the syncs and copies that work in vm's guest.
func (p *peerRelay) busy(vm string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var busy []string
	for k, what := range p.projects {
		if k.vm == vm {
			busy = append(busy, what)
		}
	}
	return busy
}

type peerRequest struct {
	ID     jsontext.Value `json:"id"`
	Method string         `json:"method"`
	Params jsontext.Value `json:"params"`
}

func (r peerRequest) decode(v any) error {
	if len(r.Params) == 0 {
		return nil
	}
	if err := json.Unmarshal(r.Params, v); err != nil {
		return proto.Errorf(proto.CodeInvalidParams, "invalid params for %s", printableStart(r.Method))
	}
	return nil
}

// printableStart is the start of a name a guest sent, safe to show.
func printableStart(s string) string {
	if r := []rune(s); len(r) > 40 {
		s = string(r[:40])
	}
	return peer.Printable(s)
}

// request is the next request; false when the connection ended, nothing came
// in time, or what came is no request. It reads a frame only when asked for
// one, so a guest cannot fill memory by sending ahead. No guard against deep
// nesting is needed, as on macOS: encoding/json/v2 refuses it, and what is not
// UTF-8.
func (s *peerSession) request(within time.Duration) (peerRequest, bool) {
	s.c.SetReadDeadline(time.Now().Add(within))
	body, err := proto.ReadFrame(s.c)
	if err != nil {
		return peerRequest{}, false
	}
	var r peerRequest
	if json.Unmarshal(body, &r) != nil || r.Method == "" || len(r.ID) == 0 {
		return peerRequest{}, false
	}
	return r, true
}

// send writes one message. The guest waits for it, so one that cannot be sent
// ends the connection.
func (s *peerSession) send(v any) error {
	body, err := json.Marshal(v)
	if err == nil {
		// A guest that reads nothing must not keep a command for ever.
		s.c.SetWriteDeadline(time.Now().Add(peerIdle))
		err = proto.WriteFrame(s.c, body)
	}
	if err != nil {
		s.c.Close()
	}
	return err
}

func (s *peerSession) reply(id jsontext.Value, result any) {
	s.send(struct {
		JSONRPC string         `json:"jsonrpc"`
		ID      jsontext.Value `json:"id"`
		Result  any            `json:"result"`
	}{"2.0", id, result})
}

func (s *peerSession) replyError(id jsontext.Value, err error) {
	s.send(struct {
		JSONRPC string         `json:"jsonrpc"`
		ID      jsontext.Value `json:"id"`
		Error   *proto.Error   `json:"error"`
	}{"2.0", id, &proto.Error{Code: proto.FromOS(err).Code, Message: peerMessage(err)}})
}

func (s *peerSession) notify(method string, params any) error {
	return s.send(struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params"`
	}{"2.0", method, params})
}

// peerMessage is err without the "rpc error N:" of a Guest Service's.
func peerMessage(err error) string {
	if pe, ok := errors.AsType[*proto.Error](err); ok {
		return pe.Message
	}
	return strings.ToValidUTF8(err.Error(), "\uFFFD")
}

// peerOpen are the params of the first request.
type peerOpen struct {
	VM      string   `json:"vm"`
	Project string   `json:"project"`
	Cwd     string   `json:"cwd"`
	Argv    []string `json:"argv"`
}

func (s *peerSession) serve() {
	first, ok := s.request(peerFirstRequest)
	if !ok {
		return
	}
	var p peerOpen
	action := map[string]string{"peer.sync": peer.Sync, "peer.copy": peer.Copy, "peer.exec": peer.Exec}[first.Method]
	switch err := first.decode(&p); {
	case first.Method == "peer.list":
		s.reply(first.ID, map[string]any{"peers": s.list()})
	case action == "":
		s.replyError(first.ID, proto.Errorf(proto.CodeNoMethod, "glov on the host does not know %s: it is older than this VM's glov-peer", printableStart(first.Method)))
	case err != nil:
		s.replyError(first.ID, err)
	default:
		s.run(first.ID, action, p)
	}
	// Closed at once, the connection could end before the guest has read the
	// last message; a guest closes it once it has.
	if cw, ok := s.c.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
	}
	s.c.SetReadDeadline(time.Now().Add(peerLinger))
	io.Copy(io.Discard, s.c)
}

type peerState struct {
	VM    string `json:"vm"`
	State string `json:"state"`
}

func (s *peerSession) list() []peerState {
	peers := []peerState{}
	me, err := s.d.Store.Load(s.owner, s.vm)
	if err != nil {
		return peers
	}
	for _, g := range me.Peers {
		if r, err := s.granted(g.VM); err == nil {
			peers = append(peers, peerState{g.VM, s.d.info(r).State})
		}
	}
	return peers
}

// granted is the record of VM other, when vm.json allows the caller to use it
// now. The refusal is the same whether or not there is such a VM.
func (s *peerSession) granted(other string) (store.Record, error) {
	if vmname.Valid(other) != nil {
		return store.Record{}, proto.Errorf(proto.CodeInvalidParams, "not a VM name")
	}
	if me, err := s.d.Store.Load(s.owner, s.vm); err == nil && me.Isolated && !s.d.peers.isRevoked(s.vm, other) {
		for _, g := range me.Peers {
			if g.VM != other {
				continue
			}
			if r, err := s.d.Store.Load(s.owner, other); err == nil && r.ID == g.UUID {
				return r, nil
			}
		}
	}
	return store.Record{}, fmt.Errorf("VM %s is not allowed to use VM %s: its owner can allow it, on the host, with: glov peer allow %s %s", s.vm, other, s.vm, other)
}

// stillAllowed is for an operation under way: vm.json may have been edited
// since it was allowed, by hand too.
func (s *peerSession) stillAllowed(r store.Record) error {
	if now, err := s.granted(r.Name); err != nil || now.ID != r.ID {
		return fmt.Errorf("stopped: VM %s may no longer use VM %s", s.vm, r.Name)
	}
	return nil
}

// peerReady refuses a VM whose Guest Service does not answer. Nothing here
// starts a VM: the errors go to the isolated VM, and name the command its
// owner runs.
func (d *Daemon) peerReady(r store.Record) error {
	if r.Install != nil {
		return fmt.Errorf("the Windows install of VM %s is not finished", r.Name)
	}
	state, gs := d.VMs.Info(r.ID)
	if state != "running" {
		return fmt.Errorf("VM %s is not running: its owner can start it, on the host, with: glov vm start %s", r.Name, r.Name)
	}
	if gs == nil || gs.State != "ready" {
		return fmt.Errorf("VM %s is not ready yet (on the host: glov vm wait %s guest-ready); try again in a minute", r.Name, r.Name)
	}
	return nil
}

// run does one operation: checks it, does it, and records it.
func (s *peerSession) run(id jsontext.Value, action string, p peerOpen) {
	started := time.Now()
	s.rec = peer.Record{VM: s.vm, Peer: p.VM, Action: action}
	if action == peer.Exec {
		s.rec.Command = strings.Join(p.Argv, " ")
	}
	if err := s.operate(id, action, p); err != nil {
		if cause := context.Cause(s.ctx); cause != nil {
			err = cause
		}
		s.rec.Problem = peerMessage(err)
		if !s.answered {
			s.replyError(id, err)
		} else if action == peer.Exec {
			s.notify("exec.exit", map[string]string{"error": s.rec.Problem})
		}
	}
	if vmname.Valid(p.VM) != nil {
		return // it is in the guest's words, of any length
	}
	if !s.answered {
		last, ok := s.d.peers.countRefusal(s.vm)
		if !ok {
			return
		}
		s.rec.Problem += last
	}
	s.rec.Finish(started)
	recordlog.Append(filepath.Join(s.d.Store.Dir(s.vm), peer.LogFile), peer.LogCap, s.rec)
}

func (s *peerSession) operate(id jsontext.Value, action string, p peerOpen) error {
	// Before the grant is read: a removal after that finds this session and
	// ends it.
	s.d.peers.mu.Lock()
	s.peer = p.VM
	s.d.peers.mu.Unlock()
	if validProject(p.Project) {
		s.rec.Project = p.Project
	}
	r, err := s.granted(p.VM)
	if err != nil {
		return err
	}
	if !validProject(p.Project) {
		return proto.Errorf(proto.CodeInvalidParams, "the project name must be 1 to 64 letters, digits, '.', '_' or '-', and a name Windows allows; choose one with --project")
	}
	if err := s.d.peerReady(r); err != nil {
		return err
	}
	if action == peer.Exec {
		return s.exec(id, r, p)
	}
	return s.transfer(id, r, action, p.Project)
}

// validProject checks a project's name, a folder's on Windows: the rule for a
// VM's, in either case.
func validProject(name string) bool {
	ascii := strings.IndexFunc(name, func(c rune) bool { return c >= utf8.RuneSelf }) < 0
	return ascii && vmname.Valid(strings.ToLower(name)) == nil
}

// peerFolder is where vm's project lives on the other VM.
func peerFolder(vm, project string) string { return `C:\glov-peer\` + vm + `\` + project }

// requireBelow checks a /-separated path below the project's folder; the Guest
// Service checks the same again, and that no link leads out.
func requireBelow(path string) error {
	if path == "" {
		return nil
	}
	bad := strings.ContainsFunc(path, func(c rune) bool { return c == ':' || c == '\\' || c < 0x20 })
	for part := range strings.SplitSeq(path, "/") {
		bad = bad || part == "" || part == "." || part == ".."
	}
	if bad {
		return proto.Errorf(proto.CodeInvalidParams, "a path must stay below the project's folder")
	}
	return nil
}

// guestCall calls r's Guest Service for the guest.
func (s *peerSession) guestCall(ctx context.Context, r store.Record, method string, params, result any) error {
	ctx, cancel := context.WithTimeout(ctx, peerIdle)
	defer cancel()
	return peerGuestErr(r, s.d.VMs.GuestCall(ctx, r.ID, method, params, result))
}

func peerGuestErr(r store.Record, err error) error {
	switch {
	case isTooOld(err):
		return fmt.Errorf("the Guest Service in VM %s is too old: its owner can update it, on the host, with: glov vm guest update %s", r.Name, r.Name)
	case errors.Is(err, vmrun.ErrNotRunning):
		return fmt.Errorf("VM %s stopped", r.Name)
	}
	return err
}

// takeCommand counts the session as a command, unless its VM runs too many.
func (p *peerRelay) takeCommand(s *peerSession) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.updating[s.peer] {
		return errUpdating(s.peer)
	}
	if p.count(s.vm, func(o *peerSession) bool { return o.command }) >= maxPeerCommands {
		return fmt.Errorf("VM %s already runs %d commands on other VMs: wait for one to end", s.vm, maxPeerCommands)
	}
	s.command = true
	return nil
}

func (s *peerSession) exec(id jsontext.Value, r store.Record, p peerOpen) error {
	if len(p.Argv) == 0 {
		return proto.Errorf(proto.CodeInvalidParams, "give a command")
	}
	if err := requireBelow(p.Cwd); err != nil {
		return err
	}
	if err := s.d.peers.takeCommand(s); err != nil {
		return err
	}
	cwd := peerFolder(s.vm, p.Project)
	if p.Cwd != "" {
		cwd += `\` + strings.ReplaceAll(p.Cwd, "/", `\`)
	}
	var st struct {
		Exists bool `json:"exists"`
		IsDir  bool `json:"isDir"`
	}
	if err := s.guestCall(s.ctx, r, "file.stat", map[string]any{"path": cwd}, &st); err != nil {
		return err
	}
	if !st.Exists || !st.IsDir {
		return fmt.Errorf("there is no folder %s on VM %s: run glov-peer sync %s first", cwd, r.Name, r.Name)
	}
	// Windows looks a relative path up from the Guest Service's folder, not
	// from the command's.
	if program := strings.ReplaceAll(p.Argv[0], "/", `\`); strings.Contains(program, `\`) && !strings.HasPrefix(program, `\`) && !strings.Contains(program, ":") {
		p.Argv[0] = cwd + `\` + program
	}
	dir := filepath.Join(s.d.Store.Root, peerOutputDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	out, err := os.CreateTemp(dir, "")
	if err != nil {
		return err
	}
	limit := cmp.Or(s.d.peers.maxOutput, maxPeerOutput)
	ends := s.d.VMs.GuestEnds(r.ID)
	var job string
	var leased bool
	started, abandoned, ended := make(chan error, 1), make(chan struct{}), make(chan struct{})
	// A goroutine of its own waits for the answer, however late: only then can
	// the command be stopped.
	go func() {
		defer close(ended)
		defer os.Remove(out.Name())
		defer out.Close()
		var err error
		job, leased, err = s.d.VMs.ExecSpool(context.WithoutCancel(s.ctx), r.ID, vmrun.ExecParams{Argv: p.Argv, Cwd: cwd, As: "user"}, vmrun.Spool{File: out, Max: limit})
		started <- err
		if err != nil {
			return
		}
		<-abandoned
		ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), peerCleanup)
		defer cancel()
		if err := s.d.VMs.ExecEnd(ctx, r.ID, job); err != nil {
			slog.Warn("stopping an isolated VM's command", "vm", s.vm, "peer", r.Name, "err", err)
		}
	}()
	select {
	case err = <-started:
	case <-time.After(peerCleanup):
		close(abandoned)
		return fmt.Errorf("VM %s did not start the command within %s", r.Name, peerCleanup)
	}
	if err != nil {
		return peerGuestErr(r, err)
	}
	defer func() {
		close(abandoned)
		<-ended
	}()
	answer := map[string]string{}
	if !leased {
		answer["note"] = fmt.Sprintf("the Guest Service of VM %s is older than the host's glov: if either restarts, this command may run on there. Its owner can update it, on the host, with: glov vm guest update %s", r.Name, r.Name)
	}
	s.reply(id, answer)
	s.answered = true
	code, err := s.follow(r, job, limit, ends)
	if err != nil {
		return err
	}
	s.rec.Code = &code
	s.notify("exec.exit", map[string]int{"code": code})
	return nil
}

// follow sends the command's output as it is written, until it exits. The
// guest closing its end (Ctrl+C) ends it. So does the end of the connection to
// the Guest Service, of which there had been ends before the start: a service
// that was restarted never reports the exit.
func (s *peerSession) follow(r store.Record, job string, limit, ends int) (int, error) {
	left := errors.New("stopped: glov-peer ended")
	gone := make(chan struct{})
	s.c.SetReadDeadline(time.Time{})
	go func() {
		defer close(gone)
		io.Copy(io.Discard, s.c)
	}()
	checked, heard, cursor := time.Now(), time.Now(), 0
	for {
		select {
		case <-s.ctx.Done():
			return 0, context.Cause(s.ctx)
		case <-gone:
			return 0, left
		default:
		}
		if time.Since(checked) > time.Second {
			if err := s.stillAllowed(r); err != nil {
				return 0, err
			}
			checked = time.Now()
		}
		rd, err := s.d.VMs.ExecRead(r.ID, job, cursor, api.MaxReadBytes)
		if err != nil {
			return 0, fmt.Errorf("lost the command: %w", err)
		}
		if len(rd.Data) > 0 {
			if s.notify("exec.output", map[string][]byte{"data": rd.Data}) != nil {
				return 0, left
			}
			cursor = rd.Cursor
			s.rec.Bytes = int64(cursor)
			continue
		}
		switch {
		case rd.Overflow:
			return 0, fmt.Errorf("stopped: the command wrote more than %d MiB", limit>>20)
		case rd.Dropped:
			return 0, errors.New("stopped: some of the command's output was lost")
		case rd.Exited && rd.Code != nil:
			return *rd.Code, nil
		case rd.Lost || rd.Exited || s.d.VMs.GuestEnds(r.ID) != ends:
			return 0, errors.New("lost the command: the VM or its Guest Service stopped")
		}
		if s.d.peerReady(r) == nil {
			heard = time.Now()
		} else if time.Since(heard) > time.Minute {
			return 0, errors.New("lost the command: the VM no longer answers")
		}
		// Polling, as glov exec does; at most maxPeerCommands per VM at once.
		select {
		case <-s.ctx.Done():
		case <-gone:
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// peerOp is a change of sync.apply that a peer may ask for.
type peerOp struct {
	Op     string `json:"op"`
	Path   string `json:"path"`
	Offset int64  `json:"offset"`
	Data   []byte `json:"data"`
	End    bool   `json:"end"`
	Hash   string `json:"hash"`
}

// peerTransfer is a sync or copy of one project's folder.
type peerTransfer struct {
	*peerSession
	r        store.Record
	id, root string
	// committed: the folder holds whole files only.
	committed bool
}

// transfer serves the guest's sync.* calls on the project's folder until it
// closes the connection.
func (s *peerSession) transfer(request jsontext.Value, r store.Record, action, project string) error {
	// The length keeps VM a's project b-c apart from VM a-b's project c.
	t := &peerTransfer{peerSession: s, r: r, root: peerFolder(s.vm, project), committed: action == peer.Copy,
		id: fmt.Sprintf("peer-%d-%s-%s", len(s.vm), s.vm, project)}
	key := peerProject{r.Name, strings.ToLower(t.id)}
	if err := s.d.peers.takeProject(key, action+" of "+s.vm+"'s project "+project); errors.Is(err, errProjectTaken) {
		return fmt.Errorf("a sync or copy of project %s is already running on VM %s", project, r.Name)
	} else if err != nil {
		return err
	}
	defer s.d.peers.freeProject(key)
	s.reply(request, map[string]string{"path": t.root})
	s.answered = true
	err := t.serve(action)
	if !t.committed {
		// Drops half-written files, so that the folder holds whole ones only.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), peerCleanup)
		defer cancel()
		s.guestCall(ctx, r, "sync.cancel", map[string]string{"id": t.id}, nil)
		if cerr := t.apply(ctx, []peerOp{}, true, nil); cerr != nil {
			slog.Warn("cleaning up an isolated VM's sync", "vm", s.vm, "peer", r.Name, "err", cerr)
		}
	}
	return err
}

var errProjectTaken = errors.New("a sync or copy of the project is already running")

func (p *peerRelay) takeProject(k peerProject, what string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.updating[k.vm] {
		return errUpdating(k.vm)
	}
	if _, taken := p.projects[k]; taken {
		return errProjectTaken
	}
	if p.projects == nil {
		p.projects = map[peerProject]string{}
	}
	p.projects[k] = what
	return nil
}

func (p *peerRelay) freeProject(k peerProject) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.projects, k)
}

func (t *peerTransfer) serve(action string) error {
	for {
		call, ok := t.request(peerIdle)
		if err := context.Cause(t.ctx); err != nil {
			return err
		}
		if !ok {
			break
		}
		if err := t.stillAllowed(t.r); err != nil {
			return err
		}
		result, err := t.answer(call, action)
		if cause := context.Cause(t.ctx); cause != nil {
			return cause
		}
		if err != nil {
			t.replyError(call.ID, err)
		} else {
			t.reply(call.ID, result)
		}
	}
	if !t.committed {
		return errors.New("glov-peer ended before the sync was complete")
	}
	return nil
}

func (t *peerTransfer) apply(ctx context.Context, ops []peerOp, commit bool, result any) error {
	return t.guestCall(ctx, t.r, "sync.apply", map[string]any{"id": t.id, "root": t.root, "ops": ops, "commit": commit}, result)
}

// carry counts n more bytes of file content.
func (t *peerTransfer) carry(n int, action string) error {
	t.rec.Bytes += int64(n)
	if t.rec.Bytes > maxPeerTransfer {
		return fmt.Errorf("more than %d GiB in one %s", maxPeerTransfer>>30, action)
	}
	return nil
}

func (t *peerTransfer) answer(call peerRequest, action string) (any, error) {
	switch {
	case call.Method == "sync.manifest":
		var p struct {
			Subdir string `json:"subdir"`
			Offset int    `json:"offset"`
		}
		if err := errors.Join(call.decode(&p), requireBelow(p.Subdir)); err != nil {
			return nil, err
		}
		exclude := []map[string]any{}
		if action == peer.Sync {
			exclude = append(exclude, map[string]any{"pattern": `^(?:.*/)?\.git$`, "negate": false, "dirOnly": false})
		}
		var page struct {
			Entries jsontext.Value `json:"entries"`
			Total   int            `json:"total"`
		}
		err := t.guestCall(t.ctx, t.r, call.Method, map[string]any{"id": t.id, "root": t.root, "subdir": p.Subdir,
			"exclude": exclude, "verify": false, "recorded": true, "offset": p.Offset}, &page)
		return page, err
	case call.Method == "sync.apply" && action == peer.Sync:
		var p struct {
			Ops    []peerOp `json:"ops"`
			Commit bool     `json:"commit"`
		}
		if err := call.decode(&p); err != nil {
			return nil, err
		}
		n := 0
		for _, op := range p.Ops {
			if err := requireBelow(op.Path); err != nil {
				return nil, err
			}
			n += len(op.Data)
		}
		if err := t.carry(n, action); err != nil {
			return nil, err
		}
		if p.Ops == nil {
			p.Ops = []peerOp{}
		}
		var res struct {
			Failures jsontext.Value `json:"failures"`
		}
		t.committed = false
		err := t.apply(t.ctx, p.Ops, p.Commit, &res)
		t.committed = err == nil && p.Commit
		return res, err
	case call.Method == "sync.read" && action == peer.Copy:
		var p struct {
			Path   string `json:"path"`
			Offset int64  `json:"offset"`
		}
		if err := errors.Join(call.decode(&p), requireBelow(p.Path)); err != nil {
			return nil, err
		}
		var chunk struct {
			Data []byte `json:"data"`
			Size int64  `json:"size"`
			Key  string `json:"key"`
			EOF  bool   `json:"eof,omitzero"`
		}
		err := t.guestCall(t.ctx, t.r, call.Method, map[string]any{"id": t.id, "root": t.root, "path": p.Path, "offset": p.Offset}, &chunk)
		if err == nil {
			err = t.carry(len(chunk.Data), action)
		}
		return chunk, err
	}
	return nil, proto.Errorf(proto.CodeNoMethod, "not available in a %s", action)
}
