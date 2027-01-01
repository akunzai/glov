package live

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/akunzai/glov/windows/internal/share"
)

// ntfsPair is a round's two sides with a real Windows folder for the host.
func ntfsPair(t *testing.T) (dir string, guest *memSide, round func(full bool, paths ...string) Result) {
	t.Helper()
	dir = t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	guest = newSide("guest")
	e := &Engine{Host: NewHost(root, share.Excludes{}, nil), Guest: guest}
	return dir, guest, func(full bool, paths ...string) Result {
		t.Helper()
		r, err := e.Round(full, paths)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
}

// onHost is the files and directories in dir as it spells them.
func onHost(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if d.IsDir() {
			out[filepath.ToSlash(rel)] = "dir"
			return nil
		}
		b, err := os.ReadFile(p)
		out[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestARenameThatOnlyChangesCaseKeepsTheFile(t *testing.T) {
	want := map[string]string{"foo.txt": "x", "src": "dir", "src/a": "a"}
	check := func(dir string, guest *memSide) {
		t.Helper()
		if got := onHost(t, dir); !maps.Equal(got, want) {
			t.Errorf("host %v", got)
		}
		if !maps.Equal(guest.files, map[string]string{"foo.txt": "x", "src/a": "a"}) || !maps.Equal(guest.dirs, map[string]bool{"src": true}) {
			t.Errorf("guest %v %v", guest.files, guest.dirs)
		}
	}
	start := func() (string, *memSide, func(bool, ...string) Result) {
		dir, guest, round := ntfsPair(t)
		write(t, dir, "Foo.txt", "x")
		write(t, dir, "Src/a", "a")
		round(true)
		return dir, guest, round
	}
	t.Run("in the guest", func(t *testing.T) {
		dir, guest, round := start()
		guest.files, guest.dirs = map[string]string{"foo.txt": "x", "src/a": "a"}, map[string]bool{"src": true}
		round(false, "Foo.txt", "foo.txt", "Src", "src")
		check(dir, guest)
		round(true)
		check(dir, guest)
	})
	t.Run("on the host", func(t *testing.T) {
		dir, guest, round := start()
		for from, to := range map[string]string{"Foo.txt": "foo.txt", "Src": "src"} {
			if err := os.Rename(filepath.Join(dir, from), filepath.Join(dir, to)); err != nil {
				t.Fatal(err)
			}
		}
		round(false, "Foo.txt", "foo.txt", "Src", "src")
		check(dir, guest)
		round(true)
		check(dir, guest)
	})
}

func TestTwoGuestFilesThatDifferOnlyInCaseStayApart(t *testing.T) {
	dir, guest, round := ntfsPair(t)
	write(t, dir, "Foo.txt", "first")
	round(true)
	guest.files["foo.txt"] = "second"
	for _, full := range []bool{false, true, true} {
		if r := round(full, "foo.txt"); !errors.Is(r.Retry["foo.txt"], ErrSpelling) {
			t.Errorf("full %v: %+v", full, r)
		}
		if got := onHost(t, dir); !maps.Equal(got, map[string]string{"Foo.txt": "first"}) {
			t.Errorf("host %v", got)
		}
		if !maps.Equal(guest.files, map[string]string{"Foo.txt": "first", "foo.txt": "second"}) {
			t.Errorf("guest %v", guest.files)
		}
	}
	delete(guest.files, "foo.txt")
	round(true)
	if got := onHost(t, dir); got["Foo.txt"] != "first" {
		t.Errorf("host %v after the guest's second file went", got)
	}
}

// Windows denies listing a folder to everyone, its owner too.
func TestAFolderThatCannotBeListedStopsNoOther(t *testing.T) {
	dir, guest, round := ntfsPair(t)
	write(t, dir, "locked/a", "a")
	write(t, dir, "b", "1")
	round(true)
	locked := filepath.Join(dir, "locked")
	icacls := filepath.Join(os.Getenv("SystemRoot"), "System32", "icacls.exe")
	if b, err := exec.Command(icacls, locked, "/deny", "*S-1-1-0:(RD)").CombinedOutput(); err != nil {
		t.Fatalf("icacls: %v %s", err, b)
	}
	defer exec.Command(icacls, locked, "/remove:d", "*S-1-1-0").Run()
	if _, err := os.ReadDir(locked); err == nil {
		t.Skip("this account lists the folder all the same")
	}
	write(t, dir, "b", "2")
	r := round(true)
	if guest.files["b"] != "2" || guest.files["locked/a"] != "a" || !guest.dirs["locked"] {
		t.Errorf("guest %v %v", guest.files, guest.dirs)
	}
	if !errors.Is(r.Retry["locked"], ErrHeld) {
		t.Errorf("retry %v", r.Retry)
	}
}

func TestAFolderRenamedOnlyInCaseTakesItsExcludedFilesAlong(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ex, err := share.CompileExcludes([]string{"node_modules"})
	if err != nil {
		t.Fatal(err)
	}
	guest := newSide("guest")
	e := &Engine{Host: NewHost(root, ex, nil), Guest: guest}
	write(t, dir, "Src/a", "a")
	write(t, dir, "Src/node_modules/x", "x")
	if _, err := e.Round(true, nil); err != nil {
		t.Fatal(err)
	}
	guest.files, guest.dirs = map[string]string{"src/a": "a"}, map[string]bool{"src": true}
	open, err := os.Open(filepath.Join(dir, "Src", "a"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.Round(false, []string{"Src", "src"})
	if got := onHost(t, dir); err != nil || got["Src/a"] != "a" && got["src/a"] != "a" || guest.files["src/a"] != "a" {
		t.Errorf("while a file is open: host %v, guest %v, %+v, %v", got, guest.files, r, err)
	}
	open.Close()
	for _, full := range []bool{false, true} {
		if r, err = e.Round(full, []string{"Src", "src"}); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"src": "dir", "src/a": "a", "src/node_modules": "dir", "src/node_modules/x": "x"}
		if got := onHost(t, dir); !maps.Equal(got, want) || !maps.Equal(guest.files, map[string]string{"src/a": "a"}) || len(r.Retry) != 0 {
			t.Errorf("full %v: host %v, guest %v, %+v", full, got, guest.files, r)
		}
	}
}
