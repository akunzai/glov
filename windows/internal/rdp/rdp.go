// Package rdp is a small RDP client without a window, for the display a VM's
// worker process serves on a named pipe: it keeps the VM's screen and sends
// it keyboard and pointer input. It speaks only what that server needs, and
// takes everything the server sends as hostile.
// Reference: https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpbcgr
package rdp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"net"
	"sync"
	"time"
	"uuid"
)

// ErrRefused reports a server that hung up on the client's first packet, as
// one does that found no certificate for the host.
var ErrRefused = errors.New("the display hung up at once")

// readyDelay is how long after a session starts input is held back: a VM's
// display drops what comes in the first milliseconds.
const readyDelay = 100 * time.Millisecond

const (
	// writeTimeout bounds sending one message to a server that stopped
	// reading.
	writeTimeout = 10 * time.Second
	// sessionTimeout bounds waiting for a session, of which the server may
	// end one and never start the next.
	sessionTimeout = 10 * time.Second
	// buttonDoubt is how long after a button event a session's end may mean
	// that the event was lost: the client learns of the end only once it has read
	// what the server sent before. firstDoubt is that for what a new connection
	// releases, shorter since a screen often changes its size right then.
	buttonDoubt = time.Second
	firstDoubt  = 300 * time.Millisecond
)

var errButtonLost = errors.New("the screen changed its size right after a button event, which may have been lost")

// Client is one connection to a display. Its methods may run concurrently.
type Client struct {
	// ID names this connection, unlike any other.
	ID string

	conn net.Conn
	r    *bufio.Reader

	screen screen
	cursor cursor
	share  uint32 // of the read loop, and of senders once active
	user   int    // the MCS user and I/O channels
	io     int
	frags  []byte // a fast-path update received in part

	mu  sync.Mutex // held while sending: packets are encrypted in order
	sec *security

	ptrMu sync.Mutex
	ptr   image.Point

	keys []Key // to release as each session starts

	stateMu sync.Mutex
	active  chan struct{} // closed while the server takes input
	ready   *time.Timer   // releases everything, then closes active
	greeted bool          // of the read loop: the first session has started
	settled bool          // everything was released once
	info    uint32        // the server's last error info
	held    Button        // the buttons pressed on this connection
	doubt   time.Time     // until then, a session's end fails the connection
	err     error
	done    chan struct{}
}

// Dial connects over conn, which the Client owns from then on, and returns
// once the server takes input. As each session starts (the first, and one
// after the screen changed its size) it lets go of the pointer buttons and of
// keys: the server does not when a connection drops, and a release sent while
// no session runs is lost.
func Dial(ctx context.Context, conn net.Conn, keys ...Key) (*Client, error) {
	c := &Client{ID: uuid.New().String(), conn: conn, r: bufio.NewReaderSize(conn, 1<<16), keys: keys, active: make(chan struct{}), done: make(chan struct{})}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	err := c.connect()
	if err == nil {
		go c.run()
		err = c.awaitActive(ctx)
	}
	if err != nil {
		conn.Close()
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("RDP: %w", err)
	}
	return c, nil
}

// Close ends the connection.
func (c *Client) Close() error { return c.conn.Close() }

// Done is closed once the connection has ended; Err then says why.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err is what ended the connection, or nil while it is up.
func (c *Client) Err() error {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.err
}

// run reads from the server until the connection ends.
func (c *Client) run() {
	err := c.receive()
	if c.info != 0 {
		err = fmt.Errorf("%w (error info 0x%x)", err, c.info)
	}
	c.fail(err)
	close(c.done)
}

// fail ends the connection for err, unless it has failed already.
func (c *Client) fail(err error) {
	c.stateMu.Lock()
	if c.err == nil {
		c.err = err
	}
	c.stateMu.Unlock()
	c.conn.Close()
}

func (c *Client) awaitActive(ctx context.Context) error {
	c.stateMu.Lock()
	active := c.active
	c.stateMu.Unlock()
	select {
	case <-active:
		return nil
	case <-c.done:
		return c.Err()
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(sessionTimeout):
		err := errors.New("the display started no session in time")
		c.fail(err)
		return err
	}
}

// started has everything released and then input accepted after readyDelay.
func (c *Client) started() {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.ready != nil {
		return
	}
	active := c.active
	c.ready = time.AfterFunc(readyDelay, func() {
		if c.releaseAll() == nil { // else the connection has failed
			close(active)
		}
	})
}

// stopped holds input back until started is called again. It fails after a
// button event that may have been lost: the server then has the button as this
// connection left it, ignores another release, and the guest goes on seeing it
// pressed. Only a new connection can let go of it (see buttons). A key's release
// is taken however often it is sent, so releaseAll makes up for a lost one.
func (c *Client) stopped() error {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if time.Now().Before(c.doubt) {
		return errButtonLost
	}
	if c.ready == nil {
		return nil
	}
	if !c.ready.Stop() {
		c.active = make(chan struct{})
	}
	c.ready = nil
	return nil
}

func (c *Client) releaseAll() error {
	for _, k := range c.keys {
		if err := c.sendKey(k, false); err != nil {
			return err
		}
	}
	c.stateMu.Lock()
	if c.held != 0 {
		c.held, c.doubt = 0, time.Now().Add(buttonDoubt)
	} else if !c.settled {
		c.doubt = time.Now().Add(firstDoubt)
	}
	c.settled = true
	c.stateMu.Unlock()
	return c.buttons(false)
}

// buttons presses all pointer buttons, or releases them, where the pointer
// is. A VM's display counts presses over all its connections, so one left by
// a connection that dropped keeps the button down in the guest, and takes
// releases only of buttons pressed on the same connection. Presses sent while
// no session runs are such, yet are not counted: the releases that follow
// take the count down, and do nothing if it is 0.
func (c *Client) buttons(down bool) error {
	flags := 0
	if down {
		flags = mouseDown
	}
	for _, b := range []Button{Left, Right, Middle} {
		p := c.pointer()
		if err := c.sendInput(eventMouse, int(b)|flags, p.X, p.Y); err != nil {
			return err
		}
	}
	return nil
}

// pointer is where the pointer is, on a screen that may have shrunk.
func (c *Client) pointer() image.Point {
	c.ptrMu.Lock()
	defer c.ptrMu.Unlock()
	size := c.screen.size()
	return image.Pt(min(c.ptr.X, size.X-1), min(c.ptr.Y, size.Y-1))
}

// Frame returns a copy of the screen, which lacks the pointer (see
// DrawPointer), waiting while the server still paints it for the first time or
// at a new size.
func (c *Client) Frame(ctx context.Context) (*image.RGBA, error) {
	if err := c.awaitActive(ctx); err != nil {
		return nil, err
	}
	for {
		if err := c.Err(); err != nil {
			return nil, err // what was painted before may be long out of date
		}
		if f := c.screen.frame(); f != nil {
			return f, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.done:
			return nil, c.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// SizeNow waits until the server takes input, and returns the screen's size then.
func (c *Client) SizeNow(ctx context.Context) (image.Point, error) {
	if err := c.awaitActive(ctx); err != nil {
		return image.Point{}, err
	}
	return c.Size(), nil
}

// Size is the screen's size in pixels.
func (c *Client) Size() image.Point { return c.screen.size() }

// Button is a pointer button.
type Button int

// The buttons, by their flags in a pointer event.
const (
	Left   Button = 0x1000
	Right  Button = 0x2000
	Middle Button = 0x4000
)

// Event types and flags (MS-RDPBCGR 2.2.8.1.1.3.1.1).
const (
	eventKey   = 0x0004
	eventMouse = 0x8001

	keyExtended = 0x0100
	keyUp       = 0xc000 // down before, and released

	mouseMove     = 0x0800
	mouseDown     = 0x8000
	mouseWheel    = 0x0200
	mouseHWheel   = 0x0400
	mouseRotation = 0x01ff // a signed 9-bit number
	wheelNotch    = 120
)

// Move moves the pointer to pixel p of the screen.
func (c *Client) Move(ctx context.Context, p image.Point) error {
	if p == (image.Point{}) {
		p.Y = 1 // a VM's display leaves the pointer where it is for 0, 0
	}
	c.ptrMu.Lock()
	c.ptr = p
	c.ptrMu.Unlock()
	return c.mouse(ctx, mouseMove)
}

// Press presses or releases a button where the pointer is.
func (c *Client) Press(ctx context.Context, b Button, down bool) error {
	flags := int(b)
	if down {
		flags |= mouseDown
	}
	for {
		if err := c.awaitActive(ctx); err != nil {
			return err
		}
		if c.pressing(b, down) {
			break
		}
	}
	p := c.pointer()
	return c.sendInput(eventMouse, flags, p.X, p.Y)
}

// pressing records a button event about to be sent, unless the session has
// stopped: so stopped sees every one sent before it.
func (c *Client) pressing(b Button, down bool) bool {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	select {
	case <-c.active:
	default:
		return false
	}
	c.held &^= b
	if down {
		c.held |= b
	}
	c.doubt = time.Now().Add(buttonDoubt)
	return true
}

// Wheel turns the wheel by one notch: down or up, or with horizontal right
// or left.
func (c *Client) Wheel(ctx context.Context, horizontal, forward bool) error {
	flags, turn := mouseWheel, wheelNotch
	if horizontal {
		flags = mouseHWheel
	}
	if horizontal != forward { // a wheel's positive turn is up, or right
		turn = -turn
	}
	return c.mouse(ctx, flags|turn&mouseRotation)
}

func (c *Client) mouse(ctx context.Context, flags int) error {
	if err := c.awaitActive(ctx); err != nil {
		return err
	}
	p := c.pointer()
	return c.sendInput(eventMouse, flags, p.X, p.Y)
}

// Key is a key by its scan code (set 1), plus Extended for those with the
// prefix E0.
type Key int

// Extended marks a key whose scan code has the prefix E0.
const Extended Key = 0x100

// Key presses or releases k.
func (c *Client) Key(ctx context.Context, k Key, down bool) error {
	if err := c.awaitActive(ctx); err != nil {
		return err
	}
	return c.sendKey(k, down)
}

func (c *Client) sendKey(k Key, down bool) error {
	flags := int(k & keyExtended)
	if !down {
		flags |= keyUp
	}
	return c.sendInput(eventKey, flags, int(k&^Extended), 0)
}

func (c *Client) sendInput(kind int, params ...int) error {
	return c.sendData(dataInput, *new(writer).le16(1, 0).le32(0).le16(kind).le16(params...))
}

// receive handles what the server sends until the connection fails.
func (c *Client) receive() error {
	for {
		fast, p, err := c.read()
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = errors.New("the display closed the connection")
			}
			return err
		}
		if fast {
			err = c.fastPath(p)
		} else {
			err = c.slowPath(p)
		}
		if err != nil {
			return err
		}
	}
}

// read returns the next packet without its transport headers: a fast-path
// update, decrypted, or else an MCS message.
func (c *Client) read() (fast bool, p []byte, err error) {
	const tpkt = 3
	head, err := c.r.Peek(4)
	if err != nil {
		return false, nil, err
	}
	n, skip := int(be.Uint16(head[2:])), 4
	fast = head[0] != tpkt
	if fast {
		n, skip = int(head[1]), 2
		if n&0x80 != 0 {
			n, skip = n&0x7f<<8|int(head[2]), 3
		}
	}
	if n < skip {
		return false, nil, fmt.Errorf("%w: a packet of %d bytes", errMalformed, n)
	}
	p = make([]byte, n)
	if _, err := io.ReadFull(c.r, p); err != nil {
		return false, nil, err
	}
	first := p[0]
	p = p[skip:]
	if !fast {
		return false, p, nil
	}
	if first&3 != 0 {
		return false, nil, fmt.Errorf("%w: neither a fast-path nor a slow-path packet", errMalformed)
	}
	const encrypted = 0x80
	if first&encrypted != 0 {
		p, err = c.decrypt(p)
	}
	return true, p, err
}

// decrypt opens a packet, whose signature proves nothing (see security).
func (c *Client) decrypt(p []byte) ([]byte, error) {
	const signature = 8
	if len(p) < signature || c.sec == nil {
		return nil, fmt.Errorf("%w: an encrypted packet", errMalformed)
	}
	p = p[signature:]
	c.sec.dec.xor(p)
	return p, nil
}

// maxUpdate bounds an update sent in fragments; connect announces it.
const maxUpdate = 4 << 20

// fastPath handles the updates in one packet (MS-RDPBCGR 2.2.9.1.2).
func (c *Client) fastPath(p []byte) error {
	const (
		bitmaps = 1

		single = 0
		last   = 1
		first  = 2
		next   = 3
	)
	r := &reader{b: p}
	for len(r.b) > 0 {
		head := r.u8()
		if head>>6 == 2 && r.u8()&compressedData != 0 {
			return errCompressed
		}
		data := r.take(r.le16())
		if r.short {
			return fmt.Errorf("%w: a short update", errMalformed)
		}
		switch head >> 4 & 3 {
		case single:
			c.frags = nil
		case first:
			c.frags = append([]byte(nil), data...)
			continue
		case next, last:
			if len(c.frags)+len(data) > maxUpdate {
				return fmt.Errorf("%w: an update over %d bytes", errMalformed, maxUpdate)
			}
			c.frags = append(c.frags, data...)
			if head>>4&3 == next {
				continue
			}
			data, c.frags = c.frags, nil
		}
		var err error
		if kind := head & 0x0f; kind == bitmaps {
			err = c.screen.update(data)
		} else {
			err = c.cursor.update(kind, data)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Flags of the security header (MS-RDPBCGR 2.2.8.1.1.2.1).
const (
	secExchange  = 0x0001
	secEncrypted = 0x0008
	secInfo      = 0x0040
	secLicence   = 0x0080
)

// slowPath handles one MCS message.
func (c *Client) slowPath(p []byte) error {
	r := &reader{b: p}
	r.take(3) // the X.224 data header
	const (
		disconnect = 8
		data       = 26
	)
	switch kind := r.u8() >> 2; {
	case r.short:
		return errMalformed
	case kind == disconnect:
		return errors.New("the display ended the connection")
	case kind != data:
		return nil
	}
	r.take(2) // from
	channel := r.be16()
	r.take(1) // priority
	r = &reader{b: r.take(r.perLength()), short: r.short}
	flags := r.le16()
	r.take(2)
	if r.short {
		return fmt.Errorf("%w: a short message", errMalformed)
	}
	p = r.b
	if flags&secEncrypted != 0 {
		var err error
		if p, err = c.decrypt(p); err != nil {
			return err
		}
	}
	if channel != c.io || flags&secLicence != 0 {
		return nil // a VM's display needs no licence, and says so
	}
	return c.shareMessages(p)
}

// Kinds of messages (MS-RDPBCGR 2.2.8.1.1.1.1 and 2.2.8.1.1.1.2).
const (
	shareDemandActive  = 1
	shareConfirmActive = 3
	shareDeactivate    = 6
	shareData          = 7
	shareVersion       = 0x10

	dataUpdate      = 0x02
	dataControl     = 0x14
	dataInput       = 0x1c
	dataSynchronize = 0x1f
	dataFontList    = 0x27
	dataFontMap     = 0x28
	dataErrorInfo   = 0x2f

	compressedData = 0x20
)

var errCompressed = errors.New("compressed data, which the client did not ask for")

func (c *Client) shareMessages(p []byte) error {
	for len(p) > 0 {
		r := &reader{b: p}
		n, kind := r.le16(), r.le16()&0x0f
		const flow = 0x8000
		if n == flow {
			return nil // a flow message, alone in its packet and long obsolete
		}
		if r.short || n < 6 || n > len(p) {
			return fmt.Errorf("%w: a message of %d bytes in %d", errMalformed, n, len(p))
		}
		body := p[min(6, n):n]
		p = p[n:]
		var err error
		switch kind {
		case shareDemandActive:
			err = c.activate(body)
		case shareDeactivate:
			err = c.stopped() // the screen's size changes: shareDemandActive follows
		case shareData:
			err = c.dataMessage(body)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) dataMessage(p []byte) error {
	r := &reader{b: p}
	r.take(8) // share, stream, length
	kind, compression := r.u8(), r.u8()
	r.take(2)
	if r.short {
		return fmt.Errorf("%w: a short data message", errMalformed)
	}
	if compression&compressedData != 0 {
		return errCompressed
	}
	switch kind {
	case dataUpdate:
		return c.screen.update(r.b)
	case dataFontMap:
		c.started()
	case dataErrorInfo:
		info := r.le32()
		c.stateMu.Lock()
		c.info = info
		c.stateMu.Unlock()
	}
	return nil
}
