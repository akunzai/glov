//go:build unix

package mirror_test

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/akunzai/glov/guest/internal/mirror"
)

// locked makes rel unreadable until the test ends; root reads it anyway.
func (f *fixture) locked(rel string) {
	f.t.Helper()
	if os.Geteuid() == 0 {
		f.t.Skip("root reads every directory")
	}
	p := filepath.Join(f.root, rel)
	if err := os.Chmod(p, 0); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { os.Chmod(p, 0o755) })
}

// A live share's host takes what is left out of a listing for deleted.
func TestADirectoryThatCannotBeListedSaysSo(t *testing.T) {
	f := newFixture(t)
	f.put("a.txt", "a")
	f.put("d/b.txt", "b")
	f.apply(true, write("a.txt", "a"), write("d/b.txt", "b"))
	f.locked("d")
	all, _ := f.manifest(mirror.ManifestParams{})
	if e := all["d"]; !e.Dir || e.Error == "" || all["a.txt"].Error != "" || len(all) != 2 {
		t.Fatalf("listed %+v", all)
	}
	sub, _ := f.manifest(mirror.ManifestParams{Subdir: "d", Links: true})
	if e := sub["d"]; e.Error == "" || len(sub) != 1 {
		t.Errorf("below it: %+v", sub)
	}
	if _, err := f.m.Manifest(mirror.ManifestParams{ID: "proj", Root: f.root, Subdir: "d"}); err == nil {
		t.Error("a listing of just that directory is no error")
	}
	// What was recorded of its files still holds.
	os.Chmod(filepath.Join(f.root, "d"), 0o755)
	if all, r := f.manifest(mirror.ManifestParams{}); r.Hashed != 0 || all["d/b.txt"].Modified {
		t.Errorf("hashed %d, %+v", r.Hashed, all)
	}
}

func TestAnUnreadableRootIsNoEmptyListing(t *testing.T) {
	f := newFixture(t)
	f.put("a.txt", "a")
	f.locked("")
	if r, err := f.m.Manifest(mirror.ManifestParams{ID: "proj", Root: f.root, Links: true}); err == nil {
		t.Errorf("listed %+v", r)
	}
}

func TestLinksAndSpecialFilesAreListedWhenAskedFor(t *testing.T) {
	f := newFixture(t)
	f.put("d/a.txt", "a")
	f.put("file", "x")
	for link, to := range map[string]string{"link": "d", "d/dangling": "nowhere"} {
		if err := os.Symlink(to, filepath.Join(f.root, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(f.root, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if all, _ := f.manifest(mirror.ManifestParams{}); len(all) != 3 {
		t.Errorf("unasked: %v", keys(all))
	}
	all, _ := f.manifest(mirror.ManifestParams{Links: true})
	for _, p := range []string{"link", "d/dangling", "fifo"} {
		if e := all[p]; !e.Other || e.Dir || e.Hash != "" {
			t.Errorf("%s: %+v", p, e)
		}
	}
	if len(all) != 6 {
		t.Errorf("listed %v", keys(all))
	}
	paths := []string{"link", "link/a.txt", "fifo", "d/a.txt", "gone", "gone/x", "file/x"}
	at, r := f.manifest(mirror.ManifestParams{Links: true, Paths: paths})
	if !at["link"].Other || !at["link/a.txt"].Other || !at["fifo"].Other || at["d/a.txt"].Hash != sum("a") || len(at) != 4 {
		t.Errorf("by path: %+v", at)
	}
	if !slices.Equal(r.Missing, []string{"gone", "gone/x", "file/x"}) {
		t.Errorf("missing %q", r.Missing)
	}
	if below, _ := f.manifest(mirror.ManifestParams{Links: true, Subdir: "link"}); !below["link"].Other || len(below) != 1 {
		t.Errorf("below the link: %+v", below)
	}
}

func TestAMissingRootIsNotAnEmptyOne(t *testing.T) {
	f := newFixture(t)
	for _, p := range []mirror.ManifestParams{{}, {Paths: []string{"a"}}} {
		if _, r := f.manifest(p); !r.RootMissing {
			t.Errorf("%+v: %+v", p, r)
		}
	}
	if err := os.Mkdir(f.root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []mirror.ManifestParams{{}, {Paths: []string{"a"}}} {
		if _, r := f.manifest(p); r.RootMissing {
			t.Errorf("%+v: %+v", p, r)
		}
	}
}
