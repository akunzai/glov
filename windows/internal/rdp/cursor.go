package rdp

import (
	"cmp"
	"fmt"
	"image"
	"strings"
	"sync"
)

const (
	// cursorCache is how many shapes a server may have the client keep; connect
	// announces it.
	cursorCache = 20
	// maxCursor is how wide and high a shape may be. A client that announces no
	// large ones, as this one, should get at most 32 (MS-RDPBCGR 2.2.9.1.1.4.4).
	maxCursor = 96
)

// shape is what the pointer looks like.
type shape struct {
	hot image.Point
	img *image.RGBA
	// inverts are the pixels, by row, that Windows inverts the screen under, as
	// those of the text pointer.
	inverts []bool
}

// arrow is the pointer until the server sends one, and stands in for one the
// client cannot decode. A VM's display tells a new connection no shape until the
// guest's next changes, not even when the pointer is moved.
var arrow = sync.OnceValue(func() *shape {
	rows := strings.Fields(`
		#...........
		##..........
		#o#.........
		#oo#........
		#ooo#.......
		#oooo#......
		#ooooo#.....
		#oooooo#....
		#ooooooo#...
		#oooooooo#..
		#ooooooooo#.
		#oooooo#####
		#ooo#oo#....
		#oo##oo#....
		#o#..#oo#...
		##...#oo#...
		#.....#oo#..
		......#oo#..
		.......##...`)
	s := newShape(image.Point{}, len(rows[0]), len(rows))
	for y, row := range rows {
		for x, c := range row {
			switch c {
			case '#':
				copy(s.img.Pix[s.img.PixOffset(x, y):], []byte{0, 0, 0, 0xff})
			case 'o':
				copy(s.img.Pix[s.img.PixOffset(x, y):], []byte{0xff, 0xff, 0xff, 0xff})
			}
		}
	}
	return s
})

func newShape(hot image.Point, w, h int) *shape {
	return &shape{hot: hot, img: image.NewRGBA(image.Rect(0, 0, w, h)), inverts: make([]bool, w*h)}
}

// cursor is the pointer's shape as the server last said.
type cursor struct {
	mu     sync.Mutex
	known  bool   // the server said something
	shape  *shape // nil while hidden
	cached [cursorCache]*shape
}

// Kinds of fast-path updates about the pointer (MS-RDPBCGR 2.2.9.1.2.1). A
// VM's display hides it with a shape that is all transparent, and does not
// tell when a program in the guest moves it.
const (
	cursorHidden  = 5
	cursorDefault = 6
	cursorColour  = 9
	cursorCached  = 10
	cursorNew     = 11
)

func (c *cursor) update(kind int, p []byte) error {
	r := &reader{b: p}
	c.mu.Lock()
	defer c.mu.Unlock()
	var s *shape
	switch kind {
	case cursorHidden:
	case cursorDefault:
		s = arrow()
	case cursorCached:
		i := r.le16()
		if r.short || i >= cursorCache {
			return fmt.Errorf("%w: a pointer outside the cache", errMalformed)
		}
		s = cmp.Or(c.cached[i], arrow())
	case cursorColour, cursorNew:
		bpp := 24
		if kind == cursorNew {
			bpp = r.le16()
		}
		i := r.le16()
		var err error
		if s, err = decodeShape(r, bpp); err != nil {
			return err
		}
		if i >= cursorCache {
			return fmt.Errorf("%w: pointer %d of %d", errMalformed, i, cursorCache)
		}
		c.cached[i] = s
	default:
		return nil
	}
	c.known, c.shape = true, s
	return nil
}

// decodeShape reads a shape from its hot spot on (MS-RDPBCGR 2.2.9.1.1.4.4): two
// pictures, the XOR mask with the colours and the AND mask with one bit per
// pixel. Rows are padded to 2 bytes and come bottom first, but top first if
// the XOR mask has one bit per pixel, too.
func decodeShape(r *reader, bpp int) (*shape, error) {
	hot := image.Pt(r.le16(), r.le16())
	w, h := r.le16(), r.le16()
	andLen, xorLen := r.le16(), r.le16()
	xor, and := r.take(xorLen), r.take(andLen)
	stride := func(bpp int) int { return (w*bpp + 15) / 16 * 2 }
	if r.short || w < 1 || h < 1 || w > maxCursor || h > maxCursor {
		return nil, fmt.Errorf("%w: a pointer of %dx%d", errMalformed, w, h)
	}
	// Servers do send a hot spot outside the shape, which FreeRDP takes for 0, too:
	// https://github.com/FreeRDP/FreeRDP/blob/master/libfreerdp/core/update.c
	if hot.X >= w {
		hot.X = 0
	}
	if hot.Y >= h {
		hot.Y = 0
	}
	if bpp != 1 && bpp != 24 && bpp != 32 {
		return arrow(), nil // of a palette or 16 bits, which a 32-bit screen has none of
	}
	if len(xor) < stride(bpp)*h || len(and) < stride(1)*h {
		return nil, fmt.Errorf("%w: a short pointer", errMalformed)
	}
	bit := func(mask []byte, x, row int) bool { return mask[row*stride(1)+x/8]&(0x80>>(x%8)) != 0 }
	alpha := false // else only the AND mask tells what is transparent
	if bpp == 32 {
		for i := 3; i < w*h*4; i += 4 {
			alpha = alpha || xor[i] != 0
		}
	}
	s := newShape(hot, w, h)
	for y := range h {
		row := y
		if bpp != 1 {
			row = h - 1 - y
		}
		for x := range w {
			to := s.img.Pix[s.img.PixOffset(x, y):][:4]
			var red, green, blue byte
			if bpp == 1 {
				if bit(xor, x, row) {
					red, green, blue = 0xff, 0xff, 0xff
				}
			} else {
				from := xor[row*stride(bpp)+x*bpp/8:]
				red, green, blue = from[2], from[1], from[0]
				if alpha { // which the colours are multiplied by already
					a := from[3]
					// Opaque black and white under the AND mask are transparent and
					// inverting all the same.
					masked := bit(and, x, row) && a == 0xff && red == green && green == blue && (red == 0 || red == 0xff)
					if !masked {
						to[0], to[1], to[2], to[3] = min(red, a), min(green, a), min(blue, a), a
						continue
					}
				}
			}
			if bit(and, x, row) {
				s.inverts[y*w+x] = red|green|blue != 0
				continue
			}
			to[0], to[1], to[2], to[3] = red, green, blue, 0xff
		}
	}
	return s, nil
}

// draw puts the pointer on img, a picture of the screen, with its hot spot at p.
func (c *cursor) draw(img *image.RGBA, p image.Point) {
	c.mu.Lock()
	s := c.shape
	if !c.known {
		s = arrow()
	}
	c.mu.Unlock()
	if s == nil {
		return
	}
	at := p.Sub(s.hot)
	part := s.img.Rect.Add(at).Intersect(img.Rect)
	for y := part.Min.Y; y < part.Max.Y; y++ {
		for x := part.Min.X; x < part.Max.X; x++ {
			from := s.img.Pix[s.img.PixOffset(x-at.X, y-at.Y):][:4]
			to := img.Pix[img.PixOffset(x, y):][:3]
			if s.inverts[(y-at.Y)*s.img.Rect.Dx()+x-at.X] {
				// Black or white instead, which can be seen on middle gray, too.
				var v byte
				if int(to[0])*3+int(to[1])*6+int(to[2]) < 0x80*10 {
					v = 0xff
				}
				to[0], to[1], to[2] = v, v, v
				continue
			}
			for i := range to {
				to[i] = from[i] + byte(int(to[i])*(0xff-int(from[3]))/0xff)
			}
		}
	}
}

// DrawPointer puts the guest's pointer on img, a Frame, which lacks it: in the
// shape it has now, where this connection last moved it.
func (c *Client) DrawPointer(img *image.RGBA) { c.cursor.draw(img, c.pointer()) }
