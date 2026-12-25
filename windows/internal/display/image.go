package display

import (
	"bytes"
	"image"
	"image/png"
	"math"

	"github.com/akunzai/glov/guest/proto"
)

// Rect is a region of a screenshot in pixels.
type Rect struct{ X, Y, Width, Height int }

// Shot is a screenshot.
type Shot struct {
	PNG []byte
	// Size is the PNG's, and Frame the whole scaled screen's, which the
	// coordinates of the input that follows are relative to.
	Size, Frame image.Point
}

// shoot scales screen down to maxWidth, never up, and then cuts out region
// (nil for all), given in pixels of the scaled screen.
func shoot(screen *image.RGBA, maxWidth int, region *Rect) (Shot, error) {
	if size := screen.Rect.Size(); size.X > maxWidth {
		h := math.Round(float64(size.Y) * float64(maxWidth) / float64(size.X))
		screen = shrink(screen, maxWidth, max(1, int(h)))
	}
	frame := screen.Rect.Size()
	var cut image.Image = screen
	if region != nil {
		r, ok := region.within(frame)
		if !ok {
			return Shot{}, proto.Errorf(proto.CodeInvalidParams, "screenshot failed: region is outside the %dx%d screen", frame.X, frame.Y)
		}
		cut = screen.SubImage(r)
	}
	var out bytes.Buffer
	if err := png.Encode(&out, cut); err != nil {
		return Shot{}, err
	}
	return Shot{PNG: out.Bytes(), Size: cut.Bounds().Size(), Frame: frame}, nil
}

// within is the part of r inside a frame, if there is any.
func (r Rect) within(frame image.Point) (image.Rectangle, bool) {
	if r.Width < 1 || r.Height < 1 || r.X >= frame.X || r.Y >= frame.Y {
		return image.Rectangle{}, false
	}
	// The far edges cannot overflow: X and Y are below the frame's.
	far := func(at, size, limit int) int { return at + min(size, limit-at) }
	in := image.Rectangle{
		Min: image.Pt(max(r.X, 0), max(r.Y, 0)),
		Max: image.Pt(far(r.X, r.Width, frame.X), far(r.Y, r.Height, frame.Y)),
	}
	return in, in.Min.X < in.Max.X && in.Min.Y < in.Max.Y
}

// shrink averages the pixels of src that fall on each of the w x h ones.
func shrink(src *image.RGBA, w, h int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	size := src.Rect.Size()
	for y := range h {
		y0 := y * size.Y / h
		y1 := max(y0+1, (y+1)*size.Y/h)
		for x := range w {
			x0 := x * size.X / w
			x1 := max(x0+1, (x+1)*size.X/w)
			var sum [4]int
			for sy := y0; sy < y1; sy++ {
				for p := src.Pix[src.PixOffset(x0, sy):][:(x1-x0)*4]; len(p) > 0; p = p[4:] {
					for c := range sum {
						sum[c] += int(p[c])
					}
				}
			}
			n, o := (y1-y0)*(x1-x0), dst.PixOffset(x, y)
			for c := range sum {
				dst.Pix[o+c] = uint8((sum[c] + n/2) / n)
			}
		}
	}
	return dst
}
