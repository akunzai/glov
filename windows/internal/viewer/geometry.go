package viewer

import "image"

// Fitted is where a frame lies in a view: scaled to fit with its aspect ratio
// kept, and centred. It is empty without a frame or a view.
func Fitted(frame, view image.Point) image.Rectangle {
	if frame.X <= 0 || frame.Y <= 0 || view.X <= 0 || view.Y <= 0 {
		return image.Rectangle{}
	}
	size := view
	if view.X*frame.Y <= view.Y*frame.X {
		size.Y = max(1, (view.X*frame.Y+frame.X/2)/frame.X)
	} else {
		size.X = max(1, (view.Y*frame.X+frame.Y/2)/frame.Y)
	}
	return image.Rectangle{Max: size}.Add(view.Sub(size).Div(2))
}

// Snug is the size of the view without the black bars beside the frame. A
// pixel of rounding stays, or the view could go on changing its size.
func Snug(frame, view image.Point) image.Point {
	size := Fitted(frame, view).Size()
	if bars := view.Sub(size); size == (image.Point{}) || bars.X <= 1 && bars.Y <= 1 {
		return view
	}
	return size
}

// GuestPoint is the frame's pixel under pixel p of a view. Outside the
// picture there is none, or with clamp the nearest.
func GuestPoint(p, view, frame image.Point, clamp bool) (at image.Point, ok bool) {
	r := Fitted(frame, view)
	if r.Empty() || (!clamp && !p.In(r)) {
		return at, false
	}
	p.X = min(max(p.X, r.Min.X), r.Max.X-1)
	p.Y = min(max(p.Y, r.Min.Y), r.Max.Y-1)
	// The middle of the view's pixel.
	scale := func(at, size, frame int) int { return (2*at + 1) * frame / (2 * size) }
	return image.Pt(scale(p.X-r.Min.X, r.Dx(), frame.X), scale(p.Y-r.Min.Y, r.Dy(), frame.Y)), true
}

// maxWidth is how wide the view opens at most, in pixels.
const maxWidth = 1280

// ViewSize is the size a view of a frame opens at: the frame's own, unless
// it is wider than 1280 or does not fit in room.
func ViewSize(frame, room image.Point) image.Point {
	return Fitted(frame, image.Pt(min(frame.X, maxWidth, room.X), min(frame.Y, room.Y))).Size()
}
