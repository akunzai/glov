package hcn

import (
	"errors"
	"net/netip"
	"slices"
)

// Network is a network as HCN reports it.
type Network struct {
	ID    string
	Name  string
	Ipams []struct {
		Subnets []struct{ IpAddressPrefix string }
	}
}

// Subnet is n's first subnet, invalid if it has none.
func (n Network) Subnet() netip.Prefix {
	for _, i := range n.Ipams {
		for _, s := range i.Subnets {
			p, _ := netip.ParsePrefix(s.IpAddressPrefix)
			return p
		}
	}
	return netip.Prefix{}
}

// Endpoint is an endpoint as HCN reports it.
type Endpoint struct {
	ID                 string
	Name               string
	HostComputeNetwork string
	MacAddress         string
}

type version struct{ Major, Minor int }

var schema = version{2, 0}

// NATNetwork is the document of a NAT network called name on subnet, whose
// first address is the host's: guests get their address and DNS from it
// and reach what the host reaches.
//
// It is the older document, without a SchemaVersion: HCN's 2.0 schema has
// no such network. Flags 3 serves DNS and DHCP, and IsolateSwitch gives the
// network a virtual switch of its own.
func NATNetwork(name string, subnet netip.Prefix) map[string]any {
	prefix := subnet.Masked()
	return map[string]any{
		"Name":          name,
		"Type":          "ICS",
		"IsolateSwitch": true,
		"Flags":         3,
		"Subnets": []any{map[string]any{
			"AddressPrefix":  prefix.String(),
			"GatewayAddress": prefix.Addr().Next().String(),
			"ObjectType":     5,
			"IpSubnets":      []any{map[string]any{"IpAddressPrefix": prefix.String(), "Flags": 3, "ObjectType": 6}},
		}},
	}
}

// NATEndpoint is the document of an endpoint called name on network.
func NATEndpoint(name, network, mac string) map[string]any {
	return map[string]any{"SchemaVersion": schema, "Name": name, "HostComputeNetwork": network, "MacAddress": mac}
}

// Taken reports whether subnet overlaps one of used, the host's own networks
// and routes.
func Taken(subnet netip.Prefix, used []netip.Prefix) bool {
	return slices.ContainsFunc(used, func(u netip.Prefix) bool {
		// A default route, or the halves a VPN splits it into, leads
		// everywhere and claims nothing.
		return u.Bits() > 1 && u.Overlaps(subnet)
	})
}

// FreeSubnet picks a private /24 that is not Taken by used.
func FreeSubnet(used []netip.Prefix) (netip.Prefix, error) {
	// The ranges the fewest networks use come first.
	for _, r := range []struct{ a, bFrom, bTo byte }{{172, 31, 16}, {10, 254, 128}, {192, 168, 168}} {
		for b := r.bFrom; b >= r.bTo; b-- {
			for _, c := range []byte{250, 240, 230, 220, 210, 200, 190, 180} {
				if p := netip.PrefixFrom(netip.AddrFrom4([4]byte{r.a, b, c, 0}), 24); !Taken(p, used) {
					return p, nil
				}
			}
		}
	}
	return netip.Prefix{}, errors.New("the host's networks and routes use every private address range glov could give its Windows VMs")
}
