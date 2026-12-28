package window

import (
	"encoding/binary"
	"image"
	"unsafe"

	"github.com/akunzai/glov/windows/internal/viewer"
)

// maxCursorScale bounds the pointer: a glovd that claims a tiny frame must not
// get one that covers the screen.
const maxCursorScale = 4

// pointerAt is where in the client area the pointer is, and that area's size,
// if the window is in use and nothing covers it there. Any goroutine may call it.
func (w *window) pointerAt() (at, view image.Point, ok bool) {
	if front, _, _ := procGetForegroundWindow.Call(); front != uintptr(w.hwnd) {
		return at, view, false
	}
	var p point
	if r, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&p))); r == 0 {
		return at, view, false
	}
	// A POINT goes by value, in one register.
	if over, _, _ := procWindowFromPoint.Call(uintptr(uint32(p.X)) | uintptr(uint32(p.Y))<<32); over != uintptr(w.hwnd) {
		return at, view, false
	}
	procScreenToClient.Call(uintptr(w.hwnd), uintptr(unsafe.Pointer(&p)))
	return image.Pt(int(p.X), int(p.Y)), w.client(), true
}

func (w *window) overPicture() bool {
	at, view, ok := w.pointerAt()
	return ok && at.In(viewer.Fitted(w.view.Size, view))
}

// showCursor gives this PC's pointer the guest's shape, or the arrow.
func (w *window) showCursor() {
	cursor := w.cursor
	if cursor == 0 {
		cursor = w.arrow
	}
	procSetCursor.Call(cursor)
}

// setCursor makes the cursor of view.Pointer, at the scale of the picture.
func (w *window) setCursor() {
	scale := 0.0
	if w.view.Pointer != nil && w.view.Size.X > 0 {
		scale = min(float64(viewer.Fitted(w.view.Size, w.client()).Dx())/float64(w.view.Size.X), maxCursorScale)
	}
	old := w.cursor
	w.cursor = 0
	if scale > 0 {
		w.cursor = newCursor(w.view.Pointer, scale)
	}
	// Windows asks again only once the pointer moves; one at rest is changed here.
	if (w.cursor != 0 || old != 0) && w.overPicture() {
		w.showCursor()
	}
	if old != 0 {
		procDestroyCursor.Call(old) // no longer shown over the picture
	}
}

// newCursor returns 0 if Windows makes no cursor of p.
func newCursor(p *viewer.PointerShape, scale float64) uintptr {
	size := p.Image.Rect.Size()
	data := cursorImage(p)
	side := func(n int) uintptr { return uintptr(max(1, int(float64(n)*scale+0.5))) }
	const isCursor, version = 0, 0x00030000
	cursor, _, _ := procCreateIconFromResourceEx.Call(uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), isCursor, version, side(size.X), side(size.Y), 0)
	return cursor
}

// cursorImage is p as a cursor resource: the hot spot, then a bitmap of 32
// bits a pixel, bottom row first, and its AND mask, which counts where a
// pointer is transparent all over.
// https://learn.microsoft.com/en-us/windows/win32/menurc/localheader
func cursorImage(p *viewer.PointerShape) []byte {
	le := binary.LittleEndian
	size := p.Image.Rect.Size()
	b := le.AppendUint16(nil, uint16(p.Hot.X))
	b = le.AppendUint16(b, uint16(p.Hot.Y))
	header := bitmapInfoHeader{Width: int32(size.X), Height: int32(2 * size.Y), Planes: 1, BitCount: 32}
	header.Size = uint32(unsafe.Sizeof(header))
	b = append(b, unsafe.Slice((*byte)(unsafe.Pointer(&header)), header.Size)...)
	stride := (size.X + 31) / 32 * 4
	mask := make([]byte, stride*size.Y)
	for row := range size.Y {
		y := size.Y - 1 - row
		for x := range size.X {
			c := p.Image.NRGBAAt(x, y)
			if c.A == 0 {
				mask[row*stride+x/8] |= 0x80 >> (x % 8)
				b = append(b, 0, 0, 0, 0) // with a colour the mask would invert
				continue
			}
			b = append(b, c.B, c.G, c.R, c.A)
		}
	}
	return append(b, mask...)
}
