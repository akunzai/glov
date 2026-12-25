package window

import (
	"image"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/akunzai/glov/windows/internal/viewer"
)

// backBuffer is a picture of the whole window, painted out of sight and then
// shown at once.
type backBuffer struct {
	dc, bitmap, old uintptr
	size            image.Point
}

func (b *backBuffer) fit(dc uintptr, size image.Point) {
	if b.size == size {
		return
	}
	b.free()
	b.dc, _, _ = procCreateCompatibleDC.Call(dc)
	b.bitmap, _, _ = procCreateCompatibleBitmap.Call(dc, uintptr(size.X), uintptr(size.Y))
	b.old, _, _ = procSelectObject.Call(b.dc, b.bitmap)
	b.size = size
}

func (b *backBuffer) free() {
	if b.dc != 0 {
		procSelectObject.Call(b.dc, b.old)
		procDeleteObject.Call(b.bitmap)
		procDeleteDC.Call(b.dc)
	}
	*b = backBuffer{}
}

// bgr turns im's pixels into a 32-bit DIB's, in dst if they fit there.
func bgr(dst []byte, im *image.RGBA) []byte {
	if im == nil {
		return nil
	}
	size := im.Rect.Size()
	n := size.X * size.Y * 4
	if cap(dst) < n {
		dst = make([]byte, n)
	}
	dst = dst[:n]
	for y := range size.Y {
		from, to := im.Pix[y*im.Stride:][:size.X*4], dst[y*size.X*4:][:size.X*4]
		for i := 0; i+3 < len(from) && i+3 < len(to); i += 4 {
			to[i], to[i+1], to[i+2], to[i+3] = from[i+2], from[i+1], from[i], 0xff
		}
	}
	return dst
}

func (w *window) paint() {
	var ps paintStruct
	dc, _, _ := procBeginPaint.Call(uintptr(w.hwnd), uintptr(unsafe.Pointer(&ps)))
	defer procEndPaint.Call(uintptr(w.hwnd), uintptr(unsafe.Pointer(&ps)))
	size := w.client()
	if dc == 0 || size.X <= 0 || size.Y <= 0 {
		return
	}
	w.back.fit(dc, size)
	to := w.back.dc
	black, _, _ := procGetStockObject.Call(blackBrush)
	all := rect{0, 0, int32(size.X), int32(size.Y)}
	procFillRect.Call(to, uintptr(unsafe.Pointer(&all)), black)
	if im := w.view.Frame; im != nil {
		from := im.Rect.Size()
		at := viewer.Fitted(w.view.Size, size)
		mode := uintptr(halftone)
		if at.Size() == from {
			mode = colorOnColor // pixel for pixel
		}
		procSetStretchBltMode.Call(to, mode)
		procSetBrushOrgEx.Call(to, 0, 0, 0)                                                             // which halftone needs set anew
		info := bitmapInfoHeader{Width: int32(from.X), Height: -int32(from.Y), Planes: 1, BitCount: 32} // from the top
		info.Size = uint32(unsafe.Sizeof(info))
		procStretchDIBits.Call(to, uintptr(at.Min.X), uintptr(at.Min.Y), uintptr(at.Dx()), uintptr(at.Dy()), 0, 0, uintptr(from.X), uintptr(from.Y),
			uintptr(unsafe.Pointer(&w.pixels[0])), uintptr(unsafe.Pointer(&info)), 0, srcCopy)
		if w.view.Away {
			w.shade(to, all, dim)
		}
	}
	banner := w.view.Banner
	if w.hinting && !w.view.Away {
		banner = hint
	}
	if banner != "" {
		w.banner(to, size, banner)
	}
	procBitBlt.Call(dc, 0, 0, uintptr(size.X), uintptr(size.Y), to, 0, 0, srcCopy)
}

// shade covers r with black, by alpha of 255.
func (w *window) shade(to uintptr, r rect, alpha uintptr) {
	dc, _, _ := procCreateCompatibleDC.Call(to)
	bitmap, _, _ := procCreateCompatibleBitmap.Call(to, 1, 1) // which begins black
	old, _, _ := procSelectObject.Call(dc, bitmap)
	procAlphaBlend.Call(to, uintptr(r.Left), uintptr(r.Top), uintptr(r.size().X), uintptr(r.size().Y), dc, 0, 0, 1, 1, alpha<<16)
	procSelectObject.Call(dc, old)
	procDeleteObject.Call(bitmap)
	procDeleteDC.Call(dc)
}

// banner writes s across the top.
func (w *window) banner(to uintptr, size image.Point, s string) {
	dpi := w.dpi()
	if w.fontDPI != dpi {
		procDeleteObject.Call(w.font)
		const getNonClientMetrics = 41
		m := nonClientMetrics{}
		m.Size = uint32(unsafe.Sizeof(m))
		procSystemParametersInfoForDpi.Call(getNonClientMetrics, uintptr(m.Size), uintptr(unsafe.Pointer(&m)), 0, dpi)
		w.font, _, _ = procCreateFontIndirect.Call(uintptr(unsafe.Pointer(&m.MessageFont)))
		w.fontDPI = dpi
	}
	old, _, _ := procSelectObject.Call(to, w.font)
	defer procSelectObject.Call(to, old)
	line, err := windows.UTF16FromString(s)
	if err != nil {
		return
	}
	margin := int32(6 * dpi / 96)
	const format = dtCenter | dtWordBreak | dtNoPrefix
	r := rect{margin, margin, int32(size.X) - margin, 0}
	procDrawText.Call(to, uintptr(unsafe.Pointer(&line[0])), uintptr(len(line)-1), uintptr(unsafe.Pointer(&r)), format|dtCalcRect)
	r = rect{margin, margin, int32(size.X) - margin, r.Bottom}
	w.shade(to, rect{0, 0, int32(size.X), r.Bottom + margin}, 191)
	procSetTextColor.Call(to, 0xffffff)
	procSetBkMode.Call(to, transparent)
	procDrawText.Call(to, uintptr(unsafe.Pointer(&line[0])), uintptr(len(line)-1), uintptr(unsafe.Pointer(&r)), format)
}
