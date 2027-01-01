package viewer

import (
	"image"
	"slices"
	"testing"
	"time"

	"github.com/akunzai/glov/windows/internal/api"
)

func TestTickets(t *testing.T) {
	var s inputState
	if _, ok := s.ticket(); ok {
		t.Error("a ticket before the first frame")
	}
	if !s.frameReceived("1", "a") || s.frameReceived("1", "a") {
		t.Error("only the first frame is a connection's first")
	}
	old, _ := s.ticket()
	if !s.accepts(old) {
		t.Error("input of now is refused")
	}
	for _, c := range []struct{ name, connection, screen string }{{"glovd's connection", "2", "a"}, {"the VM's", "2", "b"}} {
		if !s.frameReceived(c.connection, c.screen) || s.accepts(old) {
			t.Errorf("another of %s: input from before is taken", c.name)
		}
		old, _ = s.ticket()
	}
	s.disconnected()
	if _, ok := s.ticket(); ok || s.accepts(old) {
		t.Error("input is taken while away")
	}
	dimmed, _ := s.ticket()
	if !s.frameReceived("2", "b") || s.accepts(old) || s.accepts(dimmed) {
		t.Error("input from before or during a failure is taken after it, on the same connection")
	}
}

func TestPointer(t *testing.T) {
	now, later, larger := Ticket{generation: 1}, Ticket{generation: 2}, Ticket{generation: 1, size: image.Pt(9, 9)}
	var m Pointer
	click := func(x, y int, button string) Op { return Op{Method: api.MethodClick, X: x, Y: y, Button: button} }
	for _, c := range []struct {
		name     string
		from, to image.Point
		double   bool
		at       Ticket
		want     Op
		ok       bool
	}{
		{"a click", image.Pt(10, 10), image.Pt(12, 11), false, now, click(10, 10, "left"), true},
		{"the second of a double click", image.Pt(12, 9), image.Pt(12, 9), true, now, click(10, 10, "left"), true},
		{"a double click elsewhere", image.Pt(90, 90), image.Pt(90, 90), true, now, click(90, 90, "left"), true},
		{"a drag", image.Pt(10, 10), image.Pt(12, 12), false, now, Op{Method: api.MethodDrag, X: 10, Y: 10, ToX: 12, ToY: 12, Button: "left"}, true},
		{"across a reconnect", image.Pt(10, 10), image.Pt(10, 10), false, later, Op{}, false},
		{"while the screen changes its size", image.Pt(10, 10), image.Pt(15, 15), false, larger, Op{}, false},
	} {
		m.Press("left", c.from, c.double, now)
		m.Press("right", image.Pt(1, 1), false, now) // ignored meanwhile
		if _, ok := m.Release("right", c.to, now); ok || !m.Pressed() {
			t.Errorf("%s: another button ended it", c.name)
		}
		if op, ok := m.Release("left", c.to, c.at); op != c.want || ok != c.ok || m.Pressed() {
			t.Errorf("%s: %+v %v, want %+v %v", c.name, op, ok, c.want, c.ok)
		}
	}
	m.Press("middle", image.Point{}, false, now)
	m.Cancel()
	if _, ok := m.Release("middle", image.Point{}, now); ok {
		t.Error("a cancelled press was sent")
	}
}

func TestWheel(t *testing.T) {
	var m Pointer
	now := Ticket{generation: 1}
	for i, c := range []struct {
		dx, dy int
		t      Ticket
		want   image.Point
	}{
		{0, 120, now, image.Pt(0, 1)}, {0, -240, now, image.Pt(0, -2)}, {120, 0, now, image.Pt(1, 0)},
		{0, 50, now, image.Point{}}, {0, 50, now, image.Point{}}, {0, 50, now, image.Pt(0, 1)}, // 30 left
		{0, -100, now, image.Point{}}, {0, -20, now, image.Pt(0, -1)}, // the other way starts anew
		{0, 119, now, image.Point{}}, {0, 1, Ticket{generation: 2}, image.Point{}}, // so does a new connection
	} {
		op, ok := m.Wheel(image.Pt(3, 4), c.dx, c.dy, c.t)
		if got := image.Pt(op.DX, op.DY); got != c.want || ok != (c.want != image.Point{}) || op.X != 3 || op.Y != 4 {
			t.Errorf("%d: %+v %v, want %v", i, op, ok, c.want)
		}
	}
}

func TestPacing(t *testing.T) {
	for _, c := range []struct {
		failing    bool
		took, want time.Duration
	}{{false, 30 * time.Millisecond, 70 * time.Millisecond}, {false, time.Second, 0}, {true, 200 * time.Millisecond, 800 * time.Millisecond}} {
		if got := rest(c.failing, c.took); got != c.want {
			t.Errorf("rest(%v, %v) = %v, want %v", c.failing, c.took, got, c.want)
		}
	}
}

func TestFitter(t *testing.T) {
	var f fitter
	if _, ok := f.request(image.Pt(319, 900)); ok {
		t.Error("asked for a screen too small")
	}
	if got, ok := f.request(image.Pt(1000, 9000)); !ok || got != image.Pt(1000, 8192) {
		t.Errorf("%v %v", got, ok)
	}
	if _, ok := f.request(image.Pt(1000, 9000)); ok {
		t.Error("asked for the same size twice")
	}
	var waits []time.Duration
	for i := range 6 {
		wait, first := f.failed()
		if first != (i == 0) {
			t.Errorf("failure %d: first %v", i, first)
		}
		waits = append(waits, wait/time.Second)
		if _, ok := f.request(image.Pt(1000, 9000)); !ok {
			t.Error("not asked again after a failure")
		}
	}
	if want := []time.Duration{2, 4, 8, 16, 30, 30}; !slices.Equal(waits, want) {
		t.Errorf("waits %v, want %v", waits, want)
	}
	f.succeeded()
	if _, first := f.failed(); !first {
		t.Error("a failure after a success is not the first")
	}
}

// The hand moved between the two presses, not while the button was down.
func TestADoubleClickNearTheFirstIsNoDrag(t *testing.T) {
	var m Pointer
	m.Press("left", image.Pt(100, 100), false, Ticket{})
	m.Release("left", image.Pt(100, 100), Ticket{})
	m.Press("left", image.Pt(106, 100), true, Ticket{})
	if op, ok := m.Release("left", image.Pt(107, 100), Ticket{}); !ok || op.Method != api.MethodClick || op.X != 100 {
		t.Errorf("second click = %+v, %v", op, ok)
	}
}
