package transport

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// AF_HYPERV sockets.
// https://learn.microsoft.com/en-us/virtualization/hyper-v-on-windows/user-guide/make-integration-service
const (
	afHyperV      = 34
	hvProtocolRaw = 1
)

// hvParent is HV_GUID_PARENT, the address of the host this guest runs on.
var hvParent = windows.GUID{Data1: 0xa42e7cda, Data2: 0xd03f, Data3: 0x480c, Data4: [8]byte{0x9c, 0xc2, 0xa4, 0xde, 0x20, 0xab, 0xb8, 0x78}}

// sockaddrHv is SOCKADDR_HV.
type sockaddrHv struct {
	family, _ uint16
	vmID      windows.GUID
	serviceID windows.GUID
}

// vsockService is the hv_sock service ID of a vsock port, the one a Linux
// guest's port has too.
func vsockService(port uint32) windows.GUID {
	return windows.GUID{Data1: port, Data2: 0xfacb, Data3: 0x11e6, Data4: [8]byte{0xbd, 0x58, 0x64, 0x00, 0x6a, 0x79, 0x86, 0xd3}}
}

// x/sys/windows has no public way to pass SOCKADDR_HV.
var (
	ws2        = windows.NewLazySystemDLL("ws2_32.dll")
	procBind   = ws2.NewProc("bind")
	procAccept = ws2.NewProc("accept")
)

// OnHyperV reports whether this guest runs on Hyper-V, whose host reaches it
// over hv_sock instead of virtio-serial.
func OnHyperV() bool {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `HARDWARE\DESCRIPTION\System\BIOS`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	maker, _, _ := k.GetStringValue("SystemManufacturer")
	product, _, _ := k.GetStringValue("SystemProductName")
	return isHyperV(maker, product)
}

func isHyperV(maker, product string) bool {
	return maker == "Microsoft Corporation" && product == "Virtual Machine"
}

// ListenHvsock listens on the hv_sock service ID of a vsock port.
func ListenHvsock(port uint32) (Listener, error) {
	return listenHvsock(vsockService(port))
}

func listenHvsock(service windows.GUID) (Listener, error) {
	var data windows.WSAData
	if err := windows.WSAStartup(0x202, &data); err != nil {
		return nil, os.NewSyscallError("WSAStartup", err)
	}
	h, err := windows.WSASocket(afHyperV, windows.SOCK_STREAM, hvProtocolRaw, nil, 0, windows.WSA_FLAG_OVERLAPPED|windows.WSA_FLAG_NO_HANDLE_INHERIT)
	if err != nil {
		return nil, os.NewSyscallError("socket(AF_HYPERV)", err)
	}
	// The zero VM ID accepts from any peer; Accept keeps only the host.
	sa := sockaddrHv{family: afHyperV, serviceID: service}
	if r, _, err := procBind.Call(uintptr(h), uintptr(unsafe.Pointer(&sa)), unsafe.Sizeof(sa)); r != 0 {
		windows.Closesocket(h)
		return nil, os.NewSyscallError("bind", err)
	}
	if err := windows.Listen(h, windows.SOMAXCONN); err != nil {
		windows.Closesocket(h)
		return nil, os.NewSyscallError("listen", err)
	}
	return &hvsockListener{h: h, closed: make(chan struct{})}, nil
}

type hvsockListener struct {
	h      windows.Handle
	once   sync.Once
	closed chan struct{}
}

func (l *hvsockListener) Accept() (io.ReadWriteCloser, error) {
	for {
		select {
		case <-l.closed:
			return nil, os.ErrClosed
		default:
		}
		var peer sockaddrHv
		n := int32(unsafe.Sizeof(peer))
		r, _, err := procAccept.Call(uintptr(l.h), uintptr(unsafe.Pointer(&peer)), uintptr(unsafe.Pointer(&n)))
		if h := windows.Handle(r); h != windows.InvalidHandle {
			if !hvFromHost(peer) {
				slog.Warn("rejected hv_sock connection from a non-host peer", "peer", peer.vmID.String())
				windows.Closesocket(h)
				continue
			}
			p, err := newPort(h, windows.Closesocket)
			if err != nil {
				return nil, fmt.Errorf("hv_sock connection: %w", err)
			}
			return p, nil
		}
		if errors.Is(err, syscall.Errno(windows.WSAEINTR)) || errors.Is(err, windows.WSAENOTSOCK) {
			return nil, os.ErrClosed
		}
		return nil, os.NewSyscallError("accept", err)
	}
}

// hvFromHost reports whether the peer is the host. Any process in the guest
// can connect to the listener over loopback, and a connection means exec as
// SYSTEM, so only the parent partition is served.
func hvFromHost(peer sockaddrHv) bool { return peer.family == afHyperV && peer.vmID == hvParent }

// Close ends a pending Accept: closing its socket interrupts it.
func (l *hvsockListener) Close() error {
	err := os.ErrClosed
	l.once.Do(func() {
		close(l.closed)
		err = windows.Closesocket(l.h)
	})
	return err
}
