//go:build windows

package hcs

import "strconv"

// WindowsVM describes a Windows VM: Secure Boot, no TPM, a screen, a keyboard,
// a pointer and one network adapter.
type WindowsVM struct {
	// Owner, User, CPUs, MemoryMiB, Disk and KeepRunning are LinuxVM's.
	Owner       string
	User        string
	CPUs        int
	MemoryMiB   int
	Disk        string
	KeepRunning bool
	// Media are ISO images attached after Disk, for the install: the first
	// one is booted once, and then what Windows Setup made bootable.
	Media []string
	// Adapter is the VM's network adapter.
	Adapter Adapter
	// Display is the named pipe the VM's worker process serves its screen
	// and input on, over RDP; only User can open it.
	Display string
}

// MaxScreenWidth and MaxScreenHeight are a Windows VM's largest screen mode. Its
// driver also offers the common ones up to that, from 640x480 to 1920x1080, and
// the guest chooses. A screenshot's PNG has to fit in api.MaxFrame as Base64,
// which one of a 4K screen may not.
const (
	MaxScreenWidth  = 2560
	MaxScreenHeight = 1600
)

// upToMaximum is the VideoMonitor's ResolutionType, which HCS takes only as a
// number and its published schema leaves out: Hyper-V's "Maximum" (Set-VMVideo
// -ResolutionType). Without it the guest is offered the one mode alone.
const upToMaximum = 2

// Adapter is a network adapter on an HCN endpoint. ID names the device in the
// guest: the same one on every start, or the guest installs it anew.
type Adapter struct{ ID, EndpointID, MacAddress string }

// MicrosoftWindowsTemplate is Hyper-V's "Microsoft Windows" Secure Boot
// template, which trusts only Windows' own boot loader.
const MicrosoftWindowsTemplate = "1734c6e8-3154-4dda-ba5f-a874cc483422"

// Document is the HCS compute system document for v.
func (v WindowsVM) Document() map[string]any {
	disks := map[string]any{"0": map[string]any{"Type": "VirtualDisk", "Path": v.Disk}}
	for i, iso := range v.Media {
		disks[strconv.Itoa(i+1)] = map[string]any{"Type": "Iso", "Path": iso}
	}
	return map[string]any{
		"Owner":                             v.Owner,
		"SchemaVersion":                     map[string]int{"Major": 2, "Minor": 5},
		"ShouldTerminateOnLastHandleClosed": !v.KeepRunning,
		"VirtualMachine": map[string]any{
			// Windows restarts itself, during Setup and for updates.
			"StopOnReset": false,
			"Services":    map[string]any{"Shutdown": map[string]any{}, "Heartbeat": map[string]any{}},
			"Chipset": map[string]any{
				"UseUtc": true,
				"Uefi": map[string]any{
					"ApplySecureBootTemplate": "Apply",
					"SecureBootTemplateId":    MicrosoftWindowsTemplate,
					"Console":                 "Default",
					"BootThis":                map[string]any{"DeviceType": "ScsiDrive", "DiskNumber": min(len(v.Media), 1), "DevicePath": "Primary"},
				},
			},
			"ComputeTopology": map[string]any{
				"Memory":    map[string]any{"SizeInMB": v.MemoryMiB},
				"Processor": map[string]any{"Count": v.CPUs},
			},
			"Devices": map[string]any{
				"HvSocket": hvSocket(v.User),
				"Scsi":     map[string]any{"Primary": map[string]any{"Attachments": disks}},
				"NetworkAdapters": map[string]any{v.Adapter.ID: map[string]string{
					"EndpointId": v.Adapter.EndpointID, "MacAddress": v.Adapter.MacAddress,
				}},
				"VideoMonitor": map[string]any{
					"HorizontalResolution": MaxScreenWidth, "VerticalResolution": MaxScreenHeight, "ResolutionType": upToMaximum,
					// Without AccessSids only administrators could open it.
					"ConnectionOptions": map[string]any{"NamedPipe": v.Display, "AccessSids": []string{v.User}},
				},
				"Keyboard": map[string]any{},
				"Mouse":    map[string]any{},
			},
		},
	}
}
