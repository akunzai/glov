package keepawake

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32                 = windows.NewLazySystemDLL("kernel32.dll")
	procGetSystemPowerStatus = kernel32.NewProc("GetSystemPowerStatus")
	procPowerCreateRequest   = kernel32.NewProc("PowerCreateRequest")
	procPowerSetRequest      = kernel32.NewProc("PowerSetRequest")
	procPowerClearRequest    = kernel32.NewProc("PowerClearRequest")
)

const (
	powerRequestContextVersion      = 0
	powerRequestContextSimpleString = 0x1
	powerRequestSystemRequired      = 1
	acLineOffline                   = 0
)

// reasonContext is REASON_CONTEXT with its simple string; the blank field
// fills out the union to the size of its detailed form.
type reasonContext struct {
	Version, Flags uint32
	Reason         *uint16
	_              [8 + 2*unsafe.Sizeof(uintptr(0))]byte
}

// systemPowerStatus is SYSTEM_POWER_STATUS.
type systemPowerStatus struct {
	ACLineStatus, BatteryFlag, BatteryLifePercent, SystemStatusFlag byte
	BatteryLifeTime, BatteryFullLifeTime                            uint32
}

// System is the host's own power state, through a process-wide power
// request that powercfg /requests lists under SYSTEM with Reason.
type System struct{}

// OnAC is false only when Windows says the host runs on battery; a desktop
// reports AC, and an unknown status counts as AC.
func (System) OnAC() bool {
	var s systemPowerStatus
	if r, _, _ := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&s))); r == 0 {
		return true
	}
	return s.ACLineStatus != acLineOffline
}

func (System) Hold() (func(), error) {
	reason, err := windows.UTF16PtrFromString(Reason)
	if err != nil {
		return nil, err
	}
	ctx := reasonContext{Version: powerRequestContextVersion, Flags: powerRequestContextSimpleString, Reason: reason}
	r, _, err := procPowerCreateRequest.Call(uintptr(unsafe.Pointer(&ctx)))
	h := windows.Handle(r)
	if h == windows.InvalidHandle || h == 0 {
		return nil, fmt.Errorf("PowerCreateRequest: %w", err)
	}
	if r, _, err := procPowerSetRequest.Call(uintptr(h), powerRequestSystemRequired); r == 0 {
		windows.CloseHandle(h)
		return nil, fmt.Errorf("PowerSetRequest: %w", err)
	}
	return func() {
		procPowerClearRequest.Call(uintptr(h), powerRequestSystemRequired)
		windows.CloseHandle(h)
	}, nil
}
