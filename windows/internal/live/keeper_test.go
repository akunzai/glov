package live

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/rpc"
	"github.com/akunzai/glov/windows/internal/share"
)

var sessions = share.Share{Name: "sessions", HostPath: `C:\s`, Mode: share.Live}

// fakeGlovd is glovd with one VM, dev, as internal/daemon answers a live
// share's agent, over the real framing and errors.
type fakeGlovd struct {
	mu      sync.Mutex
	away    bool // refuses connections
	deleted bool
	state   string
	disk    int
	shares  []share.Share
	guest   string // the Guest Service's state
	conn    int    // its connection's number
	conns   []*proto.Conn
	holder  *proto.Conn // of the live share
	next    *proto.Conn // takes it once the holder's connection ends
	release time.Duration
	begins  int // how often the share was asked for
	inStep  int
	watches int
	// on, if set, runs before method is answered; an error is the answer.
	on func(method string) error
}

func newGlovd() *fakeGlovd {
	return &fakeGlovd{state: "running", disk: 3, shares: []share.Share{sessions}, guest: "ready"}
}

// set changes g as glovd's own state changes.
func (g *fakeGlovd) set(f func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f()
}

// restart ends every connection, and refuses new ones while away.
func (g *fakeGlovd) restart(away bool) {
	g.set(func() {
		g.away = away
		for _, c := range g.conns {
			c.Close()
		}
		g.conns = nil
	})
}

// notify sends the agent method for the share.
func (g *fakeGlovd) notify(method string) { g.send(method, api.ShareChanged{}) }

func (g *fakeGlovd) send(method string, p api.ShareChanged) {
	p.VM, p.Name = "dev", "sessions"
	g.mu.Lock()
	conns := g.conns
	g.mu.Unlock()
	for _, c := range conns {
		c.Notify(method, p)
	}
}

// guestService is called with g.mu held.
func (g *fakeGlovd) guestService() *api.GuestService {
	s := &api.GuestService{State: g.guest}
	if g.guest == "ready" {
		s.ConnectionID = new(fmt.Sprint(g.conn))
	}
	return s
}

func (g *fakeGlovd) dial(ctx context.Context, notify rpc.NotifyFunc) (*rpc.Client, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.away {
		return nil, errors.New("glovd is not running")
	}
	near, far := net.Pipe()
	conn := proto.NewConn(far)
	g.conns = append(g.conns, conn)
	go g.serve(conn)
	return rpc.New(near, notify), nil
}

func (g *fakeGlovd) serve(conn *proto.Conn) {
	ctx, cancel := context.WithCancel(context.Background())
	begunDisk := 0
	hook := func(method string) error {
		g.mu.Lock()
		on := g.on
		g.mu.Unlock()
		if on == nil {
			return nil
		}
		return on(method)
	}
	s := proto.NewServer()
	s.Handle(api.MethodVMStatus, func(api.VMParams) (api.VMInfo, error) {
		if err := hook(api.MethodVMStatus); err != nil {
			return api.VMInfo{}, err
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.deleted {
			return api.VMInfo{}, proto.Errorf(proto.CodeNotFound, "no VM named dev")
		}
		return api.VMInfo{Name: "dev", State: g.state, Disk: g.disk, GuestService: g.guestService()}, nil
	})
	s.Handle(api.MethodShareList, func(api.VMParams) ([]api.ShareInfo, error) {
		g.mu.Lock()
		defer g.mu.Unlock()
		list := []api.ShareInfo{}
		for _, s := range g.shares {
			list = append(list, api.NewShareInfo(s))
		}
		return list, nil
	})
	s.Handle(api.MethodShareLiveBegin, func(api.ShareLiveBeginParams) (api.ShareSyncBegun, error) {
		g.set(func() { g.begins++ })
		if err := hook(api.MethodShareLiveBegin); err != nil {
			return api.ShareSyncBegun{}, err
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.deleted {
			return api.ShareSyncBegun{}, proto.Errorf(proto.CodeNotFound, "no VM named dev")
		}
		if len(g.shares) == 0 {
			return api.ShareSyncBegun{}, proto.Errorf(proto.CodeNotFound, "no share named sessions")
		}
		if g.state != "running" {
			return api.ShareSyncBegun{}, errors.New("VM dev is not running: glov vm start dev")
		}
		if g.holder != nil {
			return api.ShareSyncBegun{}, errors.New("share sessions of VM dev is already kept in step by another glov share agent")
		}
		g.holder, begunDisk = conn, g.disk
		return api.ShareSyncBegun{VM: "dev", Share: api.NewShareInfo(sessions), Disk: g.disk}, nil
	})
	s.HandleAsync(api.MethodVMWait, func(api.WaitParams) (api.VMInfo, error) {
		if err := hook(api.MethodVMWait); err != nil {
			return api.VMInfo{}, err
		}
		for {
			g.mu.Lock()
			state, guest := g.state, g.guestService()
			g.mu.Unlock()
			if state != "running" {
				return api.VMInfo{}, errors.New("VM dev is not running: glov vm start dev")
			}
			if guest.State == "ready" {
				return api.VMInfo{Name: "dev", State: state, GuestService: guest}, nil
			}
			select {
			case <-ctx.Done():
				return api.VMInfo{}, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	})
	s.HandleAsync(api.MethodShareSyncCall, func(p api.ShareSyncCallParams) (any, error) {
		if err := hook(p.Method); err != nil {
			return nil, err
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.disk != begunDisk {
			return nil, errors.New("VM dev was reset since its glov share agent took share sessions: the agent takes it again")
		}
		if g.guest != "ready" {
			return nil, errors.New("the Guest Service is not ready yet")
		}
		switch p.Method {
		case "sync.watch":
			g.watches++
		case "sync.manifest":
			return map[string]any{"entries": []any{}, "total": 0}, nil
		}
		return map[string]any{}, nil
	})
	s.Handle(api.MethodShareSyncProgress, func(p api.ShareSyncProgressParams) (struct{}, error) {
		g.set(func() { g.inStep++ })
		return struct{}{}, nil
	})
	s.Serve(ctx, conn)
	conn.Close()
	cancel()
	g.mu.Lock()
	release := g.release
	g.mu.Unlock()
	time.Sleep(release)
	g.set(func() {
		if g.holder == conn {
			g.holder = g.next
		}
	})
}

// logBuffer is a log read while it is written.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) count(s string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.b.String(), s)
}

// running is a Keeper's Run under way.
type running struct {
	t         *testing.T
	g         *fakeGlovd
	log       *logBuffer
	host      *memSide
	stateFile string
	interrupt func()
	ended     chan error

	mu sync.Mutex
	// How often the host folder was opened, closed, watched and unwatched.
	opens, closes, watches, stops int
	changed                       func(paths []string) // of the last watch
}

func (r *running) count(n *int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	*n++
}

// wantFolder checks that the host folder was opened and watched n times, and
// that all but open of them were closed and unwatched.
func (r *running) wantFolder(n, open int) {
	r.t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if got, want := [4]int{r.opens, r.watches, r.closes, r.stops}, [4]int{n, n, n - open, n - open}; got != want {
		r.t.Errorf("folder opened, watched, closed, unwatched %v times, want %v", got, want)
	}
}

// keep runs a Keeper on g, with files on the host.
func keep(t *testing.T, g *fakeGlovd, files ...string) *running {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	r := &running{t: t, g: g, log: &logBuffer{}, host: newSide("host"), stateFile: filepath.Join(t.TempDir(), "sessions.live.json"),
		interrupt: cancel, ended: make(chan error, 1)}
	for _, f := range files {
		r.host.files[f] = f
	}
	k := &Keeper{
		VM: "dev", Share: "sessions", Log: slog.New(slog.NewTextHandler(r.log, nil)), Dial: g.dial,
		StateFile: func(string) (string, error) { return r.stateFile, nil },
		OpenHost: func(sh api.ShareInfo, _ share.Excludes, keys map[string]HostKey) (*HostFolder, error) {
			r.count(&r.opens)
			return &HostFolder{Side: r.host, Keys: keys, Close: func() { r.count(&r.closes) },
				Watch: func(changed func([]string), _ func()) (func(), error) {
					r.count(&r.watches)
					r.mu.Lock()
					defer r.mu.Unlock()
					r.changed = changed
					return func() { r.count(&r.stops) }, nil
				}}, nil
		},
	}
	go func() { r.ended <- k.Run(ctx) }()
	return r
}

// after lets d pass, and everything started by then settle.
func (r *running) after(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// want checks that Run is still under way, with n first full rounds done.
func (r *running) want(inStep int) {
	r.t.Helper()
	select {
	case err := <-r.ended:
		r.t.Fatalf("Run ended: %v", err)
	default:
	}
	r.g.mu.Lock()
	defer r.g.mu.Unlock()
	if r.g.inStep != inStep {
		r.t.Fatalf("in step %d times, want %d", r.g.inStep, inStep)
	}
}

// wantEnd checks that Run has ended with an error that has msg, or with nil
// for "".
func (r *running) wantEnd(msg string) {
	r.t.Helper()
	select {
	case err := <-r.ended:
		if got := fmt.Sprint(err); msg == "" && err != nil || msg != "" && !strings.Contains(got, msg) {
			r.t.Fatalf("Run = %v, want %q", err, msg)
		}
	default:
		r.t.Fatal("Run goes on")
	}
}

func (r *running) stop() {
	r.t.Helper()
	r.interrupt()
	r.after(0)
	r.wantEnd("")
}

func TestKeeperEndsWhenTheVMOrShareIsGone(t *testing.T) {
	moved, other := sessions, sessions
	moved.HostPath = `C:\t`
	other.Name = "other"
	for _, tc := range []struct {
		name   string
		change func(*fakeGlovd)
		want   string
	}{
		{"VM stopped", func(g *fakeGlovd) { g.state = "stopped" }, "VM dev stopped"},
		{"VM's storage unplugged", func(g *fakeGlovd) { g.state = api.StateStorageUnavailable }, "VM dev stopped"},
		// Stopped and deleted between two polls: glovd answers not found,
		// never stopped.
		{"VM deleted", func(g *fakeGlovd) { g.deleted = true }, "VM dev deleted"},
		{"share removed", func(g *fakeGlovd) { g.shares = []share.Share{other} }, "share sessions of VM dev removed"},
		{"share added again with another folder", func(g *fakeGlovd) { g.shares = []share.Share{moved} }, "share sessions of VM dev removed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := keep(t, newGlovd())
				r.after(10 * time.Second)
				r.want(1)
				r.g.set(func() { tc.change(r.g) })
				r.after(VMPoll)
				r.wantEnd(tc.want)
			})
		})
	}
}

func TestKeeperStaysWhenGlovdCannotSayHowTheVMIs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGlovd()
		g.on = func(method string) error {
			if method == api.MethodVMStatus {
				return errors.New("busy")
			}
			return nil
		}
		r := keep(t, g)
		r.after(time.Minute)
		r.want(1)
		r.stop()
	})
}

func TestKeeperTakesTheShareAgainWhenGlovdIsBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := keep(t, newGlovd())
		r.after(10 * time.Second)
		r.g.restart(true)
		r.after(time.Minute)
		r.want(1)
		r.g.set(func() { r.g.away = false })
		r.after(5 * time.Second)
		r.want(2)
		if n := r.log.count("glovd went away"); n != 1 {
			t.Errorf("logged %d times that glovd went away", n)
		}
		// Each absence counts on its own.
		r.g.restart(true)
		r.after(90 * time.Second)
		r.g.set(func() { r.g.away = false })
		r.after(5 * time.Second)
		r.want(3)
		r.stop()
	})
}

func TestKeeperGivesUpOnAGlovdThatStaysAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := keep(t, newGlovd())
		r.after(10 * time.Second)
		r.g.restart(true)
		r.after(reconnect)
		r.want(1)
		r.after(2 * retryAfter)
		r.wantEnd("glovd has been away for 2m0s: glovd is not running")
	})
}

func TestKeeperLeavesAShareAnotherAgentHolds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGlovd()
		g.holder = &proto.Conn{}
		r := keep(t, g)
		r.after(0)
		r.wantEnd("already kept in step by another glov share agent")
	})
}

func TestKeeperStopsWhenInterrupted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := keep(t, newGlovd())
		r.after(10 * time.Second)
		r.want(1)
		r.stop()
	})
}

func TestKeeperTakesAResetVMAgainstAnEmptyBase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := keep(t, newGlovd(), "a")
		r.after(10 * time.Second)
		r.want(1)
		r.g.set(func() { r.g.disk++ })
		r.after(10 * time.Second)
		r.want(2)
		if r.log.count("VM reset: taking the share again") != 1 || r.log.count("glovd went away") != 0 {
			t.Errorf("log %s", r.log.b.String())
		}
		base, _, err := Load(r.stateFile, sessions.HostPath, sessions.GuestPath(), 4)
		if err != nil || len(base) != 1 {
			t.Errorf("base of the new disk = %v, %v", base, err)
		}
		r.stop()
		if _, ok := r.host.files["a"]; !ok {
			t.Error("the host lost what the reset guest does not have")
		}
	})
}

func TestKeeperKeepsARewatchThatArrivesBeforeItIsReady(t *testing.T) {
	for _, at := range []string{api.MethodShareLiveBegin, api.MethodVMWait, "sync.watch"} {
		t.Run(at, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newGlovd()
				var once sync.Once
				g.on = func(method string) error {
					if method == at { // the notification overtakes the answer
						once.Do(func() { g.notify(api.NotifyShareRewatch) })
					}
					return nil
				}
				r := keep(t, g)
				r.after(10 * time.Second)
				r.want(1)
				// The first watch may be the one the Guest Service lost.
				if at == "sync.watch" && g.watches != 2 {
					t.Errorf("watched %d times, want 2", g.watches)
				}
				r.stop()
			})
		})
	}
}

func TestKeeperWatchesAgainWhenTheGuestServiceReconnects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := keep(t, newGlovd())
		r.after(10 * time.Second)
		r.g.notify(api.NotifyShareRewatch)
		r.after(time.Second)
		if n := r.log.count("full=true"); r.g.watches != 2 || n != 2 {
			t.Errorf("%d watches and %d full rounds, want 2 and 2", r.g.watches, n)
		}
		r.stop()
	})
}

// dropGuest loses the Guest Service's connection as glovd does: the calls
// under way fail first, then the state changes, and once the Guest Service
// answers again, it is ready a moment before the agent is told to rewatch.
func (g *fakeGlovd) dropGuest(back time.Duration) {
	time.Sleep(time.Millisecond)
	g.set(func() { g.guest = "connecting" })
	time.Sleep(back)
	g.set(func() { g.guest = "ready"; g.conn++ })
	time.Sleep(time.Millisecond)
	g.notify(api.NotifyShareRewatch)
}

func TestKeeperTriesItsFirstWatchAgainOnANewGuestService(t *testing.T) {
	for _, back := range []time.Duration{
		250 * time.Millisecond,
		watchGrace - 1500*time.Microsecond, // ready within watchGrace, the news after it
		watchGrace,
		20 * time.Second,
	} {
		t.Run(back.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newGlovd()
				var once sync.Once
				g.on = func(method string) (err error) {
					if method == "sync.watch" {
						once.Do(func() {
							go g.dropGuest(back)
							err = errors.New("rpc: connection closed")
						})
					}
					return err
				}
				r := keep(t, g)
				r.after(back + 5*time.Second)
				r.want(1)
				r.stop()
			})
		})
	}
}

func TestKeeperEndsWhenTheGuestCannotWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = "the inotify watch limit (fs.inotify.max_user_watches) is reached"
		g := newGlovd()
		tries := 0
		g.on = func(method string) error {
			if method == "sync.watch" {
				tries++
				return errors.New(limit)
			}
			return nil
		}
		r := keep(t, g)
		r.after(2 * time.Second)
		r.wantEnd(limit)
		if tries != 1 {
			t.Errorf("tried %d times", tries)
		}
	})
}

func TestKeeperEndsWhenTheGuestServiceNeverAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const late = "the Guest Service of VM dev did not answer within 15m0s"
		g := newGlovd()
		g.guest = "connecting"
		g.on = func(method string) error {
			if method == api.MethodVMWait {
				time.Sleep(guestReadyTimeout * time.Second)
				return errors.New(late)
			}
			return nil
		}
		r := keep(t, g)
		r.after(guestReadyTimeout*time.Second + 2*time.Second)
		r.wantEnd(late)
	})
}

// TestKeeperEndsForTheRightReasonAtEveryStep changes glovd and its VM while
// each of the agent's calls is under way.
func TestKeeperEndsForTheRightReasonAtEveryStep(t *testing.T) {
	steps := []struct {
		name, method string
		recovering   bool // the call after a failed round, not the first
	}{
		{"begin", api.MethodShareLiveBegin, false},
		{"wait for the first watch", api.MethodVMWait, false},
		{"first watch", "sync.watch", false},
		{"first round", "sync.manifest", false},
		{"recovering", api.MethodVMWait, true},
		{"watch while recovering", "sync.watch", true},
	}
	changes := []struct {
		name   string
		change func(r *running)
		again  bool   // the share is taken again
		end    string // else what Run ends with
	}{
		{"reset", func(r *running) { r.g.set(func() { r.g.disk++ }) }, true, ""},
		{"stopped", func(r *running) { r.g.set(func() { r.g.state = "stopped" }) }, false, "VM dev stopped"},
		{"deleted", func(r *running) { r.g.set(func() { r.g.deleted = true }) }, false, "VM dev deleted"},
		{"share removed", func(r *running) { r.g.set(func() { r.g.shares = nil }) }, false, "share sessions of VM dev removed"},
		{"glovd restarted", func(r *running) { r.g.restart(false) }, true, ""},
		{"interrupted", func(r *running) { r.interrupt() }, false, ""},
	}
	for _, step := range steps {
		for _, c := range changes {
			if step.name == "begin" && !c.again && c.name != "interrupted" {
				continue // glovd refuses the share itself
			}
			t.Run(step.name+"/"+c.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					g := newGlovd()
					armed := !step.recovering
					entered, answer := make(chan struct{}), make(chan struct{})
					hook := func(method string) error {
						g.mu.Lock()
						hit := armed && method == step.method
						armed = armed && !hit
						g.mu.Unlock()
						if hit {
							close(entered)
							<-answer
							return errors.New("the guest did not answer")
						}
						return nil
					}
					if step.name == "begin" {
						// glovd takes it, whatever happens meanwhile.
						inner := hook
						hook = func(method string) error { inner(method); return nil }
					}
					g.on = hook
					r := keep(t, g)
					if step.recovering {
						r.after(10 * time.Second)
						g.set(func() { g.guest, armed = "connecting", true })
						g.notify(api.NotifyShareReconcile)
						if step.method == "sync.watch" {
							r.after(time.Second)
							g.set(func() { g.guest = "ready" })
						}
					}
					<-entered
					var before int
					g.set(func() { before = g.inStep })
					c.change(r)
					g.set(func() { g.guest = "ready" })
					close(answer)
					r.after(20 * time.Second)
					if c.again {
						r.want(before + 1)
						r.stop()
						return
					}
					r.wantEnd(c.end)
				})
			})
		}
	}
}

func TestKeeperWaitsForGlovdToLetGoOfItsLastHold(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*fakeGlovd)
	}{
		{"after a reset", func(g *fakeGlovd) { g.set(func() { g.disk++ }) }},
		{"after a lost connection", func(g *fakeGlovd) { g.restart(false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newGlovd()
				g.release = 10 * time.Second // sync.unwatch and sync.cancel, 5 s each
				r := keep(t, g)
				r.after(10 * time.Second)
				tc.change(g)
				r.after(20 * time.Second)
				r.want(2)
				r.stop()
				time.Sleep(g.release)
			})
		})
	}
}

func TestKeeperEndsWhileItsLastHoldIsNotReleased(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*fakeGlovd)
		within time.Duration
		want   string
	}{
		{"another agent took the share", func(*fakeGlovd) {}, releaseTimeout + 2*retryAfter, "already kept in step by another glov share agent"},
		{"VM stopped", func(g *fakeGlovd) { g.state = "stopped" }, retryAfter, "VM dev is not running"},
		{"VM deleted", func(g *fakeGlovd) { g.deleted = true }, retryAfter, "no VM named dev"},
		{"share removed", func(g *fakeGlovd) { g.shares = nil }, retryAfter, "no share named sessions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := keep(t, newGlovd())
				r.after(10 * time.Second)
				r.g.set(func() { r.g.disk++; r.g.next = &proto.Conn{} })
				r.after(2*retryAfter + time.Second)
				r.want(1)
				if r.g.begins < 2 {
					t.Fatalf("asked for the share %d times", r.g.begins)
				}
				r.g.set(func() { tc.change(r.g) })
				r.after(tc.within)
				r.wantEnd(tc.want)
			})
		})
	}
}

func TestKeeperEndsWhenGlovdIsAwayAndRefusesByTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := keep(t, newGlovd())
		r.after(10 * time.Second)
		r.g.set(func() { r.g.next = &proto.Conn{} })
		r.g.restart(false)
		for range 60 {
			r.after(retryAfter)
			r.g.set(func() { r.g.away = !r.g.away })
		}
		r.wantEnd("already kept in step by another glov share agent")
	})
}

func TestKeeperClosesTheHostFolderBetweenSessions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*fakeGlovd)
	}{
		{"reset", func(g *fakeGlovd) { g.set(func() { g.disk++ }) }},
		{"lost connection", func(g *fakeGlovd) { g.restart(false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := keep(t, newGlovd())
				r.after(10 * time.Second)
				r.wantFolder(1, 1)
				tc.change(r.g)
				r.after(10 * time.Second)
				r.want(2)
				r.wantFolder(2, 1)
				r.stop()
				r.wantFolder(2, 0)
			})
		})
	}
}

func TestKeeperSyncsWhatTheHostWatcherReports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := keep(t, newGlovd())
		r.after(10 * time.Second)
		r.host.files["new"] = "1"
		r.changed([]string{"new"})
		r.after(time.Second)
		if r.log.count("full=false toGuest=1") != 1 {
			t.Errorf("log %s", r.log.b.String())
		}
		r.stop()
	})
}

func TestAGuestWatchThatEndedIsStartedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGlovd()
		r := keep(t, g)
		r.after(10 * time.Second)
		for i, p := range []api.ShareChanged{{Overflow: true, Error: "the watch limit is reached"}, {Overflow: true, Ended: true, Error: "the folder was moved"}} {
			g.send(api.NotifyShareChanged, p)
			r.after(10 * time.Second)
			g.set(func() {
				if g.watches != 1+i {
					t.Errorf("after %+v: watched %d times, want %d", p, g.watches, 1+i)
				}
			})
		}
		r.stop()
	})
}
