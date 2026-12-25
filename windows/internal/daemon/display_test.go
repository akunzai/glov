package daemon

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math/rand/v2"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/rdp/rdptest"
	"github.com/akunzai/glov/windows/internal/store"
	"github.com/akunzai/glov/windows/internal/vmrun"
)

func displayCalls(vm string) map[string]any {
	return map[string]any{
		api.MethodScreenshot: api.ScreenshotParams{VM: vm},
		api.MethodClick:      api.ClickParams{VM: vm},
		api.MethodMove:       api.ClickParams{VM: vm},
		api.MethodDrag:       api.DragParams{VM: vm},
		api.MethodType:       api.TypeParams{VM: vm, Text: "a"},
		api.MethodKey:        api.KeyParams{VM: vm, Key: "a"},
		api.MethodScroll:     api.ScrollParams{VM: vm, DY: 1},
	}
}

func runningWindows(t *testing.T) *winHost {
	t.Helper()
	h := installedWindows(t)
	if err := h.call(api.MethodVMStart, api.VMParams{VM: "win"}, nil); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestDisplay(t *testing.T) {
	h := runningWindows(t)
	servers := make(chan *rdptest.Server, 1)
	h.display = func() (net.Conn, error) {
		near, far := net.Pipe()
		go func() {
			s, err := rdptest.Accept(far, nil, 1280, 800)
			if err != nil {
				t.Error(err)
				return
			}
			// Noise: the PNG is over the Guest Service's 1 MiB frames.
			for y := 0; y < 800; y += 32 {
				for x := 0; x < 1280; x += 64 {
					px := make([]byte, 64*32*4)
					for i := range px {
						px[i] = byte(rand.Uint32())
					}
					s.Update(rdptest.Bitmap(image.Rect(x, y, x+64, y+32), 64, 32, 32, 0, px))
				}
			}
			servers <- s
		}()
		return near, nil
	}
	var shot api.Screenshot
	if err := h.call(api.MethodScreenshot, api.ScreenshotParams{VM: "win"}, &shot); err != nil {
		t.Fatal(err)
	}
	im, err := png.Decode(bytes.NewReader(shot.PNG))
	if err != nil {
		t.Fatal(err)
	}
	if im.Bounds().Dx() != 1280 || shot.Width != 1280 || shot.Height != 800 || shot.FrameWidth != 1280 || shot.FrameHeight != 800 || len(shot.PNG) < 1<<20 {
		t.Errorf("%v, %d bytes, %dx%d of %dx%d", im.Bounds(), len(shot.PNG), shot.Width, shot.Height, shot.FrameWidth, shot.FrameHeight)
	}
	if color.RGBAModel.Convert(im.At(0, 0)) == color.RGBAModel.Convert(im.At(640, 400)) {
		t.Error("the noise is not there")
	}
	for method, p := range displayCalls("win") {
		if method == api.MethodScreenshot {
			continue
		}
		var done api.Done
		if err := h.call(method, p, &done); err != nil || !done.OK {
			t.Errorf("%s = %+v, %v", method, done, err)
		}
	}
	(<-servers).Close()
}

func TestDisplayRefusals(t *testing.T) {
	h := runningWindows(t)
	refused := func(vm, want string) {
		t.Helper()
		for method, p := range displayCalls(vm) {
			if err := h.call(method, p, nil); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s of %s: %v, want %q", method, vm, err, want)
			}
		}
	}
	refused("dev", "VM dev runs Linux and has no screen: see its console with glov vm console dev")
	h.display = func() (net.Conn, error) { return nil, vmrun.ErrNoDisplay }
	refused("win", "started without a display, by an older glov-broker: glov vm stop win, then glov vm start win; if this repeats, glov host install-broker from an elevated shell")
	h.display = func() (net.Conn, error) {
		near, far := net.Pipe()
		go func() { far.Read(make([]byte, 64)); far.Close() }()
		return near, nil
	}
	refused("win", "hung up at once, as it does without a fitting certificate")
	if err := h.call(api.MethodVMStop, api.StopParams{VM: "win", Force: true}, nil); err != nil {
		t.Fatal(err)
	}
	refused("win", "VM win is not running: glov vm start win")
}

func TestDisplayParamsThatAreMissing(t *testing.T) {
	h := runningWindows(t)
	h.display = func() (net.Conn, error) { t.Error("connected"); return nil, vmrun.ErrNoDisplay }
	for _, c := range []struct{ method, params, missing string }{
		{api.MethodScreenshot, `{}`, "vm"},
		{api.MethodScreenshot, `{"vm":"win","region":{"x":1,"y":1,"width":5}}`, "height"},
		{api.MethodClick, `{"vm":"win"}`, "x"},
		{api.MethodClick, `{"vm":"win","x":0}`, "y"},
		{api.MethodMove, `{"vm":"win","x":null,"y":0}`, "x"},
		{api.MethodDrag, `{"vm":"win","fromX":0,"fromY":0,"toX":0}`, "toY"},
		{api.MethodType, `{"vm":"win"}`, "text"},
		{api.MethodKey, `{"vm":"win"}`, "key"},
		{api.MethodScroll, `{"vm":"win","y":1,"dy":1}`, "x"},
	} {
		err := h.call(c.method, jsontext.Value(c.params), nil)
		e, ok := errors.AsType[*proto.Error](err)
		if want := "missing parameter '" + c.missing + "'"; !ok || e.Code != proto.CodeInvalidParams || e.Message != want {
			t.Errorf("%s %s: %v, want %s", c.method, c.params, err, want)
		}
	}
	if err := h.call(api.MethodClick, nil, nil); err == nil || !strings.Contains(err.Error(), "missing parameter 'vm'") {
		t.Errorf("without params: %v", err)
	}
}

// painted serves a gray 100x100 screen.
func painted(t *testing.T, servers chan<- *rdptest.Server) func() (net.Conn, error) {
	return func() (net.Conn, error) {
		near, far := net.Pipe()
		go func() {
			s, err := rdptest.Accept(far, nil, 100, 100)
			if err != nil {
				t.Error(err)
				return
			}
			s.Paint(image.Rect(0, 0, 100, 100), color.RGBA{9, 9, 9, 0})
			servers <- s
		}()
		return near, nil
	}
}

func TestARestartForgetsTheScreenshotsScale(t *testing.T) {
	h := runningWindows(t)
	servers := make(chan *rdptest.Server, 2)
	h.display = painted(t, servers)
	width := 50
	if err := h.call(api.MethodScreenshot, api.ScreenshotParams{VM: "win", MaxWidth: &width}, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.call(api.MethodVMStop, api.StopParams{VM: "win", Force: true}, nil); err != nil {
		t.Fatal(err)
	}
	for range (<-servers).Events() { // until glovd hung up
	}
	if err := h.call(api.MethodVMStart, api.VMParams{VM: "win"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.call(api.MethodMove, api.ClickParams{VM: "win", X: 30, Y: 30}, nil); err != nil {
		t.Fatal(err)
	}
	s := <-servers
	defer s.Close()
	for e := range s.Events() {
		if e.Kind != 4 {
			if e.X != 30 || e.Y != 30 {
				t.Errorf("moved to %d,%d", e.X, e.Y)
			}
			break
		}
	}
}

func TestInputForAnEarlierConnectionIsRefused(t *testing.T) {
	h := runningWindows(t)
	servers := make(chan *rdptest.Server, 2)
	h.display = painted(t, servers)
	shoot := func() string {
		t.Helper()
		var shot api.Screenshot
		if err := h.call(api.MethodScreenshot, api.ScreenshotParams{VM: "win"}, &shot); err != nil || shot.ConnectionID == "" {
			t.Fatalf("connection %q, %v", shot.ConnectionID, err)
		}
		return shot.ConnectionID
	}
	inputs := func(id string) map[string]any {
		return map[string]any{
			api.MethodClick:  api.ClickParams{VM: "win", ConnectionID: id},
			api.MethodMove:   api.ClickParams{VM: "win", ConnectionID: id},
			api.MethodDrag:   api.DragParams{VM: "win", ConnectionID: id},
			api.MethodType:   api.TypeParams{VM: "win", Text: "a", ConnectionID: id},
			api.MethodKey:    api.KeyParams{VM: "win", Key: "a", ConnectionID: id},
			api.MethodScroll: api.ScrollParams{VM: "win", DY: 1, ConnectionID: id},
		}
	}
	first := shoot()
	if again := shoot(); again != first {
		t.Errorf("the connection was %s and is %s", first, again)
	}
	for method, p := range inputs(first) {
		if err := h.call(method, p, nil); err != nil {
			t.Errorf("%s: %v", method, err)
		}
	}
	refused := func(id, why string) {
		t.Helper()
		for method, p := range inputs(id) {
			err := h.call(method, p, nil)
			if e, ok := errors.AsType[*proto.Error](err); !ok || e.Code != api.CodeStaleInput {
				t.Errorf("%s after %s: %v", method, why, err)
			}
		}
	}
	h.mu.Lock()
	h.guestSilent = true // unresponsive for a while
	h.mu.Unlock()
	if again := shoot(); again != first {
		t.Errorf("the connection was %s and is %s for a Guest Service that is only slow", first, again)
	}
	h.mu.Lock()
	h.guestSilent = false
	h.ends++ // the guest restarted by itself
	h.mu.Unlock()
	refused(first, "a restart of the guest")
	second := shoot()
	(<-servers).Close()
	for shoot() == second { // until glovd noticed
		time.Sleep(time.Millisecond)
	}
	refused(second, "a new connection to the display")
	(<-servers).Close()
}

func TestAScreenshotAsideAndPlain(t *testing.T) {
	h := runningWindows(t)
	servers := make(chan *rdptest.Server, 1)
	h.display = painted(t, servers) // 100x100
	width := 50
	var mine, viewers api.Screenshot
	if err := h.call(api.MethodScreenshot, api.ScreenshotParams{VM: "win", MaxWidth: &width}, &mine); err != nil {
		t.Fatal(err)
	}
	width = 8192
	if err := h.call(api.MethodScreenshot, api.ScreenshotParams{VM: "win", MaxWidth: &width, Aside: true, Plain: true}, &viewers); err != nil {
		t.Fatal(err)
	}
	if viewers.FrameWidth != 100 || len(viewers.PNG) < 100*100*3 {
		t.Errorf("%d wide, %d bytes: scaled or compressed", viewers.FrameWidth, len(viewers.PNG))
	}
	if err := h.call(api.MethodMove, api.ClickParams{VM: "win", X: 10, Y: 20}, nil); err != nil {
		t.Fatal(err)
	}
	stale := h.call(api.MethodMove, api.ClickParams{VM: "win", X: 10, Y: 20, FrameWidth: 50, FrameHeight: 50, ConnectionID: viewers.ConnectionID}, nil)
	if e, ok := errors.AsType[*proto.Error](stale); !ok || e.Code != api.CodeStaleInput {
		t.Errorf("input on a screen of another size: %v", stale)
	}
	s := <-servers
	defer s.Close()
	for e := range s.Events() {
		if e.Kind != 4 {
			if e.X != 21 || e.Y != 41 {
				t.Errorf("moved to %d,%d, want 21,41", e.X, e.Y)
			}
			break
		}
	}
}

func TestInputNamesItsFrame(t *testing.T) {
	h := runningWindows(t)
	servers := make(chan *rdptest.Server, 1)
	h.display = painted(t, servers)
	if err := h.call(api.MethodMove, api.ClickParams{VM: "win", X: 10, Y: 20, FrameWidth: 50, FrameHeight: 50}, nil); err != nil {
		t.Fatal(err)
	}
	s := <-servers
	defer s.Close()
	for e := range s.Events() {
		if e.Kind != 4 {
			if e.X != 21 || e.Y != 41 {
				t.Errorf("moved to %d,%d, want 21,41", e.X, e.Y)
			}
			break
		}
	}
}

func TestScreenFit(t *testing.T) {
	h := runningWindows(t)
	h.mode = api.ScreenSize{Width: 1440, Height: 900}
	var got api.ScreenSize
	if err := h.call(api.MethodScreenFit, api.ScreenFitParams{VM: "win", Width: 1500, Height: 9999}, &got); err != nil || got != h.mode {
		t.Errorf("%+v, %v", got, err)
	}
	if want := (api.ScreenSize{Width: 1500, Height: 8192}); len(h.fitted) != 1 || h.fitted[0] != want {
		t.Errorf("asked the guest for %+v, want %+v", h.fitted, want)
	}
	fits := func(vm string) bool {
		t.Helper()
		var info api.VMInfo
		if err := h.call(api.MethodVMStatus, api.VMParams{VM: vm}, &info); err != nil {
			t.Fatal(err)
		}
		return info.ScreenFits
	}
	if !fits("win") || fits("dev") {
		t.Errorf("screenFits: win %v, dev %v", fits("win"), fits("dev"))
	}
	for _, c := range []struct {
		p    api.ScreenFitParams
		want string
	}{
		{api.ScreenFitParams{VM: "win", Width: 319, Height: 800}, "each at least 320"},
		{api.ScreenFitParams{VM: "dev", Width: 800, Height: 800}, "VM dev runs Linux and has no screen"},
	} {
		if err := h.call(api.MethodScreenFit, c.p, nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.p, err, c.want)
		}
	}
	refused := func(why, want string) {
		t.Helper()
		if err := h.call(api.MethodScreenFit, api.ScreenFitParams{VM: "win", Width: 800, Height: 800}, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", why, err, want)
		}
	}
	h.noFit = proto.Errorf(proto.CodeNoMethod, "method not found")
	refused("an old Guest Service", "too old for resizing the screen: glov vm guest update win")
	r := h.record(t, "win")
	r.Install = &store.Install{}
	if err := h.st.Save(r); err != nil {
		t.Fatal(err)
	}
	refused("Setup", "still being installed")
	r.Install = nil
	if err := h.st.Save(r); err != nil {
		t.Fatal(err)
	}
	if err := h.call(api.MethodVMStop, api.StopParams{VM: "win", Force: true}, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.call(api.MethodScreenFit, api.ScreenFitParams{VM: "win", Width: 800, Height: 800}, nil); err == nil || !strings.Contains(err.Error(), "is not running") {
		t.Errorf("of a stopped VM: %v", err)
	}
	if fits("win") {
		t.Error("the screen of a stopped VM fits")
	}
}

// slowConn takes a while to send once slow is set.
type slowConn struct {
	net.Conn
	slow *atomic.Bool
}

func (c slowConn) Write(p []byte) (int, error) {
	if c.slow.Load() {
		time.Sleep(200 * time.Millisecond)
	}
	return c.Conn.Write(p)
}

func TestServeEndsWithNothingPressed(t *testing.T) {
	var d *Daemon
	f, call := lifecycle(t, func(c *Daemon) { d = c })
	servers := make(chan *rdptest.Server, 1)
	var slow atomic.Bool
	display := painted(t, servers)
	f.display = func() (net.Conn, error) {
		c, err := display()
		return slowConn{c, &slow}, err
	}
	if err := d.Store.Create(store.Record{Name: "win", ID: "9f1c2a9e-0c5d-4b8e-9a3f-1d2e3f4a5b6c", Owner: testOwner, OS: api.Windows, Provisioned: true}); err != nil {
		t.Fatal(err)
	}
	if err := call(api.MethodVMStart, api.VMParams{VM: "win"}, nil); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan struct{})
	go func() { defer close(served); d.Serve(ctx, ln) }()
	c, err := dial(t, ln.Addr().String(), testOwner)
	if err != nil {
		t.Fatal(err)
	}
	go c.Call(t.Context(), api.MethodType, api.TypeParams{VM: "win", Text: "aaaaaaaaaa"}, nil)
	s := <-servers
	defer s.Close()
	pressed := rdptest.Event{Kind: 4, X: 0x1e}
	for e := range s.Events() {
		if e == pressed {
			break
		}
	}
	slow.Store(true)
	cancel()
	<-served
	// What glovd sent before Serve returned: its process ends now.
	select {
	case e := <-s.Events():
		if e != (rdptest.Event{Kind: 4, Flags: 0xc000, X: 0x1e}) {
			t.Errorf("sent %x", e)
		}
	case <-time.After(20 * time.Millisecond):
		t.Error("the key is still down")
	}
}
