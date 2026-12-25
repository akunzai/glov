package hcn

import (
	"net/netip"
	"slices"
	"testing"
)

func TestHostPrefixesListsTheHostsRoutes(t *testing.T) {
	loopback := netip.MustParsePrefix("127.0.0.0/8")
	all, err := HostPrefixes(netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(all, loopback) {
		t.Fatalf("routes %v lack %s", all, loopback)
	}
	rest, err := HostPrefixes(netip.MustParseAddr("127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(rest, loopback) {
		t.Fatalf("routes without the loopback interface's: %v", rest)
	}
}
