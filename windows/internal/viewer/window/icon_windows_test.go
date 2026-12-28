package window

import (
	"bytes"
	"image/png"
	"testing"
	"unsafe"

	"github.com/akunzai/glov/windows/internal/api"
)

func TestIcon(t *testing.T) {
	for _, c := range []struct {
		vm   api.VMInfo
		want []byte
	}{
		{api.VMInfo{OS: api.Windows, Engine: "hcs"}, windowsIcon},
		{api.VMInfo{Engine: "qemu"}, windowsIcon},
		{api.VMInfo{Engine: "vz"}, linuxIcon},
		{api.VMInfo{Engine: "something-new"}, plainIcon},
	} {
		if got := Icon(c.vm); &got[0] != &c.want[0] {
			t.Errorf("%+v has another icon", c.vm)
		}
	}
}

func TestIconImages(t *testing.T) {
	for name, ico := range map[string][]byte{"plain": plainIcon, "windows": windowsIcon, "linux": linuxIcon} {
		for size, want := range map[int]int{16: 16, 17: 20, 24: 24, 32: 32, 60: 64, 96: 256, 300: 256} {
			data := iconImage(ico, size)
			im, err := png.DecodeConfig(bytes.NewReader(data))
			if err != nil || im.Width != want || im.Height != want {
				t.Errorf("%s at %d is %dx%d, want %d: %v", name, size, im.Width, im.Height, want, err)
			}
			icon, _, err := procCreateIconFromResourceEx.Call(uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), 1, 0x00030000, uintptr(size), uintptr(size), 0)
			if icon == 0 {
				t.Errorf("%s at %d: Windows makes no icon of it: %v", name, size, err)
				continue
			}
			procDestroyIcon.Call(icon)
		}
	}
}
