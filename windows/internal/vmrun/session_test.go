package vmrun

import (
	"strings"
	"testing"
	"time"

	"github.com/akunzai/glov/windows/internal/rpc"
)

func TestSessionEnds(t *testing.T) {
	s := NewSession("vm", nil)
	s.end() // a Guest Service that never answered
	for i := range 2 {
		s.begin(&rpc.Client{}, "l")
		s.set("ready", &guestInfo{})
		s.set("unresponsive", nil)
		s.set("ready", nil)
		if n := s.ends(); n != i {
			t.Errorf("%d ended while the connection is up, want %d", n, i)
		}
		s.end()
		s.end()
		if n := s.ends(); n != i+1 {
			t.Errorf("%d ended, want %d", n, i+1)
		}
	}
}

func TestJobsAreLostWithTheirGuestServiceOnly(t *testing.T) {
	j := newJobs()
	s := newSession("vm", j, nil)
	connect := func(service string) {
		s.begin(&rpc.Client{}, "l")
		s.set("ready", &guestInfo{BootID: "b", ServiceID: service})
	}
	connect("one")
	c, err := s.guest()
	if err != nil {
		t.Fatal(err)
	}
	id := j.started(1, c.run, false, nil)
	s.end()
	connect("one")
	if r, _ := j.read(id, 0, 1); r.Lost {
		t.Error("lost by a dropped connection")
	}
	s.end()
	connect("two")
	if r, _ := j.read(id, 0, 1); !r.Lost {
		t.Error("still waited for after the Guest Service restarted")
	}
}

func TestSessionStatus(t *testing.T) {
	s := NewSession("vm", nil)
	if g := s.Status(); g.State != "connecting" || g.OS != nil || g.Problem != nil {
		t.Fatalf("new session = %+v", g)
	}
	user := "root"
	s.set("ready", &guestInfo{Version: "1.2", OS: "linux", User: &user, BootID: "b1"})
	if g := s.Status(); g.State != "ready" || *g.Version != "1.2" || *g.OS != "linux" || *g.User != "root" || *g.BootID != "b1" {
		t.Fatalf("ready = %+v", g)
	}
	if s.ready() {
		t.Fatal("ready before there is a connection to call the guest on")
	}
	s.client = &rpc.Client{}
	if !s.ready() {
		t.Fatal("ready() = false")
	}
	s.set("unresponsive", nil)
	s.silent = s.silent.Add(-7 * time.Second)
	g := s.Status()
	if g.State != "unresponsive" || *g.Version != "1.2" || g.User != nil || g.BootID != nil || g.Problem == nil || !strings.Contains(*g.Problem, "7s") {
		t.Fatalf("unresponsive = %+v (problem %v)", g, g.Problem)
	}
	s.set("connecting", nil)
	if g := s.Status(); g.Version != nil || g.Problem != nil {
		t.Fatalf("reconnecting = %+v", g)
	}
}
