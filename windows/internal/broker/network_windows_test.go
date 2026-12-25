package broker

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Microsoft/go-winio/pkg/guid"

	"github.com/akunzai/glov/windows/internal/hcn"
)

// fakeHCN keeps networks and endpoints in memory, as HCN does while the
// broker restarts.
type fakeHCN struct {
	networks  []hcn.Network
	endpoints []hcn.Endpoint
	used      []netip.Prefix
	// endpointFails makes CreateEndpoint fail once it has made one.
	endpointFails bool
}

func (h *fakeHCN) Networks() ([]hcn.Network, error)   { return slices.Clone(h.networks), nil }
func (h *fakeHCN) Endpoints() ([]hcn.Endpoint, error) { return slices.Clone(h.endpoints), nil }
func (h *fakeHCN) CreateNetwork(id guid.GUID, doc any) error {
	m := doc.(map[string]any)
	n := hcn.Network{ID: strings.ToUpper(id.String()), Name: m["Name"].(string)}
	n.Ipams = append(n.Ipams, struct {
		Subnets []struct{ IpAddressPrefix string }
	}{
		[]struct{ IpAddressPrefix string }{{m["Subnets"].([]any)[0].(map[string]any)["AddressPrefix"].(string)}}})
	h.networks = append(h.networks, n)
	h.used = append(h.used, n.Subnet())
	return nil
}
func (h *fakeHCN) DeleteNetwork(id guid.GUID) error {
	h.networks = slices.DeleteFunc(h.networks, func(n hcn.Network) bool { return strings.EqualFold(n.ID, id.String()) })
	return nil
}
func (h *fakeHCN) CreateEndpoint(network, id guid.GUID, doc any) (hcn.Endpoint, error) {
	m := doc.(map[string]any)
	e := hcn.Endpoint{ID: id.String(), Name: m["Name"].(string), HostComputeNetwork: network.String(), MacAddress: m["MacAddress"].(string)}
	h.endpoints = append(h.endpoints, e)
	if h.endpointFails {
		return hcn.Endpoint{}, errors.New("query failed")
	}
	return e, nil
}
func (h *fakeHCN) DeleteEndpoint(id guid.GUID) error {
	h.endpoints = slices.DeleteFunc(h.endpoints, func(e hcn.Endpoint) bool { return e.ID == id.String() })
	return nil
}

// HostPrefixes leaves out the network whose gateway is except, once.
func (h *fakeHCN) HostPrefixes(except netip.Addr) ([]netip.Prefix, error) {
	used := slices.Clone(h.used)
	if i := slices.IndexFunc(used, func(p netip.Prefix) bool { return p.Addr().Next() == except }); i >= 0 {
		used = slices.Delete(used, i, i+1)
	}
	return used, nil
}

const vm1, vm2 = "6f1c2a9e-0c5d-4b8e-9a3f-1d2e3f4a5b6c", "7f1c2a9e-0c5d-4b8e-9a3f-1d2e3f4a5b6c"

func TestEachUsersVMsShareANetworkOfTheirOwn(t *testing.T) {
	h := &fakeHCN{}
	n := &NATNetworks{Host: h}
	for _, a := range []struct{ id, sid string }{{vm1, alice}, {vm2, alice}, {"8f1c2a9e-0c5d-4b8e-9a3f-1d2e3f4a5b6c", bob}} {
		if _, err := n.Attach(a.id, a.sid); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.networks) != 2 || h.networks[0].Name == h.networks[1].Name || h.networks[0].Subnet() == h.networks[1].Subnet() {
		t.Fatalf("networks = %+v, want one each for two users", h.networks)
	}
	if e := h.endpoints; e[0].HostComputeNetwork != e[1].HostComputeNetwork || e[0].HostComputeNetwork == e[2].HostComputeNetwork {
		t.Fatalf("endpoints = %+v", e)
	}
}

func TestAVMsNextStartGetsANewEndpointWithTheSameAddress(t *testing.T) {
	h := &fakeHCN{}
	n := &NATNetworks{Host: h}
	first, err := n.Attach(vm1, alice)
	if err != nil {
		t.Fatal(err)
	}
	// The broker restarts, and the VM stops unseen.
	n = &NATNetworks{Host: h}
	second, err := n.Attach(vm1, alice)
	if err != nil {
		t.Fatal(err)
	}
	if first.EndpointID == second.EndpointID || first.MacAddress != second.MacAddress || first.ID != second.ID || first.ID == "" {
		t.Fatalf("first %+v, second %+v", first, second)
	}
	if len(h.endpoints) != 1 || len(h.networks) != 1 {
		t.Fatalf("left %+v on %+v", h.endpoints, h.networks)
	}
	n = &NATNetworks{Host: h}
	n.Detach(vm1)
	if len(h.endpoints) != 0 {
		t.Fatalf("left %+v after Detach", h.endpoints)
	}
}

func TestANetworkMovesOffARangeTheHostCameToUse(t *testing.T) {
	h := &fakeHCN{}
	n := &NATNetworks{Host: h}
	n.Attach(vm1, alice)
	before := h.networks[0].Subnet()
	h.used = append(h.used, before) // the host joined a network with that range
	n.Attach(vm2, alice)
	if got := h.networks[0].Subnet(); got != before {
		t.Fatalf("the network moved to %s with a VM on it", got)
	}
	n.Detach(vm1)
	n.Detach(vm2)
	if _, err := n.Attach(vm1, alice); err != nil {
		t.Fatal(err)
	}
	if got := h.networks[0].Subnet(); len(h.networks) != 1 || got == before {
		t.Fatalf("networks = %+v, want one off %s", h.networks, before)
	}
}

func TestAFailedAttachLeavesNoEndpoint(t *testing.T) {
	h := &fakeHCN{endpointFails: true}
	if _, err := (&NATNetworks{Host: h}).Attach(vm1, alice); err == nil || len(h.endpoints) != 0 {
		t.Fatalf("err = %v, left %+v", err, h.endpoints)
	}
}

func TestDetachingAVMWithoutAnAdapterDoesNotWaitForAnothersNetwork(t *testing.T) {
	n := &NATNetworks{Host: &fakeHCN{}}
	n.mu.Lock() // another VM's Attach waits on HCN
	defer n.mu.Unlock()
	done := make(chan struct{})
	go func() { n.Detach(vm1); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Detach waited")
	}
}

func TestRemoveLeavesOtherNetworksAlone(t *testing.T) {
	other := hcn.Network{ID: "214b120b-0195-11ee-9190-806e6f6e6962", Name: "glov NAT of someone's"}
	theirs := hcn.Endpoint{ID: "7dcdf310-f212-4782-bf66-b231983a61d1", Name: "Ethernet", HostComputeNetwork: other.ID}
	h := &fakeHCN{networks: []hcn.Network{other}, endpoints: []hcn.Endpoint{theirs}}
	n := &NATNetworks{Host: h}
	n.Attach(vm1, alice)
	n.Attach(vm2, bob)
	if err := (&NATNetworks{Host: h}).Remove(); err != nil {
		t.Fatal(err)
	}
	if len(h.networks) != 1 || h.networks[0].ID != other.ID || len(h.endpoints) != 1 || h.endpoints[0] != theirs {
		t.Fatalf("left networks %+v, endpoints %+v", h.networks, h.endpoints)
	}
}

func TestAdapterAddressesAreHyperVs(t *testing.T) {
	a, b := adapterMAC(vm1), adapterMAC(vm2)
	if a == b || !strings.HasPrefix(a, "00-15-5D-") || len(a) != 17 {
		t.Fatalf("addresses %s and %s", a, b)
	}
}
