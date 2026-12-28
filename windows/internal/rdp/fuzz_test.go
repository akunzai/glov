package rdp

import (
	"bufio"
	"bytes"
	"image"
	"io"
	"net"
	"testing"
	"time"
)

// sink is a connection that takes everything the client sends.
type sink struct{ net.Conn }

func (sink) Write(p []byte) (int, error)      { return len(p), nil }
func (sink) SetWriteDeadline(time.Time) error { return nil }

// FuzzReceive feeds whole packets to a connected client. They are not
// encrypted, which a server may do and which lets the fuzzer reach the
// decoders.
func FuzzReceive(f *testing.F) {
	packet := func(p ...byte) []byte { return *new(writer).bytes(3, 0).be16(len(p) + 4).bytes(p...) }
	message := func(kind int, p []byte) []byte {
		share := new(writer).le16(len(p)+6, kind|shareVersion, 0).bytes(p...)
		return packet(*new(writer).bytes(2, 0xf0, 0x80, 0x68, 0, 6).be16(1003).bytes(0x70).be16(len(*share)+4|0x8000).le16(0, 0).bytes(*share...)...)
	}
	bitmap := *new(writer).le16(1, 1, 0, 0, 1, 0, 2, 1, 32, 0x401, 10).bytes(0x30, 0x20, 1, 2, 0x20, 3, 4, 0x20, 5, 6)
	f.Add(append([]byte{0, byte(len(bitmap) + 5), 1, byte(len(bitmap)), 0}, bitmap...))
	f.Add(append([]byte{0, byte(len(bitmap) + 5), 0x21, byte(len(bitmap)), 0}, bitmap...))
	pointer := *new(writer).le16(32, 1, 1, 0, 2, 1, 2, 8).bytes(1, 2, 3, 4, 5, 6, 7, 8, 0x80, 0)
	f.Add(append([]byte{0, byte(len(pointer) + 5), cursorNew, byte(len(pointer)), 0}, pointer...))
	masked := *new(writer).le16(0, 0, 0, 2, 1, 2, 6).bytes(0, 0, 0xff, 0, 0, 0, 0x40, 0)
	f.Add(append([]byte{0, byte(len(masked) + 5), cursorColour, byte(len(masked)), 0}, masked...))
	f.Add([]byte{0, 7, cursorCached, 2, 0, 1, 0})
	demand := new(writer).le32(1).le16(4, 32).bytes('R', 'D', 'P', 0).le16(1, 0).le16(2, 28).zero(8).le16(64, 48).zero(12)
	f.Add(message(shareDemandActive, *demand))
	f.Add(message(shareDeactivate, nil))
	f.Add(message(shareData, *new(writer).zero(8).bytes(dataFontMap, 0, 0, 0)))
	f.Add(message(shareData, *new(writer).zero(8).bytes(dataUpdate, 0, 0, 0).bytes(bitmap...)))
	f.Add(packet(2, 0xf0, 0x80, 0x21, 0x80))
	f.Fuzz(func(t *testing.T, p []byte) {
		connected := func() *Client {
			return &Client{conn: sink{}, r: bufio.NewReader(bytes.NewReader(p)), user: firstUser, io: 1003,
				sec: keys(make([]byte, randomLen), make([]byte, randomLen)), active: make(chan struct{}), done: make(chan struct{})}
		}
		connected().receive() // before the server said the screen's size
		c := connected()
		if err := c.screen.resize(64, 48); err != nil {
			t.Fatal(err)
		}
		if err := c.receive(); err == nil || err == io.EOF {
			t.Fatalf("the end of the data was not reported: %v", err)
		}
		if img := c.screen.img; img != nil {
			c.DrawPointer(img)
		}
		if len(c.frags) > maxUpdate {
			t.Fatal("too much was kept")
		}
	})
}

func FuzzConnectResponse(f *testing.F) {
	key := new(writer).le32(0x31415352, 72, 512, 63, 65537).bytes(bytes.Repeat([]byte{0xff}, 64)...).zero(8)
	cert := new(writer).le32(1, 1, 1).le16(6, len(*key)).bytes(*key...)
	d := new(writer).le16(0x0C03, 8, 1003, 0).le16(0x0C02, 20+randomLen+len(*cert)).le32(2, 2, randomLen, uint32(len(*cert))).zero(randomLen).bytes(*cert...)
	f.Add([]byte(*new(writer).bytes([]byte("McDn")...).be16(len(*d) | 0x8000).bytes(*d...)))
	c := &Client{}
	if _, err := c.connectResponse(append([]byte("McDn\x81\x00"), *d...)); err != nil {
		f.Fatal("the seed is no response: ", err)
	}
	f.Fuzz(func(t *testing.T, p []byte) {
		random, err := new(Client).connectResponse(p)
		if err == nil && len(random) == 0 {
			t.Fatal("no random and no error")
		}
	})
}

func FuzzPlanar(f *testing.F) {
	f.Add([]byte{0x30, 0x20, 1, 2, 0x20, 3, 4, 0x20, 5, 6}, uint8(2), uint8(1))
	f.Add([]byte{0x20, 1, 2, 3, 4, 5, 6}, uint8(2), uint8(1))
	f.Add([]byte{0x10, 0x10, 7, 0x31, 0x12, 0x03}, uint8(56), uint8(1))
	f.Fuzz(func(t *testing.T, p []byte, w, h uint8) {
		planar(make([]byte, int(w)*int(h)*4), p, int(w), int(h))
	})
}

func FuzzUpdate(f *testing.F) {
	f.Add([]byte(*new(writer).le16(1, 1, 0, 0, 1, 0, 2, 1, 32, 0x401, 10).bytes(0x30, 0x20, 1, 2, 0x20, 3, 4, 0x20, 5, 6)))
	f.Fuzz(func(t *testing.T, p []byte) {
		var s screen
		s.resize(40, 30)
		s.update(p)
		if s.size() != image.Pt(40, 30) || s.unseen < 0 {
			t.Fatal("an update changed more than pixels")
		}
	})
}
