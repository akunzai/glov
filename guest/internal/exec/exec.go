// Package exec implements the exec.* methods: concurrent child processes whose
// output streams back as notifications. Output and environment values are
// never logged.
package exec

import (
	"cmp"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/akunzai/glov/guest/proto"
)

// chunkSize is the largest raw payload of one exec.output notification.
const chunkSize = 65536

// defaultPostExitDrain bounds how long run waits for stdio EOF after the
// direct child exits, so buffered output lands while lingering background
// descendants do not block exec.exit.
const defaultPostExitDrain = 150 * time.Millisecond

// A leased command ends once leaseTicks intervals of defaultLeaseInterval in a
// row passed without a word from its host session. Ticks are counted, not time,
// so that a clock that jumps, as after the host slept, ends nothing.
const (
	leaseTicks           = 12
	defaultLeaseInterval = 5 * time.Second
)

// Notifier delivers a notification, blocking until it is written. It must be
// done with params when it returns (the pump reuses its buffer).
type Notifier func(method string, params any)

type StartParams struct {
	Argv  []string          `json:"argv"`
	Cwd   string            `json:"cwd"`
	Env   map[string]string `json:"env"`
	As    string            `json:"as"`
	Stdin bool              `json:"stdin"`
	// Lease, if set, is the host session the command belongs to: it ends when
	// that session does (Renew), or on Windows with the Guest Service.
	Lease string `json:"lease"`
}

// StartResult is the exec.start result. Output starts flowing only after the
// response carrying the pid is on the wire (see proto.Sender).
type StartResult struct {
	Pid int `json:"pid"`
	// Leased tells the host that this Guest Service knows StartParams.Lease.
	Leased bool `json:"leased,omitzero"`
	begin  func(delivered bool)
}

func (r StartResult) Sent(delivered bool) { r.begin(delivered) }

type StdinParams struct {
	Pid  int    `json:"pid"`
	Data []byte `json:"data"`
	EOF  bool   `json:"eof"`
}

type KillParams struct {
	Pid int `json:"pid"`
}

type outputParams struct {
	Pid    int    `json:"pid"`
	Stream string `json:"stream"`
	Data   []byte `json:"data"`
}

type exitParams struct {
	Pid  int `json:"pid"`
	Code int `json:"code"`
}

// child is a started process, however it was created.
type child interface {
	Pid() int
	Stdout() io.ReadCloser
	Stderr() io.ReadCloser
	Wait() int   // exit code of the direct child; safe while Stdout/Stderr are read
	Kill() error // the whole process tree
	Close()      // releases process/job handles; Stdout/Stderr close on EOF
}

type proc struct {
	child
	stdin *stdinQueue // nil unless requested
	lease string
	done  chan struct{} // closed once it left Manager.procs
}

type Manager struct {
	notify        Notifier
	postExitDrain time.Duration
	leaseInterval time.Duration
	mu            sync.Mutex
	procs         map[int]*proc
	renewals      int // calls of Renew
}

func NewManager(notify Notifier) *Manager {
	return &Manager{notify: notify, procs: map[int]*proc{}}
}

func (m *Manager) Start(p StartParams) (StartResult, error) {
	if len(p.Argv) == 0 || p.Argv[0] == "" {
		return StartResult{}, proto.Errorf(proto.CodeInvalidParams, "argv is required")
	}
	var (
		c   child
		in  io.WriteCloser
		err error
	)
	switch p.As {
	case "", "system":
		c, in, err = startSystem(p)
	case "user":
		c, in, err = startUser(p)
	default:
		return StartResult{}, proto.Errorf(proto.CodeInvalidParams, `as must be "system" or "user"`)
	}
	if err != nil {
		return StartResult{}, proto.FromOS(err)
	}
	pr := &proc{child: c, lease: p.Lease, done: make(chan struct{})}
	if in != nil {
		pr.stdin = newStdinQueue(in)
	}
	m.mu.Lock()
	m.procs[c.Pid()] = pr
	seen := m.renewals
	m.mu.Unlock()
	if pr.lease != "" {
		go m.watchLease(pr, seen)
	}
	return StartResult{Pid: c.Pid(), Leased: pr.lease != "", begin: func(delivered bool) {
		if delivered {
			go m.run(pr)
		} else {
			m.discard(pr)
		}
	}}, nil
}

// Renew records that the host session lease is alive, and ends the commands of
// every other one: a new session never learns of them, so they would run on
// unseen, beside whatever their caller starts next.
func (m *Manager) Renew(lease string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.renewals++
	for _, pr := range m.procs {
		if pr.lease != "" && pr.lease != lease {
			m.revoke(pr, "its host session was replaced")
		}
	}
}

// watchLease ends pr when its host session falls silent: glovd may be gone for
// good, and virtio-serial does not say so.
func (m *Manager) watchLease(pr *proc, seen int) {
	t := time.NewTicker(cmp.Or(m.leaseInterval, defaultLeaseInterval))
	defer t.Stop()
	for quiet := 0; ; {
		select {
		case <-pr.done:
			return
		case <-t.C:
		}
		m.mu.Lock()
		if m.renewals != seen {
			seen, quiet = m.renewals, 0
		} else if quiet++; quiet >= leaseTicks && m.procs[pr.Pid()] == pr {
			m.revoke(pr, "its host session fell silent")
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()
	}
}

// revoke kills pr's tree; m.mu is held, so that pr's handles are still open.
func (m *Manager) revoke(pr *proc, why string) {
	slog.Info("ending a leased command", "pid", pr.Pid(), "why", why)
	if err := pr.Kill(); err != nil {
		slog.Warn("cannot end a leased command", "pid", pr.Pid(), "err", err)
	}
}

// remove forgets pr, whose handles may be closed after that.
func (m *Manager) remove(pr *proc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.procs, pr.Pid())
	close(pr.done)
}

// discard ends a process whose exec.start reply never reached the host: with
// no pid, the host can neither read its output nor kill it, so the tree is
// killed here, and reaped in the background, without notifications for a pid
// the host never saw.
func (m *Manager) discard(pr *proc) {
	pid := pr.Pid()
	m.remove(pr)
	if err := pr.Kill(); err != nil {
		slog.Warn("cannot kill a process whose start was not answered", "pid", pid, "err", err)
	}
	go func() {
		drain := func(r io.ReadCloser) {
			defer r.Close()
			_, _ = io.Copy(io.Discard, r)
		}
		go drain(pr.Stdout())
		go drain(pr.Stderr())
		pr.Wait()
		if pr.stdin != nil {
			pr.stdin.close()
		}
		pr.Close()
	}()
}

// run pumps both streams until EOF or shortly after the direct child exits,
// then reports exec.exit as the last notification for pid. Any output written
// afterward by lingering descendants is discarded so their pipes do not break.
func (m *Manager) run(pr *proc) {
	pid := pr.Pid()
	var notifyMu sync.Mutex
	var exited bool
	var wg sync.WaitGroup
	wg.Go(func() { m.pump(pid, "stdout", pr.Stdout(), &notifyMu, &exited) })
	wg.Go(func() { m.pump(pid, "stderr", pr.Stderr(), &notifyMu, &exited) })
	pipesDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(pipesDone)
	}()

	code := pr.Wait()
	timer := time.NewTimer(cmp.Or(m.postExitDrain, defaultPostExitDrain))
	select {
	case <-pipesDone:
		timer.Stop()
	case <-timer.C:
	}

	notifyMu.Lock()
	exited = true
	m.notify("exec.exit", exitParams{pid, code})
	notifyMu.Unlock()

	m.remove(pr)
	if pr.stdin != nil {
		pr.stdin.close()
	}
	pr.Close()
}

func (m *Manager) pump(pid int, stream string, r io.ReadCloser, mu *sync.Mutex, exited *bool) {
	defer r.Close()
	buf := make([]byte, chunkSize)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			mu.Lock()
			done := *exited
			if !done {
				m.notify("exec.output", outputParams{pid, stream, buf[:n]})
			}
			mu.Unlock()
			if done {
				_, _ = io.Copy(io.Discard, r)
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (m *Manager) lookup(pid int) (*proc, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pr, ok := m.procs[pid]
	if !ok {
		return nil, proto.Errorf(proto.CodeNotFound, "no such process: %d", pid)
	}
	return pr, nil
}

func (m *Manager) Stdin(p StdinParams) (struct{}, error) {
	pr, err := m.lookup(p.Pid)
	if err != nil {
		return struct{}{}, err
	}
	if pr.stdin == nil {
		return struct{}{}, proto.Errorf(proto.CodeInvalidParams, "process was not started with stdin")
	}
	if !pr.stdin.push(p.Data, p.EOF) {
		return struct{}{}, proto.Errorf(proto.CodeInvalidParams, "stdin is closed")
	}
	return struct{}{}, nil
}

// Kill terminates the process tree; the exec.exit notification still follows.
func (m *Manager) Kill(p KillParams) (struct{}, error) {
	pr, err := m.lookup(p.Pid)
	if err != nil {
		return struct{}{}, err
	}
	if err := pr.Kill(); err != nil {
		return struct{}{}, proto.FromOS(err)
	}
	return struct{}{}, nil
}
