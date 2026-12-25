package rdp_test

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/akunzai/glov/windows/internal/rdp"
	"github.com/akunzai/glov/windows/internal/rdp/rdptest"
)

var (
	red   = color.RGBA{0xff, 0, 0, 0xff}
	green = color.RGBA{0, 0x80, 0, 0xff}
	black = color.RGBA{0, 0, 0, 0xff}
)

func connect(t *testing.T, w, h int) (*rdp.Client, *rdptest.Server) {
	t.Helper()
	return connectTo(t, nil, w, h)
}

func connectTo(t *testing.T, guest *rdptest.Guest, w, h int, keys ...rdp.Key) (*rdp.Client, *rdptest.Server) {
	t.Helper()
	near, far := net.Pipe()
	type accepted struct {
		s   *rdptest.Server
		err error
	}
	ch := make(chan accepted, 1)
	go func() {
		s, err := rdptest.Accept(far, guest, w, h)
		ch <- accepted{s, err}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c, err := rdp.Dial(ctx, near, keys...)
	a := <-ch
	if err = errors.Join(a.err, err); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(); a.s.Close() })
	return c, a.s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func frame(t *testing.T, c *rdp.Client) *image.RGBA {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f, err := c.Frame(ctx)
	must(t, err)
	return f
}

// until waits for the screen to show want at x, y.
func until(t *testing.T, c *rdp.Client, x, y int, want color.RGBA) *image.RGBA {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		f := frame(t, c)
		if f.RGBAAt(x, y) == want {
			return f
		}
		if time.Now().After(deadline) {
			t.Fatalf("(%d,%d) is %v, want %v", x, y, f.RGBAAt(x, y), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestFrameWaitsForTheWholeScreen(t *testing.T) {
	c, s := connect(t, 200, 100)
	must(t, s.Paint(image.Rect(0, 0, 200, 50), red))
	short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.Frame(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("half a screen was returned: %v", err)
	}
	must(t, s.Paint(image.Rect(0, 50, 200, 100), green))
	f := frame(t, c)
	if f.Rect != image.Rect(0, 0, 200, 100) || f.RGBAAt(199, 49) != red || f.RGBAAt(0, 50) != green {
		t.Errorf("%v: %v above %v", f.Rect, f.RGBAAt(199, 49), f.RGBAAt(0, 50))
	}
}

// What a VM's display does on every new connection.
func TestFrameWaitsForTheContentAfterTheBlackScreen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, s := connect(t, 128, 128)
		go func() {
			whole := image.Rect(0, 0, 128, 128)
			s.Paint(whole, black)
			time.Sleep(200 * time.Millisecond)
			s.Paint(whole, black)
			s.Paint(image.Rect(0, 0, 128, 64), red)
			time.Sleep(100 * time.Millisecond)
			s.Paint(image.Rect(0, 64, 128, 128), green)
		}()
		if f := frame(t, c); f.RGBAAt(0, 0) != red || f.RGBAAt(0, 127) != green {
			t.Errorf("%v above %v", f.RGBAAt(0, 0), f.RGBAAt(0, 127))
		}
		start := time.Now()
		must(t, s.Paint(image.Rect(0, 0, 1, 1), green))
		if frame(t, c); time.Since(start) != 0 {
			t.Error("a later frame waited")
		}
	})
}

func TestABlackOrMovingScreenIsShownAfterAWhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, s := connect(t, 64, 64)
		must(t, s.Paint(image.Rect(0, 0, 64, 64), black))
		frame(t, c)
		c, s = connect(t, 64, 64)
		var wg sync.WaitGroup
		defer wg.Wait()
		wg.Go(func() {
			for s.Paint(image.Rect(0, 0, 64, 64), red) == nil {
				time.Sleep(10 * time.Millisecond)
			}
		})
		if f := frame(t, c); f.RGBAAt(0, 0) != red {
			t.Error(f.RGBAAt(0, 0))
		}
		s.Close()
	})
}

func TestAScreenNeverPaintedInFullIsShownOnceItSettles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, s := connect(t, 128, 64)
		must(t, s.Paint(image.Rect(0, 0, 64, 64), red))
		f := frame(t, c)
		if f.RGBAAt(0, 0) != red || f.RGBAAt(100, 0) != black {
			t.Errorf("%v beside %v", f.RGBAAt(0, 0), f.RGBAAt(100, 0))
		}
	})
}

// The example of MS-RDPEGDI's run-length encoding, as each colour plane of a
// 6x3 bitmap, whose rows come bottom first.
func TestCompressedBitmap(t *testing.T) {
	plane := []byte{
		0x13, 0xff, 0x20, 0xfe, 0xfd,
		0x60, 0x01, 0x7d, 0xf5, 0xc2, 0x9a, 0x38,
		0x60, 0x01, 0x67, 0x8b, 0xa3, 0x78, 0xaf,
	}
	want := [3][6]byte{
		{253, 140, 62, 14, 135, 193},
		{254, 192, 132, 96, 75, 25},
		{255, 255, 255, 255, 254, 253},
	}
	data := append([]byte{0x30}, bytes.Repeat(plane, 3)...)
	c, s := connect(t, 6, 3)
	must(t, s.Update(rdptest.Bitmap(image.Rect(0, 0, 6, 3), 6, 3, 32, 0x401, data)))
	f := frame(t, c)
	for y, row := range want {
		for x, v := range row {
			if got := f.RGBAAt(x, y); got != (color.RGBA{v, v, v, 0xff}) {
				t.Errorf("(%d,%d) = %v, want %d", x, y, got, v)
			}
		}
	}
}

// Planes come alpha, red, green, blue; 0x20 leaves out alpha and 0x10 marks
// run-length encoding.
func TestBitmapPlanesAndPadding(t *testing.T) {
	for name, data := range map[string][]byte{
		"raw":           {0x20, 10, 11, 20, 21, 30, 31, 0},
		"raw, alpha":    {0x00, 1, 2, 10, 11, 20, 21, 30, 31, 0},
		"encoded":       {0x30, 0x20, 10, 11, 0x20, 20, 21, 0x20, 30, 31},
		"with a header": {0, 0, 0, 0, 0, 0, 0, 0, 0x20, 10, 11, 20, 21, 30, 31, 0},
	} {
		t.Run(name, func(t *testing.T) {
			flags := 0x401
			if name == "with a header" {
				flags = 1
			}
			c, s := connect(t, 2, 1)
			must(t, s.Update(rdptest.Bitmap(image.Rect(0, 0, 2, 1), 2, 1, 32, flags, data)))
			f := frame(t, c)
			if a, b := f.RGBAAt(0, 0), f.RGBAAt(1, 0); a != (color.RGBA{10, 20, 30, 0xff}) || b != (color.RGBA{11, 21, 31, 0xff}) {
				t.Errorf("%v %v", a, b)
			}
		})
	}
	t.Run("long runs", func(t *testing.T) {
		// 0x31 is a run of 16+3, 0x12 one of 32+1.
		line := []byte{0x10, 7, 0x31, 0x12, 0x03}
		c, s := connect(t, 56, 1)
		must(t, s.Update(rdptest.Bitmap(image.Rect(0, 0, 56, 1), 56, 1, 32, 0x401, append([]byte{0x30}, bytes.Repeat(line, 3)...))))
		if got := frame(t, c).RGBAAt(55, 0); got != (color.RGBA{7, 7, 7, 0xff}) {
			t.Errorf("the run ends in %v", got)
		}
	})
	t.Run("wider than its place", func(t *testing.T) {
		px := []byte{1, 1, 1, 0, 2, 2, 2, 0, 9, 9, 9, 0, 9, 9, 9, 0}
		c, s := connect(t, 2, 1)
		must(t, s.Update(rdptest.Bitmap(image.Rect(0, 0, 2, 1), 4, 1, 32, 0, px)))
		if got := frame(t, c).RGBAAt(1, 0); got != (color.RGBA{2, 2, 2, 0xff}) {
			t.Error(got)
		}
	})
}

func TestUpdateInFragments(t *testing.T) {
	c, s := connect(t, 64, 64)
	must(t, s.UpdateInParts(rdptest.Bitmap(image.Rect(0, 0, 64, 64), 64, 64, 32, 0, bytes.Repeat([]byte{0, 0, 0xff, 0}, 64*64)), 5000))
	if got := frame(t, c).RGBAAt(63, 63); got != red {
		t.Error(got)
	}
}

func TestScreenChangesItsSize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, s := connect(t, 64, 64)
		must(t, s.Paint(image.Rect(0, 0, 64, 64), red))
		until(t, c, 0, 0, red)
		time.Sleep(2 * time.Second) // no button is in doubt
		must(t, s.Deactivate())
		must(t, s.DemandActive(128, 96))
		must(t, s.Paint(image.Rect(0, 0, 128, 96), green))
		if f := until(t, c, 0, 0, green); f.Rect.Max != image.Pt(128, 96) || c.Size() != f.Rect.Max {
			t.Errorf("%v, Size %v", f.Rect, c.Size())
		}
		must(t, c.Move(t.Context(), image.Pt(100, 90)))
		if e := <-s.Events(); e != (rdptest.Event{Kind: 0x8001, Flags: 0x0800, X: 100, Y: 90}) {
			t.Errorf("%+v", e)
		}
		for _, b := range []rdp.Button{rdp.Left, rdp.Right, rdp.Middle} {
			for _, down := range []bool{true, false} {
				must(t, c.Press(t.Context(), b, down))
				if e := <-s.Events(); e.Flags&int(b) == 0 || e.Flags&0x8000 != 0 != down {
					t.Errorf("%+v, want button %x, down %v", e, int(b), down)
				}
			}
		}
	})
}

// The client learns of a session's end after it released a button: the server
// has it as released then, the guest as pressed.
func TestAClickLostToAResizeIsMadeUpFor(t *testing.T) {
	for name, down := range map[string]bool{"press": true, "release": false} {
		t.Run(name, func(t *testing.T) {
			var g rdptest.Guest
			c, s := connectTo(t, &g, 64, 64)
			if !down {
				must(t, c.Press(t.Context(), rdp.Left, true))
				<-s.Events()
			}
			s.Stop()
			must(t, c.Press(t.Context(), rdp.Left, down))
			must(t, s.Deactivate())
			s.DemandActive(32, 32) // fails, if the client was quick
			select {
			case <-c.Done():
			case <-time.After(5 * time.Second):
				t.Fatalf("the connection goes on; pressed: %v", g.Pressed())
			}
			c, s = connectTo(t, &g, 32, 32)
			if g.Pressed() {
				t.Error("still pressed")
			}
			for len(s.Events()) > 0 {
				<-s.Events()
			}
			must(t, c.Press(t.Context(), rdp.Left, true))
			if e := <-s.Events(); e.Flags != int(rdp.Left)|0x8000 {
				t.Errorf("%+v", e)
			}
		})
	}
}

// A drag goes on for longer than the client doubts its events.
func TestAButtonHeldDuringAResizeIsReleased(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g rdptest.Guest
		c, s := connectTo(t, &g, 64, 64)
		must(t, c.Press(t.Context(), rdp.Left, true))
		<-s.Events()
		time.Sleep(2 * time.Second)
		must(t, s.Deactivate())
		must(t, s.DemandActive(32, 32))
		if e := <-s.Events(); e.Flags != int(rdp.Left) || g.Pressed() || c.Err() != nil {
			t.Errorf("%+v, pressed %v, %v", e, g.Pressed(), c.Err())
		}
	})
}

func TestTheCornerADisplayIgnores(t *testing.T) {
	c, s := connect(t, 64, 64)
	must(t, c.Move(t.Context(), image.Point{}))
	if e := <-s.Events(); e != (rdptest.Event{Kind: 0x8001, Flags: 0x0800, Y: 1}) {
		t.Errorf("%+v", e)
	}
}

// Both directions change keys every 4096 packets.
func TestALongSession(t *testing.T) {
	c, s := connect(t, 1, 1)
	for i := range 9000 {
		must(t, s.Paint(image.Rect(0, 0, 1, 1), color.RGBA{byte(i), byte(i >> 8), 0, 0xff}))
	}
	last := color.RGBA{0x27, 0x23, 0, 0xff} // 8999
	until(t, c, 0, 0, last)
	for i := range 9000 {
		must(t, c.Key(t.Context(), rdp.Key(i%251), true))
		if e := <-s.Events(); e.X != i%251 {
			t.Fatalf("event %d: %+v", i, e)
		}
	}
}

func TestInputEvents(t *testing.T) {
	c, s := connect(t, 64, 64)
	ctx := t.Context()
	const esc, delete = rdp.Key(0x01), rdp.Key(0x53) | rdp.Extended
	for _, step := range []struct {
		do   func() error
		want rdptest.Event
	}{
		{func() error { return c.Key(ctx, esc, true) }, rdptest.Event{Kind: 4, Flags: 0, X: 1}},
		{func() error { return c.Key(ctx, esc, false) }, rdptest.Event{Kind: 4, Flags: 0xc000, X: 1}},
		{func() error { return c.Key(ctx, delete, true) }, rdptest.Event{Kind: 4, Flags: 0x100, X: 0x53}},
		{func() error { return c.Key(ctx, delete, false) }, rdptest.Event{Kind: 4, Flags: 0xc100, X: 0x53}},
		{func() error { return c.Move(ctx, image.Pt(7, 9)) }, rdptest.Event{Kind: 0x8001, Flags: 0x0800, X: 7, Y: 9}},
		{func() error { return c.Press(ctx, rdp.Left, true) }, rdptest.Event{Kind: 0x8001, Flags: 0x9000, X: 7, Y: 9}},
		{func() error { return c.Press(ctx, rdp.Left, false) }, rdptest.Event{Kind: 0x8001, Flags: 0x1000, X: 7, Y: 9}},
		{func() error { return c.Press(ctx, rdp.Right, true) }, rdptest.Event{Kind: 0x8001, Flags: 0xa000, X: 7, Y: 9}},
		{func() error { return c.Press(ctx, rdp.Middle, true) }, rdptest.Event{Kind: 0x8001, Flags: 0xc000, X: 7, Y: 9}},
		// One notch is 120, in 9 bits with a sign.
		{func() error { return c.Wheel(ctx, false, false) }, rdptest.Event{Kind: 0x8001, Flags: 0x0278, X: 7, Y: 9}},
		{func() error { return c.Wheel(ctx, false, true) }, rdptest.Event{Kind: 0x8001, Flags: 0x0388, X: 7, Y: 9}},
		{func() error { return c.Wheel(ctx, true, true) }, rdptest.Event{Kind: 0x8001, Flags: 0x0478, X: 7, Y: 9}},
		{func() error { return c.Wheel(ctx, true, false) }, rdptest.Event{Kind: 0x8001, Flags: 0x0588, X: 7, Y: 9}},
	} {
		must(t, step.do())
		if got := <-s.Events(); got != step.want {
			t.Errorf("%+v, want %+v", got, step.want)
		}
	}
}

// What a server may send that no sound one does: the connection ends, and
// says why.
func TestMalformedUpdatesEndTheConnection(t *testing.T) {
	whole := image.Rect(0, 0, 64, 64)
	for name, update := range map[string][]byte{
		"empty":                      {},
		"no rectangle":               {1, 0, 1, 0},
		"many rectangles":            append([]byte{1, 0, 0xff, 0xff}, rdptest.Bitmap(whole, 64, 64, 32, 0, make([]byte, 64*64*4))[4:]...),
		"short pixels":               rdptest.Bitmap(whole, 64, 64, 32, 0, make([]byte, 100)),
		"short planes":               rdptest.Bitmap(whole, 64, 64, 32, 0x401, []byte{0x20, 1, 2, 3}),
		"a run past the line":        rdptest.Bitmap(image.Rect(0, 0, 2, 1), 2, 1, 32, 0x401, []byte{0x30, 0xf2, 0xf2, 0xf2}),
		"no planes":                  rdptest.Bitmap(whole, 64, 64, 32, 0x401, nil),
		"a cut header":               rdptest.Bitmap(whole, 64, 64, 32, 1, []byte{1, 2, 3}),
		"lossy":                      rdptest.Bitmap(image.Rect(0, 0, 1, 1), 1, 1, 32, 0x401, []byte{0x21, 1, 2, 3, 4}),
		"larger than the screen":     rdptest.Bitmap(whole, 65535, 65535, 32, 0x401, []byte{0x30, 0}),
		"smaller than its place":     rdptest.Bitmap(whole, 32, 64, 32, 0, make([]byte, 32*64*4)),
		"right of left, upside down": rdptest.Bitmap(image.Rectangle{Min: image.Pt(9, 9), Max: image.Pt(2, 2)}, 8, 8, 32, 0, make([]byte, 256)),
		"16 bits per pixel":          rdptest.Bitmap(whole, 64, 64, 16, 0, make([]byte, 64*64*2)),
	} {
		t.Run(name, func(t *testing.T) {
			c, s := connect(t, 64, 64)
			s.Update(update)
			if name == "empty" { // of a kind that is not a bitmap
				must(t, s.Paint(whole, red))
				until(t, c, 0, 0, red)
				return
			}
			select {
			case <-c.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("the connection is still up")
			}
			if c.Err() == nil {
				t.Error("no reason")
			}
			if _, err := c.Frame(t.Context()); err == nil {
				t.Error("a frame of a connection that ended")
			}
		})
	}
}

func TestABitmapOutsideTheScreenIsClipped(t *testing.T) {
	c, s := connect(t, 32, 32)
	must(t, s.Paint(image.Rect(0, 0, 64, 64), red))
	must(t, s.Paint(image.Rect(1000, 1000, 1010, 1010), green))
	if f := until(t, c, 31, 31, red); f.Rect.Max != image.Pt(32, 32) {
		t.Error(f.Rect)
	}
}

func TestTheReasonOfTheEndIsReported(t *testing.T) {
	c, s := connect(t, 8, 8)
	must(t, s.ErrorInfo(0x10d0))
	s.Close()
	<-c.Done()
	if err := c.Err(); err == nil || !strings.Contains(err.Error(), "0x10d0") {
		t.Error(err)
	}
	if err := c.Key(t.Context(), 1, true); err == nil {
		t.Error("a key was sent on an ended connection")
	}
}

func TestAServerThatHangsUpAtOnceIsToldApart(t *testing.T) {
	near, far := net.Pipe()
	go func() {
		io.ReadFull(far, make([]byte, 19))
		far.Close()
	}()
	if _, err := rdp.Dial(t.Context(), near); !errors.Is(err, rdp.ErrRefused) {
		t.Error(err)
	}
}

func TestDialGivesUpOnASilentServer(t *testing.T) {
	near, far := net.Pipe()
	defer far.Close()
	go io.Copy(io.Discard, far)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := rdp.Dial(ctx, near); !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
}

// Nobody releases a button for a client that dropped but the next one.
func TestAButtonLeftPressedIsReleasedByTheNextConnection(t *testing.T) {
	var g rdptest.Guest
	for _, b := range []rdp.Button{rdp.Left, rdp.Right, rdp.Middle} {
		c, s := connectTo(t, &g, 64, 64)
		must(t, c.Press(t.Context(), b, true))
		if e := <-s.Events(); e.Flags != int(b)|0x8000 || !g.Pressed() {
			t.Fatalf("%+v", e)
		}
		c.Close()
		_, s = connectTo(t, &g, 64, 64)
		if e := <-s.Events(); e != (rdptest.Event{Kind: 0x8001, Flags: int(b), X: 32, Y: 32}) || g.Pressed() {
			t.Errorf("%+v, still pressed: %v", e, g.Pressed())
		}
	}
}

func TestInputWaitsForANewSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, s := connect(t, 64, 64)
		time.Sleep(2 * time.Second) // no button is in doubt
		must(t, s.Deactivate())
		time.Sleep(20 * time.Millisecond)
		short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		if err := c.Key(short, 1, true); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("without a session: %v", err)
		}
		must(t, s.DemandActive(32, 32))
		must(t, c.Key(t.Context(), 1, true))
		if e := <-s.Events(); e.Kind != 4 {
			t.Errorf("%+v", e)
		}
	})
}

func TestAServerThatStartsNoNewSessionIsGivenUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, s := connect(t, 64, 64)
		must(t, s.Paint(image.Rect(0, 0, 64, 64), red))
		frame(t, c)
		must(t, s.Deactivate())
		synctest.Wait()
		if _, err := c.Frame(t.Context()); err == nil {
			t.Error("an old frame was returned")
		}
		if err := c.Key(t.Context(), 1, true); err == nil {
			t.Error("a key was sent")
		}
		<-c.Done()
	})
}

// stalling is a connection whose writes fail while stall is set.
type stalling struct {
	net.Conn
	stall atomic.Bool
}

func (s *stalling) Write(p []byte) (int, error) {
	if s.stall.Load() {
		return 0, os.ErrDeadlineExceeded
	}
	return s.Conn.Write(p)
}

func TestAFailedSendEndsTheConnection(t *testing.T) {
	near, far := net.Pipe()
	go rdptest.Accept(far, nil, 64, 64)
	conn := &stalling{Conn: near}
	c, err := rdp.Dial(t.Context(), conn)
	must(t, err)
	conn.stall.Store(true)
	if err := c.Key(t.Context(), 1, true); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error(err)
	}
	conn.stall.Store(false)
	if err := c.Err(); !errors.Is(err, os.ErrDeadlineExceeded) { // at once
		t.Errorf("Err is %v", err)
	}
	<-c.Done()
	if err := c.Key(t.Context(), 1, false); err == nil {
		t.Error("the connection is still in use")
	}
}

// A release that comes between two sessions is lost, so each session starts
// with one.
func TestWhatIsPressedIsReleasedInANewSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const a, del = rdp.Key(0x1e), rdp.Key(0x53) | rdp.Extended
		var g rdptest.Guest
		c, s := connectTo(t, &g, 64, 64, a, del)
		released := func() {
			t.Helper()
			for _, want := range []rdptest.Event{{Kind: 4, Flags: 0xc000, X: 0x1e}, {Kind: 4, Flags: 0xc100, X: 0x53}} {
				if e := <-s.Events(); e != want {
					t.Errorf("%+v, want %+v", e, want)
				}
			}
		}
		released()
		must(t, c.Move(t.Context(), image.Pt(60, 60)))
		must(t, c.Key(t.Context(), a, true))
		must(t, c.Press(t.Context(), rdp.Left, true))
		for range 3 {
			<-s.Events()
		}
		time.Sleep(2 * time.Second) // no button is in doubt
		must(t, s.Deactivate())
		// The client may not know yet: these are lost, or wait for the session.
		short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		c.Key(short, a, false)
		c.Press(short, rdp.Left, false)
		if !g.Pressed() {
			t.Fatal("the release was not lost")
		}
		must(t, s.DemandActive(32, 32))
		released()
		if e := <-s.Events(); e != (rdptest.Event{Kind: 0x8001, Flags: 0x1000, X: 31, Y: 31}) || g.Pressed() {
			t.Errorf("%+v, still pressed: %v", e, g.Pressed())
		}
	})
}

func TestAScreenPaintedInPartThatKeepsMovingIsShown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, s := connect(t, 128, 64)
		var wg sync.WaitGroup
		defer wg.Wait()
		wg.Go(func() {
			for s.Paint(image.Rect(0, 0, 64, 64), red) == nil {
				time.Sleep(time.Second)
			}
		})
		if f := frame(t, c); f.RGBAAt(0, 0) != red || f.RGBAAt(100, 0) != black {
			t.Errorf("%v beside %v", f.RGBAAt(0, 0), f.RGBAAt(100, 0))
		}
		s.Close()
	})
}
