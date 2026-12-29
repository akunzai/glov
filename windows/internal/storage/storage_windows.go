// Package storage is what glovd asks of the host to keep a VM's disks in a
// folder outside its data directory (glov vm create --storage), such as on an
// external drive. A folder is known by its volume's GUID, so a changed drive
// letter still finds it and another drive under the old letter does not.
package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/akunzai/glov/windows/internal/store"
	"github.com/akunzai/glov/windows/internal/vhdx"
	"github.com/akunzai/glov/windows/internal/winsec"
)

// Host is daemon.Storage on this machine.
type Host struct{}

// SlowNote is what the user hears of a USB drive.
const SlowNote = "is on a USB drive, which may be slow; stop the VM before ejecting it"

// Check returns the existing folder dir as a VM's record names it, and what
// the user should know of its drive. Only a folder on a local NTFS volume,
// neither a link nor below one, is taken: the VM's disks rely on its
// permissions.
func (Host) Check(dir string) (st store.Storage, note string, err error) {
	if !filepath.IsAbs(dir) || len(filepath.VolumeName(dir)) != 2 {
		return st, "", errors.New("want a folder on a local drive, such as E:\\glov")
	}
	dir = filepath.Clean(dir)
	letter := dir[:2]
	if err := localDrive(letter); err != nil {
		return st, "", err
	}
	pins, err := winsec.PinPath(dir, false)
	if err != nil {
		return st, "", err
	}
	defer pins.Close()
	if err := pins.NTFS(); err != nil {
		return st, "", err
	}
	if st.Root, err = pins.VolumePath(); err != nil {
		return st, "", err
	}
	if st.Path, err = pins.DrivePath(); err != nil {
		return st, "", err
	}
	if usb(letter) {
		note = st.Path + " " + SlowNote
	}
	return st, note, nil
}

// localDrive refuses a network drive and a letter that stands for a folder
// (subst), whose drive is another one.
func localDrive(letter string) error {
	root, err := windows.UTF16PtrFromString(letter + `\`)
	if err != nil {
		return err
	}
	switch windows.GetDriveType(root) {
	case windows.DRIVE_NO_ROOT_DIR:
		return fmt.Errorf("there is no drive %s", letter)
	case windows.DRIVE_REMOTE:
		return fmt.Errorf("%s is a network drive; use a local one", letter)
	}
	name, err := windows.UTF16PtrFromString(letter)
	if err != nil {
		return err
	}
	var target [windows.MAX_LONG_PATH]uint16
	if _, err := windows.QueryDosDevice(name, &target[0], uint32(len(target))); err != nil {
		return fmt.Errorf("read drive %s: %w", letter, err)
	}
	if t := windows.UTF16ToString(target[:]); strings.HasPrefix(t, `\??\`) {
		return fmt.Errorf("%s stands for the folder %s; name that folder", letter, strings.TrimPrefix(t, `\??\`))
	}
	return nil
}

// usb reports whether the drive is removable or on USB. An external USB disk
// calls itself a fixed one, so its bus is asked too; no answer means no.
func usb(letter string) bool {
	root, err := windows.UTF16PtrFromString(letter + `\`)
	if err != nil {
		return false
	}
	if windows.GetDriveType(root) == windows.DRIVE_REMOVABLE {
		return true
	}
	device, err := windows.UTF16PtrFromString(`\\.\` + letter)
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(device, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	const (
		ioctlStorageQueryProperty = 0x2D1400
		busTypeOffset             = 28 // STORAGE_DEVICE_DESCRIPTOR.BusType
		busTypeUSB                = 7
	)
	var query [12]byte // StorageDeviceProperty, PropertyStandardQuery
	var out [1024]byte
	var n uint32
	err = windows.DeviceIoControl(h, ioctlStorageQueryProperty, &query[0], uint32(len(query)), &out[0], uint32(len(out)), &n, nil)
	return err == nil && n >= busTypeOffset+4 && binary.LittleEndian.Uint32(out[busTypeOffset:]) == busTypeUSB
}

// Create makes the VM folder dir, which must not exist, for user, SYSTEM and
// administrators only: it does not inherit what a drive's root allows.
func (Host) Create(dir, user string) error { return winsec.NewDataDir(dir, user) }

// Hold keeps the folder dir from being renamed or replaced until release. It
// fails for a folder that is missing, a link or below one. With owner set,
// the folder must be owner's, and it and all in it closed to other users and
// free of links, as in the data directory: a drive may have been elsewhere.
func (Host) Hold(dir, owner string) (release func(), err error) {
	pins, err := winsec.PinPath(dir, false)
	if err != nil {
		return nil, err
	}
	if owner != "" {
		o, err := pins.Owner()
		if err == nil && o != owner {
			err = fmt.Errorf("%s is owned by %s, not you", dir, o)
		}
		if err == nil {
			err = winsec.CheckPrivateDir(dir, owner)
		}
		if err != nil {
			pins.Close()
			return nil, err
		}
	}
	return pins.Close, nil
}

// CheckDisk fails unless path is a file of its own, not another name of one
// elsewhere, that holds a disk whose parent disk is the file parent, or which
// has none if parent is empty.
func (Host) CheckDisk(path, parent string) error {
	pins, err := winsec.PinPath(path, true)
	if err != nil {
		return err
	}
	defer pins.Close()
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(pins.Handle(), &fi); err != nil {
		return err
	}
	if fi.NumberOfLinks != 1 {
		return fmt.Errorf("%s has %d hard links", path, fi.NumberOfLinks)
	}
	named, err := vhdx.Parents(path)
	if err != nil {
		return err
	}
	if parent == "" && len(named) > 0 || parent != "" && len(named) == 0 {
		return fmt.Errorf("%s builds on the disks %q, not %q", path, named, parent)
	}
	// A path that leads nowhere is one of an earlier drive letter. One that
	// leads somewhere must lead to parent.
	found := parent == ""
	for _, p := range named {
		is, err := isFile(p, filepath.Dir(path), parent)
		if err != nil {
			return fmt.Errorf("%s builds on the disk %s, not %s: %w", path, p, parent, err)
		}
		found = found || is
	}
	if !found {
		return fmt.Errorf("%s builds on the disks %q, not %s", path, named, parent)
	}
	return nil
}

// isFile reports whether path, which a disk in the folder dir names, is the
// file want, and fails if it is another one. It looks on local drives only,
// and through no link.
func isFile(path, dir, want string) (bool, error) {
	letter := len(path) > 2 && (path[0]|0x20) >= 'a' && (path[0]|0x20) <= 'z' && path[1] == ':' && path[2] == '\\'
	switch {
	case strings.Contains(path, "\x00"):
		return false, errors.New("it is not a path")
	case winsec.IsVolumePath(path):
	case letter:
		if windows.GetDriveType(windows.StringToUTF16Ptr(path[:3])) == windows.DRIVE_NO_ROOT_DIR {
			return false, nil
		}
		if err := localDrive(path[:2]); err != nil {
			return false, err
		}
	case strings.HasPrefix(path, `\`) || strings.ContainsAny(path, "/:"):
		return false, errors.New("it is not on a local drive")
	default:
		path = filepath.Join(dir, path)
	}
	pins, err := winsec.PinPath(filepath.Clean(path), true)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer pins.Close()
	got, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	expected, err := os.Stat(want)
	if err != nil {
		return false, err
	}
	if !os.SameFile(got, expected) {
		return false, errors.New("it is another file")
	}
	return true, nil
}

// Path is the folder dir with its volume's drive letter of now, or "" if the
// volume has none.
func (Host) Path(dir string) (string, error) {
	pins, err := winsec.LookPath(dir)
	if err != nil {
		return "", err
	}
	defer pins.Close()
	path, err := pins.DrivePath()
	if errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return "", nil
	}
	return path, err
}

// Watch opens the folder dir. lost reports whether its volume went away
// since, even if it is back: files open on it stay broken.
func (Host) Watch(dir string) (lost func() bool, stop func(), err error) {
	pins, err := winsec.LookPath(dir)
	if err != nil {
		return nil, nil, err
	}
	lost = func() bool {
		var info [8]byte // FILE_ATTRIBUTE_TAG_INFO
		if windows.GetFileInformationByHandleEx(pins.Handle(), windows.FileAttributeTagInfo, &info[0], uint32(unsafe.Sizeof(info))) != nil {
			return true
		}
		_, err := os.Lstat(dir)
		return err != nil
	}
	return lost, pins.Close, nil
}
