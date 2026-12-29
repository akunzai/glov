package storage

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akunzai/glov/windows/internal/vhdx"
	"github.com/akunzai/glov/windows/internal/winsec"
)

func TestAFolderIsKnownByItsVolume(t *testing.T) {
	me, err := winsec.CurrentSID()
	if err != nil {
		t.Fatal(err)
	}
	var h Host
	dir := t.TempDir()
	st, _, err := h.Check(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !winsec.IsVolumePath(st.Root) || len(filepath.VolumeName(st.Path)) != 2 {
		t.Fatalf("Check = %+v", st)
	}
	vm := filepath.Join(st.Root, "dev")
	if err := h.Create(vm, me); err != nil {
		t.Fatal(err)
	}
	if err := h.Create(vm, me); err == nil {
		t.Error("made a folder that exists")
	}
	if err := winsec.CheckDataDir(vm, me); err != nil {
		t.Errorf("the VM's folder is open to others: %v", err)
	}
	if p, err := h.Path(vm); err != nil || p != filepath.Join(st.Path, "dev") {
		t.Errorf("Path = %q, %v", p, err)
	}
	release, err := h.Hold(vm, me)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(vm, vm+"2"); err == nil {
		t.Error("renamed a held folder")
	}
	release()
	if _, err := h.Hold(vm, "S-1-5-21-1-2-3-4"); err == nil {
		t.Error("held someone else's folder")
	}
	lost, stop, err := h.Watch(vm)
	if err != nil {
		t.Fatal(err)
	}
	if lost() {
		t.Error("lost a folder that is there")
	}
	stop()
	if err := os.Remove(vm); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Hold(vm, me); err == nil {
		t.Error("held a missing folder")
	}
}

func TestCheckRefuses(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	os.MkdirAll(filepath.Join(target, "sub"), 0o700)
	os.WriteFile(filepath.Join(base, "file"), nil, 0o600)
	link := filepath.Join(base, "link")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v %s", err, out)
	}
	for dir, want := range map[string]string{
		"relative":                    "local drive",
		`\\server\share`:              "local drive",
		link:                          "link or junction",
		filepath.Join(link, "sub"):    "link or junction",
		filepath.Join(base, "file"):   "not a folder",
		filepath.Join(base, "absent"): "cannot find",
	} {
		if _, _, err := (Host{}).Check(dir); err == nil || want != "cannot find" && !strings.Contains(err.Error(), want) {
			t.Errorf("Check(%s) = %v, want %q", dir, err, want)
		}
	}
}

func TestCheckDisk(t *testing.T) {
	me, err := winsec.CurrentSID()
	if err != nil {
		t.Fatal(err)
	}
	var h Host
	st, _, err := h.Check(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(st.Root, "dev")
	if err := h.Create(dir, me); err != nil {
		t.Fatal(err)
	}
	base, other := filepath.Join(st.Path, "base.vhdx"), filepath.Join(st.Path, "other.vhdx")
	disk, plain, notDisk := filepath.Join(dir, "disk.vhdx"), filepath.Join(dir, "plain.vhdx"), filepath.Join(dir, "x.vhdx")
	for _, err := range []error{vhdx.New(base, 1<<30), vhdx.New(other, 1<<30), vhdx.New(plain, 1<<30),
		vhdx.Differencing(disk, base, 1<<30), os.WriteFile(notDisk, []byte("x"), 0o600)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := h.CheckDisk(disk, base); err != nil {
		t.Error(err)
	}
	if err := h.CheckDisk(plain, ""); err != nil {
		t.Error(err)
	}
	refused := func(what, path, parent string) {
		t.Helper()
		if err := h.CheckDisk(path, parent); err == nil {
			t.Errorf("accepted %s", what)
		}
	}
	refused("another parent", disk, other)
	if err := os.Rename(base, base+"2"); err != nil {
		t.Fatal(err)
	}
	refused("a parent that is not where the disk says", disk, base+"2")
	if err := os.Rename(base+"2", base); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{`\\localhost\C$\x.vhdx`, `//localhost/C$/x.vhdx`, `\??\UNC\localhost\C$\x.vhdx`, `\\?\UNC\localhost\C$\x.vhdx`, `\x.vhdx`, `C:x.vhdx`, `C:/x.vhdx`, "\x00:\\x.vhdx", "x\x00.vhdx", other} {
		if is, err := isFile(p, dir, base); is || err == nil {
			t.Errorf("isFile(%s) = %v, %v; want it refused", p, is, err)
		}
	}
	refused("an unexpected parent", disk, "")
	refused("no parent", plain, base)
	refused("a file that is no disk", notDisk, "")
	refused("a missing disk", filepath.Join(dir, "none.vhdx"), "")
	if err := os.Link(plain, filepath.Join(st.Path, "link.vhdx")); err != nil {
		t.Fatal(err)
	}
	refused("a second name of a file", plain, "")

	// The folder is checked with all in it.
	release, err := h.Hold(dir, me)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(dir, "snapshots"), t.TempDir()).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v %s", err, out)
	}
	if _, err := h.Hold(dir, me); err == nil {
		t.Error("held a folder with a junction in it")
	}
	os.Remove(filepath.Join(dir, "snapshots"))
	// Nor is a folder looked at through one.
	through := filepath.Join(st.Root, "through")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(st.Path, "through"), st.Path).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v %s", err, out)
	}
	if p, err := h.Path(filepath.Join(through, "dev")); err == nil {
		t.Errorf("Path through a junction = %q", p)
	}
	if _, _, err := h.Watch(filepath.Join(through, "dev")); err == nil {
		t.Error("watched a folder through a junction")
	}
	if out, err := exec.Command("icacls", dir, "/grant", "*S-1-1-0:F").CombinedOutput(); err != nil {
		t.Fatalf("icacls: %v %s", err, out)
	}
	if _, err := h.Hold(dir, me); err == nil {
		t.Error("held a folder open to everyone")
	}
}
