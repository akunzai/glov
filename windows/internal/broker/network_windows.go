package broker

import (
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"github.com/Microsoft/go-winio/pkg/guid"
	"golang.org/x/sys/windows"

	"github.com/akunzai/glov/windows/internal/hcn"
	"github.com/akunzai/glov/windows/internal/hcs"
)

// NATNetworks is Networks on the Host Compute Network service. Each user's
// VMs share a NAT network of the user's own, on a virtual switch of its
// own: Windows does not forward between two such networks, so VMs of
// different users cannot reach each other or take over each other's
// addresses, while one user's can.
//
// A network is made for the user's first VM, stays for the next one, and
// goes with uninstall-broker or a host restart. HCN itself is the record of
// what exists, so nothing is lost when the broker restarts.
type NATNetworks struct {
	Host NetworkHost

	mu sync.Mutex // held while a network is looked up, made or removed

	// attachedMu guards attached and is not held during HCN calls but the
	// first, so that a VM without an adapter, as every Linux VM, never waits
	// for another's.
	attachedMu sync.Mutex
	attached   map[string][]guid.GUID // VM ID -> its endpoints; nil until read from HCN
}

// NetworkHost is what NATNetworks asks of HCN; HCN is the real one.
type NetworkHost interface {
	Networks() ([]hcn.Network, error)
	Endpoints() ([]hcn.Endpoint, error)
	CreateNetwork(id guid.GUID, doc any) error
	DeleteNetwork(id guid.GUID) error
	CreateEndpoint(network, id guid.GUID, doc any) (hcn.Endpoint, error)
	DeleteEndpoint(id guid.GUID) error
	HostPrefixes(except netip.Addr) ([]netip.Prefix, error)
}

// networkSpace is the namespace of the version 5 UUIDs that network IDs and
// adapter addresses are derived from.
var networkSpace = guid.GUID{Data1: 0x5d0c3a5e, Data2: 0x8f0b, Data3: 0x4d8e, Data4: [8]byte{0x9b, 0x1f, 0x36, 0x3a, 0x54, 0x9c, 0x7e, 0x21}}

// endpointPrefix starts the name of every endpoint glov-broker makes,
// followed by its VM's ID.
const endpointPrefix = "glov VM "

// networkName is unique, as HCN wants it, and tells glov's networks from
// others when they are removed.
func networkName(id guid.GUID) string { return "glov NAT " + id.String()[:8] }

func derive(name string) guid.GUID {
	g, _ := guid.NewV5(networkSpace, []byte(name)) // fails for no input
	return g
}

// adapterMAC is a VM's MAC address, in Hyper-V's range: always the same, so
// that the guest sees the same adapter on every boot.
func adapterMAC(id string) string {
	b := derive("adapter " + id).ToArray()
	return fmt.Sprintf("00-15-5D-%02X-%02X-%02X", b[0], b[1], b[2])
}

func (n *NATNetworks) Attach(id, sid string) (hcs.Adapter, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.detach(id); err != nil {
		return hcs.Adapter{}, err
	}
	network, err := n.network(sid)
	if err != nil {
		return hcs.Adapter{}, err
	}
	// An endpoint serves one start of a VM: HCN does not attach it twice.
	eid, err := guid.NewV4()
	if err != nil {
		return hcs.Adapter{}, err
	}
	// Recorded first: HCN may have made it even if the call fails.
	n.attachedMu.Lock()
	n.attached[id] = append(n.attached[id], eid)
	n.attachedMu.Unlock()
	ep, err := n.Host.CreateEndpoint(network, eid, hcn.NATEndpoint(endpointPrefix+id, network.String(), adapterMAC(id)))
	if err != nil {
		n.detach(id)
		return hcs.Adapter{}, err
	}
	return hcs.Adapter{ID: derive("adapter " + id).String(), EndpointID: eid.String(), MacAddress: ep.MacAddress}, nil
}

// network returns the ID of sid's network, made if it is missing, and made
// anew if the host has come to use its address range, as after joining
// another network, unless a VM is on it.
func (n *NATNetworks) network(sid string) (guid.GUID, error) {
	id := derive("network " + sid)
	networks, err := n.Host.Networks()
	if err != nil {
		return id, err
	}
	for _, have := range networks {
		if !strings.EqualFold(have.ID, id.String()) {
			continue
		}
		subnet := have.Subnet()
		used, err := n.Host.HostPrefixes(subnet.Addr().Next())
		if err != nil {
			return id, err
		}
		if !hcn.Taken(subnet, used) {
			return id, nil
		}
		endpoints, err := n.Host.Endpoints()
		if err != nil {
			return id, err
		}
		for _, e := range endpoints {
			if strings.EqualFold(e.HostComputeNetwork, have.ID) {
				slog.Warn("the host uses the VM network's address range; it changes once no VM is on it", "user", sid, "subnet", subnet)
				return id, nil
			}
		}
		if err := n.Host.DeleteNetwork(id); err != nil {
			return id, err
		}
	}
	used, err := n.Host.HostPrefixes(netip.Addr{})
	if err != nil {
		return id, err
	}
	subnet, err := hcn.FreeSubnet(used)
	if err != nil {
		return id, err
	}
	if err := n.Host.CreateNetwork(id, hcn.NATNetwork(networkName(id), subnet)); err != nil {
		return id, err
	}
	slog.Info("network made", "id", id.String(), "user", sid, "subnet", subnet)
	return id, nil
}

func (n *NATNetworks) Detach(id string) {
	if err := n.detach(id); err != nil {
		slog.Warn("listing the VMs' network endpoints", "err", err)
	}
}

// detach removes VM id's endpoints, and keeps those HCN does not remove for
// the next time. It fails only if the endpoints cannot be listed.
func (n *NATNetworks) detach(id string) error {
	n.attachedMu.Lock()
	err := n.load()
	endpoints := n.attached[id]
	delete(n.attached, id)
	n.attachedMu.Unlock()
	for _, e := range endpoints {
		if err := n.Host.DeleteEndpoint(e); err != nil && !hcn.NotFound(err) {
			slog.Warn("removing a VM's network endpoint", "id", id, "err", err)
			n.attachedMu.Lock()
			n.attached[id] = append(n.attached[id], e)
			n.attachedMu.Unlock()
		}
	}
	return err
}

// load reads the endpoints an earlier glov-broker made; n.attachedMu is held.
func (n *NATNetworks) load() error {
	if n.attached != nil {
		return nil
	}
	endpoints, err := n.Host.Endpoints()
	if err != nil {
		return err
	}
	attached := map[string][]guid.GUID{}
	for _, e := range endpoints {
		if vm, ok := strings.CutPrefix(e.Name, endpointPrefix); ok {
			id, err := guid.FromString(e.ID)
			if err != nil {
				return err
			}
			attached[vm] = append(attached[vm], id)
		}
	}
	n.attached = attached
	return nil
}

// Remove deletes every network and endpoint glov-broker made, for
// uninstall-broker.
func (n *NATNetworks) Remove() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.attachedMu.Lock()
	err := n.load()
	ids := slices.Collect(maps.Keys(n.attached))
	n.attachedMu.Unlock()
	if err != nil {
		return err
	}
	for _, id := range ids {
		n.detach(id)
	}
	networks, err := n.Host.Networks()
	if err != nil {
		return err
	}
	for _, have := range networks {
		id, err := guid.FromString(have.ID)
		if err != nil || have.Name != networkName(id) {
			continue
		}
		if err := n.Host.DeleteNetwork(id); err != nil && !hcn.NotFound(err) {
			return fmt.Errorf("delete the network %s: %w", have.Name, err)
		}
	}
	return nil
}

// HCN is NetworkHost on this host.
type HCN struct{}

// Networks and Endpoints do not start HCN's service: it keeps nothing of
// glov's across its own restart, so while it is stopped there is nothing.
func (HCN) Networks() ([]hcn.Network, error) {
	if !serviceRunning("hns") {
		return nil, nil
	}
	return hcn.Networks()
}

func (HCN) Endpoints() ([]hcn.Endpoint, error) {
	if !serviceRunning("hns") {
		return nil, nil
	}
	return hcn.Endpoints()
}

func (HCN) CreateNetwork(id guid.GUID, doc any) error { return hcn.CreateNetwork(id, doc) }
func (HCN) DeleteNetwork(id guid.GUID) error          { return hcn.DeleteNetwork(id) }
func (HCN) CreateEndpoint(network, id guid.GUID, doc any) (hcn.Endpoint, error) {
	return hcn.CreateEndpoint(network, id, doc)
}
func (HCN) DeleteEndpoint(id guid.GUID) error { return hcn.DeleteEndpoint(id) }
func (HCN) HostPrefixes(except netip.Addr) ([]netip.Prefix, error) {
	return hcn.HostPrefixes(except)
}

func serviceRunning(name string) bool {
	m, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return false
	}
	defer windows.CloseServiceHandle(m)
	n, _ := windows.UTF16PtrFromString(name)
	s, err := windows.OpenService(m, n, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return false
	}
	defer windows.CloseServiceHandle(s)
	var st windows.SERVICE_STATUS
	return windows.QueryServiceStatus(s, &st) == nil && st.CurrentState == windows.SERVICE_RUNNING
}
