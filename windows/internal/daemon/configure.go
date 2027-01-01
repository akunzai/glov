package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/store"
	"github.com/akunzai/glov/windows/internal/vmname"
	"github.com/akunzai/glov/windows/internal/vmrun"
)

// configure changes a stopped VM's CPUs, memory or disk size. The disk only
// grows; a Linux guest grows its root file system on the next boot, a Windows
// one leaves the new space unallocated.
func (d *Daemon) configure(caller string, p api.ConfigureParams) (api.VMInfo, error) {
	if p.CPUs == 0 && p.MemoryMiB == 0 && p.DiskGiB == 0 {
		return api.VMInfo{}, proto.Errorf(proto.CodeInvalidParams, "pass at least one of cpus, memory or disk size")
	}
	switch {
	case p.CPUs < 0 || p.CPUs > runtime.NumCPU():
		return api.VMInfo{}, proto.Errorf(proto.CodeInvalidParams, "cpus must be 1 to %d (this host's logical processors)", runtime.NumCPU())
	case p.MemoryMiB != 0 && p.MemoryMiB < api.MinMemoryMiB:
		return api.VMInfo{}, proto.Errorf(proto.CodeInvalidParams, "memory must be at least %d MiB", api.MinMemoryMiB)
	case p.DiskGiB < 0 || p.DiskGiB > api.MaxDiskGiB:
		return api.VMInfo{}, proto.Errorf(proto.CodeInvalidParams, "disk size must be 1 to %d GiB", api.MaxDiskGiB)
	}
	r, unlock, err := d.locked(caller, p.VM)
	if err != nil {
		return api.VMInfo{}, err
	}
	defer unlock()
	if d.VMs.Running(r.ID) {
		return api.VMInfo{}, fmt.Errorf("VM %s is running: glov vm stop %s first", r.Name, r.Name)
	}
	releaseStorage, err := d.holdStorage(r)
	if err != nil {
		return api.VMInfo{}, err
	}
	defer releaseStorage()
	if r.OS == api.Windows && p.CPUs != 0 && p.CPUs < api.MinWindowsCPUs {
		return api.VMInfo{}, proto.Errorf(proto.CodeInvalidParams, "a Windows VM needs at least %d cpus", api.MinWindowsCPUs)
	}
	if r.OS == api.Windows && p.MemoryMiB != 0 && p.MemoryMiB < api.MinWindowsMemoryMiB {
		return api.VMInfo{}, proto.Errorf(proto.CodeInvalidParams, "a Windows VM needs at least %d MiB of memory", api.MinWindowsMemoryMiB)
	}
	if p.DiskGiB != 0 && p.DiskGiB < r.DiskGiB {
		return api.VMInfo{}, proto.Errorf(proto.CodeInvalidParams, "the disk of VM %s is %d GiB and cannot shrink", r.Name, r.DiskGiB)
	}
	if p.DiskGiB > r.DiskGiB {
		if err := d.ResizeDisk(filepath.Join(d.diskDir(r), DiskFile), uint64(p.DiskGiB)<<30); err != nil {
			return api.VMInfo{}, fmt.Errorf("grow the disk: %w", err)
		}
		r.DiskGiB = p.DiskGiB
	}
	if p.CPUs != 0 {
		r.CPUs = p.CPUs
	}
	if p.MemoryMiB != 0 {
		r.MemoryMiB = p.MemoryMiB
	}
	if err := d.disks(r).save(r); err != nil {
		return api.VMInfo{}, err
	}
	slog.Info("VM configured", "vm", r.Name, "cpus", r.CPUs, "memoryMiB", r.MemoryMiB, "diskGiB", r.DiskGiB)
	return d.info(r), nil
}

// removeGrace bounds how long delete retries the VM's directory while a
// file in it is open. A live share's agent (glov, run by the user) keeps
// its log in the directory until its next look at the VM, every 2 s,
// finds the VM gone; on Windows an open file cannot be deleted.
const removeGrace = 6 * time.Second

// removeDir removes name's directory, retrying while something holds a
// file in it open.
func removeDir(st store.Store, name string) error {
	return retryRemove(func() error { return st.Remove(name) })
}

// removeAll is os.RemoveAll with removeDir's patience.
func removeAll(path string) error {
	return retryRemove(func() error { return os.RemoveAll(path) })
}

func retryRemove(remove func() error) error {
	deadline := time.Now().Add(removeGrace)
	for {
		err := remove()
		if err == nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// delete removes a VM and its directory, force-stopping it first when
// Force is set. name must be exact: a prefix that happens to match is too
// easy to get wrong here.
func (d *Daemon) delete(ctx context.Context, caller string, p api.DeleteParams) (api.VMDeleted, error) {
	if err := vmname.Valid(p.VM); err != nil {
		return api.VMDeleted{}, proto.Errorf(proto.CodeInvalidParams, "%v", err)
	}
	defer d.lock(p.VM)()
	r, err := d.Store.Load(caller, p.VM)
	if errors.Is(err, fs.ErrNotExist) {
		return api.VMDeleted{}, proto.Errorf(proto.CodeNotFound, "no VM named %s (vm delete needs the exact name)", p.VM)
	}
	if err != nil {
		return api.VMDeleted{}, err
	}
	if err := d.created(p.VM); err != nil {
		return api.VMDeleted{}, err
	}
	if err := d.deletable(r); err != nil {
		return api.VMDeleted{}, err
	}
	if r.ID != "" && d.VMs.Running(r.ID) {
		if !p.Force {
			return api.VMDeleted{}, fmt.Errorf("VM %s is running: glov vm stop %s first, or pass --force", r.Name, r.Name)
		}
		if err := d.VMs.Stop(ctx, r.ID, true); err != nil && !errors.Is(err, vmrun.ErrNotRunning) {
			return api.VMDeleted{}, err
		}
	}
	// Before the record, which a delete that failed is tried again by.
	left, err := d.removeStorage(r)
	if err != nil {
		return api.VMDeleted{}, err
	}
	if r.ID != "" {
		// The base image is shared and stays; drop the deleted VM's grant.
		if err := d.VMs.Release(d.spec(r)); err != nil {
			slog.Warn("revoking the VM's access", "vm", r.Name, "err", err)
		}
	}
	gone := removeDir(d.Store, r.Name)
	if _, err := d.Store.Load(r.Owner, r.Name); gone != nil && err == nil {
		return api.VMDeleted{}, gone // to be tried again
	}
	// Without its record the VM is gone and there is no other try, whatever
	// else is left.
	d.dropPeersOf(r)
	res := api.VMDeleted{LeftStorage: left}
	res.RemovedTokens, res.LeftTokens = d.dropTokensOf(r)
	if gone != nil {
		slog.Warn("files of a deleted VM stay", "vm", r.Name, "err", gone)
		res.LeftFiles = fmt.Sprintf("%s: %v", d.Store.Dir(r.Name), gone)
	}
	slog.Info("VM deleted", "vm", r.Name)
	return res, nil
}
