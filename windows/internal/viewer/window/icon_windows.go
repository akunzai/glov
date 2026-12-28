package window

import (
	_ "embed"
	"encoding/binary"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/akunzai/glov/windows/internal/api"
)

// The macOS viewer's icon, plain or with the badge of the guest's OS, rendered
// from Sources/GlovViewer/Icons: change them together. The sizes under 32
// pixels, where the badge cannot be made out, have none.
var (
	//go:embed icons/plain.ico
	plainIcon []byte
	//go:embed icons/windows.ico
	windowsIcon []byte
	//go:embed icons/linux.ico
	linuxIcon []byte
)

// Icon is the .ico file for the window of a VM. A Mac tells no OS: it runs
// Windows on the engine qemu and Linux on vz.
func Icon(vm api.VMInfo) []byte {
	switch {
	case vm.OS == api.Windows, vm.Engine == "qemu":
		return windowsIcon
	case vm.Engine == "vz":
		return linuxIcon
	}
	return plainIcon
}

// iconImage returns the image of an .ico file to show at size pixels: the
// smallest that is no smaller, or else the last, its largest.
// https://learn.microsoft.com/en-us/previous-versions/ms997538(v=msdn.10)
func iconImage(ico []byte, size int) []byte {
	const header, entry = 6, 16
	le := binary.LittleEndian
	var image []byte
	for i := range int(le.Uint16(ico[4:])) {
		e := ico[header+i*entry:]
		image = ico[le.Uint32(e[12:]):][:le.Uint32(e[8:])]
		width := int(e[0])
		if width == 0 {
			width = 256
		}
		if width >= size {
			break
		}
	}
	return image
}

// setIcons shows the window's icon in its title bar, and in the taskbar and
// Alt+Tab, at the sizes of the monitor it is on.
func (w *window) setIcons() {
	const smCxIcon, smCxSmIcon = 11, 49
	const iconSmall, iconBig = 0, 1
	for kind, metric := range map[uintptr]uintptr{iconSmall: smCxSmIcon, iconBig: smCxIcon} {
		size, _, _ := procGetSystemMetricsForDpi.Call(metric, w.dpi())
		image := iconImage(w.ico, int(size))
		const isIcon, version = 1, 0x00030000
		icon, _, _ := procCreateIconFromResourceEx.Call(uintptr(unsafe.Pointer(&image[0])), uintptr(len(image)), isIcon, version, size, size, 0)
		if icon == 0 {
			continue // keeps the one it has
		}
		procSendMessage.Call(uintptr(w.hwnd), wmSetIcon, kind, icon)
		if old := w.icons[kind]; old != 0 {
			procDestroyIcon.Call(uintptr(old))
		}
		w.icons[kind] = windows.Handle(icon)
	}
}
