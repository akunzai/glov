package viewer

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/rpc"
)

// fakeConn is a glovd with one VM.
type fakeConn struct {
	mu         sync.Mutex
	connection string
	screen     string
	err        error // of every call
	inputErr   error
	fitErr     error
	fits       bool
	slow       time.Duration // of an input
	shots      int
	asked      api.ScreenshotParams // the last
	size       image.Point
	pointer    *api.Pointer // handed over when asked for apart
	sent       []string
	fitted     []image.Point
}

func (f *fakeConn) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeConn) Call(ctx context.Context, on, method string, params, result any) (string, error) {
	f.mu.Lock()
	slow, err, connection := f.slow, f.err, f.connection
	f.mu.Unlock()
	if err != nil {
		return "", err
	}
	if on != "" && on != connection {
		return "", ErrStale
	}
	if strings.HasPrefix(method, "input.") {
		if sleep(ctx, slow); ctx.Err() != nil {
			return "", ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch method {
	case api.MethodScreenshot:
		f.shots++
		f.asked = params.(api.ScreenshotParams)
		var b bytes.Buffer
		if err := png.Encode(&b, image.NewGray(image.Rectangle{Max: f.size})); err != nil {
			return "", err
		}
		*result.(*api.Screenshot) = api.Screenshot{PNG: b.Bytes(), FrameWidth: f.size.X, FrameHeight: f.size.Y, ConnectionID: f.screen}
		if f.asked.SeparatePointer {
			result.(*api.Screenshot).Pointer = f.pointer
		}
	case api.MethodVMStatus:
		*result.(*api.VMInfo) = api.VMInfo{ScreenFits: f.fits}
	case api.MethodScreenFit:
		p := params.(api.ScreenFitParams)
		f.fitted = append(f.fitted, image.Pt(p.Width, p.Height))
		*result.(*api.ScreenSize) = api.ScreenSize{Width: 800, Height: 600}
		return connection, f.fitErr
	default:
		b, err := json.Marshal(params)
		if err != nil {
			return "", err
		}
		f.sent = append(f.sent, method+" "+string(b))
		return connection, f.inputErr
	}
	return connection, nil
}

func (f *fakeConn) texts() (s []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, line := range f.sent {
		_, params, _ := strings.Cut(line, " ")
		var p api.TypeParams
		if json.Unmarshal(jsontext.Value(params), &p) == nil {
			s = append(s, p.Text)
		}
	}
	return s
}

type logBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.Buffer.Write(p)
}

// run runs f with a Viewer that has shown its first frame, in a bubble where time stands
// still while everything waits.
func run(t *testing.T, opt Options, f func(v *Viewer, c *fakeConn, log *logBuffer)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		c := &fakeConn{connection: "1", screen: "a", size: image.Pt(64, 40)}
		log := &logBuffer{}
		opt.VM, opt.Log = "win", log
		v := New(c, opt)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); v.Run(ctx) }()
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		f(v, c, log)
		cancel()
		<-done
		synctest.Wait()
	})
}

func typed(s string) Op { return Op{Method: api.MethodType, Text: s} }

func TestInputArrivesInOrderWithItsConnection(t *testing.T) {
	run(t, Options{}, func(v *Viewer, c *fakeConn, _ *logBuffer) {
		c.set(func() { c.slow = 50 * time.Millisecond })
		v.Forward(v.View().Ticket, Op{Method: api.MethodClick, X: 1, Y: 2, Button: "right"}, false)
		v.Forward(v.View().Ticket, Op{Method: api.MethodMove, X: 9, Y: 9}, true) // after the click
		v.Forward(v.View().Ticket, Op{Method: api.MethodDrag, X: 1, Y: 2, ToX: 3, ToY: 4, Button: "left"}, false)
		v.Forward(v.View().Ticket, Op{Method: api.MethodScroll, X: 1, Y: 2, DY: -1}, false)
		v.Forward(v.View().Ticket, typed("a"), false)
		v.Forward(v.View().Ticket, typed("a"), true) // dropped: a key that repeats
		v.Forward(v.View().Ticket, Op{Method: api.MethodKey, Text: "enter"}, false)
		time.Sleep(time.Second)
		v.Forward(v.View().Ticket, Op{Method: api.MethodMove, X: 5, Y: 6}, true)
		synctest.Wait()
		v.Forward(v.View().Ticket, Op{Method: api.MethodMove, X: 7, Y: 7}, true)
		v.Forward(v.View().Ticket, Op{Method: api.MethodMove, X: 8, Y: 8}, true) // the last one
		time.Sleep(time.Second)
		want := []string{
			`input.click {"vm":"win","x":1,"y":2,"button":"right","frameWidth":64,"frameHeight":40,"connectionID":"a"}`,
			`input.move {"vm":"win","x":9,"y":9,"frameWidth":64,"frameHeight":40,"connectionID":"a"}`,
			`input.drag {"vm":"win","fromX":1,"fromY":2,"toX":3,"toY":4,"button":"left","frameWidth":64,"frameHeight":40,"connectionID":"a"}`,
			`input.scroll {"vm":"win","x":1,"y":2,"dy":-1,"frameWidth":64,"frameHeight":40,"connectionID":"a"}`,
			`input.type {"vm":"win","text":"a","connectionID":"a"}`,
			`input.key {"vm":"win","key":"enter","connectionID":"a"}`,
			`input.move {"vm":"win","x":5,"y":6,"frameWidth":64,"frameHeight":40,"connectionID":"a"}`,
			`input.move {"vm":"win","x":8,"y":8,"frameWidth":64,"frameHeight":40,"connectionID":"a"}`,
		}
		if !slices.Equal(c.sent, want) {
			t.Errorf("sent\n%s\nwant\n%s", strings.Join(c.sent, "\n"), strings.Join(want, "\n"))
		}
	})
}

func TestInputQueuedBeforeAReconnectIsDropped(t *testing.T) {
	for name, reconnect := range map[string]func(*fakeConn){
		"glovd's connection": func(c *fakeConn) { c.connection = "2" },
		"the screen's":       func(c *fakeConn) { c.screen = "b" },
	} {
		run(t, Options{}, func(v *Viewer, c *fakeConn, _ *logBuffer) {
			c.set(func() { c.slow = 400 * time.Millisecond })
			for _, s := range []string{"a", "b", "c", "d"} {
				v.Forward(v.View().Ticket, typed(s), false)
			}
			synctest.Wait()
			c.set(func() { reconnect(c) })
			time.Sleep(3 * time.Second)
			v.Forward(v.View().Ticket, typed("e"), false)
			time.Sleep(time.Second)
			if got := c.texts(); !slices.Equal(got, []string{"a", "e"}) {
				t.Errorf("another of %s: sent %q, want a, which was on its way, and e", name, got)
			}
		})
	}
}

func TestAwayAndBack(t *testing.T) {
	run(t, Options{LogFPS: true}, func(v *Viewer, c *fakeConn, log *logBuffer) {
		if s := v.View(); s.Frame == nil || s.Size != image.Pt(64, 40) || s.Away || s.Banner != "" || !s.Forwards {
			t.Errorf("at first: %+v", s)
		}
		c.set(func() { c.err = &proto.Error{Code: 1, Message: "VM win is not running: glov vm start win"} })
		time.Sleep(200 * time.Millisecond)
		if s := v.View(); s.Frame == nil || !s.Away || s.Banner != "VM win is not running: glov vm start win" {
			t.Errorf("away: %+v", s)
		}
		if v.View().Live {
			t.Error("input is taken while the VM is away")
		}
		v.Forward(v.View().Ticket, typed("lost"), false)
		c.set(func() { c.err = nil })
		time.Sleep(1100 * time.Millisecond)
		if s := v.View(); s.Away || s.Banner != "" {
			t.Errorf("back: %+v", s)
		}
		v.Forward(v.View().Ticket, typed("x"), false)
		time.Sleep(3 * time.Second)
		if got := c.texts(); !slices.Equal(got, []string{"x"}) {
			t.Errorf("sent %q", got)
		}
		lines := strings.Split(strings.TrimSpace(log.String()), "\n")
		want := []string{`viewer: disconnected: VM win is not running: glov vm start win`, `viewer: frame stream recovered`,
			`viewer: \d+\.\d fps, \d+\.\d\d MiB/s frame payload, \d+ ms frame RTT, input RPC (n/a|\d+ ms) \(64x40\)`}
		if len(lines) != len(want) {
			t.Fatalf("logged %q", lines)
		}
		for i, re := range want {
			if !regexp.MustCompile("^" + re + "$").MatchString(lines[i]) {
				t.Errorf("logged %q, want %q", lines[i], re)
			}
		}
	})
}

// The window may still show the frame before.
func TestInputMadeOnAnEarlierViewIsDropped(t *testing.T) {
	run(t, Options{}, func(v *Viewer, c *fakeConn, _ *logBuffer) {
		old := v.View().Ticket
		c.set(func() { c.screen = "b" })
		time.Sleep(200 * time.Millisecond)
		v.Forward(old, typed("a"), false)
		v.Forward(v.View().Ticket, typed("b"), false)
		time.Sleep(time.Second)
		if got := c.texts(); !slices.Equal(got, []string{"b"}) {
			t.Errorf("sent %q", got)
		}
	})
}

func TestATerminalThatTakesNothingDoesNotHoldUpTheView(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &fakeConn{connection: "1", screen: "a", size: image.Pt(64, 40), fits: true, fitErr: errors.New("nobody signed in")}
		out := &blocked{entered: make(chan struct{}), free: make(chan struct{})}
		v := New(c, Options{VM: "win", Log: out, LogFPS: true})
		v.Resized(image.Pt(900, 600))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); v.Run(ctx) }()
		<-out.entered
		before := c.shots
		time.Sleep(time.Minute)
		if n := c.shots - before; n < 590 {
			t.Errorf("%d frames in a minute", n)
		}
		close(out.free)
		cancel()
		<-done
	})
}

type blocked struct {
	entered, free chan struct{}
	once          sync.Once
}

func (b *blocked) Write(p []byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.free
	return len(p), nil
}

// The guest's own pixels, and without moving what an agent's coordinates mean.
func TestHowAFrameIsAskedFor(t *testing.T) {
	for _, local := range []bool{true, false} {
		run(t, Options{Local: local}, func(_ *Viewer, c *fakeConn, _ *logBuffer) {
			if p := c.asked; p.VM != "win" || p.MaxWidth == nil || *p.MaxWidth != 8192 || !p.Aside || p.Plain != local || p.Region != nil {
				t.Errorf("local %v: %+v", local, p)
			}
		})
	}
}

// A Mac hands the guest's pointer over while this PC's leads it, and otherwise
// draws it: never both, and never neither.
func TestTheGuestsPointer(t *testing.T) {
	shape := func(w, h, hot int) *api.Pointer {
		var b bytes.Buffer
		if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, w, h))); err != nil {
			t.Fatal(err)
		}
		return &api.Pointer{PNG: b.Bytes(), HotX: hot, HotY: hot}
	}
	run(t, Options{}, func(v *Viewer, c *fakeConn, _ *logBuffer) {
		if c.asked.SeparatePointer {
			t.Error("asked for without a pointer of this PC's")
		}
		over := true
		at := image.Pt(320, 200)
		c.set(func() { c.pointer = shape(32, 32, 3) })
		v.mu.Lock() // which poll takes before it asks
		v.PointerAt = func() (image.Point, image.Point, bool) {
			c.mu.Lock()
			defer c.mu.Unlock()
			return at, image.Pt(640, 440), over
		}
		v.mu.Unlock()
		next := func() (bool, *PointerShape) {
			time.Sleep(time.Second)
			synctest.Wait()
			return c.asked.SeparatePointer, v.View().Pointer
		}
		asked, first := next()
		if !asked || first == nil || first.Hot != image.Pt(3, 3) || first.Image.Rect.Dx() != 32 {
			t.Fatalf("asked %v, got %+v", asked, first)
		}
		if _, p := next(); p != first {
			t.Error("the same shape is another pointer")
		}
		for name, bad := range map[string]*api.Pointer{"large": shape(65, 1, 0), "hot spot outside": shape(8, 8, 8), "no PNG": {PNG: []byte("MZ")}} {
			c.set(func() { c.pointer = bad })
			if _, p := next(); p != nil {
				t.Errorf("%s: taken", name)
			}
		}
		c.set(func() { c.pointer = shape(32, 32, 3) })
		next()
		v.SetReadOnly(true)
		if v.View().Pointer != nil {
			t.Error("kept while no input is forwarded")
		}
		if asked, _ := next(); asked {
			t.Error("asked for while no input is forwarded")
		}
		v.SetReadOnly(false)
		next()
		c.set(func() { at = image.Pt(320, 10) }) // on the bar above the picture
		if asked, p := next(); asked || p != nil {
			t.Errorf("beside the picture: asked %v, got %v", asked, p)
		}
		c.set(func() { at, over = image.Pt(320, 200), false })
		if asked, p := next(); asked || p != nil {
			t.Errorf("in another window: asked %v, got %v", asked, p)
		}
	})
}

func TestReadOnly(t *testing.T) {
	run(t, Options{ReadOnly: true}, func(v *Viewer, c *fakeConn, _ *logBuffer) {
		const banner = "Read-only: input is not forwarded"
		if s := v.View(); s.Banner != banner || s.Forwards || !s.ReadOnly {
			t.Errorf("%+v", s)
		}
		v.Forward(v.View().Ticket, typed("a"), false)
		v.SetReadOnly(false)
		c.set(func() { c.slow = 100 * time.Millisecond })
		v.Forward(v.View().Ticket, typed("b"), false)
		v.Forward(v.View().Ticket, typed("c"), false)
		synctest.Wait()
		v.SetReadOnly(true) // b is on its way
		v.SetReadOnly(false)
		time.Sleep(time.Second)
		if got := c.texts(); len(got) != 0 { // b was given up
			t.Errorf("sent %q", got)
		}
		v.Forward(v.View().Ticket, typed("d"), false)
		time.Sleep(time.Second)
		if got := c.texts(); !slices.Equal(got, []string{"d"}) {
			t.Errorf("sent %q", got)
		}
	})
}

func TestAReadOnlyViewLeavesTheGuestsScreen(t *testing.T) {
	run(t, Options{ReadOnly: true}, func(v *Viewer, c *fakeConn, _ *logBuffer) {
		c.set(func() { c.fits, c.screen = true, "b" })
		v.Resized(image.Pt(900, 600))
		time.Sleep(time.Minute)
		if len(c.fitted) != 0 || v.View().Fits {
			t.Errorf("fitted to %v", c.fitted)
		}
		v.SetReadOnly(false)
		time.Sleep(time.Second)
		if want := []image.Point{{X: 900, Y: 600}}; !slices.Equal(c.fitted, want) || !v.View().Fits {
			t.Errorf("with input on: fitted to %v", c.fitted)
		}
	})
}

func TestInputThatTakesTooLongIsGivenUp(t *testing.T) {
	run(t, Options{}, func(v *Viewer, c *fakeConn, _ *logBuffer) {
		c.set(func() { c.slow = callTimeout + time.Second })
		v.Forward(v.View().Ticket, typed("a"), false)
		v.Forward(v.View().Ticket, typed("b"), false)
		time.Sleep(callTimeout + 5*time.Millisecond)
		if s := v.View(); s.Banner != "glovd did not answer within 30s" {
			t.Errorf("%+v", s)
		}
		c.set(func() { c.slow = 0 })
		time.Sleep(time.Minute)
		if got := c.texts(); len(got) != 0 {
			t.Errorf("sent %q", got)
		}
	})
}

func TestInputFailures(t *testing.T) {
	for _, c := range []struct {
		name, banner   string
		err            error
		forwards, away bool
	}{
		{"refused", "Input refused: agent control is off for this VM (view only)", errors.New("agent control is disabled for VM win"), false, false},
		{"stale", "", proto.Errorf(api.CodeStaleInput, "restarted"), true, false},
		{"failed", "it broke", errors.New("it broke"), true, false},
	} {
		run(t, Options{}, func(v *Viewer, f *fakeConn, _ *logBuffer) {
			f.set(func() { f.inputErr = c.err; f.slow = time.Millisecond })
			v.Forward(v.View().Ticket, typed("a"), false)
			v.Forward(v.View().Ticket, typed("b"), false)
			time.Sleep(5 * time.Millisecond)
			if s := v.View(); s.Banner != c.banner || s.Forwards != c.forwards {
				t.Errorf("%s: %+v", c.name, s)
			}
			if got := f.texts(); !slices.Equal(got, []string{"a"}) {
				t.Errorf("%s: sent %q", c.name, got)
			}
			time.Sleep(200 * time.Millisecond) // the next frame
			if ok := v.View().Live; ok != c.forwards {
				t.Errorf("%s: input is taken afterwards: %v", c.name, ok)
			}
		})
	}
}

func TestAHiddenWindowAsksForNothing(t *testing.T) {
	run(t, Options{}, func(v *Viewer, c *fakeConn, _ *logBuffer) {
		c.set(func() { c.fits, c.screen = true, "b" })
		time.Sleep(time.Second)
		if c.shots < 9 || c.shots > 11 {
			t.Errorf("%d frames in a second", c.shots)
		}
		v.SetPaused(true)
		time.Sleep(200 * time.Millisecond)
		before := c.shots
		time.Sleep(time.Minute)
		v.Resized(image.Pt(900, 600))
		time.Sleep(time.Second)
		if c.shots != before || len(c.fitted) != 0 {
			t.Errorf("%d frames and %d fits while hidden", c.shots-before, len(c.fitted))
		}
		v.SetPaused(false)
		synctest.Wait()
		if c.shots != before+1 {
			t.Error("no frame at once when shown again")
		}
		time.Sleep(time.Second)
		if len(c.fitted) != 1 {
			t.Errorf("fitted %d times when shown again", len(c.fitted))
		}
	})
}

func TestTheScreenFollowsTheView(t *testing.T) {
	run(t, Options{}, func(v *Viewer, c *fakeConn, _ *logBuffer) {
		v.Resized(image.Pt(900, 600))
		time.Sleep(time.Second)
		if len(c.fitted) != 0 || v.View().Fits {
			t.Errorf("fitted a screen that does not: %v", c.fitted)
		}
	})
	run(t, Options{}, func(v *Viewer, c *fakeConn, log *logBuffer) {
		c.set(func() { c.fits = true; c.screen = "b" })
		for x := range 10 { // a window being resized
			v.Resized(image.Pt(900+x, 600))
			time.Sleep(50 * time.Millisecond)
		}
		time.Sleep(time.Second)
		if !slices.Equal(c.fitted, []image.Point{{X: 909, Y: 600}}) || !v.View().Fits {
			t.Errorf("asked for %v", c.fitted)
		}
		if got, want := v.View().Fit, (Fit{View: image.Pt(909, 600), Screen: image.Pt(800, 600)}); got != want {
			t.Errorf("tells %v, want %v", got, want)
		}
		c.set(func() { c.screen, c.fitErr, c.fitted = "c", errors.New("nobody signed in"), nil })
		time.Sleep(3 * time.Second)
		if got := v.View().Fit; got != (Fit{}) {
			t.Errorf("tells %v of the screen before", got)
		}
		c.set(func() { c.fitErr = nil })
		time.Sleep(time.Minute)
		if want := (image.Point{X: 909, Y: 600}); len(c.fitted) != 3 || c.fitted[2] != want {
			t.Errorf("after a restart asked for %v", c.fitted)
		}
		if got := log.String(); got != "viewer: cannot fit the guest's screen to 909x600, retrying: nobody signed in\n" {
			t.Errorf("logged %q", got)
		}
	})
}

func TestTitle(t *testing.T) {
	for want, c := range map[string][2]string{"win - glov": {"win", ""}, "win @ pc - glov": {"win", "pc"}} {
		if got := Title(c[0], c[1]); got != want {
			t.Errorf("Title%v = %q, want %q", c, got, want)
		}
	}
}

func TestHint(t *testing.T) {
	if got, want := Hint("win", "", false), "Viewing win. To end, close the window or press Ctrl+C here; keys pressed in the window go to the VM."; got != want {
		t.Errorf("Hint = %q, want %q", got, want)
	}
	if got, want := Hint("win", "pc", true), "Viewing win @ pc. To end, close the window or press Ctrl+C here."; got != want {
		t.Errorf("read-only: Hint = %q, want %q", got, want)
	}
}

func TestDecodeRefusesAHugePicture(t *testing.T) {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	huge := bytes.Clone(b.Bytes())
	copy(huge[16:], []byte{0, 1, 0, 0, 0, 1, 0, 0}) // IHDR's size; its CRC is wrong now, too
	if _, err := decode(huge); err == nil {
		t.Error("taken")
	}
	if im, err := decode(b.Bytes()); err != nil || im.Rect.Dx() != 1 {
		t.Errorf("%v, %v", im, err)
	}
}

func TestRedialer(t *testing.T) {
	var ends []net.Conn
	r := &Redialer{Dial: func(context.Context) (Client, error) {
		if len(ends) == 2 {
			return nil, errors.New("glovd is not running")
		}
		near, far := net.Pipe()
		ends = append(ends, far)
		go answer(far, len(ends))
		return rpc.New(near, nil), nil
	}}
	var n int
	id, err := r.Call(t.Context(), "", "m", nil, &n)
	if err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if again, err := r.Call(t.Context(), id, "m", nil, &n); err != nil || again != id {
		t.Errorf("on the same connection: %q, %v", again, err)
	}
	ends[0].Close()
	<-r.client.(*rpc.Client).Done()
	if _, err := r.Call(t.Context(), id, "m", nil, &n); !errors.Is(err, ErrStale) || len(ends) != 1 {
		t.Errorf("input for a connection that ended: %v, %d connections", err, len(ends))
	}
	second, err := r.Call(t.Context(), "", "m", nil, &n)
	if err != nil || n != 2 || second == id {
		t.Errorf("a new connection: %q, %d, %v", second, n, err)
	}
	if _, err := r.Call(t.Context(), id, "m", nil, &n); !errors.Is(err, ErrStale) {
		t.Errorf("input for the one before: %v", err)
	}
	hung, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.Call(hung, second, "hang", nil, nil); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	<-r.client.(*rpc.Client).Done() // so glovd gives up what waited
	r.Close()
	if _, err := r.Call(t.Context(), "", "m", nil, &n); err == nil || err.Error() != "glovd is not running" {
		t.Error(err)
	}
}

// answer answers every request on c with n, but never one of the method hang.
func answer(c io.ReadWriter, n int) {
	for {
		b, err := proto.ReadFrame(c)
		if err != nil {
			return
		}
		var m struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(b, &m) != nil {
			return
		}
		if m.Method == "hang" {
			continue
		}
		if proto.WriteFrame(c, fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%d,"result":%d}`, m.ID, n)) != nil {
			return
		}
	}
}
