package display

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/akunzai/glov/guest/internal/exec"
	"github.com/akunzai/glov/guest/proto"
)

// HelperCommand is the glov-guest argument that runs Apply in the console
// user's session: display settings belong to the session, and the Guest
// Service runs in session 0.
const HelperCommand = "display-set"

// Set is display.set: it runs this executable as HelperCommand in the console
// user's session and returns the mode it applied.
var Set = set

func set(p SetParams) (Mode, error) {
	if err := p.Validate(); err != nil {
		return Mode{}, err
	}
	self, err := os.Executable()
	if err != nil {
		return Mode{}, err
	}
	stdout, stderr, code, err := exec.RunUser([]string{self, HelperCommand, strconv.Itoa(p.Width), strconv.Itoa(p.Height)}, 20*time.Second)
	if err != nil {
		return Mode{}, err
	}
	if code != 0 {
		return Mode{}, proto.Errorf(proto.CodeOS, "%s exited with %d: %s", HelperCommand, code, strings.TrimSpace(string(stderr)))
	}
	var m Mode
	if err := json.Unmarshal(stdout, &m); err != nil {
		return Mode{}, proto.Errorf(proto.CodeOS, "%s printed %q: %v", HelperCommand, stdout, err)
	}
	return m, nil
}

// RunHelper is HelperCommand: it applies the mode Pick chooses for args
// (width, height) and prints it as JSON.
func RunHelper(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: %s WIDTH HEIGHT", HelperCommand)
	}
	w, errW := strconv.Atoi(args[0])
	h, errH := strconv.Atoi(args[1])
	if errW != nil || errH != nil {
		return fmt.Errorf("usage: %s WIDTH HEIGHT", HelperCommand)
	}
	if err := (SetParams{w, h}).Validate(); err != nil {
		return err
	}
	m, err := Apply(w, h)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(m)
}

// devMode is DEVMODEW for a display device.
// https://learn.microsoft.com/windows/win32/api/wingdi/ns-wingdi-devmodew
type devMode struct {
	DeviceName         [32]uint16
	SpecVersion        uint16
	DriverVersion      uint16
	Size               uint16
	DriverExtra        uint16
	Fields             uint32
	PositionX          int32
	PositionY          int32
	DisplayOrientation uint32
	DisplayFixedOutput uint32
	Color              int16
	Duplex             int16
	YResolution        int16
	TTOption           int16
	Collate            int16
	FormName           [32]uint16
	LogPixels          uint16
	BitsPerPel         uint32
	PelsWidth          uint32
	PelsHeight         uint32
	DisplayFlags       uint32
	DisplayFrequency   uint32
	ICMMethod          uint32
	ICMIntent          uint32
	MediaType          uint32
	DitherType         uint32
	Reserved1          uint32
	Reserved2          uint32
	PanningWidth       uint32
	PanningHeight      uint32
}

// sizeof(DEVMODEW) is 220 bytes.
var _ [220]byte = [unsafe.Sizeof(devMode{})]byte{}

const (
	enumCurrentSettings = 0xFFFFFFFF
	dmPelsWidth         = 0x00080000
	dmPelsHeight        = 0x00100000
)

var (
	user32                    = windows.NewLazySystemDLL("user32.dll")
	procEnumDisplaySettings   = user32.NewProc("EnumDisplaySettingsW")
	procChangeDisplaySettings = user32.NewProc("ChangeDisplaySettingsW")
)

func enumSettings(mode uint32) (devMode, bool) {
	dm := devMode{Size: uint16(unsafe.Sizeof(devMode{}))}
	r, _, _ := procEnumDisplaySettings.Call(0, uintptr(mode), uintptr(unsafe.Pointer(&dm)))
	return dm, r != 0
}

// Apply switches the primary display to the mode Pick chooses for w x h.
// It must run in the session whose display it changes.
func Apply(w, h int) (Mode, error) {
	cur, ok := enumSettings(enumCurrentSettings)
	if !ok {
		return Mode{}, fmt.Errorf("cannot read the current display mode")
	}
	var modes []Mode
	for i := uint32(0); ; i++ {
		dm, ok := enumSettings(i)
		if !ok {
			break
		}
		// Only modes at the current depth: the change keeps it.
		if dm.BitsPerPel == cur.BitsPerPel {
			modes = append(modes, Mode{int(dm.PelsWidth), int(dm.PelsHeight)})
		}
	}
	m, ok := Pick(modes, w, h)
	if !ok {
		return Mode{}, fmt.Errorf("the display driver offers no modes")
	}
	if int(cur.PelsWidth) == m.Width && int(cur.PelsHeight) == m.Height {
		return m, nil
	}
	cur.PelsWidth, cur.PelsHeight = uint32(m.Width), uint32(m.Height)
	cur.Fields = dmPelsWidth | dmPelsHeight
	// Flags 0 changes the mode for this session only; the host asks again on
	// every viewer connection.
	if r, _, _ := procChangeDisplaySettings.Call(uintptr(unsafe.Pointer(&cur)), 0); int32(r) != 0 {
		return Mode{}, fmt.Errorf("ChangeDisplaySettings %dx%d returned %d", m.Width, m.Height, int32(r))
	}
	return m, nil
}
