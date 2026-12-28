package window

import (
	"image"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	gdi32    = windows.NewLazySystemDLL("gdi32.dll")
	msimg32  = windows.NewLazySystemDLL("msimg32.dll")
	imm32    = windows.NewLazySystemDLL("imm32.dll")
	dwmapi   = windows.NewLazySystemDLL("dwmapi.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	procRegisterClassEx               = user32.NewProc("RegisterClassExW")
	procCreateWindowEx                = user32.NewProc("CreateWindowExW")
	procDestroyWindow                 = user32.NewProc("DestroyWindow")
	procDefWindowProc                 = user32.NewProc("DefWindowProcW")
	procGetMessage                    = user32.NewProc("GetMessageW")
	procTranslateMessage              = user32.NewProc("TranslateMessage")
	procDispatchMessage               = user32.NewProc("DispatchMessageW")
	procPostMessage                   = user32.NewProc("PostMessageW")
	procPostQuitMessage               = user32.NewProc("PostQuitMessage")
	procShowWindow                    = user32.NewProc("ShowWindow")
	procSetForegroundWindow           = user32.NewProc("SetForegroundWindow")
	procSetWindowPos                  = user32.NewProc("SetWindowPos")
	procGetWindowPlacement            = user32.NewProc("GetWindowPlacement")
	procSetWindowPlacement            = user32.NewProc("SetWindowPlacement")
	procGetWindowLongPtr              = user32.NewProc("GetWindowLongPtrW")
	procSetWindowLongPtr              = user32.NewProc("SetWindowLongPtrW")
	procGetWindowRect                 = user32.NewProc("GetWindowRect")
	procGetClientRect                 = user32.NewProc("GetClientRect")
	procScreenToClient                = user32.NewProc("ScreenToClient")
	procAdjustWindowRectExForDpi      = user32.NewProc("AdjustWindowRectExForDpi")
	procGetDpiForWindow               = user32.NewProc("GetDpiForWindow")
	procSystemParametersInfoForDpi    = user32.NewProc("SystemParametersInfoForDpi")
	procMonitorFromWindow             = user32.NewProc("MonitorFromWindow")
	procGetMonitorInfo                = user32.NewProc("GetMonitorInfoW")
	procIsIconic                      = user32.NewProc("IsIconic")
	procIsZoomed                      = user32.NewProc("IsZoomed")
	procIsWindowArranged              = user32.NewProc("IsWindowArranged")
	procIsWindowVisible               = user32.NewProc("IsWindowVisible")
	procGetFocus                      = user32.NewProc("GetFocus")
	procSetCapture                    = user32.NewProc("SetCapture")
	procReleaseCapture                = user32.NewProc("ReleaseCapture")
	procSetTimer                      = user32.NewProc("SetTimer")
	procKillTimer                     = user32.NewProc("KillTimer")
	procGetKeyState                   = user32.NewProc("GetKeyState")
	procGetKeyboardLayout             = user32.NewProc("GetKeyboardLayout")
	procMapVirtualKeyEx               = user32.NewProc("MapVirtualKeyExW")
	procVkKeyScanEx                   = user32.NewProc("VkKeyScanExW")
	procLoadCursor                    = user32.NewProc("LoadCursorW")
	procCreateIconFromResourceEx      = user32.NewProc("CreateIconFromResourceEx")
	procDestroyCursor                 = user32.NewProc("DestroyCursor")
	procSetCursor                     = user32.NewProc("SetCursor")
	procGetCursorPos                  = user32.NewProc("GetCursorPos")
	procWindowFromPoint               = user32.NewProc("WindowFromPoint")
	procGetForegroundWindow           = user32.NewProc("GetForegroundWindow")
	procDestroyIcon                   = user32.NewProc("DestroyIcon")
	procGetSystemMetricsForDpi        = user32.NewProc("GetSystemMetricsForDpi")
	procSendMessage                   = user32.NewProc("SendMessageW")
	procCreateMenu                    = user32.NewProc("CreateMenu")
	procCreatePopupMenu               = user32.NewProc("CreatePopupMenu")
	procAppendMenu                    = user32.NewProc("AppendMenuW")
	procSetMenu                       = user32.NewProc("SetMenu")
	procDestroyMenu                   = user32.NewProc("DestroyMenu")
	procCheckMenuItem                 = user32.NewProc("CheckMenuItem")
	procEnableMenuItem                = user32.NewProc("EnableMenuItem")
	procInvalidateRect                = user32.NewProc("InvalidateRect")
	procBeginPaint                    = user32.NewProc("BeginPaint")
	procEndPaint                      = user32.NewProc("EndPaint")
	procFillRect                      = user32.NewProc("FillRect")
	procDrawText                      = user32.NewProc("DrawTextW")

	procCreateCompatibleDC     = gdi32.NewProc("CreateCompatibleDC")
	procCreateCompatibleBitmap = gdi32.NewProc("CreateCompatibleBitmap")
	procDeleteDC               = gdi32.NewProc("DeleteDC")
	procDeleteObject           = gdi32.NewProc("DeleteObject")
	procSelectObject           = gdi32.NewProc("SelectObject")
	procGetStockObject         = gdi32.NewProc("GetStockObject")
	procSetStretchBltMode      = gdi32.NewProc("SetStretchBltMode")
	procSetBrushOrgEx          = gdi32.NewProc("SetBrushOrgEx")
	procStretchDIBits          = gdi32.NewProc("StretchDIBits")
	procBitBlt                 = gdi32.NewProc("BitBlt")
	procSetTextColor           = gdi32.NewProc("SetTextColor")
	procSetBkMode              = gdi32.NewProc("SetBkMode")
	procCreateFontIndirect     = gdi32.NewProc("CreateFontIndirectW")

	procAlphaBlend            = msimg32.NewProc("AlphaBlend")
	procImmAssociateContext   = imm32.NewProc("ImmAssociateContext")
	procDwmGetWindowAttribute = dwmapi.NewProc("DwmGetWindowAttribute")
	procRtlMoveMemory         = kernel32.NewProc("RtlMoveMemory")
)

const (
	wmDestroy       = 0x0002
	wmSize          = 0x0005
	wmKillFocus     = 0x0008
	wmPaint         = 0x000f
	wmClose         = 0x0010
	wmEraseBkgnd    = 0x0014
	wmSetCursor     = 0x0020
	wmDisplayChange = 0x007e
	wmSetIcon       = 0x0080
	wmKeyDown       = 0x0100
	wmKeyUp         = 0x0101
	wmChar          = 0x0102
	wmSysKeyDown    = 0x0104
	wmSysKeyUp      = 0x0105
	wmCommand       = 0x0111
	wmTimer         = 0x0113
	wmInitMenuPopup = 0x0117
	wmMouseMove     = 0x0200
	wmLButtonDown   = 0x0201
	wmLButtonUp     = 0x0202
	wmLButtonDblClk = 0x0203
	wmRButtonDown   = 0x0204
	wmRButtonUp     = 0x0205
	wmRButtonDblClk = 0x0206
	wmMButtonDown   = 0x0207
	wmMButtonUp     = 0x0208
	wmMButtonDblClk = 0x0209
	wmMouseWheel    = 0x020a
	wmMouseHWheel   = 0x020e
	wmCaptureChange = 0x0215
	wmEnterSizeMove = 0x0231
	wmExitSizeMove  = 0x0232
	wmDpiChanged    = 0x02e0
	wmApp           = 0x8000

	csDblClks          = 0x8
	wsOverlappedWindow = 0x00cf0000
	wsClipChildren     = 0x02000000
	wsVisible          = 0x10000000
	wsPopup            = 0x80000000

	swShowNormal = 1

	swpNoSize       = 0x1
	swpNoMove       = 0x2
	swpNoZOrder     = 0x4
	swpNoActivate   = 0x10
	swpFrameChanged = 0x20

	srcCopy      = 0x00cc0020
	halftone     = 4
	colorOnColor = 3
	blackBrush   = 4
	transparent  = 1

	dtCenter    = 0x1
	dtWordBreak = 0x10
	dtCalcRect  = 0x400
	dtNoPrefix  = 0x800

	mfString    = 0x0
	mfGrayed    = 0x1
	mfChecked   = 0x8
	mfPopup     = 0x10
	mfByCommand = 0x0

	mapVKToChar = 2
	vkShift     = 0x10
	vkControl   = 0x11
	vkMenu      = 0x12
	vkLWin      = 0x5b
	vkRWin      = 0x5c
	vkLControl  = 0xa2
	vkRMenu     = 0xa5
)

// gwlStyle is the index GWL_STYLE.
const gwlStyle = ^uintptr(15) // -16

type rect struct{ Left, Top, Right, Bottom int32 }

func (r rect) size() image.Point {
	return image.Pt(int(r.Right-r.Left), int(r.Bottom-r.Top))
}

type point struct{ X, Y int32 }

type msg struct {
	Hwnd    windows.HWND
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      point
	Private uint32
}

type wndClassEx struct {
	Size, Style                        uint32
	WndProc                            uintptr
	ClsExtra, WndExtra                 int32
	Instance, Icon, Cursor, Background windows.Handle
	MenuName, ClassName                *uint16
	IconSm                             windows.Handle
}

type windowPlacement struct {
	Length, Flags, ShowCmd uint32
	Min, Max               point
	Normal                 rect
}

type monitorInfo struct {
	Size          uint32
	Monitor, Work rect
	Flags         uint32
}

type paintStruct struct {
	Hdc                uintptr
	Erase              int32
	Paint              rect
	Restore, IncUpdate int32
	Reserved           [32]byte
}

type bitmapInfoHeader struct {
	Size                         uint32
	Width, Height                int32
	Planes, BitCount             uint16
	Compression, SizeImage       uint32
	XPelsPerMeter, YPelsPerMeter int32
	ClrUsed, ClrImportant        uint32
}

type logFont struct {
	Height, Width, Escapement, Orientation, Weight                          int32
	Italic, Underline, StrikeOut, CharSet, OutPrecision, ClipPrecision, Qty byte
	PitchAndFamily                                                          byte
	FaceName                                                                [32]uint16
}

type nonClientMetrics struct {
	Size                                   uint32
	BorderWidth, ScrollWidth, ScrollHeight int32
	CaptionWidth, CaptionHeight            int32
	CaptionFont                            logFont
	SmCaptionWidth, SmCaptionHeight        int32
	SmCaptionFont                          logFont
	MenuWidth, MenuHeight                  int32
	MenuFont, StatusFont, MessageFont      logFont
	PaddedBorderWidth                      int32
}

// text is s for a call, which has to be in the call's own argument list.
func text(s string) *uint16 {
	p, err := windows.UTF16PtrFromString(s)
	if err != nil { // a NUL, which nothing shown here has
		panic(err)
	}
	return p
}

func lo(v uintptr) int { return int(int16(uint16(v))) }
func hi(v uintptr) int { return int(int16(uint16(v >> 16))) }

func keyDown(vk uintptr) bool {
	s, _, _ := procGetKeyState.Call(vk)
	return s&0x8000 != 0
}

// rectAt copies the RECT a message's lParam points to.
func rectAt(lParam uintptr) (r rect) {
	procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&r)), lParam, unsafe.Sizeof(r))
	return r
}
