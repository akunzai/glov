package vmrun

import (
	"encoding/json/jsontext"
	"net"

	"github.com/akunzai/glov/windows/internal/egress"
)

// ConsoleLog is the serial console's log in the VM's directory, written
// anew on every start by glovd.
const ConsoleLog = "console.log"

// PeerPort is the host's hv_sock (vsock) port an isolated guest's glov-peer
// connects to (docs/guest-protocol.md "Peer VMs").
const PeerPort = 4026

// MountPort is the host's hv_sock (vsock) port a guest's mounted shares
// connect to (docs/guest-protocol.md "Mounted shares").
const MountPort = 4027

// Spec is what starting a VM takes.
type Spec struct {
	// ID is the VM's GUID, its HCS ID and hv_sock VM ID.
	ID   string
	Name string
	// OS is api.Windows for a Windows VM, empty for a Linux one.
	OS string
	// Media are the ISO images a Windows VM is installed from, the bootable
	// one first. Such a VM is turned off when glovd goes away.
	Media []string
	// Dir is the VM's directory; the serial console is logged there.
	Dir      string
	Disk     string
	BaseDisk string
	// Storage is broker.CreateParams.Storage: where Disk is when not in the
	// glov home.
	Storage string
	// Template, if set, lies between BaseDisk and Disk (a frozen VM).
	Template string
	// Snapshots are the snapshot disks between Template (or BaseDisk) and
	// Disk, newest first.
	Snapshots []string
	CPUs      int
	MemoryMiB int
	// SecureBoot boots with Secure Boot (Debian and Ubuntu).
	SecureBoot bool
	// Egress serves a Linux guest's connections to hv_sock port
	// egress.Port, its only way out: the VM has no network adapter. Start
	// refuses a Linux VM without one (a record from before every VM was
	// isolated). A Windows VM has none: glov-broker gives it an adapter.
	Egress *egress.Proxy
	// Peers serves an isolated guest's connections to hv_sock port PeerPort
	// until the listener closes: what it asks of the Windows VMs its owner
	// allowed it (glov peer). Set along with Egress.
	Peers func(net.Listener)
	// Mounts serves the guest's connections to hv_sock port MountPort until the
	// listener closes. Set along with Egress.
	Mounts func(net.Listener)
	// OnReady, if set, runs in its own goroutine each time a connection to
	// the Guest Service becomes ready (a boot, or a reconnect), as macOS
	// delivers a harness's tmpfs secrets.
	OnReady func()
	// OnStopped, if set, runs once the VM has stopped, before it can start
	// again: it must not block.
	OnStopped func()
	// OnNotify, if set, receives the Guest Service's notifications that
	// the VM's session does not handle itself (sync.changed), on the
	// session's read loop: it must not block.
	OnNotify func(method string, params jsontext.Value)
}
