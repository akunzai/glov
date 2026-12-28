// Package rdptest is a stand-in for the RDP server of a VM's display, for
// tests: it runs the connection sequence, paints what a test asks for and
// records the input it gets. Its security is written from MS-RDPBCGR 5.3, not
// shared with the client's.
package rdptest

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"crypto/rand"
	"crypto/rc4"
	"crypto/rsa"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"math/big"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

var (
	le = binary.LittleEndian
	be = binary.BigEndian
)

const (
	user    = 1007
	channel = 1003
)

// Server is one connection's server side.
type Server struct {
	conn net.Conn
	r    *bufio.Reader

	mu      sync.Mutex // held while sending
	out, in *cipher
	events  chan Event

	guest   *Guest
	pressed map[int]bool              // buttons, as this connection has them
	early   map[int]bool              // those pressed while no session ran, after the first
	ready   atomic.Pointer[time.Time] // when input is no longer dropped; nil without a session
	greeted atomic.Bool               // a session has run
}

// Guest is what outlives a connection: how often each pointer button is
// pressed, by its flag. A display counts that over all connections, and does
// not release what a connection leaves behind. A button pressed between two
// sessions of a connection and released in the next one is dead from then on.
type Guest struct {
	mu      sync.Mutex
	presses map[int]int
	dead    map[int]bool
}

// Pressed reports whether the guest sees any button down.
func (g *Guest) Pressed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, n := range g.presses {
		if n > 0 {
			return true
		}
	}
	return false
}

// deaf is how long after a session's start input is dropped.
const deaf = 5 * time.Millisecond

// Event is an input event: a key's (Kind 4) flags and scan code, or a
// pointer's (Kind 0x8001) flags and position.
type Event struct{ Kind, Flags, X, Y int }

// key is the server's, made once.
var key = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		panic(err)
	}
	return k
})

// Accept runs the connection sequence on conn with a w x h screen, of which
// nothing is painted yet, and then takes the client's input for guest (nil
// for a new one) until the connection ends.
func Accept(conn net.Conn, guest *Guest, w, h int) (*Server, error) {
	if guest == nil {
		guest = &Guest{}
	}
	s := &Server{conn: conn, r: bufio.NewReader(conn), events: make(chan Event, 1024), guest: guest, pressed: map[int]bool{}, early: map[int]bool{}}
	if err := s.accept(w, h); err != nil {
		conn.Close()
		return nil, fmt.Errorf("rdptest: %w", err)
	}
	go s.receive()
	return s, nil
}

// Events is the client's input as far as the guest notices it; it is closed once the connection ends.
func (s *Server) Events() <-chan Event { return s.events }

// Close ends the connection.
func (s *Server) Close() error { return s.conn.Close() }

func (s *Server) accept(w, h int) error {
	if _, err := s.packet(); err != nil { // connection request
		return err
	}
	if err := s.raw([]byte{14, 0xd0, 0, 0, 0, 0, 0, 2, 0, 8, 0, 0, 0, 0, 0}); err != nil {
		return err
	}
	if p, err := s.packet(); err != nil || !bytes.Contains(p, []byte("Duca")) {
		return fmt.Errorf("connect initial: %w", err)
	}
	random := make([]byte, 32)
	rand.Read(random)
	if err := s.mcs(connectResponse(random)); err != nil {
		return err
	}
	for i, answer := range [][]byte{nil, {0x2e, 0, 0, user - 1001}, {0x3e, 0}, {0x3e, 0}} {
		if _, err := s.packet(); err != nil {
			return fmt.Errorf("channel message %d: %w", i, err)
		}
		if answer != nil {
			if err := s.mcs(answer); err != nil {
				return err
			}
		}
	}
	p, err := s.message()
	if err != nil {
		return err
	}
	k := key()
	x := slices.Clone(p[4 : 4+k.Size()])
	slices.Reverse(x)
	client := new(big.Int).Exp(new(big.Int).SetBytes(x), k.D, k.N).FillBytes(make([]byte, 32))
	slices.Reverse(client)
	s.in, s.out = sessionKeys(client, random)
	if _, err := s.message(); err != nil { // the client's information
		return err
	}
	// "Valid client": no licence is needed.
	if err := s.send(0x80, []byte{0xff, 3, 16, 0, 7, 0, 0, 0, 2, 0, 0, 0, 4, 0, 0, 0}); err != nil {
		return err
	}
	return s.DemandActive(w, h)
}

// DemandActive starts the session anew with a w x h screen.
func (s *Server) DemandActive(w, h int) error {
	general := pack(uint16(1), uint16(24), make([]byte, 20))
	bitmap := pack(uint16(2), uint16(28), uint16(32), make([]byte, 6), uint16(w), uint16(h), make([]byte, 12))
	return s.share(1, pack(uint32(0x103ea), uint16(4), uint16(len(general)+len(bitmap)+4), []byte("RDP\x00"), uint16(2), uint16(0), general, bitmap, uint32(0)))
}

// Stop drops input from now on, before Deactivate tells the client.
func (s *Server) Stop() { s.ready.Store(nil) }

// Deactivate stops the session until the next DemandActive; input is dropped
// from now on, whether or not the client knows.
func (s *Server) Deactivate() error {
	s.Stop()
	return s.share(6, nil)
}

// ErrorInfo tells the client why the connection is about to end.
func (s *Server) ErrorInfo(code uint32) error { return s.data(0x2f, pack(code)) }

// Paint fills r with c, as one uncompressed bitmap for each 64x64 tile.
func (s *Server) Paint(r image.Rectangle, c color.RGBA) error {
	for y := r.Min.Y; y < r.Max.Y; y += 64 {
		for x := r.Min.X; x < r.Max.X; x += 64 {
			t := image.Rect(x, y, min(x+64, r.Max.X), min(y+64, r.Max.Y))
			px := bytes.Repeat([]byte{c.B, c.G, c.R, 0}, t.Dx()*t.Dy())
			if err := s.Update(Bitmap(t, t.Dx(), t.Dy(), 32, 0, px)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Bitmap is a bitmap update of one rectangle.
func Bitmap(r image.Rectangle, w, h, bpp, flags int, data []byte) []byte {
	return pack(uint16(1), uint16(1), uint16(r.Min.X), uint16(r.Min.Y), uint16(r.Max.X-1), uint16(r.Max.Y-1),
		uint16(w), uint16(h), uint16(bpp), uint16(flags), uint16(len(data)), data)
}

// Update sends a bitmap update on the fast path.
func (s *Server) Update(p []byte) error { return s.fast(1, p) }

// UpdateInParts sends p in fragments of size bytes.
func (s *Server) UpdateInParts(p []byte, size int) error {
	first := true
	for len(p) > size {
		frag := byte(3) // next
		if first {
			frag, first = 2, false
		}
		if err := s.fast(1|frag<<4, p[:size]); err != nil {
			return err
		}
		p = p[size:]
	}
	return s.fast(1|1<<4, p)
}

// Pointer sends an update of the pointer of a kind of MS-RDPBCGR 2.2.9.1.2.1.
func (s *Server) Pointer(kind byte, p []byte) error { return s.fast(kind, p) }

// Shape is a new pointer's update, for the place cache of the client's cache.
func Shape(bpp, cache int, hot image.Point, w, h int, xor, and []byte) []byte {
	return pack(uint16(bpp), uint16(cache), uint16(hot.X), uint16(hot.Y), uint16(w), uint16(h), uint16(len(and)), uint16(len(xor)), xor, and)
}

func (s *Server) fast(head byte, p []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	body := s.out.seal(pack(head, uint16(len(p)), p))
	n := len(body) + 3
	_, err := s.conn.Write(pack(byte(0x80), byte(n>>8|0x80), byte(n), body))
	return err
}

// receive records input and answers the font list, the end of an activation.
func (s *Server) receive() {
	defer close(s.events)
	for {
		p, err := s.message()
		if err != nil || len(p) < 18 {
			return
		}
		if le.Uint16(p[2:])&0xf != 7 {
			continue
		}
		body := p[18:]
		switch p[14] {
		case 0x27:
			if s.data(0x28, make([]byte, 8)) != nil {
				return
			}
			s.ready.Store(new(time.Now().Add(deaf)))
			s.greeted.Store(true)
		case 0x1c:
			for e := body[4:]; len(e) >= 12; e = e[12:] {
				if e := (Event{int(le.Uint16(e[4:])), int(le.Uint16(e[6:])), int(le.Uint16(e[8:])), int(le.Uint16(e[10:]))}); s.take(e) {
					s.events <- e
				}
			}
		}
	}
}

// take reports whether the guest notices e.
func (s *Server) take(e Event) bool {
	from := s.ready.Load()
	ready := from != nil && time.Now().After(*from)
	b := e.Flags & 0x7000
	if e.Kind != 0x8001 || b == 0 {
		return ready
	}
	down := e.Flags&0x8000 != 0
	if down == s.pressed[b] {
		return false
	}
	s.pressed[b] = down
	g := s.guest
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.presses == nil {
		g.presses, g.dead = map[int]int{}, map[int]bool{}
	}
	if !ready {
		s.early[b] = down && s.greeted.Load()
		return false
	}
	if !down && s.early[b] {
		g.dead[b] = true
	}
	s.early[b] = false
	if g.dead[b] {
		return false
	}
	before := g.presses[b]
	if down {
		g.presses[b]++
	} else {
		g.presses[b] = max(0, before-1)
	}
	return (before > 0) != (g.presses[b] > 0)
}

// packet reads one slow-path packet, without its TPKT header.
func (s *Server) packet() ([]byte, error) {
	h := make([]byte, 4)
	if _, err := io.ReadFull(s.r, h); err != nil {
		return nil, err
	}
	if h[0] != 3 {
		return nil, errors.New("not a slow-path packet")
	}
	p := make([]byte, int(be.Uint16(h[2:]))-4)
	_, err := io.ReadFull(s.r, p)
	return p, err
}

// message reads what the client sent on the channel, decrypted.
func (s *Server) message() ([]byte, error) {
	p, err := s.packet()
	if err != nil {
		return nil, err
	}
	if len(p) < 15 || p[3] != 0x64 {
		return nil, fmt.Errorf("not a send data request: % x", p[:min(len(p), 16)])
	}
	p = p[3+6:] // X.224; the request, its user, channel and priority
	p = p[2:]   // a length of two bytes
	flags := le.Uint16(p)
	p = p[4:]
	if flags&8 != 0 {
		return s.in.open(p)
	}
	return p, nil
}

func (s *Server) raw(p []byte) error {
	_, err := s.conn.Write(pack([]byte{3, 0}, be.AppendUint16(nil, uint16(len(p)+4)), p))
	return err
}

func (s *Server) mcs(p []byte) error { return s.raw(append([]byte{2, 0xf0, 0x80}, p...)) }

func (s *Server) send(flags int, p []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p = pack(uint16(flags|8), uint16(0), s.out.seal(p))
	return s.mcs(pack([]byte{0x68, 0, user - 1001}, be.AppendUint16(nil, channel), byte(0x70), be.AppendUint16(nil, uint16(len(p)|0x8000)), p))
}

func (s *Server) share(kind int, p []byte) error {
	return s.send(0, pack(uint16(len(p)+6), uint16(kind|0x10), uint16(user), p))
}

func (s *Server) data(kind byte, p []byte) error {
	return s.share(7, pack(uint32(0x103ea), byte(0), byte(1), uint16(len(p)+4), kind, byte(0), uint16(0), p))
}

// connectResponse holds the server's random, its key and the I/O channel.
func connectResponse(random []byte) []byte {
	k := key()
	mod := k.N.FillBytes(make([]byte, k.Size()))
	slices.Reverse(mod)
	mod = append(mod, make([]byte, 8)...)
	blob := pack([]byte("RSA1"), uint32(len(mod)), uint32(k.N.BitLen()), uint32(k.Size()-1), uint32(k.E), mod)
	cert := pack(uint32(1), uint32(1), uint32(1), uint16(6), uint16(len(blob)), blob, uint16(8), uint16(72), make([]byte, 72))
	settings := pack(
		uint16(0x0C01), uint16(12), uint32(0x80004), uint32(0),
		uint16(0x0C02), uint16(20+len(random)+len(cert)), uint32(2), uint32(2), uint32(len(random)), uint32(len(cert)), random, cert,
		uint16(0x0C03), uint16(8), uint16(channel), uint16(0),
	)
	return pack([]byte("\x7f\x66 ... McDn"), be.AppendUint16(nil, uint16(len(settings)|0x8000)), settings)
}

// cipher is one direction of standard RDP security. It checks the client's
// signatures, which the client does not do for the server's.
type cipher struct {
	mac, first, cur []byte
	c               *rc4.Cipher
	n               int
}

func newCipher(mac, k []byte) *cipher {
	c, _ := rc4.NewCipher(k)
	return &cipher{mac: mac, first: k, cur: k, c: c}
}

func (c *cipher) xor(p []byte) {
	if c.n > 0 && c.n%4096 == 0 {
		k := hash(c.first, c.cur, nil)
		t, _ := rc4.NewCipher(k)
		c.cur = make([]byte, 16)
		t.XORKeyStream(c.cur, k)
		c.c, _ = rc4.NewCipher(c.cur)
	}
	c.c.XORKeyStream(p, p)
	c.n++
}

// hash is MD5(k + pad2 + SHA1(k + pad1 + a + b)).
func hash(k, a, b []byte) []byte {
	inner := sha1.Sum(pack(k, bytes.Repeat([]byte{0x36}, 40), a, b))
	outer := md5.Sum(pack(k, bytes.Repeat([]byte{0x5c}, 48), inner[:]))
	return outer[:]
}

func (c *cipher) seal(p []byte) []byte {
	sig := hash(c.mac, pack(uint32(len(p))), p)[:8]
	p = slices.Clone(p)
	c.xor(p)
	return append(sig, p...)
}

func (c *cipher) open(p []byte) ([]byte, error) {
	if len(p) < 8 {
		return nil, errors.New("no signature")
	}
	sig, p := p[:8], p[8:]
	c.xor(p)
	if !bytes.Equal(sig, hash(c.mac, pack(uint32(len(p))), p)[:8]) {
		return nil, errors.New("wrong signature")
	}
	return p, nil
}

func sessionKeys(client, server []byte) (fromClient, toClient *cipher) {
	block := func(secret []byte, label string) []byte {
		var out []byte
		for i := range 3 {
			h := sha1.Sum(pack(bytes.Repeat([]byte{label[0] + byte(i)}, i+1), secret, client, server))
			k := md5.Sum(pack(secret, h[:]))
			out = append(out, k[:]...)
		}
		return out
	}
	session := block(block(pack(client[:24], server[:24]), "A"), "X")
	final := func(k []byte) []byte { h := md5.Sum(pack(k, client, server)); return h[:] }
	return newCipher(session[:16], final(session[32:48])), newCipher(session[:16], final(session[16:32]))
}

// pack joins bytes and little-endian numbers.
func pack(vs ...any) []byte {
	var b []byte
	for _, v := range vs {
		switch v := v.(type) {
		case byte:
			b = append(b, v)
		case uint16:
			b = le.AppendUint16(b, v)
		case uint32:
			b = le.AppendUint32(b, v)
		case []byte:
			b = append(b, v...)
		default:
			panic(fmt.Sprintf("pack %T", v))
		}
	}
	return b
}
