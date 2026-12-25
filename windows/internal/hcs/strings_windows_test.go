package hcs

import (
	"reflect"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// swap makes *proc run the callback made of fn until the test ends.
func swap(t *testing.T, proc **windows.LazyProc, fn any) {
	t.Helper()
	set := func(target any, field string, v any) {
		f := reflect.ValueOf(target).Elem().FieldByName(field)
		reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem().Set(reflect.ValueOf(v))
	}
	p, fake := &windows.Proc{Name: "fake"}, &windows.LazyProc{Name: "fake"}
	set(p, "addr", windows.NewCallback(fn))
	set(fake, "proc", p)
	old := *proc
	*proc = fake
	t.Cleanup(func() { *proc = old })
}

// Strings passed to HCS must outlive a garbage collection during the call.
// The arguments stay uintptrs until then: a pointer would keep them alive.
func TestStringsOutliveTheCall(t *testing.T) {
	const op, handle = 1, 2
	want := strings.Repeat("x", 200)
	var kept [][]uint16 // overwrites what was freed
	check := func(name string, args ...uintptr) uintptr {
		runtime.GC()
		runtime.GC()
		for range 20000 {
			b := make([]uint16, len(want)+1)
			for i := range len(want) {
				b[i] = 'y'
			}
			kept = append(kept, b)
		}
		for i, a := range args {
			if got := windows.UTF16PtrToString(*(**uint16)(unsafe.Pointer(&a))); !strings.Contains(got, want) {
				t.Errorf("%s: string %d was freed during the call", name, i+1)
			}
		}
		kept = nil
		return 0x80004005
	}
	swap(t, &procCreateOperation, func(_, _ uintptr) uintptr { return op })
	swap(t, &procCloseOperation, func(_ uintptr) uintptr { return 0 })
	swap(t, &procCreateComputeSystem, func(id, doc, _, _, _ uintptr) uintptr { return check("Create", id, doc) })
	swap(t, &procOpenComputeSystem, func(id, _, _ uintptr) uintptr { return check("Open", id) })
	swap(t, &procModifyComputeSystem, func(_, _, doc, _ uintptr) uintptr { return check("Modify", doc) })
	swap(t, &procGetProperties, func(_, _, query uintptr) uintptr { return check("Properties", query) })
	swap(t, &procEnumerateSystems, func(query, _ uintptr) uintptr { return check("Enumerate", query) })
	swap(t, &procGrantVmAccess, func(id, path uintptr) uintptr { return check("GrantVmAccess", id, path) })
	swap(t, &procRevokeVmAccess, func(id, path uintptr) uintptr { return check("RevokeVmAccess", id, path) })

	s := &System{ID: want, handle: handle}
	for name, f := range map[string]func() error{
		"Create":         func() error { _, err := Create(want, want); return err },
		"Open":           func() error { _, err := Open(want); return err },
		"Modify":         func() error { return s.Modify(want) },
		"Properties":     func() error { _, err := s.Properties(want); return err },
		"Enumerate":      func() error { _, err := Enumerate(want); return err },
		"GrantVmAccess":  func() error { return GrantVmAccess(want, want) },
		"RevokeVmAccess": func() error { return RevokeVmAccess(want, want) },
	} {
		if err := f(); err == nil {
			t.Errorf("%s did not reach the fake", name)
		}
	}
}
