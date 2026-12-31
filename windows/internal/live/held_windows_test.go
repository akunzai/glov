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
	look := func(want string, ok func(State) bool) {
		t.Helper()
		listed, err := h.List("")
		if err != nil || !ok(listed["a.db"]) {
			t.Errorf("%s: listed %+v, %v", want, listed["a.db"], err)
		}
		looked, err := h.Stat([]string{"a.db", "gone"})
		if _, gone := looked["gone"]; err != nil || !ok(looked["a.db"]) || gone {
			t.Errorf("%s: looked up %+v, %v", want, looked, err)
		}
	}
	look("held", func(s State) bool { return s.Held })
	windows.CloseHandle(held)
	look("let go", func(s State) bool { return !s.Held && s.Hash != "" })
}

// Below a junction the host's side is out of the sync, not deleted; below a
// file there is nothing.
func TestWhatIsBelowAJunctionIsNotTakenForDeleted(t *testing.T) {
	f := newHostileFixture(t)
	if err := os.WriteFile(filepath.Join(f.dir, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := f.host.Stat([]string{"j", "j/victim.txt", "j/gone/x", "file/x", "gone/x"})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"j", "j/victim.txt", "j/gone/x"} {
		if st := got[p]; !st.Other || st.Held || st.Hash != "" {
			t.Errorf("%s: %+v", p, st)
		}
	}
	if len(got) != 3 {
		t.Errorf("got %+v", got)
	}
}
