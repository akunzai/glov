package window

import (
	"image"
	"image/color"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/akunzai/glov/windows/internal/viewer"
)

// Windows draws the cursor, which shows its shape, hot spot and transparency.
func TestCursor(t *testing.T) {
	const w, h = 40, 24
	red := color.NRGBA{R: 255, A: 255}
	shape := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range 4 {
		for x := range w {
			shape.SetNRGBA(x, y, red) // on top
		}
	}
	p := &viewer.PointerShape{Image: shape, Hot: image.Pt(10, 6)}
	for _, scale := range []int{1, 2} {
		cursor := newCursor(p, float64(scale))
		if cursor == 0 {
			t.Fatalf("Windows makes no cursor at %d", scale)
		}
		defer procDestroyCursor.Call(cursor)
		var info struct {
			Icon        int32
			HotX, HotY  uint32
			Mask, Color windows.Handle
		}
		if r, _, err := user32.NewProc("GetIconInfo").Call(cursor, uintptr(unsafe.Pointer(&info))); r == 0 {
			t.Fatal(err)
		}
		procDeleteObject.Call(uintptr(info.Mask))
		procDeleteObject.Call(uintptr(info.Color))
		if info.Icon != 0 || int(info.HotX) != 10*scale || int(info.HotY) != 6*scale {
			t.Errorf("at %d: %+v", scale, info)
		}

		screen, _, _ := user32.NewProc("GetDC").Call(0)
		defer user32.NewProc("ReleaseDC").Call(0, screen)
		dc, _, _ := procCreateCompatibleDC.Call(screen)
		defer procDeleteDC.Call(dc)
		bitmap, _, _ := procCreateCompatibleBitmap.Call(screen, w*2, h*2)
		defer procDeleteObject.Call(bitmap)
		old, _, _ := procSelectObject.Call(dc, bitmap)
		defer procSelectObject.Call(dc, old)
		all := rect{Right: w * 2, Bottom: h * 2}
		white, _, _ := procGetStockObject.Call(0)
		procFillRect.Call(dc, uintptr(unsafe.Pointer(&all)), white)
		const diNormal = 3
		if r, _, err := user32.NewProc("DrawIconEx").Call(dc, 0, 0, cursor, 0, 0, 0, 0, diNormal); r == 0 {
			t.Fatal(err)
		}
		at := func(x, y int) uintptr {
			c, _, _ := gdi32.NewProc("GetPixel").Call(dc, uintptr(x), uintptr(y))
			return c & 0xffffff
		}
		// Scaling may round a colour off.
		if top, below := at(20*scale, scale), at(20*scale, 12*scale); top&0xfcfcfc != 0x0000fc || below != 0xffffff {
			t.Errorf("at %d: %06x on top and %06x below, want red and what was there", scale, top, below)
		}
	}
}

func TestATransparentCursor(t *testing.T) {
	p := &viewer.PointerShape{Image: image.NewNRGBA(image.Rect(0, 0, 8, 1))}
	data := cursorImage(p)
	if mask := data[len(data)-4]; mask != 0xff {
		t.Errorf("mask %#x", mask)
	}
}
