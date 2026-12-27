package mount

import (
	"fmt"
	"io"
	"os"

	"github.com/akunzai/glov/windows/internal/share"
)

// ServeShare is Serve for a VM's share, whose folder must still be the one
// that was shared: not a link put in its place.
func ServeShare(c io.ReadWriteCloser, s share.Share, owner uint32) error {
	defer c.Close()
	path, err := share.Canonical(s.HostPath)
	if err != nil {
		return err
	}
	if !share.Within(path, s.HostPath) || !share.Within(s.HostPath, path) {
		return fmt.Errorf("host path %s is now %s", s.HostPath, path)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	return Serve(c, Share{Root: root, RO: s.Mode == share.RO}, owner)
}
