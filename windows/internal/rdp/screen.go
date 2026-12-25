package rdp

import (
	"fmt"
	"image"
	"slices"
	"sync"
	"time"
)

// MaxPixels bounds the screen a server may announce, and so what a
// connection allocates for it.
const MaxPixels = 1 << 24

// A new connection's server paints the whole screen black, once or twice,
// before its content, and nothing marks the end. So the first frame waits for
// a pause after something other than black was painted. If there is no such
// pause (an animation) or no such pixel (a screen that is black, or painted
// in part), what there is counts after longer, and longer still if both.
const (
	paintPause = 150 * time.Millisecond
	paintLimit = 2 * time.Second
	paintEnd   = 5 * time.Second
)

// maxResizes bounds the sizes a server may announce in a minute: each has the
// whole screen cleared for a message of a few bytes.
const maxResizes = 60

// screen is the VM's screen as far as the server has sent it.
type screen struct {
	mu      sync.Mutex
	img     *image.RGBA // nil until the server says its size
	seen    []bool      // by pixel, painted since the size was set
	unseen  int
	lit     bool // something other than black was painted
	settled bool // the first frame is complete, see paintPause
	resized time.Time
	resizes int       // since counted
	counted time.Time // at most a minute ago
	updated time.Time

	scratch []byte // the read loop's, for decoded rectangles
}

// resize starts an empty screen.
func (s *screen) resize(w, h int) error {
	if w < 1 || h < 1 || w*h > MaxPixels {
		return fmt.Errorf("%w: a screen of %dx%d", errMalformed, w, h)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if now.Sub(s.counted) > time.Minute {
		s.counted, s.resizes = now, 0
	}
	if s.resizes++; s.resizes > maxResizes {
		return fmt.Errorf("%w: more than %d screen sizes in a minute", errMalformed, maxResizes)
	}
	var pix []byte
	if s.img != nil {
		pix = s.img.Pix
	}
	s.img = &image.RGBA{Pix: cleared(pix, w*h*4), Stride: w * 4, Rect: image.Rect(0, 0, w, h)}
	for i := 3; i < len(s.img.Pix); i += 4 {
		s.img.Pix[i] = 0xff
	}
	s.seen, s.unseen, s.lit, s.settled = cleared(s.seen, w*h), w*h, false, false
	s.resized, s.updated = now, now
	return nil
}

// cleared is n zeros, in b if they fit.
func cleared[T any](b []T, n int) []T {
	if cap(b) < n {
		return make([]T, n)
	}
	clear(b[:n])
	return b[:n]
}

func (s *screen) size() image.Point {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.img == nil {
		return image.Point{}
	}
	return s.img.Rect.Max
}

// frame is a copy of the screen, or nil while it is still being painted.
func (s *screen) frame() *image.RGBA {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.img == nil {
		return nil
	}
	if !s.settled {
		pause, age := time.Since(s.updated), time.Since(s.resized)
		s.settled = pause >= paintLimit || age >= paintEnd || s.unseen == 0 && (s.lit && pause >= paintPause || age >= paintLimit)
		if !s.settled {
			return nil
		}
	}
	return &image.RGBA{Pix: slices.Clone(s.img.Pix), Stride: s.img.Stride, Rect: s.img.Rect}
}

// tile is how much larger than the screen a bitmap may be: servers pad them.
const tile = 64

// Bitmap flags (MS-RDPBCGR 2.2.9.1.1.3.1.2.2).
const (
	bitmapCompressed = 0x0001
	bitmapNoHeader   = 0x0400
)

// update applies a graphics update; those other than bitmaps are ones the
// client did not ask for or does not need, such as palettes.
func (s *screen) update(p []byte) error {
	r := &reader{b: p}
	const bitmaps = 1
	if kind := r.le16(); kind != bitmaps {
		return nil
	}
	size := s.size()
	if size.X == 0 {
		return fmt.Errorf("%w: a bitmap before the screen's size", errMalformed)
	}
	for range r.le16() {
		left, top, right, bottom := r.le16(), r.le16(), r.le16(), r.le16()
		w, h, bpp, flags := r.le16(), r.le16(), r.le16(), r.le16()
		data := r.take(r.le16())
		if r.short || right < left || bottom < top || right-left >= w || bottom-top >= h || w*h > (size.X+tile)*(size.Y+tile) {
			return fmt.Errorf("%w: a bitmap of %dx%d for %d,%d to %d,%d", errMalformed, w, h, left, top, right, bottom)
		}
		if bpp != 32 {
			return fmt.Errorf("a bitmap of %d bits per pixel, not 32", bpp)
		}
		if flags&bitmapCompressed != 0 {
			if flags&bitmapNoHeader == 0 {
				data = data[min(8, len(data)):]
			}
			s.scratch = slices.Grow(s.scratch[:0], w*h*4)[:w*h*4]
			if !planar(s.scratch, data, w, h) {
				return fmt.Errorf("%w: a compressed bitmap", errMalformed)
			}
			data = s.scratch
		} else if len(data) < w*h*4 {
			return fmt.Errorf("%w: a short bitmap", errMalformed)
		}
		s.paint(data, w, h, image.Rect(left, top, right+1, bottom+1))
	}
	if r.short {
		return errMalformed
	}
	return nil
}

// paint copies a w x h bitmap of BGRX pixels, bottom row first, to dst, whose
// size is at most the bitmap's.
func (s *screen) paint(px []byte, w, h int, dst image.Rectangle) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updated = time.Now()
	width := s.img.Rect.Dx()
	for y := dst.Min.Y; y < min(dst.Max.Y, s.img.Rect.Max.Y); y++ {
		row := px[(h-1-(y-dst.Min.Y))*w*4:]
		for x := dst.Min.X; x < min(dst.Max.X, width); x++ {
			from, i := row[(x-dst.Min.X)*4:][:4], y*width+x
			to := s.img.Pix[i*4:][:3]
			to[0], to[1], to[2] = from[2], from[1], from[0]
			s.lit = s.lit || from[0]|from[1]|from[2] != 0
			if !s.seen[i] {
				s.seen[i] = true
				s.unseen--
			}
		}
	}
}

// planar decodes an RDP 6.0 bitmap (MS-RDPEGDI 2.2.2.5.1) into out, w*h
// pixels of 4 bytes, and reports whether it was whole. Only what a server
// sends to a client that announces no lossy compression is taken: the colour
// planes in full, each raw or run-length encoded.
func planar(out, p []byte, w, h int) bool {
	const (
		lossy    = 0x0f // colour loss level and chroma subsampling
		rle      = 0x10
		noAlpha  = 0x20
		channels = 4
	)
	if len(p) == 0 || p[0]&lossy != 0 {
		return false
	}
	head := p[0]
	p = p[1:]
	first := channels - 1 // alpha, red, green, blue
	if head&noAlpha != 0 {
		first--
	}
	for ch := first; ch >= 0; ch-- {
		if head&rle == 0 {
			if len(p) < w*h {
				return false
			}
			for i, v := range p[:w*h] {
				out[i*channels+ch] = v
			}
			p = p[w*h:]
			continue
		}
		for y := range h {
			var ok bool
			if p, ok = planarLine(out, p, w, y, ch); !ok {
				return false
			}
		}
	}
	return true
}

// planarLine decodes line y of one run-length encoded plane and returns what
// follows it. A line but the first holds differences to the one before.
func planarLine(out, p []byte, w, y, ch int) (rest []byte, ok bool) {
	x, last := 0, byte(0)
	put := func() {
		i := (y*w+x)*4 + ch
		v := last
		if y > 0 {
			v += out[i-w*4]
		}
		out[i] = v
		x++
	}
	for x < w {
		if len(p) == 0 {
			return nil, false
		}
		run, raw := int(p[0]&0x0f), int(p[0]>>4)
		p = p[1:]
		if run == 1 || run == 2 { // a long run: 16 or 32 more, and no raw bytes
			run, raw = raw+16*run, 0
		}
		if raw > len(p) || x+raw+run > w {
			return nil, false
		}
		for _, v := range p[:raw] {
			if y > 0 { // the sign is in the lowest bit
				v = v>>1 ^ -(v & 1)
			}
			last = v
			put()
		}
		p = p[raw:]
		for range run {
			put()
		}
	}
	return p, true
}
