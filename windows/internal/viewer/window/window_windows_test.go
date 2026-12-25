package window

import (
	"image"
	"slices"
	"testing"
	"unsafe"
)

// The sizes on 64-bit Windows, which checks some of them.
func TestStructSizes(t *testing.T) {
	for name, c := range map[string][2]uintptr{
		"MSG":              {unsafe.Sizeof(msg{}), 48},
		"WNDCLASSEXW":      {unsafe.Sizeof(wndClassEx{}), 80},
		"WINDOWPLACEMENT":  {unsafe.Sizeof(windowPlacement{}), 44},
		"MONITORINFO":      {unsafe.Sizeof(monitorInfo{}), 40},
		"PAINTSTRUCT":      {unsafe.Sizeof(paintStruct{}), 72},
		"BITMAPINFOHEADER": {unsafe.Sizeof(bitmapInfoHeader{}), 40},
		"LOGFONTW":         {unsafe.Sizeof(logFont{}), 92},
		"NONCLIENTMETRICS": {unsafe.Sizeof(nonClientMetrics{}), 504},
	} {
		if c[0] != c[1] {
			t.Errorf("%s has %d bytes, want %d", name, c[0], c[1])
		}
	}
}

func TestCoordinates(t *testing.T) {
	for _, want := range []image.Point{{X: 3, Y: 4}, {X: -5, Y: 700}, {X: 1900, Y: -1}, {X: -32768, Y: 32767}} {
		lParam := uintptr(uint32(uint16(want.Y))<<16 | uint32(uint16(want.X)))
		if got := image.Pt(lo(lParam), hi(lParam)); got != want {
			t.Errorf("%#x is %v, want %v", lParam, got, want)
		}
	}
}

func TestBGR(t *testing.T) {
	im := &image.RGBA{Pix: []byte{1, 2, 3, 0, 4, 5, 6, 0, 99, 99, 99, 99, 7, 8, 9, 0, 10, 11, 12, 0}, Stride: 12, Rect: image.Rect(0, 0, 2, 2)}
	want := []byte{3, 2, 1, 255, 6, 5, 4, 255, 9, 8, 7, 255, 12, 11, 10, 255}
	large := make([]byte, 100)
	for _, dst := range [][]byte{nil, large} {
		if got := bgr(dst, im); !slices.Equal(got, want) {
			t.Errorf("%v, want %v", got, want)
		}
	}
	if &bgr(large, im)[0] != &large[0] {
		t.Error("the buffer was not used again")
	}
	if bgr(large, nil) != nil {
		t.Error("pixels without a picture")
	}
}
