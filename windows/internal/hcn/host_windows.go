package hcn

import (
	"net/netip"
	"unsafe"

	"golang.org/x/sys/windows"
)

// HostPrefixes lists the IPv4 ranges the host's routes lead to, but not
// those of the interface with the address except (a network of glov's own).
func HostPrefixes(except netip.Addr) ([]netip.Prefix, error) {
	var addrs *windows.MibUnicastIpAddressTable
	if err := windows.GetUnicastIpAddressTable(windows.AF_INET, &addrs); err != nil {
		return nil, err
	}
	defer windows.FreeMibTable(unsafe.Pointer(addrs))
	var skip uint32
	for _, a := range unsafe.Slice(&addrs.Table[0], addrs.NumEntries) {
		if ip, ok := ipv4(unsafe.Pointer(&a.Address)); ok && ip == except {
			skip = a.InterfaceIndex
		}
	}
	var routes *windows.MibIpForwardTable2
	if err := windows.GetIpForwardTable2(windows.AF_INET, &routes); err != nil {
		return nil, err
	}
	defer windows.FreeMibTable(unsafe.Pointer(routes))
	var used []netip.Prefix
	for _, r := range routes.Rows() {
		if ip, ok := ipv4(unsafe.Pointer(&r.DestinationPrefix.Prefix)); ok && (skip == 0 || r.InterfaceIndex != skip) {
			used = append(used, netip.PrefixFrom(ip, int(r.DestinationPrefix.PrefixLength)))
		}
	}
	return used, nil
}

// ipv4 is the address in the SOCKADDR_INET at p, if it is an IPv4 one.
func ipv4(p unsafe.Pointer) (netip.Addr, bool) {
	a := (*windows.RawSockaddrInet4)(p)
	return netip.AddrFrom4(a.Addr), a.Family == windows.AF_INET
}
