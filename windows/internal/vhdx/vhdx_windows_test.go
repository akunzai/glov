package vhdx

import (
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"unsafe"

	"github.com/Microsoft/go-winio/vhd"
)

func fixtureVHD(t *testing.T) string {
	t.Helper()
	f, err := os.Open("../bootfs/testdata/fat32.vhd.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "src.vhd")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := io.Copy(out, z); err != nil {
		t.Fatal(err)
	}
	return path
}

// opens checks that virtdisk accepts the file as a virtual disk (for a
// differencing disk, that includes finding its parent).
func opens(t *testing.T, path string) {
	t.Helper()
	h, err := vhd.OpenVirtualDisk(path, vhd.VirtualDiskAccessNone, vhd.OpenVirtualDiskFlagNone)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	syscall.CloseHandle(h)
}

var procGetVirtualDiskInformation = virtdisk.NewProc("GetVirtualDiskInformation")

// virtualSize reads a disk's virtual size in bytes. It asks virtdisk, as
// diskpart answers in the language of Windows and needs elevation.
func virtualSize(t *testing.T, path string) uint64 {
	t.Helper()
	h, err := vhd.OpenVirtualDisk(path, vhd.VirtualDiskAccessNone, vhd.OpenVirtualDiskFlagNone)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer syscall.CloseHandle(h)
	// GET_VIRTUAL_DISK_INFO with its Size member.
	info := struct {
		version               uint32
		virtual, physical     uint64
		blockSize, sectorSize uint32
	}{version: 1} // GET_VIRTUAL_DISK_INFO_SIZE
	size := uint32(unsafe.Sizeof(info))
	if r, _, _ := procGetVirtualDiskInformation.Call(uintptr(h), uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&info)), 0); r != 0 {
		t.Fatalf("size of %s: %v", path, syscall.Errno(r))
	}
	return info.virtual
}

func TestConvertAndDifferencing(t *testing.T) {
	src := fixtureVHD(t)
	dir := t.TempDir()
	base := filepath.Join(dir, "base.vhdx")
	if err := FromVHD(src, base); err != nil {
		t.Fatal(err)
	}
	opens(t, base)
	if _, err := os.Stat(base + ".part.vhdx"); !os.IsNotExist(err) {
		t.Fatal("the .part file was left behind")
	}
	child := filepath.Join(dir, "vm", "disk.vhdx")
	os.MkdirAll(filepath.Dir(child), 0o700)
	if err := Differencing(child, base, 1<<30); err != nil {
		t.Fatal(err)
	}
	opens(t, child)
	if base, child := virtualSize(t, base), virtualSize(t, child); base != 64<<20 || child != 1<<30 {
		t.Fatalf("virtual sizes: base %d, child %d; want 64 MiB and 1 GiB", base, child)
	}
	if err := Differencing(child, base, 1<<30); err == nil {
		t.Fatal("Differencing overwrote an existing disk")
	}
}

func TestNewIsEmptyAndTakesNoSpace(t *testing.T) {
	disk := filepath.Join(t.TempDir(), "disk.vhdx")
	if err := New(disk, 64<<30); err != nil {
		t.Fatal(err)
	}
	opens(t, disk)
	if size := virtualSize(t, disk); size != 64<<30 {
		t.Errorf("virtual size %d", size)
	}
	if fi, err := os.Stat(disk); err != nil || fi.Size() > 64<<20 {
		t.Errorf("file size %v, %v", fi.Size(), err)
	}
	if err := New(disk, 64<<30); err == nil {
		t.Error("New overwrote an existing disk")
	}
}

func TestDifferencingRefusesToShrink(t *testing.T) {
	src := fixtureVHD(t)
	dir := t.TempDir()
	base := filepath.Join(dir, "base.vhdx")
	if err := FromVHD(src, base); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(dir, "disk.vhdx")
	if err := Differencing(child, base, 16<<20); err == nil {
		t.Fatal("Differencing shrank the disk")
	}
	if _, err := os.Stat(child); !os.IsNotExist(err) {
		t.Fatal("a failed Differencing left the disk behind")
	}
}

// A template chain: base, then template (the frozen disk), then child; a
// merge folds the child into the template, which stays a valid disk on
// base, and a new child opens on it.
func TestMergeFoldsAChildIntoItsParent(t *testing.T) {
	src := fixtureVHD(t)
	dir := t.TempDir()
	base := filepath.Join(dir, "base.vhdx")
	if err := FromVHD(src, base); err != nil {
		t.Fatal(err)
	}
	template := filepath.Join(dir, "template.vhdx")
	child := filepath.Join(dir, "disk.vhdx")
	if err := Differencing(template, base, 1<<30); err != nil {
		t.Fatal(err)
	}
	if err := Differencing(child, template, 1<<30); err != nil {
		t.Fatal(err)
	}
	if err := Merge(child); err != nil {
		t.Fatal(err)
	}
	opens(t, template)
	os.Remove(child)
	if err := Differencing(child, template, 2<<30); err != nil {
		t.Fatal(err)
	}
	opens(t, child)
	if err := Merge(filepath.Join(dir, "missing.vhdx")); err == nil {
		t.Error("merged a missing disk")
	}
}
