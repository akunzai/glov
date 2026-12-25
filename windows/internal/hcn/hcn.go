//go:build windows

// Package hcn is a minimal wrapper over the Host Compute Network API in
// computenetwork.dll: the NAT networks glov-broker makes for Windows VMs and
// the endpoints on them. Every call needs an elevated token.
// Reference: https://learn.microsoft.com/en-us/windows-server/networking/technologies/hcn/hcn-top
package hcn

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"unsafe"

	"github.com/Microsoft/go-winio/pkg/guid"
	"golang.org/x/sys/windows"
)

var (
	computenetwork = windows.NewLazySystemDLL("computenetwork.dll")

	procCreateNetwork      = computenetwork.NewProc("HcnCreateNetwork")
	procOpenNetwork        = computenetwork.NewProc("HcnOpenNetwork")
	procCloseNetwork       = computenetwork.NewProc("HcnCloseNetwork")
	procDeleteNetwork      = computenetwork.NewProc("HcnDeleteNetwork")
	procQueryNetwork       = computenetwork.NewProc("HcnQueryNetworkProperties")
	procEnumerateNetworks  = computenetwork.NewProc("HcnEnumerateNetworks")
	procCreateEndpoint     = computenetwork.NewProc("HcnCreateEndpoint")
	procOpenEndpoint       = computenetwork.NewProc("HcnOpenEndpoint")
	procCloseEndpoint      = computenetwork.NewProc("HcnCloseEndpoint")
	procDeleteEndpoint     = computenetwork.NewProc("HcnDeleteEndpoint")
	procQueryEndpoint      = computenetwork.NewProc("HcnQueryEndpointProperties")
	procEnumerateEndpoints = computenetwork.NewProc("HcnEnumerateEndpoints")
)

// Not-found results: HCN_E_NETWORK_NOT_FOUND and HCN_E_ENDPOINT_NOT_FOUND.
const (
	networkNotFound  = 0x803B0001
	endpointNotFound = 0x803B0002
)

// Error carries the HRESULT and the error document HCN returned.
type Error struct {
	Op     string
	HR     uint32
	Detail string
}

func (e *Error) Error() string { return fmt.Sprintf("%s: HRESULT 0x%08X %s", e.Op, e.HR, e.Detail) }

// NotFound reports whether err says the network or endpoint does not exist.
func NotFound(err error) bool {
	e, ok := errors.AsType[*Error](err)
	return ok && (e.HR == networkNotFound || e.HR == endpointNotFound)
}

func takeString(p *uint16) string {
	if p == nil {
		return ""
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(p))
	return windows.UTF16PtrToString(p)
}

// call runs proc with one to four args and the error record HCN functions
// take last. uintptrescapes keeps what callers convert to uintptr in the
// argument list on the heap and alive during call. Convert only there: an
// append would leave record on the stack, which may move before HCN writes.
//
//go:uintptrescapes
func call(proc *windows.LazyProc, args ...uintptr) error {
	if err := proc.Find(); err != nil {
		return err
	}
	var record *uint16
	var r uintptr
	switch len(args) {
	case 1:
		r, _, _ = proc.Call(args[0], uintptr(unsafe.Pointer(&record)))
	case 2:
		r, _, _ = proc.Call(args[0], args[1], uintptr(unsafe.Pointer(&record)))
	case 3:
		r, _, _ = proc.Call(args[0], args[1], args[2], uintptr(unsafe.Pointer(&record)))
	case 4:
		r, _, _ = proc.Call(args[0], args[1], args[2], args[3], uintptr(unsafe.Pointer(&record)))
	default:
		return fmt.Errorf("%s: %d arguments", proc.Name, len(args))
	}
	detail := takeString(record)
	if int32(uint32(r)) < 0 {
		return &Error{Op: proc.Name, HR: uint32(r), Detail: detail}
	}
	return nil
}

func encode(doc any) (*uint16, error) {
	b, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return windows.UTF16PtrFromString(string(b))
}

// CreateNetwork creates the network id from doc. It lasts until it is
// deleted or the host restarts, whatever becomes of this process.
func CreateNetwork(id guid.GUID, doc any) error {
	settings, err := encode(doc)
	if err != nil {
		return err
	}
	var h uintptr
	if err := call(procCreateNetwork, uintptr(unsafe.Pointer(&id)), uintptr(unsafe.Pointer(settings)), uintptr(unsafe.Pointer(&h))); err != nil {
		return err
	}
	procCloseNetwork.Call(h)
	return nil
}

// DeleteNetwork deletes the network id.
func DeleteNetwork(id guid.GUID) error {
	return call(procDeleteNetwork, uintptr(unsafe.Pointer(&id)))
}

// CreateEndpoint creates the endpoint id on network from doc.
func CreateEndpoint(network, id guid.GUID, doc any) (Endpoint, error) {
	settings, err := encode(doc)
	if err != nil {
		return Endpoint{}, err
	}
	var n, h uintptr
	if err := call(procOpenNetwork, uintptr(unsafe.Pointer(&network)), uintptr(unsafe.Pointer(&n))); err != nil {
		return Endpoint{}, err
	}
	defer procCloseNetwork.Call(n)
	if err := call(procCreateEndpoint, n, uintptr(unsafe.Pointer(&id)), uintptr(unsafe.Pointer(settings)), uintptr(unsafe.Pointer(&h))); err != nil {
		return Endpoint{}, err
	}
	defer procCloseEndpoint.Call(h)
	return queryEndpoint(h)
}

// DeleteEndpoint deletes the endpoint id.
func DeleteEndpoint(id guid.GUID) error {
	return call(procDeleteEndpoint, uintptr(unsafe.Pointer(&id)))
}

// Networks lists the host's networks.
func Networks() ([]Network, error) {
	return enumerate(procEnumerateNetworks, procOpenNetwork, procCloseNetwork, queryNetwork)
}

// Endpoints lists the host's endpoints.
func Endpoints() ([]Endpoint, error) {
	return enumerate(procEnumerateEndpoints, procOpenEndpoint, procCloseEndpoint, queryEndpoint)
}

func queryNetwork(h uintptr) (n Network, err error) { return n, query(procQueryNetwork, h, &n) }

func queryEndpoint(h uintptr) (e Endpoint, err error) { return e, query(procQueryEndpoint, h, &e) }

func query(proc *windows.LazyProc, h uintptr, out any) error {
	q, err := encode(map[string]any{"SchemaVersion": schema})
	if err != nil {
		return err
	}
	var props *uint16
	if err := call(proc, h, uintptr(unsafe.Pointer(q)), uintptr(unsafe.Pointer(&props))); err != nil {
		return err
	}
	doc := takeString(props)
	if err := json.Unmarshal([]byte(doc), out); err != nil {
		return fmt.Errorf("%s: %q: %w", proc.Name, doc, err)
	}
	return nil
}

func enumerate[T any](list, open, closeH *windows.LazyProc, get func(uintptr) (T, error)) ([]T, error) {
	q, err := encode(map[string]any{"SchemaVersion": schema})
	if err != nil {
		return nil, err
	}
	var out *uint16
	if err := call(list, uintptr(unsafe.Pointer(q)), uintptr(unsafe.Pointer(&out))); err != nil {
		return nil, err
	}
	doc := takeString(out)
	var ids []string
	if err := json.Unmarshal([]byte(doc), &ids); err != nil {
		return nil, fmt.Errorf("%s: %q: %w", list.Name, doc, err)
	}
	var all []T
	for _, s := range ids {
		id, err := guid.FromString(s)
		if err != nil {
			return nil, fmt.Errorf("%s: %q: %w", list.Name, s, err)
		}
		var h uintptr
		if err := call(open, uintptr(unsafe.Pointer(&id)), uintptr(unsafe.Pointer(&h))); err != nil {
			if NotFound(err) {
				continue // deleted since
			}
			return nil, err
		}
		v, err := get(h)
		closeH.Call(h)
		if err != nil {
			if NotFound(err) {
				continue
			}
			return nil, err
		}
		all = append(all, v)
	}
	return all, nil
}
