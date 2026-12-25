package rdp

import (
	"encoding/binary"
	"errors"
)

var (
	le = binary.LittleEndian
	be = binary.BigEndian
)

// errMalformed ends a connection whose server sent something out of bounds.
var errMalformed = errors.New("malformed RDP data")

// reader takes values off the front of a server's bytes. Past the end it
// returns zeros and sets short, so a decoder may check once, before it uses
// what it read.
type reader struct {
	b     []byte
	short bool
}

// take returns the next n bytes, or nil if there are fewer.
func (r *reader) take(n int) []byte {
	if n < 0 || n > len(r.b) {
		r.b, r.short = nil, true
		return nil
	}
	p := r.b[:n:n]
	r.b = r.b[n:]
	return p
}

func (r *reader) u8() int {
	if p := r.take(1); p != nil {
		return int(p[0])
	}
	return 0
}

func (r *reader) le16() int {
	if p := r.take(2); p != nil {
		return int(le.Uint16(p))
	}
	return 0
}

func (r *reader) be16() int {
	if p := r.take(2); p != nil {
		return int(be.Uint16(p))
	}
	return 0
}

func (r *reader) le32() uint32 {
	if p := r.take(4); p != nil {
		return le.Uint32(p)
	}
	return 0
}

// perLength reads an ASN.1 PER length of one or two bytes.
func (r *reader) perLength() int {
	n := r.u8()
	switch {
	case n&0x80 == 0:
		return n
	case n&0x40 == 0:
		return n&0x3f<<8 | r.u8()
	}
	r.b, r.short = nil, true // fragments, which nothing this small needs
	return 0
}

// writer builds a message; ints are cut to the size written.
type writer []byte

func (w *writer) bytes(p ...byte) *writer { *w = append(*w, p...); return w }
func (w *writer) zero(n int) *writer      { *w = append(*w, make([]byte, n)...); return w }
func (w *writer) be16(v int) *writer      { *w = be.AppendUint16(*w, uint16(v)); return w }

func (w *writer) le16(vs ...int) *writer {
	for _, v := range vs {
		*w = le.AppendUint16(*w, uint16(v))
	}
	return w
}

func (w *writer) le32(vs ...uint32) *writer {
	for _, v := range vs {
		*w = le.AppendUint32(*w, v)
	}
	return w
}

// ber is an ASN.1 BER value with a two-byte length.
func ber(tag []byte, p []byte) []byte {
	w := new(writer).bytes(tag...).bytes(0x82).be16(len(p)).bytes(p...)
	return *w
}
