package viewer

import (
	"image"
	"testing"
)

func TestFitted(t *testing.T) {
	for _, c := range []struct {
		frame, view image.Point
		want        image.Rectangle
	}{
		{image.Pt(1280, 800), image.Pt(1280, 800), image.Rect(0, 0, 1280, 800)},
		{image.Pt(1280, 800), image.Pt(1920, 1200), image.Rect(0, 0, 1920, 1200)}, // 150%
		{image.Pt(1280, 800), image.Pt(1280, 1000), image.Rect(0, 100, 1280, 900)},
		{image.Pt(800, 600), image.Pt(1000, 600), image.Rect(100, 0, 900, 600)},
		{image.Pt(1920, 1080), image.Pt(960, 600), image.Rect(0, 30, 960, 570)},
		{image.Point{}, image.Pt(960, 600), image.Rectangle{}},
		{image.Pt(1280, 800), image.Pt(960, 0), image.Rectangle{}},
	} {
		if got := Fitted(c.frame, c.view); got != c.want {
			t.Errorf("Fitted(%v, %v) = %v, want %v", c.frame, c.view, got, c.want)
		}
	}
}

func TestGuestPoint(t *testing.T) {
	screen := image.Pt(1280, 800)
	for _, c := range []struct {
		p, view image.Point
		clamp   bool
		want    image.Point
		ok      bool
	}{
		{image.Pt(0, 0), screen, false, image.Pt(0, 0), true},
		{image.Pt(1279, 799), screen, false, image.Pt(1279, 799), true},
		{image.Pt(1280, 0), screen, false, image.Point{}, false},
		{image.Pt(-5, 900), screen, true, image.Pt(0, 799), true},
		{image.Pt(1919, 1199), image.Pt(1920, 1200), false, image.Pt(1279, 799), true},
		{image.Pt(960, 600), image.Pt(1920, 1200), false, image.Pt(640, 400), true},
		{image.Pt(639, 399), image.Pt(640, 400), false, image.Pt(1279, 799), true},
		{image.Pt(0, 99), image.Pt(1280, 1000), false, image.Point{}, false}, // the bar above
		{image.Pt(0, 100), image.Pt(1280, 1000), false, image.Pt(0, 0), true},
		{image.Pt(0, 0), image.Point{}, true, image.Point{}, false},
	} {
		if got, ok := GuestPoint(c.p, c.view, screen, c.clamp); got != c.want || ok != c.ok {
			t.Errorf("GuestPoint(%v, %v, clamp %v) = %v %v, want %v %v", c.p, c.view, c.clamp, got, ok, c.want, c.ok)
		}
	}
}

// Every pixel of a screen shown pixel for pixel or larger is under some pixel
// of the view, and each view pixel's guest pixel is the one drawn there.
func TestGuestPointReachesEveryPixel(t *testing.T) {
	for _, view := range []int{640, 800, 960, 1280, 1366} {
		next := 0
		for x := range view {
			p, ok := GuestPoint(image.Pt(x, 0), image.Pt(view, 10000), image.Pt(640, 1), true)
			if !ok || p.X != next && p.X != next-1 {
				t.Fatalf("view %d wide: %v under pixel %d, want %d", view, p, x, next)
			}
			next = p.X + 1
		}
		if next != 640 {
			t.Errorf("view %d wide reaches %d of 640", view, next)
		}
	}
}

func TestViewSize(t *testing.T) {
	for _, c := range []struct{ frame, room, want image.Point }{
		{image.Pt(1280, 800), image.Pt(2500, 1400), image.Pt(1280, 800)},
		{image.Pt(1024, 768), image.Pt(2500, 1400), image.Pt(1024, 768)},
		{image.Pt(2560, 1600), image.Pt(2500, 1400), image.Pt(1280, 800)},
		{image.Pt(1280, 800), image.Pt(1366, 600), image.Pt(960, 600)},
	} {
		if got := ViewSize(c.frame, c.room); got != c.want {
			t.Errorf("ViewSize(%v, %v) = %v, want %v", c.frame, c.room, got, c.want)
		}
	}
}
