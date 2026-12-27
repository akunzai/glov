package harness

import (
	"strings"

	"golang.org/x/sys/windows"
)

// finalPath is path with links and junctions followed. It asks Windows, for
// filepath.EvalSymlinks does not follow a junction.
func finalPath(path string) (string, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	h, err := windows.CreateFile(p, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil {
		return "", err
	}
	final := windows.UTF16ToString(buf[:n])
	if unc, ok := strings.CutPrefix(final, `\\?\UNC\`); ok {
		return `\\` + unc, nil
	}
	return strings.TrimPrefix(final, `\\?\`), nil
}
