package live

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/akunzai/glov/windows/internal/share"
)

func TestAFileHeldWithoutSharingIsSeenAsHeld(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.db")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ex, err := share.CompileExcludes(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := NewHost(root, ex, nil)
	name, _ := windows.UTF16PtrFromString(file)
	held, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := h.List("")
	windows.CloseHandle(held)
	if err != nil || !snap["a.db"].Held {
		t.Errorf("held: %+v, %v", snap["a.db"], err)
	}
	if snap, err = h.List(""); err != nil || snap["a.db"].Held || snap["a.db"].Hash == "" {
		t.Errorf("let go: %+v, %v", snap["a.db"], err)
	}
}
