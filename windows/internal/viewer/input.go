package viewer

import (
	"image"
	"time"

	"github.com/akunzai/glov/windows/internal/api"
)

// Ticket names what the user saw when they made an input: which run of
// frames, over which connection, and how large a frame. Input whose ticket is no longer current is
// dropped.
type Ticket struct {
	generation int
	// connection is the Conn's, and screen the one glovd names its own
	// connection to the VM's screen by (api.Screenshot).
	connection, screen string
	size               image.Point
}

// inputState decides which ticket is current. Every failure and every new
// connection begins a new generation.
type inputState struct {
	generation int
	connected  bool
	connection string
	screen     string
}

func (s *inputState) ticket() (Ticket, bool) {
	return Ticket{generation: s.generation, connection: s.connection, screen: s.screen}, s.connected
}

// accepts takes input made on a frame of another size too: it names that.
func (s *inputState) accepts(t Ticket) bool {
	now, ok := s.ticket()
	now.size = t.size
	return ok && now == t
}

// frameReceived reports whether the frame is the first of its connection.
func (s *inputState) frameReceived(connection, screen string) (first bool) {
	first = !s.connected || s.connection != connection || s.screen != screen
	if first { // also after a failure: what was done meanwhile was on an old picture
		s.generation++
	}
	s.connected, s.connection, s.screen = true, connection, screen
	return first
}

func (s *inputState) disconnected() {
	s.connected = false
	s.generation++
}

// Op is one input to forward: a glovd method and what it takes. X and Y are
// pixels of the frame.
type Op struct {
	Method string
	X, Y   int
	// ToX and ToY are where a drag ends, DX and DY a scroll's notches.
	ToX, ToY, DX, DY int
	Button           string
	// Text is what to type, or the key or chord.
	Text string
}

func (o Op) params(vm string, t Ticket) any {
	switch o.Method {
	case api.MethodDrag:
		return api.DragParams{VM: vm, FromX: o.X, FromY: o.Y, ToX: o.ToX, ToY: o.ToY, Button: o.Button, FrameWidth: t.size.X, FrameHeight: t.size.Y, ConnectionID: t.screen}
	case api.MethodScroll:
		return api.ScrollParams{VM: vm, X: o.X, Y: o.Y, DX: o.DX, DY: o.DY, FrameWidth: t.size.X, FrameHeight: t.size.Y, ConnectionID: t.screen}
	case api.MethodType:
		return api.TypeParams{VM: vm, Text: o.Text, ConnectionID: t.screen}
	case api.MethodKey:
		return api.KeyParams{VM: vm, Key: o.Text, ConnectionID: t.screen}
	}
	return api.ClickParams{VM: vm, X: o.X, Y: o.Y, Button: o.Button, FrameWidth: t.size.X, FrameHeight: t.size.Y, ConnectionID: t.screen}
}

// dragDistance is how many of the frame's pixels a press moves before it is
// a drag rather than a click.
const dragDistance = 4

// Pointer turns presses, releases and turns of the wheel into input. The
// zero value has nothing pressed.
type Pointer struct {
	button string // pressed, or empty
	at     image.Point
	from   image.Point // where the button went down, which at need not be
	ticket Ticket
	// clicked is the last click, whose place a double click keeps.
	clicked image.Point

	turned       image.Point // of the wheel, in parts of a notch
	turnedTicket Ticket
}

// Press begins a click or a drag at p. double marks the second press of what
// this PC takes for a double click: it is sent as another click at the very place
// of the first, for the guest to pair.
func (m *Pointer) Press(button string, p image.Point, double bool, t Ticket) {
	if m.button != "" {
		return
	}
	m.from = p
	if by := p.Sub(m.clicked); double && max(by.X, -by.X)+max(by.Y, -by.Y) < 4*dragDistance {
		p = m.clicked
	}
	m.button, m.at, m.ticket = button, p, t
}

// Release ends the click or drag that button began, at p. There is none if the
// connection or the size of the frame changed since.
func (m *Pointer) Release(button string, p image.Point, t Ticket) (op Op, ok bool) {
	if m.button != button {
		return op, false
	}
	m.button = ""
	if m.ticket != t {
		return op, false
	}
	if by := p.Sub(m.from); max(by.X, -by.X)+max(by.Y, -by.Y) >= dragDistance {
		return Op{Method: api.MethodDrag, X: m.at.X, Y: m.at.Y, ToX: p.X, ToY: p.Y, Button: button}, true
	}
	m.clicked = m.at
	return Op{Method: api.MethodClick, X: m.at.X, Y: m.at.Y, Button: button}, true
}

// Pressed reports whether a button is down.
func (m *Pointer) Pressed() bool { return m.button != "" }

// Cancel forgets a press, for a window that lost the pointer.
func (m *Pointer) Cancel() { m.button = "" }

// WheelNotch is how far Windows reports one notch of a wheel; precise wheels
// and touchpads report parts of one.
const WheelNotch = 120

// Wheel adds a turn, down and to the right where positive, and returns the
// scroll at p once whole notches have come together.
func (m *Pointer) Wheel(p image.Point, dx, dy int, t Ticket) (op Op, ok bool) {
	add := func(have, by int) int {
		if have > 0 != (by > 0) { // the other way: at once, not after what was left
			return by
		}
		return have + by
	}
	if t != m.turnedTicket {
		m.turned, m.turnedTicket = image.Point{}, t
	}
	if dx != 0 {
		m.turned.X = add(m.turned.X, dx)
	}
	if dy != 0 {
		m.turned.Y = add(m.turned.Y, dy)
	}
	op = Op{Method: api.MethodScroll, X: p.X, Y: p.Y, DX: m.turned.X / WheelNotch, DY: m.turned.Y / WheelNotch}
	m.turned.X %= WheelNotch
	m.turned.Y %= WheelNotch
	return op, op.DX != 0 || op.DY != 0
}

// How often the screen is asked for.
const (
	frameInterval = 100 * time.Millisecond
	// errorInterval is for a VM or glovd that is away.
	errorInterval = time.Second
)

// rest is how long to wait after a frame that took so long.
func rest(failing bool, took time.Duration) time.Duration {
	every := frameInterval
	if failing {
		every = errorInterval
	}
	return max(0, every-took)
}

// fitter decides which screen size to ask the guest for: one request per
// size of the view, and the same again once one failed (a guest still
// booting, or nobody signed in yet), after a growing wait.
type fitter struct {
	last     image.Point
	failures int
}

// The sides of a screen the Guest Service takes (docs/guest-protocol.md, display.set).
const minSide, maxSide = 320, 8192

func (f *fitter) request(view image.Point) (size image.Point, ok bool) {
	if view.X < minSide || view.Y < minSide {
		return size, false
	}
	size = image.Pt(min(view.X, maxSide), min(view.Y, maxSide))
	if size == f.last {
		return size, false
	}
	f.last = size
	return size, true
}

// failed returns how long to wait before asking again, and whether it is the
// first failure in a row, the one worth reporting.
func (f *fitter) failed() (retry time.Duration, first bool) {
	f.last = image.Point{}
	f.failures++
	return min(30*time.Second, 2*time.Second<<min(f.failures-1, 4)), f.failures == 1
}

func (f *fitter) succeeded() { f.failures = 0 }
