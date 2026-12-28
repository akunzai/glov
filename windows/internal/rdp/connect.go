package rdp

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"io"
	"slices"
	"time"
)

// connect runs the connection sequence (MS-RDPBCGR 1.3.1.1) up to the
// client's information; the server then sends its capabilities, which
// activate answers.
func (c *Client) connect() error {
	// X.224 connection request, asking for no security protocol but RDP's own:
	// the server refuses TLS.
	if err := c.send([]byte{14, 0xe0, 0, 0, 0, 0, 0, 1, 0, 8, 0, 0, 0, 0, 0}); err != nil {
		return err
	}
	p, err := c.reply()
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return ErrRefused
	}
	if err != nil {
		return err
	}
	const confirm, failure = 0xd0, 3
	if len(p) < 2 || p[1] != confirm || (len(p) > 7 && p[7] == failure) {
		return errors.New("the display refused to negotiate")
	}

	if err := c.sendMCS(connectInitial()); err != nil {
		return err
	}
	if p, err = c.reply(); err != nil {
		return err
	}
	random, err := c.connectResponse(p)
	if err != nil {
		return err
	}

	// Erect domain, attach user, and join the user's and the I/O channel.
	if err := errors.Join(c.sendMCS([]byte{4, 1, 0, 1, 0}), c.sendMCS([]byte{0x28})); err != nil {
		return err
	}
	const attachConfirm, joinConfirm = 0x2e, 0x3e
	r, err := c.confirm(attachConfirm)
	if err != nil {
		return err
	}
	if c.user = r.be16() + firstUser; r.short {
		return fmt.Errorf("%w: a user without a channel", errMalformed)
	}
	for _, channel := range []int{c.user, c.io} {
		if err := c.sendMCS(*new(writer).bytes(0x38).be16(c.user - firstUser).be16(channel)); err != nil {
			return err
		}
		if _, err := c.confirm(joinConfirm); err != nil {
			return err
		}
	}

	if err := c.sendSecure(secExchange, *new(writer).le32(uint32(len(random))).bytes(random...)); err != nil {
		return err
	}
	// No name, password or program: the VM's own screen is what is shown.
	const mouse, noCtrlAltDel, unicode, maximize, notify, windowsKey = 0x1, 0x2, 0x10, 0x20, 0x40, 0x100
	info := new(writer).le32(0, mouse|noCtrlAltDel|unicode|maximize|notify|windowsKey).le16(0, 0, 0, 0, 0).zero(5 * 2)
	info.le16(2, 2, 0, 2, 0).zero(172).le32(0, 0).le16(0)
	return c.sendSecure(secInfo, *info)
}

const firstUser = 1001 // the base of MCS user channels

// connectInitial is the MCS connect request with the client's settings
// (MS-RDPBCGR 2.2.1.3).
func connectInitial() []byte {
	const (
		core, secure, network, cluster = 0xC001, 0xC002, 0xC003, 0xC004

		rdp5       = 0x00080004
		colour8    = 0xCA01
		sasDel     = 0xAA03
		usEnglish  = 0x409
		want32bpp  = 0x0002
		errorInfo  = 0x0001
		rc4128     = 2
		redirectV4 = 0x0d
	)
	d := new(writer)
	// The size is a request; the server answers with the VM's.
	d.le16(core, 216).le32(rdp5).le16(1280, 800, colour8, sasDel).le32(usEnglish, 2600).zero(32).le32(4, 0, 12).zero(64)
	d.le16(colour8, 1).le32(0).le16(24, 0x0f, errorInfo|want32bpp).zero(64).bytes(0, 0).le32(0)
	d.le16(cluster, 12).le32(redirectV4, 0)
	d.le16(secure, 12).le32(rc4128, 0)
	d.le16(network, 8).le32(0) // no channels: no clipboard, sound or drives

	g := new(writer).bytes(0, 5, 0, 0x14, 0x7c, 0, 1).be16(len(*d) + 14 | 0x8000)
	g.bytes(0, 8, 0, 0x10, 0, 1, 0xc0, 0, 'D', 'u', 'c', 'a').be16(len(*d) | 0x8000).bytes(*d...)

	domain := func(vs ...int) []byte {
		w := new(writer)
		for _, v := range vs {
			w.bytes(2, 3, byte(v>>16), byte(v>>8), byte(v))
		}
		return ber([]byte{0x30}, *w)
	}
	m := new(writer).bytes(4, 1, 1, 4, 1, 1, 1, 1, 0xff)
	m.bytes(domain(34, 2, 0, 1, 0, 1, 65535, 2)...)
	m.bytes(domain(1, 1, 1, 1, 0, 1, 1056, 2)...)
	m.bytes(domain(65535, 64535, 65535, 1, 0, 1, 65535, 2)...)
	m.bytes(ber([]byte{4}, *g)...)
	return ber([]byte{0x7f, 0x65}, *m)
}

// connectResponse reads the server's settings: the I/O channel, and the key
// material, from which it makes the session's keys. It returns the client's
// random, encrypted.
func (c *Client) connectResponse(p []byte) (random []byte, err error) {
	// The GCC user data after the server's key "McDn"; what precedes it says
	// nothing a client could act on.
	_, p, ok := bytes.Cut(p, []byte("McDn"))
	if !ok {
		return nil, errors.New("the display refused to connect")
	}
	r := &reader{b: p}
	r.perLength()
	const secure, network = 0x0C02, 0x0C03
	for len(r.b) >= 4 {
		kind, n := r.le16(), r.le16()
		b := &reader{b: r.take(n - 4), short: r.short}
		switch kind {
		case network:
			c.io = b.le16()
		case secure:
			const rc4128 = 2
			if method := b.le32(); method != rc4128 {
				return nil, fmt.Errorf("encryption method %d, not 128-bit RC4", method)
			}
			b.le32() // the level
			randomLen, certLen := b.le32(), b.le32()
			serverRandom, cert := b.take(int(randomLen)), b.take(int(certLen))
			if b.short {
				break
			}
			if c.sec, random, err = exchange(serverRandom, cert); err != nil {
				return nil, err
			}
		}
		if b.short {
			return nil, fmt.Errorf("%w: the server's settings", errMalformed)
		}
	}
	if c.io == 0 || c.sec == nil {
		return nil, fmt.Errorf("%w: incomplete server settings", errMalformed)
	}
	return random, nil
}

// reply reads the next packet of the connection sequence.
func (c *Client) reply() ([]byte, error) {
	fast, p, err := c.read()
	if err == nil && fast {
		err = fmt.Errorf("%w: an update before the connection is up", errMalformed)
	}
	return p, err
}

// confirm reads an MCS confirmation of the kind and returns what follows its
// result.
func (c *Client) confirm(kind int) (*reader, error) {
	p, err := c.reply()
	if err != nil {
		return nil, err
	}
	r := &reader{b: p}
	r.take(3)
	if got, result := r.u8(), r.u8(); r.short || got&^1 != kind&^1 || result != 0 {
		return nil, fmt.Errorf("the display refused a channel (0x%x, %d)", got, result)
	}
	return r, nil
}

// capability is one capability set.
func capability(kind int, body *writer) []byte {
	return *new(writer).le16(kind, len(*body)+4).bytes(*body...)
}

// activate answers the server's capabilities, which hold the screen's size,
// with the client's, and starts the session (MS-RDPBCGR 1.3.1.1, "Capabilities
// Exchange" and "Connection Finalization"). It runs again when the screen's
// size changes.
func (c *Client) activate(p []byte) error {
	r := &reader{b: p}
	share := r.le32()
	source := r.le16()
	r.take(2)
	r.take(source)
	count := r.le16()
	r.take(2)
	const bitmap = 2
	var w, h int
	for range count {
		kind, n := r.le16(), r.le16()
		b := &reader{b: r.take(n - 4)}
		if r.short {
			break
		}
		if kind == bitmap {
			b.take(8)
			w, h = b.le16(), b.le16()
		}
	}
	if r.short {
		return fmt.Errorf("%w: the server's capabilities", errMalformed)
	}
	if err := c.screen.resize(w, h); err != nil {
		return err
	}
	c.mu.Lock()
	c.share = share
	c.mu.Unlock()

	w16 := func(vs ...int) *writer { return new(writer).le16(vs...) }
	caps := [][]byte{
		capability(1, w16(1, 3, 0x200, 0, 0, 0x0405, 0, 0, 0).bytes(1, 1)), // general: fast-path output
		capability(bitmap, w16(32, 1, 1, 1, w, h, 0, 1, 1).bytes(0, 8).le16(1, 0)),
		capability(3, new(writer).zero(16).le32(0).le16(1, 20, 0, 1, 0, 0x0a).zero(32).le16(0, 0).le32(0, 0x38400).le16(0, 0, 0, 0)), // no drawing orders: bitmaps only

		capability(8, w16(1, cursorCache, cursorCache)),               // pointer
		capability(13, w16(0x0115, 0).le32(0x409, 4, 0, 12).zero(64)), // input: scan codes, both wheels
		capability(15, new(writer).le32(0)),
		capability(16, new(writer).zero(48)),
		capability(20, new(writer).le32(0)),
		capability(9, w16(0, 0)),
		capability(14, w16(1, 0)),
		capability(0x1a, new(writer).le32(maxUpdate)),
	}
	all := slices.Concat(caps...)
	const originator = 0x3ea
	name := "glov\x00"
	confirm := new(writer).le32(share).le16(originator, len(name), len(all)+4).bytes([]byte(name)...).le16(len(caps), 0).bytes(all...)
	const cooperate, request = 4, 1
	err := errors.Join(
		c.sendShare(shareConfirmActive, *confirm),
		c.sendData(dataSynchronize, *w16(1, originator)),
		c.sendData(dataControl, *w16(cooperate, 0).le32(0)),
		c.sendData(dataControl, *w16(request, 0).le32(0)),
	)
	if !c.greeted { // the display puts a new connection's pointer there
		c.greeted = true
		c.ptrMu.Lock()
		c.ptr = image.Pt(w, h).Div(2)
		c.ptrMu.Unlock()
		// Before the font list, which starts the session. Not again when the
		// screen's size changed: on a connection the display knows already, the
		// guest then took no more clicks until the VM was stopped.
		if err == nil {
			err = c.buttons(true)
		}
	}
	if err != nil {
		return err
	}
	return c.sendData(dataFontList, *w16(0, 0, 3, 50))
}

// send writes one packet.
func (c *Client) send(p []byte) error {
	c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, err := c.conn.Write(*new(writer).bytes(3, 0).be16(len(p) + 4).bytes(p...))
	if err != nil {
		// The server would take what follows for the rest of this packet, or
		// decrypt it with the wrong part of the key stream.
		c.fail(fmt.Errorf("send to the display: %w", err))
		return c.Err() // which may be an earlier failure, and why this one
	}
	return nil
}

func (c *Client) sendMCS(p []byte) error { return c.send(append([]byte{2, 0xf0, 0x80}, p...)) }

// sendSecure sends p to the I/O channel, encrypted unless it is the message
// that carries the key.
func (c *Client) sendSecure(flags int, p []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sendLocked(flags, p)
}

func (c *Client) sendLocked(flags int, p []byte) error {
	if flags&secExchange == 0 {
		p = c.sec.seal(p)
		flags |= secEncrypted
	}
	w := new(writer).bytes(0x64).be16(c.user - firstUser).be16(c.io).bytes(0x70).be16(len(p) + 4 | 0x8000)
	return c.sendMCS(*w.le16(flags, 0).bytes(p...))
}

func (c *Client) sendShare(kind int, p []byte) error {
	return c.sendSecure(0, *new(writer).le16(len(p)+6, kind|shareVersion, c.user).bytes(p...))
}

func (c *Client) sendData(kind byte, p []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := new(writer).le32(c.share).bytes(0, 1).le16(len(p)+4).bytes(kind, 0).le16(0).bytes(p...)
	return c.sendLocked(0, *new(writer).le16(len(*d)+6, shareData|shareVersion, c.user).bytes(*d...))
}
