package hcn

import (
	"reflect"
	"runtime"
	"strings"
	"testing"
	"unsafe"
	"weak"

	"github.com/Microsoft/go-winio/pkg/guid"
	"golang.org/x/sys/windows"
)

// goProc is a LazyProc that runs the callback made of fn.
func goProc(fn any) *windows.LazyProc {
	p := &windows.LazyProc{Name: "goProc"}
	set := func(target any, field string, v any) {
		f := reflect.ValueOf(target).Elem().FieldByName(field)
		reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem().Set(reflect.ValueOf(v))
	}
	proc := &windows.Proc{Name: "goProc"}
	set(proc, "addr", windows.NewCallback(fn))
	set(p, "proc", proc)
	return p
}

// growStack makes the goroutine's stack move.
func growStack(n int) byte {
	var b [1 << 10]byte
	if n > 0 {
		b[n] = growStack(n - 1)
	}
	return b[0] + b[n]
}

var written = guid.GUID{Data1: 0x5d0c3a5e, Data2: 1, Data3: 2, Data4: [8]byte{3}}

// store writes v at the address HCN would write at. The address stays a
// uintptr until then, as the runtime would adjust a pointer to the stack.
func store[T any](addr uintptr, v T) { **(**T)(unsafe.Pointer(&addr)) = v }

// A stack that moves and a garbage collection during the call must leave
// every address that call passes on valid.
func TestCallKeepsWhatItPointsToInPlace(t *testing.T) {
	var settings weak.Pointer[uint16]
	alive := false
	during := func() {
		growStack(500)
		runtime.GC()
		runtime.GC()
		alive = settings.Value() != nil
	}
	fail := func(record uintptr) uintptr {
		windows.NewLazySystemDLL("ole32.dll").NewProc("StringFromCLSID").Call(uintptr(unsafe.Pointer(&written)), record)
		return 0x80004005
	}
	check := func(args int, err error) {
		t.Helper()
		if e, ok := err.(*Error); !ok || !strings.EqualFold(e.Detail, "{"+written.String()+"}") {
			t.Errorf("%d arguments: err = %v, want the error record", args, err)
		}
	}

	// Each on a goroutine of its own, whose small stack the callback grows.
	run := func(f func()) {
		done := make(chan struct{})
		go func() { defer close(done); f() }()
		<-done
	}
	run(func() {
		check(1, call(goProc(func(_, record uintptr) uintptr { during(); return fail(record) }), 1))
	})
	run(func() {
		var out uint64
		check(2, call(goProc(func(_, out, record uintptr) uintptr {
			during()
			store(out, uint64(7))
			return fail(record)
		}), 1, uintptr(unsafe.Pointer(&out))))
		if out != 7 {
			t.Errorf("out = %d, want what the call wrote", out)
		}
	})
	run(func() {
		s, err := encode(strings.Repeat("x", 100))
		if err != nil {
			t.Error(err)
			return
		}
		settings = weak.Make(s)
		var out uint64
		check(3, call(goProc(func(_, _, out, record uintptr) uintptr {
			during()
			store(out, uint64(8))
			return fail(record)
		}), 1, uintptr(unsafe.Pointer(s)), uintptr(unsafe.Pointer(&out))))
		if out != 8 || !alive {
			t.Errorf("out = %d, the settings kept: %v", out, alive)
		}
	})
	run(func() {
		var out uint64
		check(4, call(goProc(func(_, _, _, out, record uintptr) uintptr {
			during()
			store(out, uint64(9))
			return fail(record)
		}), 1, 2, 3, uintptr(unsafe.Pointer(&out))))
		if out != 9 {
			t.Errorf("out = %d, want what the call wrote", out)
		}
	})
}
