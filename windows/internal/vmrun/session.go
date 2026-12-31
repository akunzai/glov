package vmrun

import (
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/rpc"
)

// Timings from docs/guest-protocol.md (Heartbeat): guest.info every 5 s,
// 3 s for each answer, two misses in a row make the session unresponsive.
const (
	heartbeatEvery   = 5 * time.Second
	heartbeatTimeout = 3 * time.Second
	heartbeatMisses  = 2
	// dialTimeout is short: a connect sent before the guest listens hangs
	// for 30 s (see guest.Dial), and the guest listens about 2 s after boot.
	dialTimeout = time.Second
	redialWait  = 250 * time.Millisecond
)

// guestInfo is guest.info's result and guest.ready's params.
type guestInfo struct {
	Version string  `json:"version"`
	OS      string  `json:"os"`
	User    *string `json:"user"`
	BootID  string  `json:"bootId"`
	// ServiceID is new whenever the Guest Service starts; empty from one that
	// is too old to say.
	ServiceID string `json:"serviceId"`
}

// run names the Guest Service process that answered: jobs end with it, as far
// as the host can tell. A connection that dropped changes nothing, since the
// service keeps output and exits for the next one.
func (i *guestInfo) run() string { return i.BootID + "/" + i.ServiceID }

// Dialer connects to a Guest Service, or gives up when ctx ends; notify takes
// that service's notifications.
type Dialer func(ctx context.Context, notify rpc.NotifyFunc) (*rpc.Client, error)

// Session is the host's connection to one VM's Guest Service. It redials for
// as long as Run runs.
type Session struct {
	name string // the VM's
	dial Dialer
	jobs *jobs // the VM's, kept across boots
	// commandWait bounds a Command's start, and its end while the Guest Service
	// does not answer.
	commandWait time.Duration

	mu     sync.Mutex
	state  string // "connecting", "ready" or "unresponsive"
	info   *guestInfo
	silent time.Time   // when the last answer came, while unresponsive
	client *rpc.Client // while connected
	lease  string      // the connection's, sent with each heartbeat
	conns  int         // connections established, for ConnectionID
	ended  int         // those of them that ended
	off    bool        // the VM stopped
	// onReady runs once each connection is ready.
	onReady func()
	// onNotify receives the notifications notify does not handle.
	onNotify func(method string, params jsontext.Value)
}

// NewSession is for the VM called name, without jobs of an earlier one.
func NewSession(name string, dial Dialer) *Session { return newSession(name, newJobs(), dial) }

func newSession(name string, j *jobs, dial Dialer) *Session {
	return &Session{name: name, dial: dial, state: "connecting", jobs: j, commandWait: 30 * time.Second}
}

// connection is one to a Guest Service that answers.
type connection struct {
	*rpc.Client
	run   string // guestInfo.run
	lease string
}

func (s *Session) guest() (connection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.state == "unresponsive":
		return connection{}, errors.New("the Guest Service is not responding")
	case s.state != "ready" || s.client == nil:
		return connection{}, errors.New("the Guest Service is not ready yet: glov vm wait <vm> guest-ready")
	}
	return connection{s.client, s.info.run(), s.lease}, nil
}

func (s *Session) ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state == "ready" && s.client != nil // guest() needs both
}

func (s *Session) set(state string, info *guestInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state == "unresponsive" && s.state != "unresponsive" {
		s.silent = time.Now()
	}
	s.state = state
	if info != nil {
		if s.info == nil || s.info.run() != info.run() {
			s.jobs.keepOnly(info.run())
		}
		s.info = info
	}
}

// Status is the Guest Service part of vm.status.
func (s *Session) Status() *api.GuestService {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := &api.GuestService{State: s.state}
	if s.info != nil && s.state != "connecting" {
		g.OS, g.Version = &s.info.OS, &s.info.Version
		if s.state == "ready" {
			g.User, g.BootID = s.info.User, &s.info.BootID
			if s.client != nil {
				id := strconv.Itoa(s.conns)
				g.ConnectionID = &id
			}
		}
	}
	if s.state == "unresponsive" {
		p := fmt.Sprintf("no answer for %s", time.Since(s.silent).Round(time.Second))
		g.Problem = &p
	}
	return g
}

// Run keeps a connection to the Guest Service until ctx ends.
func (s *Session) Run(ctx context.Context) {
	for ctx.Err() == nil {
		s.connect(ctx)
		if ctx.Err() == nil {
			s.set("connecting", nil)
			select {
			case <-ctx.Done():
			case <-time.After(redialWait):
			}
		}
	}
}

// connect dials once and, if the Guest Service answers, heartbeats until
// the connection ends.
func (s *Session) connect(ctx context.Context) {
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	c, err := s.dial(dctx, s.notify)
	cancel()
	if err != nil {
		return
	}
	defer c.Close()
	defer s.end()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	lease := rand.Text()
	if !s.heartbeat(ctx, c, lease) {
		return
	}
	s.begin(c, lease)
	if s.onReady != nil {
		go s.onReady()
	}
	misses := 0
	t := time.NewTicker(heartbeatEvery)
	defer t.Stop()
	for {
		select {
		case <-c.Done():
			return
		case <-t.C:
		}
		if s.heartbeat(ctx, c, lease) {
			misses = 0
		} else if misses++; misses >= heartbeatMisses {
			s.set("unresponsive", nil)
		}
	}
}

func (s *Session) begin(c *rpc.Client, lease string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.client, s.lease = c, lease
	s.conns++
}

func (s *Session) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		s.client = nil
		s.ended++
	}
}

func (s *Session) ends() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ended
}

// notify handles the Guest Service's notifications.
func (s *Session) notify(method string, params jsontext.Value) {
	switch method {
	case "guest.ready":
		var info guestInfo
		if json.Unmarshal(params, &info) == nil {
			s.set("ready", &info)
		}
	case "exec.output":
		var p struct {
			PID  int    `json:"pid"`
			Data []byte `json:"data"`
		}
		if json.Unmarshal(params, &p) == nil {
			s.jobs.output(p.PID, p.Data)
		}
	case "exec.exit":
		var p struct {
			PID  int `json:"pid"`
			Code int `json:"code"`
		}
		if json.Unmarshal(params, &p) == nil {
			s.jobs.exit(p.PID, p.Code, s.connectedLease())
		}
	default:
		if s.onNotify != nil {
			s.onNotify(method, params)
		}
	}
}

// Stopped says that the VM is off: the jobs that still ran are lost.
func (s *Session) Stopped() {
	s.mu.Lock()
	s.off = true
	s.mu.Unlock()
	s.jobs.stopped()
}

func (s *Session) isOff() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.off
}

// connectedLease is the lease of the connection that is up, or empty.
func (s *Session) connectedLease() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client == nil {
		return ""
	}
	return s.lease
}

// heartbeat calls guest.info and records the answer.
func (s *Session) heartbeat(ctx context.Context, c *rpc.Client, lease string) bool {
	cctx, cancel := context.WithTimeout(ctx, heartbeatTimeout)
	defer cancel()
	var info guestInfo
	if err := c.Call(cctx, "guest.info", map[string]string{"lease": lease}, &info); err != nil {
		return false
	}
	s.set("ready", &info)
	return true
}
