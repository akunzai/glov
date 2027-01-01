package mirror

import (
	"os"

	"golang.org/x/sys/unix"
)

// syncRoot waits until what r's file system holds is on the disk. One call for
// all of it costs less than one per file written.
func syncRoot(r *os.Root) error {
	d, err := r.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	return os.NewSyscallError("syncfs", unix.Syncfs(int(d.Fd())))
}
