// Package window is glov view's window: it paints what a viewer.Viewer has
// and hands it the keyboard, the pointer and the wheel. Nothing in it waits
// for glovd.
package window

import (
	"context"
	"fmt"
	"image"
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/viewer"
)

const (
	// wmChanged says that the Viewer has something new to show.
	wmChanged = wmApp + 1

	timerVisible = 1
	timerHint    = 2

	menuCtrlAltDel = 1
	menuReadOnly   = 2
	menuFullScreen = 3

	hint     = "Press Ctrl+Alt+Enter to leave full screen"
	hintTime = 4 * time.Second
	// dim is how much black covers the last frame while the VM is away, of 255.
	dim = 140
)

type window struct {
	hwnd windows.HWND
	menu uintptr
	v    *viewer.Viewer
	// ico is the .ico file that icons, the small and the big one, are made of.
	ico   []byte
	icons [2]windows.Handle
	// arrow is Windows' own. cursor is what view.Pointer looks like at
	// cursorScale, or 0.
	arrow, cursor uintptr
	cursorScale   float64
	// posted: a wmChanged is on its way.
	posted atomic.Bool

	view viewer.View
	// pixels are the frame's as GDI wants them: blue, green, red.
	pixels []byte
	keys   viewer.Keyboard
	ptr    viewer.Pointer
	layout uintptr
	altGr  bool // layout has one

	sizing  bool // the user is dragging the window or its edge
	full    bool
	hinting bool
	restore windowPlacement // to when full screen is left
	back    backBuffer
	font    uintptr
	fontDPI uintptr
}

// Run opens a window titled title, with the icon of the .ico file ico, for the
// Viewer that start makes, and returns once it is closed or ctx ends. start is
// given what to call when the Viewer changed.
func Run(ctx context.Context, title string, ico []byte, start func(changed func()) *viewer.Viewer) error {
	runtime.LockOSThread() // a window belongs to a thread
	defer runtime.UnlockOSThread()
	const perMonitorV2 = ^uintptr(3) // -4
	if ok, _, err := procSetProcessDpiAwarenessContext.Call(perMonitorV2); ok == 0 {
		return fmt.Errorf("make the window DPI-aware: %w", err)
	}
	w := &window{ico: ico}
	if err := w.create(title); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w.v = start(func() {
		if w.posted.CompareAndSwap(false, true) {
			procPostMessage.Call(uintptr(w.hwnd), wmChanged, 0, 0)
		}
	})
	w.v.PointerAt = w.pointerAt
	w.changed()
	w.resized()
	stop := context.AfterFunc(ctx, func() { procPostMessage.Call(uintptr(w.hwnd), wmClose, 0, 0) })
	defer stop()
	go w.v.Run(ctx)

	procSetTimer.Call(uintptr(w.hwnd), timerVisible, 1000, 0)
	procShowWindow.Call(uintptr(w.hwnd), swShowNormal)
	procSetForegroundWindow.Call(uintptr(w.hwnd))
	return w.loop()
}

func (w *window) create(title string) error {
	var instance windows.Handle
	if err := windows.GetModuleHandleEx(0, nil, &instance); err != nil {
		return err
	}
	const idcArrow = 32512
	w.arrow, _, _ = procLoadCursor.Call(0, idcArrow)
	name := text("glov-view")
	class := wndClassEx{Style: csDblClks, WndProc: windows.NewCallback(w.proc), Instance: instance,
		Cursor: windows.Handle(w.arrow), ClassName: name}
	class.Size = uint32(unsafe.Sizeof(class))
	if r, _, err := procRegisterClassEx.Call(uintptr(unsafe.Pointer(&class))); r == 0 {
		return fmt.Errorf("register the window class: %w", err)
	}
	w.menu = newMenu()
	const useDefault = 0x80000000
	hwnd, _, err := procCreateWindowEx.Call(0, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(text(title))), wsOverlappedWindow|wsClipChildren,
		useDefault, useDefault, 800, 600, 0, w.menu, uintptr(instance), 0)
	if hwnd == 0 {
		return fmt.Errorf("open a window: %w", err)
	}
	w.hwnd = windows.HWND(hwnd)
	w.setIcons()
	// No input method composes here: the guest has its own, and only what a key
	// types by itself can be sent.
	procImmAssociateContext.Call(hwnd, 0)
	w.setClient(image.Pt(1280, 800), true)
	return nil
}

func newMenu() uintptr {
	bar, _, _ := procCreateMenu.Call()
	for _, m := range []struct {
		title string
		items []string
		ids   []uintptr
	}{
		{"&Input", []string{"Send Ctrl+Alt+&Delete", "&Read-only"}, []uintptr{menuCtrlAltDel, menuReadOnly}},
		{"&View", []string{"&Full Screen\tCtrl+Alt+Enter"}, []uintptr{menuFullScreen}},
	} {
		popup, _, _ := procCreatePopupMenu.Call()
		for i, item := range m.items {
			procAppendMenu.Call(popup, mfString, m.ids[i], uintptr(unsafe.Pointer(text(item))))
		}
		procAppendMenu.Call(bar, mfPopup, popup, uintptr(unsafe.Pointer(text(m.title))))
	}
	return bar
}

// loop runs the window until it is gone.
func (w *window) loop() error {
	for {
		var m msg
		switch r, _, err := procGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0); int32(r) {
		case -1:
			return fmt.Errorf("read the window's messages: %w", err)
		case 0:
			return nil
		}
		translate, dispatch := true, true
		if m.Hwnd == w.hwnd {
			translate, dispatch = w.key(m)
		}
		if translate {
			procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		}
		if dispatch {
			procDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
		}
	}
}

// forward sends op, made on what the window shows, unless that is out of date.
func (w *window) forward(op viewer.Op, hint bool) {
	if w.view.Live {
		w.v.Forward(w.view.Ticket, op, hint)
	}
}

// key handles a key message, before Windows makes characters or menus of it.
func (w *window) key(m msg) (translate, dispatch bool) {
	var action viewer.Action
	var op viewer.Op
	repeat := false
	switch m.Message {
	case wmKeyDown, wmSysKeyDown:
		repeat = m.LParam&(1<<30) != 0
		action, op = w.keys.Down(w.pressed(uint16(m.WParam), repeat), w.view.Forwards)
	case wmKeyUp, wmSysKeyUp:
		action, op = w.keys.Up(uint16(m.WParam), w.view.Forwards)
	default:
		return true, true
	}
	switch action {
	case viewer.Send:
		w.forward(op, repeat)
	case viewer.FullScreen:
		w.toggleFullScreen()
	case viewer.Translate:
		return true, false
	case viewer.Local:
		return true, true
	}
	return false, false
}

// pressed describes the key vk with the modifiers held as its message was sent.
func (w *window) pressed(vk uint16, repeat bool) viewer.Key {
	layout, _, _ := procGetKeyboardLayout.Call(0)
	if layout != w.layout {
		w.layout, w.altGr = layout, hasAltGr(layout)
	}
	base, _, _ := procMapVirtualKeyEx.Call(uintptr(vk), mapVKToChar, layout)
	return viewer.Key{VK: vk, Base: rune(base & 0xffff), Repeat: repeat,
		Ctrl: keyDown(vkControl), Alt: keyDown(vkMenu), Shift: keyDown(vkShift), Win: keyDown(vkLWin) || keyDown(vkRWin),
		// Windows presses the left Ctrl along with AltGr.
		AltGr: w.altGr && keyDown(vkRMenu) && keyDown(vkLControl)}
}

// hasAltGr reports whether a keyboard layout types some character with Ctrl
// and Alt, as those with an AltGr key do.
func hasAltGr(layout uintptr) bool {
	for r := uintptr(0x20); r <= 0x20ac; r++ { // to the euro sign
		if r == 0x180 {
			r = 0x20ac
		}
		const ctrlAlt = 6
		if k, _, _ := procVkKeyScanEx.Call(r, layout); int16(k) != -1 && k>>8&ctrlAlt == ctrlAlt {
			return true
		}
	}
	return false
}

func (w *window) proc(hwnd windows.HWND, message uint32, wParam, lParam uintptr) uintptr {
	if w.v == nil { // still being made
		return w.def(hwnd, message, wParam, lParam)
	}
	switch message {
	case wmChanged:
		w.posted.Store(false)
		w.changed()
		return 0
	case wmPaint:
		w.paint()
		return 0
	case wmEraseBkgnd:
		return 1 // paint covers everything, at once
	case wmSize:
		w.resized()
		return 0
	case wmSetCursor:
		const htClient = 1
		if lParam&0xffff == htClient && w.overPicture() {
			w.showCursor()
			return 1
		}
	case wmEnterSizeMove:
		w.sizing = true
	case wmExitSizeMove:
		w.sizing = false
		w.snug()
	case wmDpiChanged:
		w.setIcons()
		if w.full {
			w.coverMonitor()
			return 0
		}
		r := rectAt(lParam)
		procSetWindowPos.Call(uintptr(w.hwnd), 0, uintptr(r.Left), uintptr(r.Top), uintptr(r.size().X), uintptr(r.size().Y), swpNoZOrder|swpNoActivate)
		w.invalidate()
		return 0
	case wmDisplayChange:
		if w.full {
			w.coverMonitor()
		}
	case wmTimer:
		if wParam == timerHint {
			w.endHint()
		}
		w.v.SetPaused(!w.visible())
		return 0
	case wmChar:
		if op, ok := viewer.Text(rune(wParam)); ok {
			w.forward(op, lParam&(1<<30) != 0)
		}
		return 0
	case wmKillFocus:
		w.keys.Interrupt()
	case wmMouseMove, wmLButtonDown, wmLButtonDblClk, wmLButtonUp, wmRButtonDown, wmRButtonDblClk, wmRButtonUp, wmMButtonDown, wmMButtonDblClk, wmMButtonUp:
		w.mouse(message, image.Pt(lo(lParam), hi(lParam)))
		return 0
	case wmCaptureChange:
		w.ptr.Cancel()
	case wmMouseWheel:
		w.wheel(lParam, 0, -hi(wParam)) // up is positive
		return 0
	case wmMouseHWheel:
		w.wheel(lParam, hi(wParam), 0)
		return 1
	case wmInitMenuPopup:
		check, enable := uintptr(0), uintptr(mfGrayed)
		if w.view.ReadOnly {
			check = mfChecked
		}
		if w.view.Live {
			enable = 0
		}
		procCheckMenuItem.Call(w.menu, menuReadOnly, mfByCommand|check)
		procEnableMenuItem.Call(w.menu, menuCtrlAltDel, mfByCommand|enable)
	case wmCommand:
		switch wParam & 0xffff {
		case menuCtrlAltDel:
			w.forward(viewer.Op{Method: api.MethodKey, Text: "ctrl+alt+delete"}, false)
		case menuReadOnly:
			w.v.SetReadOnly(!w.view.ReadOnly)
		case menuFullScreen:
			w.toggleFullScreen()
		}
		return 0
	case wmDestroy:
		if w.full {
			procDestroyMenu.Call(w.menu) // which is not the window's now
		}
		w.back.free()
		if w.cursor != 0 {
			procSetCursor.Call(w.arrow)
			procDestroyCursor.Call(w.cursor)
			w.cursor = 0
		}
		procPostQuitMessage.Call(0)
		return 0
	}
	return w.def(hwnd, message, wParam, lParam)
}

func (w *window) def(hwnd windows.HWND, message uint32, wParam, lParam uintptr) uintptr {
	r, _, _ := procDefWindowProc.Call(uintptr(hwnd), uintptr(message), wParam, lParam)
	return r
}

// visible reports whether anybody can see the window: it is not minimized,
// hidden, or on another virtual desktop.
func (w *window) visible() bool {
	iconic, _, _ := procIsIconic.Call(uintptr(w.hwnd))
	visible, _, _ := procIsWindowVisible.Call(uintptr(w.hwnd))
	const cloaked = 14
	var hidden uint32
	procDwmGetWindowAttribute.Call(uintptr(w.hwnd), cloaked, uintptr(unsafe.Pointer(&hidden)), unsafe.Sizeof(hidden))
	return iconic == 0 && visible != 0 && hidden == 0
}

func (w *window) client() image.Point {
	var r rect
	procGetClientRect.Call(uintptr(w.hwnd), uintptr(unsafe.Pointer(&r)))
	return r.size()
}

func (w *window) invalidate() { procInvalidateRect.Call(uintptr(w.hwnd), 0, 0) }

func (w *window) resized() {
	visible := w.visible()
	w.v.SetPaused(!visible)
	if size := w.client(); visible && size.X > 0 {
		w.v.Resized(size)
	}
	w.setCursor()
	w.invalidate()
}

// changed takes over what the Viewer has.
func (w *window) changed() {
	old := w.view
	w.view = w.v.View()
	if w.view == old {
		return
	}
	if w.view.Frame != old.Frame {
		w.pixels = bgr(w.pixels, w.view.Frame)
	}
	// A guest that follows the window must not resize it in turn, nor must the
	// boot screen of a VM that was started with the window open.
	follow := !w.view.Fits
	if old.Size == (image.Point{}) {
		follow = !old.Away
	}
	if w.view.Size != old.Size && follow {
		if zoomed, _, _ := procIsZoomed.Call(uintptr(w.hwnd)); zoomed == 0 && !w.full && w.visible() {
			w.setClient(w.view.Size, false)
		}
	}
	if w.view.Pointer != old.Pointer || w.view.Size != old.Size {
		w.setCursor()
	}
	if w.view.Fit != old.Fit {
		w.snug()
	}
	w.invalidate()
}

// snug takes the black bars off the window: a guest has only some screen
// sizes, and so rarely the window's. Its size is the user's while they drag it, and
// Windows' while it is maximized or snapped to a side of the screen.
func (w *window) snug() {
	arranged := uintptr(0)
	if procIsWindowArranged.Find() == nil { // since Windows 10 1903
		arranged, _, _ = procIsWindowArranged.Call(uintptr(w.hwnd))
	}
	zoomed, _, _ := procIsZoomed.Call(uintptr(w.hwnd))
	if w.sizing || w.full || zoomed != 0 || arranged != 0 || !w.visible() {
		return
	}
	view, screen := w.client(), w.view.Size
	if w.view.Fits && !w.view.ReadOnly {
		if w.view.Fit.View != view {
			return // the guest has yet to answer for this size
		}
		screen = w.view.Fit.Screen
	}
	if size := viewer.Snug(screen, view); size != view {
		w.place(size, false)
	}
}

func (w *window) monitor() monitorInfo {
	const nearest = 2
	m, _, _ := procMonitorFromWindow.Call(uintptr(w.hwnd), nearest)
	info := monitorInfo{Size: uint32(unsafe.Sizeof(monitorInfo{}))}
	procGetMonitorInfo.Call(m, uintptr(unsafe.Pointer(&info)))
	return info
}

func (w *window) dpi() uintptr {
	dpi, _, _ := procGetDpiForWindow.Call(uintptr(w.hwnd))
	return dpi
}

// setClient sizes the window for a frame. It stays where it is as far as it fits
// on its monitor, or is centred there.
func (w *window) setClient(frame image.Point, centre bool) {
	w.place(viewer.ViewSize(frame, w.monitor().Work.size().Sub(w.border())), centre)
}

// border is how much larger the window is than what it shows.
func (w *window) border() image.Point {
	var border rect
	procAdjustWindowRectExForDpi.Call(uintptr(unsafe.Pointer(&border)), wsOverlappedWindow, 1, 0, w.dpi())
	return border.size()
}

// place gives the window room for a view of this size, as setClient does.
func (w *window) place(view image.Point, centre bool) {
	work := w.monitor().Work
	size := view.Add(w.border())
	var at rect
	procGetWindowRect.Call(uintptr(w.hwnd), uintptr(unsafe.Pointer(&at)))
	x, y := int(at.Left), int(at.Top)
	if centre {
		x, y = int(work.Left)+(work.size().X-size.X)/2, int(work.Top)+(work.size().Y-size.Y)/2
	}
	x = max(int(work.Left), min(x, int(work.Right)-size.X))
	y = max(int(work.Top), min(y, int(work.Bottom)-size.Y))
	procSetWindowPos.Call(uintptr(w.hwnd), 0, uintptr(x), uintptr(y), uintptr(size.X), uintptr(size.Y), swpNoZOrder|swpNoActivate)
}

func (w *window) toggleFullScreen() {
	w.full = !w.full
	if !w.full {
		w.endHint()
		procSetWindowLongPtr.Call(uintptr(w.hwnd), gwlStyle, wsOverlappedWindow|wsClipChildren|wsVisible)
		procSetMenu.Call(uintptr(w.hwnd), w.menu)
		procSetWindowPlacement.Call(uintptr(w.hwnd), uintptr(unsafe.Pointer(&w.restore)))
		procSetWindowPos.Call(uintptr(w.hwnd), 0, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoZOrder|swpFrameChanged)
		return
	}
	w.restore.Length = uint32(unsafe.Sizeof(w.restore))
	procGetWindowPlacement.Call(uintptr(w.hwnd), uintptr(unsafe.Pointer(&w.restore)))
	w.hinting = true
	procSetTimer.Call(uintptr(w.hwnd), timerHint, uintptr(hintTime/time.Millisecond), 0)
	procSetMenu.Call(uintptr(w.hwnd), 0)
	procSetWindowLongPtr.Call(uintptr(w.hwnd), gwlStyle, wsPopup|wsClipChildren|wsVisible)
	w.coverMonitor()
}

func (w *window) coverMonitor() {
	r := w.monitor().Monitor
	procSetWindowPos.Call(uintptr(w.hwnd), 0, uintptr(r.Left), uintptr(r.Top), uintptr(r.size().X), uintptr(r.size().Y), swpFrameChanged)
	w.invalidate()
}

func (w *window) endHint() {
	w.hinting = false
	procKillTimer.Call(uintptr(w.hwnd), timerHint)
	w.invalidate()
}

func (w *window) mouse(message uint32, at image.Point) {
	if message == wmMouseMove {
		// As on a Mac, the guest's pointer follows only over the window in use.
		if focus, _, _ := procGetFocus.Call(); focus != uintptr(w.hwnd) || w.ptr.Pressed() {
			return
		}
		if p, ok := viewer.GuestPoint(at, w.client(), w.view.Size, false); ok {
			w.forward(viewer.Op{Method: api.MethodMove, X: p.X, Y: p.Y}, true)
		}
		return
	}
	button := "left"
	switch message {
	case wmRButtonDown, wmRButtonDblClk, wmRButtonUp:
		button = "right"
	case wmMButtonDown, wmMButtonDblClk, wmMButtonUp:
		button = "middle"
	}
	w.keys.Interrupt()
	switch message {
	case wmLButtonUp, wmRButtonUp, wmMButtonUp:
		p, _ := viewer.GuestPoint(at, w.client(), w.view.Size, true)
		if op, ok := w.ptr.Release(button, p, w.view.Ticket); ok {
			w.forward(op, false)
		}
		if !w.ptr.Pressed() { // another button may still be dragging
			procReleaseCapture.Call()
		}
	default:
		p, ok := viewer.GuestPoint(at, w.client(), w.view.Size, false)
		if !ok || !w.view.Live {
			return
		}
		if w.ptr.Pressed() {
			return // capturing again would cancel the drag that goes on
		}
		procSetCapture.Call(uintptr(w.hwnd)) // for a release outside the window
		w.ptr.Press(button, p, message == wmLButtonDblClk || message == wmRButtonDblClk || message == wmMButtonDblClk, w.view.Ticket)
	}
}

func (w *window) wheel(lParam uintptr, dx, dy int) {
	at := point{int32(lo(lParam)), int32(hi(lParam))} // of the screen
	procScreenToClient.Call(uintptr(w.hwnd), uintptr(unsafe.Pointer(&at)))
	w.keys.Interrupt()
	p, ok := viewer.GuestPoint(image.Pt(int(at.X), int(at.Y)), w.client(), w.view.Size, false)
	if !ok || !w.view.Live {
		return
	}
	if op, ok := w.ptr.Wheel(p, dx, dy, w.view.Ticket); ok {
		w.forward(op, false)
	}
}
