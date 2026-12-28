// Package display takes screenshots of a running VM and sends it keyboard
// and pointer input, over one RDP connection per VM that all callers share.
// It is opened when it is needed and closed when it has not been for a while.
// Coordinates and keys follow the macOS edition's Console.
package display

import (
	"context"
	"errors"
	"fmt"
	"image"
	"log/slog"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/rdp"
)

// ErrHungUp reports a display that ended the connection at once, as one does
// that found no certificate for this host when its VM started.
var ErrHungUp = errors.New("the VM's display hung up at once")

const (
	// DefaultWidth is how wide a screenshot is at most unless asked.
	DefaultWidth = 1280
	// idleTimeout is how long an unused connection is kept. A new one puts the
	// pointer in the middle of the screen, which closes what hovering opened,
	// so it is longer than an agent takes between two calls.
	idleTimeout = 10 * time.Minute
	// connectTimeout bounds connecting, also to a display that accepts and
	// then says nothing.
	connectTimeout = 10 * time.Second
	// paintTimeout bounds waiting for a new connection's first full screen.
	paintTimeout = 10 * time.Second

	keyHold   = 20 * time.Millisecond
	typePause = 80 * time.Millisecond // Windows 11 Notepad loses keys and shifts at 40
	dragSteps = 8
	dragPause = 10 * time.Millisecond

	maxClicks = 100
	maxScroll = 1000
)

// Displays holds the VMs' displays by VM ID. The zero value has none.
type Displays struct{ vms sync.Map }

// Of is the display of the VM with ID id, which dial connects to.
func (d *Displays) Of(id string, dial func(context.Context) (net.Conn, error)) *Display {
	v, _ := d.vms.LoadOrStore(id, &Display{id: id, dial: dial, connecting: make(chan struct{}, 1), inputting: make(chan struct{}, 1)})
	return v.(*Display)
}

// Forget drops the display of a VM that stopped, with the scale of its latest
// screenshot. Calls still using it fail rather than connect to the VM's next
// run, which gets a new Display.
func (d *Displays) Forget(id string) {
	v, ok := d.vms.LoadAndDelete(id)
	if !ok {
		return
	}
	old := v.(*Display)
	old.mu.Lock()
	defer old.mu.Unlock()
	old.gone = true
	if old.idle != nil {
		old.idle.Stop()
	}
	if old.client != nil {
		old.client.Close()
	}
}

// Settle returns once no display holds a key or button down, and lets no
// input follow: for a glovd that ends, after it cancelled its calls.
func (d *Displays) Settle() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, v := range d.vms.Range {
		if lock(ctx, v.(*Display).inputting) != nil {
			return
		}
	}
}

// Display is one VM's. Its methods may run concurrently: input is taken one
// call at a time, so that two callers' keys never mix.
type Display struct {
	id   string
	dial func(context.Context) (net.Conn, error)

	connecting chan struct{} // held while connecting
	inputting  chan struct{} // held during a call's input

	mu     sync.Mutex
	gone   bool // see Forget
	client *rdp.Client
	users  int
	idle   *time.Timer
	frame  image.Point // of the latest screenshot
}

// release lets go of a key or a button.
type release func(context.Context, *rdp.Client) error

func lock(ctx context.Context, l chan struct{}) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// with calls f with the VM's connection, made first if there is none or it
// has ended.
func (d *Display) with(ctx context.Context, f func(*rdp.Client) error) error {
	c, err := d.acquire(ctx)
	if err != nil {
		return err
	}
	defer d.release()
	return f(c)
}

var errGone = errors.New("the VM stopped")

// use is the live connection with one more user, or nil. It takes c, a new
// one, for the VM's.
func (d *Display) use(c *rdp.Client) (*rdp.Client, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.gone {
		return nil, errGone
	}
	if c != nil {
		d.client = c
	}
	if d.client == nil || d.client.Err() != nil {
		return nil, nil
	}
	d.users++
	if d.idle != nil {
		d.idle.Stop()
	}
	return d.client, nil
}

func (d *Display) acquire(ctx context.Context) (*rdp.Client, error) {
	if err := lock(ctx, d.connecting); err != nil {
		return nil, err
	}
	defer func() { <-d.connecting }()
	if c, err := d.use(nil); c != nil || err != nil {
		return c, err
	}
	ctx, cancel := context.WithTimeoutCause(ctx, connectTimeout, errors.New("the VM's display did not answer in time"))
	defer cancel()
	conn, err := d.dial(ctx)
	if err != nil {
		return nil, cause(ctx, err)
	}
	c, err := rdp.Dial(ctx, conn, allKeys...)
	if errors.Is(err, rdp.ErrRefused) {
		return nil, ErrHungUp
	}
	if err != nil {
		return nil, fmt.Errorf("connect to the VM's display: %w", cause(ctx, err))
	}
	slog.Info("display connected", "vm", d.id)
	go func() {
		<-c.Done()
		slog.Info("display connection ended", "vm", d.id, "reason", c.Err())
	}()
	used, err := d.use(c)
	if err != nil {
		c.Close()
		return nil, err
	}
	if used == nil {
		return nil, fmt.Errorf("the VM's display: %w", c.Err())
	}
	return used, nil
}

// cause is why ctx ended, if that is what err reports.
func cause(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}

func (d *Display) release() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.users--
	if d.users > 0 {
		return
	}
	d.idle = time.AfterFunc(idleTimeout, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.users == 0 && d.client != nil {
			d.client.Close()
			d.client = nil
		}
	})
}

// Screenshot takes a picture of the screen at most maxWidth wide (0 for
// DefaultWidth), or of a region of it.
func (d *Display) Screenshot(ctx context.Context, maxWidth int, region *Rect) (Shot, error) {
	return d.ScreenshotFor(ctx, maxWidth, region, How{})
}

// How a screenshot is taken, for a program that shows every frame.
type How struct {
	// Plain leaves out compression, which takes most of the time.
	Plain bool
	// Aside keeps the coordinates of input without a frame (see InFrame) those of
	// the screenshot before, and leaves the guest's pointer out: whoever shows
	// every frame has a pointer over them.
	Aside bool
}

// ScreenshotFor is Screenshot, taken as how says.
func (d *Display) ScreenshotFor(ctx context.Context, maxWidth int, region *Rect, how How) (Shot, error) {
	if maxWidth < 0 {
		return Shot{}, proto.Errorf(proto.CodeInvalidParams, "maxWidth must be positive")
	}
	if maxWidth == 0 {
		maxWidth = DefaultWidth
	}
	var screen *image.RGBA
	var connection string
	take := func(c *rdp.Client) (err error) {
		ctx, cancel := context.WithTimeoutCause(ctx, paintTimeout, errors.New("the VM's display sent no picture in time"))
		defer cancel()
		connection = c.ID
		screen, err = c.Frame(ctx)
		if err == nil && !how.Aside {
			c.DrawPointer(screen)
		}
		return cause(ctx, err)
	}
	err := d.with(ctx, func(c *rdp.Client) error {
		err := take(c)
		if err != nil && c.Err() != nil {
			return errDropped
		}
		return err
	})
	if err == errDropped {
		err = d.with(ctx, take)
	}
	if err != nil {
		return Shot{}, fmt.Errorf("screenshot failed: %w", err)
	}
	shot, err := shoot(screen, maxWidth, region, how.Plain)
	if err != nil {
		return Shot{}, err
	}
	shot.Connection = connection
	if !how.Aside {
		d.mu.Lock()
		d.frame = shot.Frame
		d.mu.Unlock()
	}
	return shot, nil
}

var errDropped = errors.New("the connection to the VM's display ended")

type (
	checkKey struct{}
	frameKey struct{}
)

// InFrame has the input calls made with the returned context take their
// coordinates for pixels of a screenshot whose Frame was frame, instead of the
// latest one's.
func InFrame(ctx context.Context, frame image.Point) context.Context {
	return context.WithValue(ctx, frameKey{}, frame)
}

// Check says whether input may go to a connection to the display, by its name,
// whose screen has this size now.
type Check func(connection string, size image.Point) error

// Checked has the input calls made with the returned context ask check once
// their turn has come, and again before each move and press. They fail with its
// error if nothing was pressed yet.
func Checked(ctx context.Context, check Check) context.Context {
	return context.WithValue(ctx, checkKey{}, check)
}

// input runs f as the only one sending input.
func (d *Display) input(ctx context.Context, f func(*pointer) error) error {
	if err := lock(ctx, d.inputting); err != nil {
		return err
	}
	defer func() { <-d.inputting }()
	return d.with(ctx, func(c *rdp.Client) error {
		p := &pointer{ctx: ctx, d: d, c: c}
		p.frame, _ = ctx.Value(frameKey{}).(image.Point)
		p.check, _ = ctx.Value(checkKey{}).(Check)
		_, err := p.ready()
		if err == nil {
			err = f(p)
		}
		switch {
		case err == nil || ctx.Err() != nil:
			return err
		case p.refused != nil && !p.pressed:
			return p.refused
		case p.refused != nil: // without its code, which says that nothing was sent
			return fmt.Errorf("the input arrived in part: %v", err)
		}
		return fmt.Errorf("the input may have arrived in part, take a screenshot to see: %w", err)
	})
}

// letGo releases what a call pressed, last first, also when the call was
// cancelled. If this connection cannot, a new one does as it starts (see
// rdp.Dial): at once, or when the next call makes it.
func (d *Display) letGo(ctx context.Context, c *rdp.Client, pressed []release) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), connectTimeout)
	defer cancel()
	for _, release := range slices.Backward(pressed) {
		if err := release(ctx, c); err != nil {
			d.drop(c)
			d.with(ctx, func(*rdp.Client) error { return nil })
			return err
		}
	}
	return nil
}

// drop closes c and has the next call connect anew.
func (d *Display) drop(c *rdp.Client) {
	c.Close()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.client == c {
		d.client = nil
	}
}

func sleep(ctx context.Context, t time.Duration) error {
	select {
	case <-time.After(t):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// chord presses keys together and lets go of them.
func (d *Display) chord(ctx context.Context, c *rdp.Client, keys []rdp.Key) error {
	var pressed []release
	var err error
	for _, k := range keys {
		// Counted as pressed also if sending it failed: it may have arrived.
		pressed = append(pressed, func(ctx context.Context, c *rdp.Client) error { return c.Key(ctx, k, false) })
		if err = c.Key(ctx, k, true); err != nil {
			break
		}
	}
	if err == nil {
		err = sleep(ctx, keyHold)
	}
	return errors.Join(err, d.letGo(ctx, c, pressed))
}

// Type types text; characters that cannot be typed fail it before any key.
func (d *Display) Type(ctx context.Context, text string) error {
	keys, err := textKeys(text)
	if err != nil {
		return err
	}
	return d.input(ctx, func(p *pointer) error {
		for _, k := range keys {
			if err := d.chord(ctx, p.c, k); err != nil {
				return err
			}
			if err := sleep(ctx, typePause); err != nil {
				return err
			}
		}
		return nil
	})
}

// Key presses a key or chord such as "enter" or "ctrl+alt+delete".
func (d *Display) Key(ctx context.Context, chord string) error {
	keys, err := chordKeys(chord)
	if err != nil {
		return err
	}
	return d.input(ctx, func(p *pointer) error { return d.chord(ctx, p.c, keys) })
}

// pointer is the pointer during one call.
type pointer struct {
	ctx context.Context
	d   *Display
	c   *rdp.Client
	// frame is the screenshot the call's coordinates are of: InFrame's, or the
	// latest when it first moves, whatever others take meanwhile.
	frame image.Point
	check Check // or nil
	// refused is check's error, pressed whether a button was pressed before.
	refused error
	pressed bool
}

// ready waits until the display takes input, which it does not while the
// screen changes its size, and returns the size, if check lets the call go on.
func (p *pointer) ready() (image.Point, error) {
	size, err := p.c.SizeNow(p.ctx)
	if err == nil && p.check != nil {
		p.refused = p.check(p.c.ID, size)
		err = p.refused
	}
	return size, err
}

// move moves to pixel x, y of the latest screenshot, or of a default one if
// there is none yet.
func (p *pointer) move(x, y int) error {
	if p.frame.X == 0 {
		p.d.mu.Lock()
		p.frame = p.d.frame
		p.d.mu.Unlock()
	}
	if p.frame.X == 0 {
		shot, err := p.d.Screenshot(p.ctx, 0, nil)
		if err != nil {
			return err
		}
		p.frame = shot.Frame
	}
	size, err := p.ready()
	if err != nil {
		return err
	}
	return p.c.Move(p.ctx, image.Pt(onScreen(x, p.frame.X, size.X), onScreen(y, p.frame.Y, size.Y)))
}

// onScreen is the screen's pixel at the middle of a frame's pixel at, or the
// nearest there is.
func onScreen(at, frame, screen int) int {
	v := (float64(at) + 0.5) / float64(frame) * float64(screen)
	return int(min(max(v, 0), float64(screen-1)))
}

// hold keeps button b pressed while f runs.
func (p *pointer) hold(b rdp.Button, f func() error) error {
	if _, err := p.ready(); err != nil {
		return err
	}
	p.pressed = true
	err := p.c.Press(p.ctx, b, true)
	if err == nil {
		err = f()
	}
	return errors.Join(err, p.d.letGo(p.ctx, p.c, []release{
		func(ctx context.Context, c *rdp.Client) error { return c.Press(ctx, b, false) }}))
}

func button(name string) (rdp.Button, error) {
	switch name {
	case "", "left":
		return rdp.Left, nil
	case "right":
		return rdp.Right, nil
	case "middle":
		return rdp.Middle, nil
	}
	return 0, proto.Errorf(proto.CodeInvalidParams, "unknown button %q: left, right or middle", name)
}

// Move moves the pointer to pixel x, y of the latest screenshot.
func (d *Display) Move(ctx context.Context, x, y int) error {
	return d.input(ctx, func(p *pointer) error { return p.move(x, y) })
}

// Click clicks count times at x, y.
func (d *Display) Click(ctx context.Context, x, y int, buttonName string, count int) error {
	b, err := button(buttonName)
	if err != nil {
		return err
	}
	if count < 1 || count > maxClicks {
		return proto.Errorf(proto.CodeInvalidParams, "count must be 1 to %d", maxClicks)
	}
	return d.input(ctx, func(p *pointer) error {
		if err := p.move(x, y); err != nil {
			return err
		}
		for range count {
			if err := p.hold(b, func() error { return nil }); err != nil {
				return err
			}
		}
		return nil
	})
}

// Drag presses a button at one place and lets go of it at another.
func (d *Display) Drag(ctx context.Context, from, to image.Point, buttonName string) error {
	b, err := button(buttonName)
	if err != nil {
		return err
	}
	return d.input(ctx, func(p *pointer) error {
		if err := p.move(from.X, from.Y); err != nil {
			return err
		}
		return p.hold(b, func() error {
			by := to.Sub(from)
			for i := 1; i <= dragSteps; i++ {
				at := from.Add(by.Mul(i).Div(dragSteps))
				if err := p.move(at.X, at.Y); err != nil {
					return err
				}
				if err := sleep(ctx, dragPause); err != nil {
					return err
				}
			}
			return nil
		})
	})
}

// Scroll turns the wheel by notches at x, y: down for a positive dy, right
// for a positive dx.
func (d *Display) Scroll(ctx context.Context, x, y, dx, dy int) error {
	for _, n := range []int{dx, dy} {
		if n < -maxScroll || n > maxScroll {
			return proto.Errorf(proto.CodeInvalidParams, "dx and dy must be -%d to %d", maxScroll, maxScroll)
		}
	}
	return d.input(ctx, func(p *pointer) error {
		if err := p.move(x, y); err != nil {
			return err
		}
		for range max(dy, -dy) {
			if err := p.c.Wheel(ctx, false, dy > 0); err != nil {
				return err
			}
		}
		for range max(dx, -dx) {
			if err := p.c.Wheel(ctx, true, dx > 0); err != nil {
				return err
			}
		}
		return nil
	})
}
