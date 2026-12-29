package winsec

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/windows"
)

// volumeRoot is the root of a volume by its GUID, which stays the same when
// the volume's drive letter changes.
var volumeRoot = regexp.MustCompile(`^(?i)\\\\\?\\Volume\{[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}\}\\`)

// IsVolumePath reports whether path names its volume by GUID.
func IsVolumePath(path string) bool { return volumeRoot.MatchString(path) }

// splitVolume splits a clean absolute path on a drive letter or a volume GUID
// into the volume's root and the names below it.
func splitVolume(path string) (root string, names []string, err error) {
	if root = volumeRoot.FindString(path); root == "" {
		if len(filepath.VolumeName(path)) != 2 || len(path) < 3 || path[2] != '\\' {
			return "", nil, fmt.Errorf("%s: want a clean absolute path on a local drive", path)
		}
		root = path[:3]
	}
	if len(path) == len(root) {
		return root, nil, nil
	}
	names = strings.Split(path[len(root):], `\`)
	for _, n := range names {
		if n == "" || n == "." || n == ".." || strings.ContainsAny(n, "/:\x00") {
			return "", nil, fmt.Errorf("%s: want a clean absolute path on a local drive", path)
		}
	}
	return root, names, nil
}

// Pins are the open handles that keep a path naming what it named when
// PinPath checked it.
type Pins []windows.Handle

// PinPath opens every folder from the volume root of path down, and path
// itself, a file or a folder as asked, without following reparse points and
// without FILE_SHARE_DELETE. It refuses any reparse point, so until Close
// nobody can rename or replace a part of path.
func PinPath(path string, file bool) (Pins, error) {
	// Reading, as a file's data or a folder's list, is what makes the share
	// mode count: without it Windows lets others rename.
	return openPath(path, file, windows.READ_CONTROL|windows.FILE_READ_DATA, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
}

// LookPath is PinPath for a folder that is only looked at: it refuses the
// same paths, but keeps nobody from renaming path and no one's handle keeps
// it from path.
func LookPath(path string) (Pins, error) {
	return openPath(path, false, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE)
}

func openPath(path string, file bool, access, share uint32) (pins Pins, err error) {
	root, names, err := splitVolume(path)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		names = []string{""} // the root itself
	}
	defer func() {
		if err != nil {
			pins.Close()
			pins = nil
		}
	}()
	cur := root
	for i, name := range names {
		if i > 0 {
			cur += `\`
		}
		cur += name
		wantFile := file && i == len(names)-1
		p, err := windows.UTF16PtrFromString(cur)
		if err != nil {
			return pins, err
		}
		h, err := windows.CreateFile(p, access, share, nil,
			windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if err != nil {
			return pins, fmt.Errorf("open %s: %w", cur, err)
		}
		pins = append(pins, h)
		var fi windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
			return pins, fmt.Errorf("read %s: %w", cur, err)
		}
		if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return pins, fmt.Errorf("%s is a link or junction", cur)
		}
		if isFile := fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0; isFile != wantFile {
			return pins, fmt.Errorf("%s is not a %s", cur, map[bool]string{true: "file", false: "folder"}[wantFile])
		}
	}
	return pins, nil
}

// Close lets go of the path.
func (p Pins) Close() {
	for _, h := range p {
		windows.CloseHandle(h)
	}
}

// Handle is the handle of the path itself.
func (p Pins) Handle() windows.Handle { return p[len(p)-1] }

// Owner is the SID of the path's owner.
func (p Pins) Owner() (string, error) {
	sd, err := windows.GetSecurityInfo(p.Handle(), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return "", err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return "", err
	}
	return owner.String(), nil
}

// VolumePath is the path with its volume named by GUID, as Windows reports it
// for the open handle.
func (p Pins) VolumePath() (string, error) {
	path, err := finalPath(p.Handle(), 1) // VOLUME_NAME_GUID
	if err == nil && !IsVolumePath(path) {
		err = fmt.Errorf("%s is not on a local volume", path)
	}
	return path, err
}

// DrivePath is the path with its volume's drive letter.
func (p Pins) DrivePath() (string, error) {
	path, err := finalPath(p.Handle(), 0) // VOLUME_NAME_DOS
	return strings.TrimPrefix(path, `\\?\`), err
}

func finalPath(h windows.Handle, flags uint32) (string, error) {
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), flags)
	if err != nil {
		return "", fmt.Errorf("resolve the path: %w", err)
	}
	if int(n) >= len(buf) {
		return "", errors.New("resolve the path: too long")
	}
	return windows.UTF16ToString(buf[:n]), nil
}

// NTFS fails unless the path is on an NTFS volume.
func (p Pins) NTFS() error {
	name := make([]uint16, 32)
	if err := windows.GetVolumeInformationByHandle(p.Handle(), nil, 0, nil, nil, nil, &name[0], uint32(len(name))); err != nil {
		return fmt.Errorf("read the volume's file system: %w", err)
	}
	if fs := windows.UTF16ToString(name); fs != "NTFS" {
		return fmt.Errorf("the volume is %s, not NTFS", fs)
	}
	return nil
}
