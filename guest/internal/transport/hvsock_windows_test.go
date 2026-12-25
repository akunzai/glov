package transport

import (
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// docs/guest-protocol.md names this service ID, and the host dials it.
func TestTheHvsockServiceIsTheVsockPorts(t *testing.T) {
	if got, want := vsockService(VsockPort).String(), "{00000FB6-FACB-11E6-BD58-64006A7986D3}"; got != want {
		t.Fatalf("service ID = %s, want %s", got, want)
	}
}

func TestOnlyTheParentPartitionIsAccepted(t *testing.T) {
	for _, tc := range []struct {
		name string
		peer sockaddrHv
		want bool
	}{
		{"host", sockaddrHv{family: afHyperV, vmID: hvParent}, true},
		{"loopback", sockaddrHv{family: afHyperV, vmID: windows.GUID{Data1: 0xe0e16197, Data2: 0xdd56, Data3: 0x4a10, Data4: [8]byte{0x91, 0x95, 0x5e, 0xe7, 0xa1, 0x55, 0xa8, 0x38}}}, false},
		{"unspecified", sockaddrHv{family: afHyperV}, false},
		{"other family", sockaddrHv{family: windows.AF_INET, vmID: hvParent}, false},
	} {
		if got := hvFromHost(tc.peer); got != tc.want {
			t.Errorf("%s: hvFromHost = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestOnlyAHyperVGuestUsesHvsock(t *testing.T) {
	for _, tc := range []struct {
		maker, product string
		want           bool
	}{
		{"Microsoft Corporation", "Virtual Machine", true},
		{"QEMU", "QEMU Virtual Machine", false},
		{"Microsoft Corporation", "Surface Pro", false},
		{"", "", false},
	} {
		if got := isHyperV(tc.maker, tc.product); got != tc.want {
			t.Errorf("isHyperV(%q, %q) = %v, want %v", tc.maker, tc.product, got, tc.want)
		}
	}
}

func TestClosingTheHvsockListenerUnblocksAccept(t *testing.T) {
	l, err := ListenHvsock(40220)
	if err != nil {
		t.Skipf("cannot listen on hv_sock here: %v", err)
	}
	res := make(chan error, 1)
	go func() { _, err := l.Accept(); res <- err }()
	time.Sleep(100 * time.Millisecond)
	l.Close()
	select {
	case err := <-res:
		if err == nil {
			t.Fatal("Accept returned no error after Close")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not unblock Accept")
	}
	if _, err := l.Accept(); err == nil {
		t.Fatal("Accept after Close succeeded")
	}
	if err := l.Close(); err == nil {
		t.Fatal("a second Close closed the socket again")
	}
}
