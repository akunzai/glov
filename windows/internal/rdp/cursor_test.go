package rdp_test

import (
	"bytes"
	"image"
	"image/color"
	"slices"
	"testing"
	"time"

	"github.com/akunzai/glov/windows/internal/rdp"
	"github.com/akunzai/glov/windows/internal/rdp/rdptest"
)

var white = color.RGBA{0xff, 0xff, 0xff, 0xff}

// Kinds of pointer updates.
const (
	hidden  = 5
	normal  = 6
	colour  = 9
	cached  = 10
	pointer = 11
)

// onGreen is a client whose 64x48 screen is all green, with the pointer at 20, 10.
func onGreen(t *testing.T) (*rdp.Client, *rdptest.Server) {
	t.Helper()
	c, s := connect(t, 64, 48)
	must(t, s.Paint(image.Rect(0, 0, 64, 48), green))
	until(t, c, 63, 47, green)
	must(t, c.Move(t.Context(), image.Pt(20, 10)))
	return c, s
}

// shows waits for the pointer to make these pixels of a picture.
func shows(t *testing.T, c *rdp.Client, want map[image.Point]color.RGBA) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		f := frame(t, c)
		c.DrawPointer(f)
		wrong := false
		for p, v := range want {
			wrong = wrong || f.RGBAAt(p.X, p.Y) != v
		}
		if !wrong {
			return
		}
		if time.Now().After(deadline) {
			for p, v := range want {
				t.Errorf("%v is %v, want %v", p, f.RGBAAt(p.X, p.Y), v)
			}
			t.FailNow()
		}
	}
}

func TestThePointerIsAnArrowAtFirst(t *testing.T) {
	c, s := onGreen(t)
	arrow := map[image.Point]color.RGBA{{X: 20, Y: 10}: black, {X: 21, Y: 13}: white, {X: 19, Y: 10}: green, {X: 24, Y: 10}: green}
	shows(t, c, arrow)
	if got := frame(t, c).RGBAAt(20, 10); got != green {
		t.Errorf("the frame itself has %v", got)
	}
	must(t, s.Pointer(hidden, nil))
	shows(t, c, map[image.Point]color.RGBA{{X: 20, Y: 10}: green, {X: 21, Y: 13}: green})
	must(t, s.Pointer(normal, nil))
	shows(t, c, arrow)
}

func TestPointerShapes(t *testing.T) {
	hot := image.Pt(1, 0)
	left, right, below := image.Pt(19, 10), image.Pt(20, 10), image.Pt(19, 11)
	for name, u := range map[string]struct {
		kind  byte
		shape []byte
		want  map[image.Point]color.RGBA
	}{
		// Bottom row first; half of a blue over green, then opaque red.
		"32 bits": {pointer, rdptest.Shape(32, 0, hot, 2, 2, []byte{0, 0, 0, 0, 0, 0, 0, 0, 0x80, 0, 0, 0x80, 0, 0, 0xff, 0xff}, []byte{0xc0, 0, 0, 0}),
			map[image.Point]color.RGBA{left: {0, 0x3f, 0x80, 0xff}, right: red, below: green}},
		// The AND mask makes the right pixel transparent.
		"32 bits without alpha": {pointer, rdptest.Shape(32, 0, hot, 2, 1, []byte{0, 0, 0xff, 0, 0, 0, 0, 0}, []byte{0x40, 0}),
			map[image.Point]color.RGBA{left: red, right: green}},
		"24 bits, unpadded and masked at the end": {colour, rdptest.Shape(24, 0, hot, 2, 1, []byte{0, 0, 0xff, 0, 0, 0}, []byte{0x40, 0})[2:],
			map[image.Point]color.RGBA{left: red, right: green}},
		"24 bits, padded": {colour, rdptest.Shape(24, 0, hot, 3, 1, []byte{0, 0, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0}, []byte{0x60, 0})[2:],
			map[image.Point]color.RGBA{left: red, right: white, {X: 21, Y: 10}: green}},
		// Top row first: white and black, then one that inverts and a transparent one.
		"1 bit": {pointer, rdptest.Shape(1, 0, hot, 2, 2, []byte{0x80, 0, 0x80, 0}, []byte{0, 0, 0xc0, 0}),
			map[image.Point]color.RGBA{left: white, right: black, below: white, {X: 20, Y: 11}: green}},
		"32 bits with alpha and a mask": {pointer, rdptest.Shape(32, 0, hot, 3, 1, []byte{0, 0, 0, 0xff, 0xff, 0xff, 0xff, 0xff, 0, 0, 0xff, 0xff}, []byte{0xe0, 0}),
			map[image.Point]color.RGBA{left: green, right: white, {X: 21, Y: 10}: red}},
		"a hot spot outside": {pointer, rdptest.Shape(32, 0, image.Pt(1, 9), 2, 1, []byte{0, 0, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, []byte{0, 0}),
			map[image.Point]color.RGBA{left: red, right: white}},
		"a palette's, unknown": {pointer, rdptest.Shape(8, 0, hot, 2, 2, make([]byte, 4), make([]byte, 4)),
			map[image.Point]color.RGBA{right: black, {X: 21, Y: 13}: white}},
	} {
		t.Run(name, func(t *testing.T) {
			c, s := onGreen(t)
			must(t, s.Pointer(hidden, nil))
			shows(t, c, map[image.Point]color.RGBA{right: green})
			must(t, s.Pointer(u.kind, u.shape))
			shows(t, c, u.want)
		})
	}
}

func TestACachedPointerIsShownAgain(t *testing.T) {
	c, s := onGreen(t)
	dot := func(cache int, bgr ...byte) []byte {
		return rdptest.Shape(32, cache, image.Point{}, 1, 1, append(bgr, 0xff), []byte{0, 0})
	}
	at := image.Pt(20, 10)
	must(t, s.Pointer(pointer, dot(0, 0, 0, 0xff)))
	must(t, s.Pointer(pointer, dot(19, 0xff, 0xff, 0xff)))
	shows(t, c, map[image.Point]color.RGBA{at: white})
	must(t, s.Pointer(cached, []byte{0, 0}))
	shows(t, c, map[image.Point]color.RGBA{at: red})
	must(t, s.Pointer(cached, []byte{7, 0})) // never sent
	shows(t, c, map[image.Point]color.RGBA{at: black})
}

func TestAPointerAtTheEdgeIsClipped(t *testing.T) {
	c, s := onGreen(t)
	must(t, s.Pointer(pointer, rdptest.Shape(32, 0, image.Pt(16, 16), 32, 32, bytes.Repeat([]byte{0, 0, 0xff, 0xff}, 32*32), make([]byte, 32*4))))
	for _, p := range []image.Point{{X: 1, Y: 1}, {X: 63, Y: 47}} {
		must(t, c.Move(t.Context(), p))
		shows(t, c, map[image.Point]color.RGBA{p: red})
	}
}

func TestMalformedPointersEndTheConnection(t *testing.T) {
	good := rdptest.Shape(32, 0, image.Point{}, 2, 2, make([]byte, 16), make([]byte, 4))
	with := func(at int, v byte) []byte {
		p := slices.Clone(good)
		p[at] = v
		return p
	}
	for name, u := range map[string]struct {
		kind byte
		p    []byte
	}{
		"outside the cache":    {cached, []byte{20, 0}},
		"no cache place":       {cached, nil},
		"stored outside":       {pointer, with(2, 20)},
		"no width":             {pointer, with(8, 0)},
		"too wide":             {pointer, with(8, 97)},
		"larger than its data": {pointer, with(10, 3)},
		"cut off":              {pointer, good[:len(good)-1]},
	} {
		t.Run(name, func(t *testing.T) {
			c, s := onGreen(t)
			must(t, s.Pointer(u.kind, u.p))
			select {
			case <-c.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("the connection goes on")
			}
		})
	}
}

func TestTheTextPointerIsSeenOnAnyBackground(t *testing.T) {
	c, s := connect(t, 64, 48)
	gray := color.RGBA{0x80, 0x80, 0x80, 0xff}
	must(t, s.Paint(image.Rect(0, 0, 32, 48), gray))
	must(t, s.Paint(image.Rect(32, 0, 64, 48), color.RGBA{0x10, 0x10, 0x10, 0xff}))
	must(t, s.Pointer(pointer, rdptest.Shape(1, 0, image.Point{}, 1, 1, []byte{0x80, 0}, []byte{0x80, 0})))
	// White here only once the shape has arrived: the arrow's tip is black.
	must(t, c.Move(t.Context(), image.Pt(40, 10)))
	shows(t, c, map[image.Point]color.RGBA{{X: 40, Y: 10}: white})
	for x, want := range map[int]color.RGBA{10: black, 40: white} {
		must(t, c.Move(t.Context(), image.Pt(x, 10)))
		shows(t, c, map[image.Point]color.RGBA{{X: x, Y: 10}: want})
	}
}
