// Package viewer is glov view without its window: it fetches a VM's screen
// from glovd, forwards input to it in order, keeps the guest's screen the size
// of the view, and recovers when the VM or glovd was away. It follows the
// macOS edition's viewer (Sources/GlovViewer).
package viewer

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/relay"
)

const (
	// callTimeout bounds each call: a new connection to the screen takes
	// glovd up to 20 s.
	callTimeout = 30 * time.Second
	// fitDelay is how long the view's size has to stay the same before the
	// guest is asked for it: resizing a window by hand gives many.
	fitDelay = 400 * time.Millisecond
	// logInterval is how often LogFPS prints.
	logInterval = 3 * time.Second
	// maxLogLines wait for a terminal that takes none, such as one where text
	// is being selected; further ones are dropped.
	maxLogLines = 8
	// maxPixels bounds the frame that is decoded.
	maxPixels = maxSide * maxSide
)

// Title is the window's.
func Title(vm, host string) string {
	if host != "" {
		vm += " @ " + host
	}
	return vm + " - glov"
}

// Hint tells the terminal how to end the viewer. The window opens in front, so
// a Ctrl+C meant for the terminal easily goes to the guest.
func Hint(vm, host string, readOnly bool) string {
	if host != "" {
		vm += " @ " + host
	}
	hint := "Viewing " + vm + ". To end, close the window or press Ctrl+C here"
	if !readOnly {
		hint += "; keys pressed in the window go to the VM"
	}
	return hint + "."
}

// Options are what New takes besides the connection.
type Options struct {
	VM       string
	ReadOnly bool
	// Local: glovd is on this PC, so pictures are sooner sent than compressed.
	Local bool
	// LogFPS prints frame rate, bandwidth and timing to Log every few seconds.
	LogFPS bool
	Log    io.Writer
	// Changed, if not nil, is called after View may have changed, on any goroutine.
	Changed func()
}

// PointerShape is what the guest's pointer looks like. Hot is the point of Image
// that points.
type PointerShape struct {
	Image *image.NRGBA
	Hot   image.Point
}

// View is what the window shows.
type View struct {
	// Frame is the latest, not to be changed, or nil before the first. Size is
	// the whole screen's.
	Frame *image.RGBA
	Size  image.Point
	// Pointer is the shape this PC's own pointer is to take over Frame, not to
	// be changed, or nil: then Frame may have the guest's.
	Pointer *PointerShape
	// Away: the VM or glovd is away; Frame is out of date.
	Away bool
	// Banner is what to tell the user, or empty.
	Banner string
	// Fits: the guest's screen follows the view, as it does while input is on.
	Fits bool
	// Fit is what the guest last made of the view's size.
	Fit Fit
	// ReadOnly: the user turned input off. Forwards: input may be sent, if not now
	// then once the VM is back.
	ReadOnly, Forwards bool
	// Ticket is what input made on this view belongs to. Live: input is taken now.
	Ticket Ticket
	Live   bool
}

// Fit is a size of the view and the screen size the guest switched to for it.
type Fit struct{ View, Screen image.Point }

// Viewer shows one VM. Its methods return at once and may be called on any goroutine.
type Viewer struct {
	// PointerAt, if set before Run, tells where in a view of what size this PC's
	// pointer is, if it is over the view and moves the guest's. Any goroutine calls it.
	PointerAt func() (at, view image.Point, ok bool)

	opt  Options
	conn Conn

	mu       sync.Mutex
	shown    View
	problem  string
	refused  bool // by glovd, for good
	paused   bool
	input    inputState
	queue    []queued
	moved    *queued            // the last pointer move that waits for the queue
	sending  bool               // the queue's former head is on its way
	recall   context.CancelFunc // of that
	size     image.Point
	fit      fitter
	stats    stats
	png      []byte      // of shown.Frame
	shape    api.Pointer // of shown.Pointer
	lines    chan string // for Log
	resumed  chan struct{}
	pending  chan struct{}
	fitAfter chan time.Duration
}

type queued struct {
	ticket Ticket
	op     Op
}

// stats are LogFPS's since it last printed.
type stats struct {
	since               time.Time
	frames, inputs      int
	bytes               int
	frameTime, sendTime time.Duration
}

// New makes a Viewer, which does nothing until Run.
func New(conn Conn, opt Options) *Viewer {
	return &Viewer{opt: opt, conn: conn, shown: View{ReadOnly: opt.ReadOnly},
		lines: make(chan string, maxLogLines), resumed: make(chan struct{}, 1), pending: make(chan struct{}, 1), fitAfter: make(chan time.Duration, 1)}
}

// Run fetches frames and sends input until ctx ends.
func (v *Viewer) Run(ctx context.Context) {
	v.mu.Lock()
	v.stats.since = time.Now()
	v.mu.Unlock()
	go v.logLoop(ctx) // not waited for: the terminal may take nothing
	var wg sync.WaitGroup
	wg.Go(func() { v.pollLoop(ctx) })
	wg.Go(func() { v.sendLoop(ctx) })
	wg.Go(func() { v.fitLoop(ctx) })
	wg.Wait()
}

func (v *Viewer) logLoop(ctx context.Context) {
	for {
		select {
		case line := <-v.lines:
			fmt.Fprintf(v.opt.Log, "viewer: %s\n", line)
		case <-ctx.Done():
			return
		}
	}
}

// logf writes a line to Log, if that takes any.
func (v *Viewer) logf(format string, args ...any) {
	select {
	case v.lines <- fmt.Sprintf(format, args...):
	default:
	}
}

// View returns what to show now.
func (v *Viewer) View() View {
	v.mu.Lock()
	defer v.mu.Unlock()
	s := v.shown
	s.Forwards = !s.ReadOnly && !v.refused
	s.Ticket, s.Live = v.ticket()
	s.Fits = s.Fits && !s.ReadOnly
	if !s.Live {
		s.Pointer = nil
	}
	switch {
	case v.problem != "":
		s.Banner = v.problem
	case v.refused:
		s.Banner = "Input refused: agent control is off for this VM (view only)"
	case s.ReadOnly:
		s.Banner = "Read-only: input is not forwarded"
	}
	return s
}

func (v *Viewer) changed() {
	if v.opt.Changed != nil {
		v.opt.Changed()
	}
}

// wake has the loop that waits on c look again.
func wake(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func (v *Viewer) call(ctx context.Context, on, method string, params, result any) (string, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, callTimeout, fmt.Errorf("glovd did not answer within %v", callTimeout))
	defer cancel()
	id, err := v.conn.Call(ctx, on, method, params, result)
	if err != nil && errors.Is(err, ctx.Err()) {
		err = context.Cause(ctx)
	}
	return id, err
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}

// SetPaused stops asking for frames, and the guest to fit its screen, while
// the window cannot be seen.
func (v *Viewer) SetPaused(paused bool) {
	v.mu.Lock()
	was := v.paused
	v.paused = paused
	v.mu.Unlock()
	if was && !paused {
		wake(v.resumed)
		v.scheduleFit(fitDelay)
	}
}

func (v *Viewer) isPaused() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.paused
}

func (v *Viewer) pollLoop(ctx context.Context) {
	failing := false
	for ctx.Err() == nil {
		if v.isPaused() {
			select {
			case <-v.resumed:
			case <-ctx.Done():
			}
			continue
		}
		start := time.Now()
		err := v.poll(ctx, start)
		if ctx.Err() != nil {
			return
		}
		if v.opt.LogFPS && failing != (err != nil) {
			if err != nil {
				v.logf("disconnected: %s", message(err))
			} else {
				v.logf("frame stream recovered")
			}
		}
		if failing = err != nil; failing {
			v.away(message(err))
		}
		v.changed()
		sleep(ctx, rest(failing, time.Since(start)))
	}
}

// poll fetches a frame and shows it.
func (v *Viewer) poll(ctx context.Context, start time.Time) error {
	// The guest's own pixels: the window scales them.
	width := maxSide
	var shot api.Screenshot
	params := api.ScreenshotParams{VM: v.opt.VM, MaxWidth: &width, Plain: v.opt.Local, Aside: true, SeparatePointer: v.leadsPointer()}
	connection, err := v.call(ctx, "", api.MethodScreenshot, params, &shot)
	if err != nil {
		return err
	}
	if shot.FrameWidth < 1 || shot.FrameHeight < 1 || shot.FrameWidth > maxSide || shot.FrameHeight > maxSide {
		return fmt.Errorf("a screen of %dx%d is not one to show", shot.FrameWidth, shot.FrameHeight)
	}
	v.mu.Lock()
	frame, same := v.shown.Frame, bytes.Equal(shot.PNG, v.png)
	v.mu.Unlock()
	if !same {
		if frame, err = decode(shot.PNG); err != nil {
			return fmt.Errorf("screenshot is not a PNG: %w", err)
		}
	}
	took := time.Since(start)

	v.mu.Lock()
	first := v.input.frameReceived(connection, shot.ConnectionID)
	v.shown.Frame, v.shown.Size, v.shown.Away = frame, image.Pt(shot.FrameWidth, shot.FrameHeight), false
	v.png, v.problem = shot.PNG, ""
	v.takePointer(shot.Pointer)
	line := ""
	if s := &v.stats; v.opt.LogFPS {
		s.frames++
		s.bytes += base64.StdEncoding.EncodedLen(len(shot.PNG))
		s.frameTime += took
		if since := time.Since(s.since); since >= logInterval {
			line = s.line(since, v.shown.Size)
			*s = stats{since: time.Now()}
		}
	}
	v.mu.Unlock()
	if line != "" {
		v.logf("%s", line)
	}
	if first {
		// The VM may have been started since, or come back at another size.
		go v.updateFitting(ctx)
	}
	return nil
}

// leadsPointer reports whether this PC's pointer leads the guest's now. Elsewhere
// the guest's own is to be seen, as when an agent moves it.
func (v *Viewer) leadsPointer() bool {
	s := v.View()
	if v.PointerAt == nil || !s.Live {
		return false
	}
	at, view, ok := v.PointerAt()
	if ok {
		_, ok = GuestPoint(at, view, s.Size, false)
	}
	return ok
}

// takePointer keeps shown.Pointer the same while p is.
func (v *Viewer) takePointer(p *api.Pointer) {
	if p == nil {
		v.shown.Pointer, v.shape = nil, api.Pointer{}
		return
	}
	if p.HotX == v.shape.HotX && p.HotY == v.shape.HotY && bytes.Equal(p.PNG, v.shape.PNG) {
		return
	}
	v.shown.Pointer, v.shape = decodePointer(*p), *p
}

// decodePointer returns nil for one unfit to be this PC's: a glovd, maybe on
// another host, must not cover the screen with one, or have it point elsewhere
// than where it shows. No guest's pointer on virtio-gpu is over 64 pixels.
func decodePointer(p api.Pointer) *PointerShape {
	const maxShape = 64
	c, err := png.DecodeConfig(bytes.NewReader(p.PNG))
	hot := image.Pt(p.HotX, p.HotY)
	if err != nil || c.Width > maxShape || c.Height > maxShape || !hot.In(image.Rect(0, 0, c.Width, c.Height)) {
		return nil
	}
	im, err := png.Decode(bytes.NewReader(p.PNG))
	if err != nil {
		return nil
	}
	shape := image.NewNRGBA(image.Rectangle{Max: im.Bounds().Size()})
	draw.Draw(shape, shape.Rect, im, im.Bounds().Min, draw.Src)
	return &PointerShape{Image: shape, Hot: hot}
}

func (s stats) line(since time.Duration, size image.Point) string {
	input := "n/a"
	if s.inputs > 0 {
		input = fmt.Sprintf("%.0f ms", 1000*s.sendTime.Seconds()/float64(s.inputs))
	}
	return fmt.Sprintf("%.1f fps, %.2f MiB/s frame payload, %.0f ms frame RTT, input RPC %s (%dx%d)",
		float64(s.frames)/since.Seconds(), float64(s.bytes)/since.Seconds()/(1<<20), 1000*s.frameTime.Seconds()/float64(s.frames), input, size.X, size.Y)
}

func decode(b []byte) (*image.RGBA, error) {
	c, err := png.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	if c.Width > maxPixels/max(c.Height, 1) {
		return nil, fmt.Errorf("%dx%d is too large", c.Width, c.Height)
	}
	im, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	if rgba, ok := im.(*image.RGBA); ok && rgba.Rect.Min == (image.Point{}) {
		return rgba, nil
	}
	rgba := image.NewRGBA(image.Rectangle{Max: im.Bounds().Size()})
	draw.Draw(rgba, rgba.Rect, im, im.Bounds().Min, draw.Src)
	return rgba, nil
}

// away shows why there are no frames, and drops the input that waits.
func (v *Viewer) away(problem string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.input.disconnected()
	v.shown.Away, v.problem = true, problem
}

// message is a failure as the window and the terminal tell it.
func message(err error) string {
	if e, ok := errors.AsType[*proto.Error](err); ok {
		return relay.Clean(e.Message)
	}
	return relay.Clean(err.Error())
}

// inputRefused reports a VM whose owner lets nothing control it.
func inputRefused(err error) bool { return strings.Contains(err.Error(), "agent control is disabled") }

func isStale(err error) bool {
	e, ok := errors.AsType[*proto.Error](err)
	return errors.Is(err, ErrStale) || ok && e.Code == api.CodeStaleInput
}

// SetReadOnly turns forwarding off or on, and with it fitting the guest's
// screen. Input that waits is dropped, here and in glovd.
func (v *Viewer) SetReadOnly(on bool) {
	v.mu.Lock()
	v.shown.ReadOnly = on
	// A new generation, on the same connection.
	v.input.generation++
	if v.sending && on {
		v.recall()
	}
	v.fit = fitter{} // the guest's screen may have another size by now
	v.mu.Unlock()
	v.scheduleFit(fitDelay)
	v.changed()
}

// ticket is what input made now belongs to; there is none while input is not
// forwarded.
func (v *Viewer) ticket() (Ticket, bool) {
	t, ok := v.input.ticket()
	t.size = v.shown.Size
	return t, ok && !v.shown.ReadOnly && !v.refused
}

// Forward queues op, made on the View that t is from, for the guest. While
// earlier input is still on its way a hint, such as a key that repeats, is
// dropped, but the last pointer move goes after it: the guest's pointer is to
// end up where the PC's is.
func (v *Viewer) Forward(t Ticket, op Op, hint bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.ticket(); !ok || !v.input.accepts(t) {
		return
	}
	if hint && (v.sending || len(v.queue) > 0) {
		if op.Method == api.MethodMove {
			v.moved = &queued{t, op}
		}
		return
	}
	if v.moved != nil {
		v.queue = append(v.queue, *v.moved)
		v.moved = nil
	}
	v.queue = append(v.queue, queued{t, op})
	wake(v.pending)
}

// next takes the queue's head, skipping input that is stale. SetReadOnly ends
// the context to send it with.
func (v *Viewer) next(ctx context.Context) (_ context.Context, q queued, ok bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sending = false
	if len(v.queue) == 0 && v.moved != nil {
		v.queue = append(v.queue, *v.moved)
		v.moved = nil
	}
	for len(v.queue) > 0 {
		q, v.queue = v.queue[0], v.queue[1:]
		if _, on := v.ticket(); on && v.input.accepts(q.ticket) {
			v.sending = true
			ctx, v.recall = context.WithCancel(ctx)
			return ctx, q, true
		}
	}
	return ctx, q, false
}

// sendLoop delivers input in order, one call at a time.
func (v *Viewer) sendLoop(ctx context.Context) {
	for ctx.Err() == nil {
		sendCtx, q, ok := v.next(ctx)
		if !ok {
			select {
			case <-v.pending:
			case <-ctx.Done():
			}
			continue
		}
		start := time.Now()
		_, err := v.call(sendCtx, q.ticket.connection, q.op.Method, q.op.params(v.opt.VM, q.ticket), nil)
		if ctx.Err() != nil {
			return
		}
		v.mu.Lock()
		v.recall()
		switch {
		case err == nil:
			v.stats.inputs++
			v.stats.sendTime += time.Since(start)
		case !v.input.accepts(q.ticket):
			// What went wrong is known, and may be over.
		case inputRefused(err):
			v.refused = true
		default:
			v.input.disconnected()
			if !isStale(err) { // else the next frame is the new connection's
				v.problem = message(err)
			}
		}
		v.mu.Unlock()
		if err != nil {
			v.changed()
		}
	}
}

// Resized tells the size of the view, in pixels.
func (v *Viewer) Resized(size image.Point) {
	v.mu.Lock()
	changed := v.size != size
	v.size = size
	v.mu.Unlock()
	if changed {
		v.scheduleFit(fitDelay)
	}
}

// updateFitting asks, on each new connection, whether the guest's screen can
// follow the view, and has it do so.
func (v *Viewer) updateFitting(ctx context.Context) {
	var info api.VMInfo
	if _, err := v.call(ctx, "", api.MethodVMStatus, api.VMParams{VM: v.opt.VM}, &info); err != nil {
		return
	}
	v.mu.Lock()
	v.shown.Fits, v.shown.Fit = info.ScreenFits, Fit{}
	v.fit = fitter{}
	v.mu.Unlock()
	v.changed()
	v.scheduleFit(fitDelay)
}

// scheduleFit has fitLoop fit the screen after d, instead of what was scheduled.
func (v *Viewer) scheduleFit(d time.Duration) {
	for {
		select {
		case v.fitAfter <- d:
			return
		case <-v.fitAfter:
		}
	}
}

func (v *Viewer) fitLoop(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case d := <-v.fitAfter:
			timer.Reset(d)
		case <-timer.C:
			if retry := v.fitScreen(ctx); retry > 0 {
				timer.Reset(retry)
			}
		case <-ctx.Done():
			return
		}
	}
}

// fitScreen asks for the view's size, and returns when to ask again if that
// failed.
func (v *Viewer) fitScreen(ctx context.Context) (retry time.Duration) {
	v.mu.Lock()
	want, ok := image.Point{}, false
	if v.input.connected && v.shown.Fits && !v.paused && !v.shown.ReadOnly { // else the next connection, SetPaused or SetReadOnly asks
		want, ok = v.fit.request(v.size)
	}
	v.mu.Unlock()
	if !ok {
		return 0
	}
	var got api.ScreenSize
	_, err := v.call(ctx, "", api.MethodScreenFit, api.ScreenFitParams{VM: v.opt.VM, Width: want.X, Height: want.Y}, &got)
	if ctx.Err() != nil {
		return 0
	}
	first := false
	v.mu.Lock()
	if err == nil {
		v.fit.succeeded()
		v.shown.Fit = Fit{want, image.Pt(got.Width, got.Height)}
	} else {
		retry, first = v.fit.failed()
	}
	v.mu.Unlock()
	v.changed()
	if first {
		v.logf("cannot fit the guest's screen to %dx%d, retrying: %s", want.X, want.Y, message(err))
	}
	return retry
}
