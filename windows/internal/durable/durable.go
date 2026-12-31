// Package durable replaces small files whose loss would cost the user a VM or
// a secret.
package durable

import (
	"os"
	"path/filepath"
	"time"
)

// tries bounds the rename's attempts, 10 ms apart.
const tries = 100

// WriteFile replaces the file at path with data, so that a crash or a power
// cut leaves the old or the new one, never an empty one or half of one: the
// data is on the disk before the name leads to it. Its folder must exist, and
// path's writers take turns.
func WriteFile(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	// Go opens files without FILE_SHARE_DELETE, so on Windows the rename fails
	// while another goroutine reads path, as an isolated VM's egress proxy does
	// with vm.json for every connection; such a read is over in moments.
	for i := 0; err == nil; i++ {
		if err = os.Rename(tmp, filepath.Clean(path)); err == nil {
			return nil
		}
		if i < tries && !os.IsNotExist(err) {
			err = nil
			time.Sleep(10 * time.Millisecond)
		}
	}
	os.Remove(tmp)
	return err
}
