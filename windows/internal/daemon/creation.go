package daemon

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/store"
	"github.com/akunzai/glov/windows/internal/vmrun"
)

// creation is a VM being created, of any OS: its record, its ID and the folder
// of its disks, which stays held. Until end or undo, every request that would
// change or delete the VM is refused (created): the create saves its own
// record, and fills the VM's folders.
type creation struct {
	d           *Daemon
	rec         store.Record
	release     func()
	undoStorage func() error
}

// beginCreate records rec's VM, whose ID the broker handed out, and makes the
// folder of its disks. On an error nothing of the VM is left.
func (d *Daemon) beginCreate(rec store.Record) (*creation, error) {
	c := &creation{d: d, rec: rec}
	// Under the name's lock: a delete of the same name may still be
	// removing the old folder (removeDir), whose vm.json is already gone,
	// and would remove this VM's files with it.
	unlock := d.lock(rec.Name)
	err := d.Store.Create(rec)
	if err == nil {
		d.newborns.Store(rec.Name, true)
	}
	unlock()
	if err != nil {
		c.releaseID()
		if errors.Is(err, store.ErrExists) { // another create took the name
			return nil, proto.Errorf(proto.CodeInvalidParams, "a VM named %s exists", rec.Name)
		}
		return nil, err
	}
	if c.release, c.undoStorage, err = d.createStorage(rec); err != nil {
		return nil, c.undo(err)
	}
	return c, nil
}

// end lets go of the created VM. After undo it does nothing.
func (c *creation) end() {
	if c.release != nil {
		c.release()
		c.release = nil
		c.d.newborns.Delete(c.rec.Name)
	}
}

// undo removes the VM and what it was granted, and returns why with what
// could not be removed.
func (c *creation) undo(why error) error {
	c.release()
	c.release = nil
	if left := c.undoStorage(); left != nil {
		why = fmt.Errorf("%w; %w", why, left)
	}
	c.releaseID()
	defer c.d.lock(c.rec.Name)()
	defer c.d.newborns.Delete(c.rec.Name)
	if err := removeDir(c.d.Store, c.rec.Name); err != nil {
		slog.Warn("removing a VM that was not created", "vm", c.rec.Name, "err", err)
	}
	return why
}

// releaseID gives back the VM's ID, and its grant to the base image.
func (c *creation) releaseID() {
	if err := c.d.VMs.Release(vmrun.Spec{ID: c.rec.ID, Name: c.rec.Name, BaseDisk: c.rec.BaseDisk}); err != nil {
		slog.Warn("releasing a VM that was not created", "vm", c.rec.Name, "err", err)
	}
}

// created refuses a VM that is still being created. The caller holds its lock.
func (d *Daemon) created(name string) error {
	if _, ok := d.newborns.Load(name); ok {
		return fmt.Errorf("VM %s is still being created: wait for its glov vm create, or end that with Ctrl+C", name)
	}
	return nil
}
