package display

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/rdp"
	"github.com/akunzai/glov/windows/internal/rdp/rdptest"
)

var (
	blue = color.RGBA{0, 0, 0xff, 0xff}
	gray = color.RGBA{0x40, 0x40, 0x40, 0xff}
)

// host stands in for a VM's display: each connection gets a new screen,
// painted blue on the left and gray on the right.
type host struct {
	t       *testing.T
	size    image.Point
	mu      sync.Mutex
	servers []*rdptest.Server
	dialErr error
	guest   rdptest.Guest
}

func (h *host) dial(context.Context) (net.Conn, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dialErr != nil {
		return nil, h.dialErr
	}
	near, far := net.Pipe()
	h.servers = append(h.servers, nil)
	i := len(h.servers) - 1
	ready := make(chan struct{})
	go func() {
		defer close(ready)
		s, err := rdptest.Accept(far, &h.guest, h.size.X, h.size.Y)
		if err != nil {
			h.t.Error(err)
			return
		}
		h.mu.Lock()
		h.servers[i] = s
		h.mu.Unlock()
		s.Paint(image.Rect(0, 0, h.size.X/2, h.size.Y), blue)
		s.Paint(image.Rect(h.size.X/2, 0, h.size.X, h.size.Y), gray)
	}()
	return near, nil
}

func (h *host) connections() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.servers)
}

func (h *host) server(i int) *rdptest.Server {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.servers[i]
}

func newDisplay(t *testing.T, w, h int) (*Display, *host) {
	t.Helper()
	s := &host{t: t, size: image.Pt(w, h)}
	d := new(Displays).Of("vm", s.dial)
	t.Cleanup(func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.client != nil {
			d.client.Close()
		}
		if d.idle != nil {
			d.idle.Stop()
		}
	})
	return d, s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// drain takes the events that arrived so far, but for the keys released at
// the start of a connection.
func drain(s *rdptest.Server) []rdptest.Event {
	events := drainAll(s)
	if g := greeting(); len(events) >= len(g) && slices.Equal(events[:len(g)], g) {
		return events[len(g):]
	}
	return events
}

func greeting() (events []rdptest.Event) {
	for _, k := range allKeys {
		events = append(events, key(int(k&0xff), up|int(k&rdp.Extended)))
	}
	return events
}

func drainAll(s *rdptest.Server) (events []rdptest.Event) {
	for {
		select {
		case e, ok := <-s.Events():
			if !ok {
				return events
			}
			events = append(events, e)
		case <-time.After(20 * time.Millisecond):
			return events
		}
	}
}

func decode(t *testing.T, s Shot) image.Image {
	t.Helper()
	im, err := png.Decode(bytes.NewReader(s.PNG))
	must(t, err)
	if im.Bounds().Size() != s.Size {
		t.Errorf("the PNG is %v, not %v", im.Bounds().Size(), s.Size)
	}
	return im
}

func TestScreenshot(t *testing.T) {
	d, _ := newDisplay(t, 1600, 100)
	for _, c := range []struct {
		width       int
		region      *Rect
		size, frame image.Point
	}{
		{0, nil, image.Pt(1280, 80), image.Pt(1280, 80)},
		{400, nil, image.Pt(400, 25), image.Pt(400, 25)},
		{9000, nil, image.Pt(1600, 100), image.Pt(1600, 100)},
		{1, nil, image.Pt(1, 1), image.Pt(1, 1)},
		{400, &Rect{390, -5, 100, 10}, image.Pt(10, 5), image.Pt(400, 25)},
		{400, &Rect{-1 << 62, 0, 1<<62 + 7, 1 << 62}, image.Pt(7, 25), image.Pt(400, 25)},
	} {
		shot, err := d.Screenshot(t.Context(), c.width, c.region)
		must(t, err)
		decode(t, shot)
		if shot.Size != c.size || shot.Frame != c.frame {
			t.Errorf("%d %v: %v of %v, want %v of %v", c.width, c.region, shot.Size, shot.Frame, c.size, c.frame)
		}
	}
	shot, err := d.Screenshot(t.Context(), 400, &Rect{199, 0, 2, 1})
	must(t, err)
	if im := decode(t, shot); color.RGBAModel.Convert(im.At(0, 0)) != blue || color.RGBAModel.Convert(im.At(1, 0)) != gray {
		t.Errorf("%v beside %v", im.At(0, 0), im.At(1, 0))
	}
	for _, r := range []Rect{{400, 0, 5, 5}, {0, 25, 5, 5}, {-5, 0, 5, 5}, {0, 0, 0, 5}, {0, 0, 5, -1}, {1 << 62, 0, 1 << 62, 1}} {
		if _, err := d.Screenshot(t.Context(), 400, &r); err == nil || !strings.Contains(err.Error(), "region is outside the 400x25 screen") {
			t.Errorf("%v: %v", r, err)
		}
	}
	if _, err := d.Screenshot(t.Context(), -1, nil); err == nil {
		t.Error("a negative width was taken")
	}
}

const (
	down = 0
	up   = 0xc000
)

func key(code, flags int) rdptest.Event { return rdptest.Event{Kind: 4, Flags: flags, X: code} }

func TestTypeAndKeys(t *testing.T) {
	d, h := newDisplay(t, 64, 64)
	must(t, d.Type(t.Context(), "aB\n~"))
	must(t, d.Key(t.Context(), "Ctrl+ALT+delete"))
	must(t, d.Key(t.Context(), "f12"))
	must(t, d.Key(t.Context(), "ctrl++"))
	want := []rdptest.Event{
		key(0x1e, down), key(0x1e, up),
		key(0x2a, down), key(0x30, down), key(0x30, up), key(0x2a, up),
		key(0x1c, down), key(0x1c, up),
		key(0x2a, down), key(0x29, down), key(0x29, up), key(0x2a, up),
		key(0x1d, down), key(0x38, down), key(0x53, 0x100), key(0x53, 0xc100), key(0x38, up), key(0x1d, up),
		key(0x58, down), key(0x58, up),
		key(0x1d, down), key(0x2a, down), key(0x0d, down), key(0x0d, up), key(0x2a, up), key(0x1d, up),
	}
	if got := drain(h.server(0)); !slices.Equal(got, want) {
		t.Errorf("sent %v\nwant %v", got, want)
	}
	for _, text := range []string{"okay é", "\r", "\x00", "字"} {
		if err := d.Type(t.Context(), text); err == nil || !strings.Contains(err.Error(), "cannot type character") {
			t.Errorf("%q: %v", text, err)
		}
	}
	for _, k := range []string{"", "ctrl+", "f13", "ctrl+nope", "é"} {
		if err := d.Key(t.Context(), k); err == nil {
			t.Errorf("key %q was taken", k)
		}
	}
	if got := drain(h.server(0)); len(got) != 0 {
		t.Errorf("refused input sent %v", got)
	}
}

// Every printable character is on the keyboard, and each on its own key.
func TestEveryPrintableCharacterCanBeTyped(t *testing.T) {
	text := "\n\t"
	for c := ' '; c <= '~'; c++ {
		text += string(c)
	}
	keys, err := textKeys(text)
	must(t, err)
	seen := map[string]bool{}
	for i, k := range keys {
		var id strings.Builder
		for _, c := range k {
			id.WriteRune(rune(c))
		}
		if seen[id.String()] {
			t.Errorf("%q shares its keys", text[i])
		}
		seen[id.String()] = true
	}
	if len(typed) != len(text) {
		t.Errorf("%d characters can be typed, want %d", len(typed), len(text))
	}
}

func mouse(flags, x, y int) rdptest.Event {
	return rdptest.Event{Kind: 0x8001, Flags: flags, X: x, Y: y}
}

func TestPointerFollowsTheLatestScreenshot(t *testing.T) {
	d, h := newDisplay(t, 2560, 100)
	ctx := t.Context()
	must(t, d.Click(ctx, 10, 10, "", 2)) // of a default screenshot: 1280 wide
	_, err := d.Screenshot(ctx, 256, nil)
	must(t, err)
	must(t, d.Move(ctx, 10, 5))
	must(t, d.Move(ctx, -7, 1<<40))
	must(t, d.Click(ctx, 10, 5, "right", 1))
	must(t, d.Scroll(ctx, 0, 0, -1, 2))
	want := []rdptest.Event{
		mouse(0x0800, 21, 21), mouse(0x9000, 21, 21), mouse(0x1000, 21, 21), mouse(0x9000, 21, 21), mouse(0x1000, 21, 21),
		mouse(0x0800, 105, 55), mouse(0x0800, 0, 99),
		mouse(0x0800, 105, 55), mouse(0xa000, 105, 55), mouse(0x2000, 105, 55),
		mouse(0x0800, 5, 5), mouse(0x0388, 5, 5), mouse(0x0388, 5, 5), mouse(0x0588, 5, 5),
	}
	if got := drain(h.server(0)); !slices.Equal(got, want) {
		t.Errorf("sent %x\nwant %x", got, want)
	}
	// A viewer's own frames, and its clicks among another caller's.
	_, err = d.ScreenshotFor(ctx, 8192, nil, How{Aside: true})
	must(t, err)
	must(t, d.Move(InFrame(ctx, image.Pt(2560, 100)), 10, 5))
	must(t, d.Move(ctx, 10, 5))
	if got, want := drain(h.server(0)), []rdptest.Event{mouse(0x0800, 10, 5), mouse(0x0800, 105, 55)}; !slices.Equal(got, want) {
		t.Errorf("sent %x\nwant %x", got, want)
	}
	for _, err := range []error{d.Click(ctx, 0, 0, "fourth", 1), d.Click(ctx, 0, 0, "", 0), d.Click(ctx, 0, 0, "", maxClicks+1),
		d.Drag(ctx, image.Point{}, image.Point{}, "x"), d.Scroll(ctx, 0, 0, 0, maxScroll+1), d.Scroll(ctx, 0, 0, -maxScroll-1, 0)} {
		if err == nil {
			t.Error("a bad argument was taken")
		}
	}
	if got := drain(h.server(0)); len(got) != 0 {
		t.Errorf("refused input sent %x", got)
	}
}

func TestCheckedInput(t *testing.T) {
	d, h := newDisplay(t, 64, 64)
	shot, err := d.ScreenshotFor(t.Context(), 0, nil, How{Plain: true})
	must(t, err)
	if len(shot.PNG) < 64*64*3 {
		t.Errorf("a plain screenshot has %d bytes", len(shot.PNG))
	}
	stale := errors.New("stale")
	ctx := Checked(t.Context(), func(connection string, size image.Point) error {
		if connection != shot.Connection || size != shot.Frame {
			return stale
		}
		return nil
	})
	must(t, d.Click(ctx, 5, 5, "", 1))
	drain(h.server(0))
	h.server(0).Close()
	<-d.client.Done()
	if err := d.Click(ctx, 5, 5, "", 1); !errors.Is(err, stale) {
		t.Errorf("input for the connection before: %v", err)
	}
	if got := drain(h.server(1)); len(got) != 0 {
		t.Errorf("sent %x", got)
	}
}

// Input that waits for a screen to change its size is not for the new one.
func TestCheckedInputDuringAResize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, h := newDisplay(t, 100, 100)
		shot, err := d.Screenshot(t.Context(), 0, nil)
		must(t, err)
		time.Sleep(2 * time.Second)
		stale := errors.New("stale")
		ctx := Checked(t.Context(), func(_ string, size image.Point) error {
			if size != shot.Frame {
				return stale
			}
			return nil
		})
		s := h.server(0)
		drain(s)
		must(t, s.Deactivate())
		synctest.Wait()
		done := make(chan error)
		go func() { done <- d.Click(ctx, 90, 90, "", 1) }()
		synctest.Wait()
		must(t, s.DemandActive(50, 50))
		if err := <-done; err != stale {
			t.Errorf("a click on the screen before: %v", err)
		}
		for _, e := range drain(s) {
			if e.Kind != 4 {
				t.Errorf("sent %x", e)
			}
		}
	})
}

// The largest uncompressed picture of noise has to fit in an answer.
func TestThePlainPictureFitsInAFrame(t *testing.T) {
	const w = 2560
	im := image.NewRGBA(image.Rect(0, 0, w, maxPlain/w))
	rand.NewChaCha8([32]byte{}).Read(im.Pix)
	for i := 3; i < len(im.Pix); i += 4 {
		im.Pix[i] = 0xff
	}
	shot, err := shoot(im, 8192, nil, true)
	must(t, err)
	b, err := json.Marshal(api.Screenshot{PNG: shot.PNG})
	must(t, err)
	if n := len(b) + 1024; n > api.MaxFrame { // for the rest of the message
		t.Errorf("%d bytes, over %d", n, api.MaxFrame)
	}
}

func TestDrag(t *testing.T) {
	d, h := newDisplay(t, 100, 100)
	must(t, d.Drag(t.Context(), image.Pt(90, 10), image.Pt(10, 50), "left"))
	want := []rdptest.Event{mouse(0x0800, 90, 10), mouse(0x9000, 90, 10)}
	for i := 1; i <= 8; i++ {
		want = append(want, mouse(0x0800, 90-10*i, 10+5*i))
	}
	want = append(want, mouse(0x1000, 10, 50))
	if got := drain(h.server(0)); !slices.Equal(got, want) {
		t.Errorf("sent %x\nwant %x", got, want)
	}
}

func TestCallersShareOneConnectionAndTheirInputDoesNotMix(t *testing.T) {
	d, h := newDisplay(t, 64, 64)
	var wg sync.WaitGroup
	for _, text := range []string{"aaaaa", "bbbbb"} {
		wg.Go(func() {
			if err := d.Type(t.Context(), text); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			for range 5 {
				if _, err := d.Screenshot(t.Context(), 0, nil); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if n := h.connections(); n != 1 {
		t.Errorf("%d connections", n)
	}
	var codes []int
	for _, e := range drain(h.server(0)) {
		if e.Flags == down {
			codes = append(codes, e.X)
		}
	}
	if len(codes) != 10 || len(slices.Compact(codes)) != 2 {
		t.Errorf("keys %x", codes)
	}
}

func TestADroppedConnectionIsMadeAgain(t *testing.T) {
	d, h := newDisplay(t, 64, 64)
	_, err := d.Screenshot(t.Context(), 32, nil)
	must(t, err)
	drop := func(s *rdptest.Server) {
		s.Close()
		for { // until the client has noticed
			if c, _ := d.use(nil); c == nil {
				return
			}
			d.release()
		}
	}
	drop(h.server(0))
	_, err = d.Screenshot(t.Context(), 32, nil)
	must(t, err)
	drop(h.server(1))
	must(t, d.Click(t.Context(), 31, 31, "", 1)) // of the screenshot before the drop
	if got := drain(h.server(2)); len(got) != 3 || got[0] != mouse(0x0800, 63, 63) {
		t.Errorf("sent %x", got)
	}
}

func TestADropReleasesWhatWasPressed(t *testing.T) {
	d, h := newDisplay(t, 64, 64)
	_, err := d.Screenshot(t.Context(), 0, nil)
	must(t, err)
	go func() {
		for e := range h.server(0).Events() {
			if e == key(0x1e, down) {
				h.server(0).Close()
				return
			}
		}
	}()
	if err := d.Key(t.Context(), "shift+a"); err == nil {
		t.Error("the drop was not reported")
	}
	// Without waiting for another call.
	if got := drainAll(h.server(1)); !slices.Equal(got, greeting()) {
		t.Errorf("after the drop %v", got)
	}
}

// With no display to connect to, the next call that finds one lets go first.
func TestWhatStaysPressedIsReleasedByTheNextCall(t *testing.T) {
	d, h := newDisplay(t, 64, 64)
	dropOn := func(server int, press rdptest.Event) {
		for e := range h.server(server).Events() {
			if e.Kind == press.Kind && e.Flags == press.Flags {
				h.mu.Lock()
				h.dialErr = errors.New("no display")
				h.servers[server].Close()
				h.mu.Unlock()
				return
			}
		}
	}
	back := func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.dialErr = nil
	}
	_, err := d.Screenshot(t.Context(), 0, nil)
	must(t, err)
	go dropOn(0, mouse(0x9000, 0, 0))
	if err := d.Drag(t.Context(), image.Pt(1, 1), image.Pt(9, 9), ""); err == nil {
		t.Error("the drop was not reported")
	}
	if !h.guest.Pressed() {
		t.Fatal("the button is not pressed")
	}
	back()
	_, err = d.Screenshot(t.Context(), 0, nil)
	must(t, err)
	if got := drain(h.server(1)); len(got) != 1 || got[0].Flags != 0x1000 || h.guest.Pressed() {
		t.Errorf("after the drop %x", got)
	}
	go dropOn(1, key(0x1e, down))
	if err := d.Key(t.Context(), "a"); err == nil {
		t.Error("the drop was not reported")
	}
	back()
	_, err = d.Screenshot(t.Context(), 0, nil) // enough by itself
	must(t, err)
	got := drainAll(h.server(2))
	if !slices.Equal(got, greeting()) || !slices.Contains(got, key(0x1e, up)) || !slices.Contains(got, key(0x53, up|0x100)) {
		t.Errorf("sent %x", got)
	}
}

func TestACancelledCallReleasesWhatItPressed(t *testing.T) {
	d, h := newDisplay(t, 64, 64)
	_, err := d.Screenshot(t.Context(), 0, nil)
	must(t, err)
	drain(h.server(0))
	ctx, cancel := context.WithCancel(t.Context())
	var got []rdptest.Event
	done := make(chan struct{})
	go func() {
		defer close(done)
		got = append(got, <-h.server(0).Events())
		cancel()
		got = append(got, drain(h.server(0))...)
	}()
	if err := d.Type(ctx, "aaaaaaaaaa"); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	<-done
	if !slices.Equal(got, []rdptest.Event{key(0x1e, down), key(0x1e, up)}) {
		t.Errorf("sent %v", got)
	}
}

func TestAnIdleConnectionIsClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, h := newDisplay(t, 64, 64)
		for range 5 {
			_, err := d.Screenshot(t.Context(), 0, nil)
			must(t, err)
			time.Sleep(idleTimeout - time.Second)
		}
		if h.connections() != 1 {
			t.Errorf("%d connections while in use", h.connections())
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		drain(h.server(0))
		if _, open := <-h.server(0).Events(); open {
			t.Error("the idle connection is still open")
		}
		_, err := d.Screenshot(t.Context(), 0, nil)
		must(t, err)
		if h.connections() != 2 {
			t.Errorf("%d connections", h.connections())
		}
	})
}

func TestASilentDisplayDoesNotHang(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		near, far := net.Pipe()
		defer far.Close()
		go func() { // takes everything and says nothing
			for b := make([]byte, 100); ; {
				if _, err := far.Read(b); err != nil {
					return
				}
			}
		}()
		d := new(Displays).Of("vm", func(context.Context) (net.Conn, error) { return near, nil })
		if _, err := d.Screenshot(t.Context(), 0, nil); err == nil || !strings.Contains(err.Error(), "did not answer in time") {
			t.Error(err)
		}
	})
}

func TestADisplayThatHangsUpAtOnce(t *testing.T) {
	d := new(Displays).Of("vm", func(context.Context) (net.Conn, error) {
		near, far := net.Pipe()
		go func() { far.Read(make([]byte, 100)); far.Close() }()
		return near, nil
	})
	if _, err := d.Screenshot(t.Context(), 0, nil); !errors.Is(err, ErrHungUp) {
		t.Error(err)
	}
}

func TestADragKeepsItsScreenshot(t *testing.T) {
	d, h := newDisplay(t, 100, 100)
	_, err := d.Screenshot(t.Context(), 0, nil)
	must(t, err)
	drain(h.server(0))
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() {
		<-h.server(0).Events() // the move to the start
		if _, err := d.Screenshot(t.Context(), 50, nil); err != nil {
			t.Error(err)
		}
	})
	must(t, d.Drag(t.Context(), image.Pt(10, 10), image.Pt(50, 50), ""))
	got := drain(h.server(0))
	if last := got[len(got)-1]; last != mouse(0x1000, 50, 50) {
		t.Errorf("the drag ends in %x", last)
	}
}

func TestSettleWaitsForTheReleaseAndStopsInput(t *testing.T) {
	h := &host{t: t, size: image.Pt(64, 64)}
	var all Displays
	d := all.Of("vm", h.dial)
	ctx, cancel := context.WithCancel(t.Context())
	_, err := d.Screenshot(ctx, 0, nil)
	must(t, err)
	defer h.server(0).Close()
	drain(h.server(0))
	done := make(chan error, 1)
	go func() { done <- d.Type(ctx, "aaaaaaaaaa") }()
	<-h.server(0).Events() // pressed
	cancel()
	all.Settle()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("still typing")
	}
	if got := drain(h.server(0)); !slices.Equal(got, []rdptest.Event{key(0x1e, up)}) {
		t.Errorf("sent %v", got)
	}
	short, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	if err := d.Key(short, "a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("input after Settle: %v", err)
	}
}

func TestAScreenshotCutShortIsTakenAgain(t *testing.T) {
	h := &host{t: t, size: image.Pt(64, 64)}
	first := true
	d := new(Displays).Of("vm", func(ctx context.Context) (net.Conn, error) {
		if !first {
			return h.dial(ctx)
		}
		first = false
		near, far := net.Pipe()
		go func() { // hangs up before it paints
			s, err := rdptest.Accept(far, nil, 64, 64)
			if err != nil {
				t.Error(err)
				return
			}
			for e := range s.Events() {
				if e == greeting()[len(allKeys)-1] {
					break
				}
			}
			time.Sleep(100 * time.Millisecond)
			s.Close()
		}()
		return near, nil
	})
	_, err := d.Screenshot(t.Context(), 0, nil)
	must(t, err)
	if h.connections() != 1 {
		t.Errorf("%d more connections", h.connections())
	}
	h.server(0).Close()
}

func TestAVMsNextRunGetsANewDisplay(t *testing.T) {
	h := &host{t: t, size: image.Pt(100, 100)}
	var all Displays
	old := all.Of("vm", h.dial)
	_, err := old.Screenshot(t.Context(), 50, nil)
	must(t, err)
	all.Forget("vm")
	all.Forget("vm")
	if _, open := <-h.server(0).Events(); open {
		for range h.server(0).Events() { // until it is closed
		}
	}
	if err := old.Key(t.Context(), "a"); !errors.Is(err, errGone) {
		t.Errorf("a call of the last run: %v", err)
	}
	d := all.Of("vm", h.dial)
	must(t, d.Move(t.Context(), 30, 30))
	defer d.client.Close()
	if got := drain(h.server(1)); h.connections() != 2 || !slices.Equal(got, []rdptest.Event{mouse(0x0800, 30, 30)}) {
		t.Errorf("sent %x", got)
	}
}

func TestTheMenuKeyIsNotReleasedUnasked(t *testing.T) {
	if len(allKeys) < 75 || slices.Contains(allKeys, named["menu"]) || !slices.Contains(allKeys, named["win"]) {
		t.Errorf("%d keys: %x", len(allKeys), allKeys)
	}
}

func TestAScreenshotHasThePointerUnlessAside(t *testing.T) {
	d, h := newDisplay(t, 200, 100)
	_, err := d.Screenshot(t.Context(), 0, nil)
	must(t, err)
	must(t, d.Move(t.Context(), 20, 30))
	red := color.RGBA{0xff, 0, 0, 0xff}
	must(t, h.server(0).Pointer(11, rdptest.Shape(32, 0, image.Point{}, 1, 1, []byte{0, 0, 0xff, 0xff}, []byte{0, 0})))
	at := func(how How) color.Color {
		shot, err := d.ScreenshotFor(t.Context(), 0, nil, how)
		must(t, err)
		return color.RGBAModel.Convert(decode(t, shot).At(20, 30))
	}
	for deadline := time.Now().Add(5 * time.Second); at(How{}) != red; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no pointer but %v", at(How{}))
		}
	}
	if got := at(How{Aside: true}); got != blue {
		t.Errorf("a frame for a viewer has %v where the pointer is", got)
	}
}
