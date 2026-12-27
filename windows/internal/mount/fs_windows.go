package mount

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// attr is what the guest sees of a file.
type attr struct {
	id, size           uint64
	mode, nlink        uint32
	atime, mtime, ctim time.Time
}

const (
	sIFDIR = 0o040000
	sIFREG = 0o100000
	sIFLNK = 0o120000
)

var errHidden = errors.New("not a file, folder or symbolic link")

func native(p string) string {
	if p == "" {
		return "."
	}
	return filepath.FromSlash(p)
}

// openAttrs asks os.Root for a handle with no read or write access (an
// access mode that is none of the three), so a file another program holds
// open without sharing can still be described.
const openAttrs = os.O_RDONLY | os.O_WRONLY | os.O_RDWR | windows.FILE_FLAG_BACKUP_SEMANTICS

// stat describes p. Every file shows as executable, so that scripts run: NTFS
// does not say. A link shows as one, for the guest's kernel to follow within
// the guest; a junction, which Linux has no name for, does not show.
func stat(root *os.Root, p string) (attr, error) {
	fi, err := root.Lstat(native(p))
	if err != nil {
		return attr{}, err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return attr{id: nameID(p), mode: sIFLNK | 0o777, nlink: 1, atime: fi.ModTime(), mtime: fi.ModTime(), ctim: fi.ModTime()}, nil
	}
	if !fi.IsDir() && !fi.Mode().IsRegular() {
		return attr{}, errHidden // a junction, or a device
	}
	f, err := root.OpenFile(native(p), openAttrs, 0)
	if err != nil {
		return attr{}, err
	}
	defer f.Close()
	return statFile(f)
}

func statFile(f *os.File) (attr, error) {
	var i windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &i); err != nil {
		return attr{}, err
	}
	a := attr{
		id:    uint64(i.FileIndexHigh)<<32 | uint64(i.FileIndexLow),
		mode:  sIFREG | 0o755,
		nlink: i.NumberOfLinks,
		size:  uint64(i.FileSizeHigh)<<32 | uint64(i.FileSizeLow),
		atime: time.Unix(0, i.LastAccessTime.Nanoseconds()),
		mtime: time.Unix(0, i.LastWriteTime.Nanoseconds()),
	}
	a.ctim = a.mtime
	if i.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		a.mode, a.size = sIFDIR|0o755, 0
	}
	return a, nil
}

// nameID stands in for a file ID where asking for the real one would take
// another call.
func nameID(p string) uint64 {
	h := uint64(14695981039346656037)
	for i := range len(p) {
		h = (h ^ uint64(p[i])) * 1099511628211
	}
	return h | 1<<63
}

func freeSpace(root *os.Root) (total, free uint64) {
	p, err := windows.UTF16PtrFromString(root.Name())
	if err == nil {
		windows.GetDiskFreeSpaceEx(p, &free, &total, nil)
	}
	return total, free
}

// Linux errno values, as the guest reads them.
const (
	eperm, enoent, eio, eacces, ebusy, eexist = 1, 2, 5, 13, 16, 17
	enotdir, eisdir, einval, emfile, enospc   = 20, 21, 22, 24, 28
	erofs, enametoolong, enosys, enotempty    = 30, 36, 38, 39
	estale                                    = 116
)

type errno uint32

func (e errno) Error() string { return fmt.Sprintf("errno %d", uint32(e)) }

func toErrno(err error) uint32 {
	if e, ok := errors.AsType[errno](err); ok {
		return uint32(e)
	}
	if e, ok := errors.AsType[windows.Errno](err); ok {
		switch e {
		case windows.ERROR_SHARING_VIOLATION, windows.ERROR_LOCK_VIOLATION:
			return ebusy
		case windows.ERROR_DIR_NOT_EMPTY:
			return enotempty
		case windows.ERROR_DISK_FULL:
			return enospc
		case windows.ERROR_DIRECTORY:
			return enotdir
		case windows.ERROR_INVALID_NAME:
			return einval
		}
	}
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, errHidden):
		return enoent
	case errors.Is(err, fs.ErrExist):
		return eexist
	case errors.Is(err, fs.ErrPermission):
		return eacces
	}
	return eio
}
