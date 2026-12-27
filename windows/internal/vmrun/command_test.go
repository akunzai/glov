package vmrun

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/rpc"
)

// fakeGuest is a Guest Service whose commands do what the test has it say.
type fakeGuest struct {
	t       *testing.T
	s       *Session
	dir     string
	service string // guest.info's serviceId

	mu     sync.Mutex
	conn   *proto.Conn
	leases []string // exec.start's
	killed []int
	refuse error         // exec.start's answer
	hold   chan struct{} // exec.start answers once it is closed
	gone   bool          // it knows no process
}

func newFakeGuest(t *testing.T) *fakeGuest {
	g := &fakeGuest{t: t, dir: t.TempDir(), service: "one"}
	g.s = NewSession("win11", g.dial)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); g.s.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	g.connected()
	return g
}

func (g *fakeGuest) dial(_ context.Context, notify rpc.NotifyFunc) (*rpc.Client, error) {
	host, guest := net.Pipe()
	s, c := proto.NewServer(), proto.NewConn(guest)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.conn = c
	service := g.service
	s.Handle("guest.info", func(struct{}) (map[string]string, error) {
		return map[string]string{"bootId": "b", "serviceId": service}, nil
	})
	s.HandleAsync("exec.start", func(p ExecParams) (map[string]any, error) {
		g.mu.Lock()
		g.leases = append(g.leases, p.Lease)
		hold, refuse := g.hold, g.refuse
		g.mu.Unlock()
		if hold != nil {
			<-hold
		}
		return map[string]any{"pid": 7, "leased": true}, refuse
	})
	s.HandleAsync("exec.kill", func(p struct{ PID int }) (struct{}, error) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.gone {
			return struct{}{}, proto.Errorf(proto.CodeNotFound, "no such process")
		}
		g.killed = append(g.killed, p.PID)
		return struct{}{}, nil
	})
	go s.Serve(context.Background(), c)
	return rpc.New(host, notify), nil
}

func (g *fakeGuest) eventually(what string, done func() bool) {
	g.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			g.t.Fatal("never:", what)
		}
	}
}

func (g *fakeGuest) connected() {
	g.t.Helper()
	g.eventually("connected", func() bool { return g.s.Status().ConnectionID != nil })
}

// drop ends the connection; the Guest Service called service answers next.
func (g *fakeGuest) drop(service string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.service = service
	g.conn.Close()
}

func (g *fakeGuest) output(data string) {
	g.conn.Notify("exec.output", map[string]any{"pid": 7, "data": []byte(data)})
}

func (g *fakeGuest) exit(code int) {
	g.conn.Notify("exec.exit", map[string]int{"pid": 7, "code": code})
}

func (g *fakeGuest) kills() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.killed)
}

func (g *fakeGuest) start(maxOutput int) *Command {
	g.t.Helper()
	c, err := g.s.StartCommand(ExecParams{Argv: []string{"x"}}, g.dir, maxOutput)
	if err != nil {
		g.t.Fatal(err)
	}
	return c
}

// empty checks that no output file is left.
func (g *fakeGuest) empty() {
	g.t.Helper()
	if left, err := os.ReadDir(g.dir); err != nil || len(left) > 0 {
		g.t.Errorf("left %v, %v", left, err)
	}
}

func follow(t *testing.T, c *Command) (string, int, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var out bytes.Buffer
	code, err := c.Follow(ctx, func(b []byte) error { out.Write(b); return nil })
	return out.String(), code, err
}

func TestACommandIsFollowedToItsEnd(t *testing.T) {
	g := newFakeGuest(t)
	c := g.start(100)
	g.output("one ")
	g.output("two")
	g.exit(3)
	// All that came before the connection ended still counts.
	g.drop("two")
	g.eventually("dropped", func() bool { return g.s.connectedLease() != c.lease })
	if out, code, err := follow(t, c); out != "one two" || code != 3 || err != nil {
		t.Errorf("Follow = %q, %d, %v", out, code, err)
	}
	c.Close()
	g.empty()
	if n := g.kills(); n != 0 {
		t.Errorf("%d kills of an ended command", n)
	}
	if !c.Leased() || !slices.Equal(g.leases, []string{c.lease}) || c.lease == "" {
		t.Errorf("leases = %q, the connection's is %q", g.leases, c.lease)
	}
}

func TestClosingACommandStopsIt(t *testing.T) {
	g := newFakeGuest(t)
	c := g.start(100)
	left := errors.New("left")
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(left)
	if _, err := c.Follow(ctx, nil); err != left {
		t.Errorf("Follow = %v", err)
	}
	c.Close()
	g.empty()
	if n := g.kills(); n != 1 {
		t.Errorf("%d kills", n)
	}
}

func TestACommandThatWritesTooMuchIsStoppedBeforeItsOutputIsRead(t *testing.T) {
	g := newFakeGuest(t)
	c := g.start(1 << 20)
	defer c.Close()
	for range 4 {
		g.output(strings.Repeat("x", 1<<18)) // a frame takes 1 MiB
	}
	g.output("y")
	g.eventually("killed", func() bool { return g.kills() == 1 })
	if out, _, err := follow(t, c); len(out) != 1<<20 || err == nil || err.Error() != "stopped: the command wrote more than 1 MiB" {
		t.Errorf("Follow = %d bytes, %v", len(out), err)
	}
}

// The lease ends the command with its connection, even if the same Guest
// Service answers again.
func TestACommandIsLostWithItsConnection(t *testing.T) {
	for _, service := range []string{"one", "two"} {
		g := newFakeGuest(t)
		c := g.start(100)
		g.drop(service)
		g.eventually("dropped", func() bool { return g.s.connectedLease() != c.lease })
		g.connected()
		g.exit(1) // its lease ended it
		g.eventually("exit heard", func() bool { _, err := g.s.jobs.pid(c.job); return err != nil })
		if _, _, err := follow(t, c); err == nil || err.Error() != "lost the command: the VM or its Guest Service stopped" {
			t.Errorf("Follow = %v", err)
		}
		g.mu.Lock()
		g.gone = true
		g.mu.Unlock()
		c.Close()
		g.empty()
		if n := g.s.jobs.running(); n != 0 {
			t.Errorf("%d jobs left", n)
		}
	}
}

func TestClosingACommandOfAStoppedVMDoesNotWaitForIt(t *testing.T) {
	g := newFakeGuest(t)
	g.s.Stopped()
	c := g.start(100) // its answer crossed the VM's end
	began := time.Now()
	c.Close()
	g.empty()
	if n := g.kills(); n != 0 || time.Since(began) > 5*time.Second {
		t.Errorf("%d kills in %s", n, time.Since(began))
	}
}

func TestACommandThatStartsTooLateIsStopped(t *testing.T) {
	g := newFakeGuest(t)
	g.hold = make(chan struct{})
	g.s.commandWait = 50 * time.Millisecond
	if _, err := g.s.StartCommand(ExecParams{}, g.dir, 100); err == nil || err.Error() != "VM win11 did not start the command within 50ms" {
		t.Fatalf("StartCommand = %v", err)
	}
	close(g.hold)
	g.eventually("killed", func() bool { return g.kills() == 1 })
	g.eventually("file removed", func() bool { left, _ := os.ReadDir(g.dir); return len(left) == 0 })
}

func TestARefusedCommandLeavesNothing(t *testing.T) {
	g := newFakeGuest(t)
	g.refuse = proto.Errorf(proto.CodeNoUser, "no user is signed in")
	_, err := g.s.StartCommand(ExecParams{}, g.dir, 100)
	if pe, ok := errors.AsType[*proto.Error](err); !ok || pe.Code != proto.CodeNoUser {
		t.Errorf("StartCommand = %v", err)
	}
	g.eventually("file removed", func() bool { left, _ := os.ReadDir(g.dir); return len(left) == 0 })
}
