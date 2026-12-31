package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/akunzai/glov/windows/internal/store"
)

// SnapshotsDir holds a VM's snapshots, one folder each, inside its
// directory. A snapshot's disk is the VM's disk as it was, moved there;
// the VM's disk then differences it, so the chain is the cache's base
// disk, the template (a frozen VM), the snapshots from the oldest the
// current one builds on, then DiskFile. No disk another one names as its
// parent is ever moved.
const SnapshotsDir = "snapshots"

// TemplateFile is a frozen VM's template disk inside its directory: the
// disk as glov vm harness install left it, which DiskFile, a differencing
// disk on it, starts from again on every glov vm reset. The chain is the
// cache's base disk, then TemplateFile, then DiskFile.
const TemplateFile = "template.vhdx"

// Files an operation on the chain leaves only when it was interrupted.
const (
	// mergingFile is the VM's disk while it is merged into its parent. The
	// merge changes both: neither is any use without the other until it is
	// done.
	mergingFile = "merging.vhdx"
	// mergedFile is mergingFile once its parent holds all of it.
	mergedFile = "merged.vhdx"
	// replacedFile is the VM's disk that a revert or reset gives up, until
	// the record is saved and the new one is in place.
	replacedFile = "replaced.vhdx"
	// droppedFile is the disk, in its folder, of a snapshot being deleted
	// that DiskFile does not build on.
	droppedFile = "dropped.vhdx"
)

// nextFile is the empty disk that is to be DiskFile once vm.json is r, and
// that another record has no use for. It has t for a VM with a template.
func nextFile(r store.Record) string {
	template := ""
	if r.Template != nil {
		template = "t"
	}
	return fmt.Sprintf("next-%d%s-%s.vhdx", r.Disk, template, r.Head)
}

func isNextFile(name string) bool {
	return strings.HasPrefix(name, "next-") && strings.HasSuffix(name, ".vhdx")
}

// errDisksChanged is about disks in a state glov does not leave them in.
var errDisksChanged = errors.New("the disks are not as glov left them")

func changed(format string, args ...any) error {
	return fmt.Errorf("%w: %w", errDisksChanged, fmt.Errorf(format, args...))
}

// diskChain is the disks of the stopped VM r, whose lock and storage the
// caller holds. Each operation returns the record it saved, r with its
// Template, Snapshots, Head and Disk changed.
//
// An operation moves DiskFile away, builds a new one aside, saves the record,
// then puts the new one in place. Whatever step it stops at, the file with the
// VM's data stays: while DiskFile is missing, ready puts the new one there if
// vm.json is its record, else the one that was moved. Only a merge cannot be
// taken back: ready finishes one into the template, and drop, run again, one
// into a snapshot.
type diskChain struct {
	d *Daemon
	r store.Record
}

func (d *Daemon) disks(r store.Record) diskChain { return diskChain{d, r} }

// path is the disk file name in the VM's folder.
func (c diskChain) path(name string) string { return filepath.Join(c.d.diskDir(c.r), name) }

func (c diskChain) snapshot(name string) string {
	return c.path(filepath.Join(SnapshotsDir, name, DiskFile))
}

func (c diskChain) dropped(name string) string {
	return c.path(filepath.Join(SnapshotsDir, name, droppedFile))
}

// below is the disk that one on snapshot head, or on none, builds on.
func (c diskChain) below(head string) string {
	switch {
	case head != "":
		return c.snapshot(head)
	case c.r.Template != nil:
		return c.path(TemplateFile)
	}
	return c.r.BaseDisk
}

// snapshots are the names of those DiskFile builds on, newest first.
func (c diskChain) snapshots() []string {
	var names []string
	for name := c.r.Head; name != "" && len(names) <= len(c.r.Snapshots); {
		s, err := findSnapshot(c.r, name)
		if err != nil {
			break
		}
		names = append(names, name)
		name = s.Parent
	}
	return names
}

// chain is the snapshot disks r's disk builds on, newest first.
func (d *Daemon) chain(r store.Record) []string {
	var disks []string
	for _, name := range d.disks(r).snapshots() {
		disks = append(disks, d.disks(r).snapshot(name))
	}
	return disks
}

// files are all the disks that may be there, interrupted operations' too.
func (c diskChain) files() ([]string, error) {
	f, err := c.look()
	files := []string{c.path(DiskFile), c.path(TemplateFile), c.path(mergingFile), c.path(mergedFile), c.path(replacedFile)}
	for _, name := range f.next {
		files = append(files, c.path(name))
	}
	for _, s := range c.r.Snapshots {
		files = append(files, c.snapshot(s.Name), c.dropped(s.Name))
	}
	for _, name := range f.unlisted {
		files = append(files, c.snapshot(name), c.dropped(name))
	}
	return files, err
}

// found is which disk files are there.
type found struct {
	disk, template, merging, merged, replaced bool
	// head is whether the disk of the snapshot DiskFile builds on is.
	head bool
	next []string // see nextFile
	// unlisted are the snapshot folders that the record does not list.
	unlisted []string
}

// there is whether path is.
func there(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func readDir(dir string) ([]fs.DirEntry, error) {
	es, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return es, err
}

func (c diskChain) look() (f found, err error) {
	es, err := readDir(c.d.diskDir(c.r))
	if err != nil {
		return f, err
	}
	for _, e := range es {
		switch name := e.Name(); {
		case name == DiskFile:
			f.disk = true
		case name == TemplateFile:
			f.template = true
		case name == mergingFile:
			f.merging = true
		case name == mergedFile:
			f.merged = true
		case name == replacedFile:
			f.replaced = true
		case isNextFile(name):
			f.next = append(f.next, name)
		}
	}
	// Windows may give the folder of a snapshot another name: without the
	// dot at its end, or in the case of an earlier one.
	var listed []fs.FileInfo
	for _, s := range c.r.Snapshots {
		if fi, err := os.Stat(filepath.Dir(c.snapshot(s.Name))); err == nil {
			listed = append(listed, fi)
		}
	}
	if es, err = readDir(c.path(SnapshotsDir)); err != nil {
		return f, err
	}
	for _, e := range es {
		fi, err := os.Stat(filepath.Dir(c.snapshot(e.Name())))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return f, err
		}
		if fi.IsDir() && !slices.ContainsFunc(listed, func(l fs.FileInfo) bool { return os.SameFile(l, fi) }) {
			f.unlisted = append(f.unlisted, e.Name())
		}
	}
	if c.r.Head != "" {
		f.head, err = there(c.snapshot(c.r.Head))
	}
	return f, err
}

// check fails unless the disk at path is there and, outside the data
// directory, where the drive may have been elsewhere, builds on parent.
func (c diskChain) check(path, parent string) error {
	var err error
	if c.r.Storage != nil {
		err = c.d.Storage.CheckDisk(path, parent)
	} else {
		_, err = os.Lstat(path)
	}
	if err != nil {
		return changed("%w", err)
	}
	return nil
}

// builds reports whether the disk at path is known to build on parent: the
// file itself says so. Only an unusual state is told by it, since Windows may
// have left the file so that glov does not read it.
func (c diskChain) builds(path, parent string) bool {
	return c.d.Storage != nil && c.d.Storage.CheckDisk(path, parent) == nil
}

// checkBelow checks the disks below DiskFile, and outside the data directory
// the other snapshots too. moved is whether the current one's is DiskFile now.
func (c diskChain) checkBelow(moved bool) error {
	if c.r.Template != nil {
		if err := c.check(c.path(TemplateFile), c.r.BaseDisk); err != nil {
			return err
		}
	}
	current := c.snapshots()
	for _, s := range c.r.Snapshots {
		if moved && s.Name == c.r.Head || c.r.Storage == nil && !slices.Contains(current, s.Name) {
			continue
		}
		disk := c.snapshot(s.Name)
		if c.halfDropped(s.Name) {
			disk = c.dropped(s.Name)
		}
		if err := c.check(disk, c.below(s.Parent)); err != nil {
			return err
		}
	}
	return nil
}

// halfDropped is whether the listed snapshot's disk is at droppedFile.
func (c diskChain) halfDropped(name string) bool {
	disk, err := there(c.snapshot(name))
	dropped, _ := there(c.dropped(name))
	return err == nil && !disk && dropped
}

func (d *Daemon) atDiskStep(name string) error {
	if d.diskStep == nil {
		return nil
	}
	return d.diskStep(name)
}

// rename moves a disk. On Windows it fails while another program, such as a
// virus scanner, has the file open, which may be over in moments.
func (c diskChain) rename(from, to string) error {
	if err := c.d.atDiskStep("rename"); err != nil {
		return err
	}
	var err error
	for range 100 {
		if err = os.Rename(from, to); err == nil || errors.Is(err, fs.ErrNotExist) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return err
}

// remove deletes path, which may be gone already.
func (c diskChain) remove(path string) error {
	if ok, err := there(path); err != nil || !ok {
		return err
	}
	if err := c.d.atDiskStep("remove"); err != nil {
		return err
	}
	return os.Remove(path)
}

func (c diskChain) save(r store.Record) error {
	if err := c.d.atDiskStep("save"); err != nil {
		return err
	}
	return c.d.Store.Save(r)
}

// ready makes the disks what the record says, after an operation that was
// interrupted too, or fails without changing anything if they are in a state
// that glov does not leave. DiskFile alone may be missing: a revert or a reset
// makes a new one. A snapshot whose delete was interrupted while DiskFile was
// merged into it stops everything but deleting, the snapshot about to be
// deleted.
func (c diskChain) ready(deleting string) error {
	f, err := c.look()
	if err != nil {
		return err
	}
	head := c.r.Head
	var current store.Snapshot
	if head != "" {
		if current, err = findSnapshot(c.r, head); err != nil {
			return changed("%w", err)
		}
	}
	// The merged snapshot took DiskFile's place, which mergedFile tells, or,
	// after an older glov, what DiskFile builds on.
	moved := f.disk && head != "" && !f.head && (f.merged || c.builds(c.path(DiskFile), c.below(current.Parent)))
	if err := c.checkBelow(moved); err != nil {
		return err
	}
	switch {
	case f.merging && f.disk:
		return changed("there is a %s beside %s", mergingFile, DiskFile)
	case moved || head != "" && !f.disk && (f.merging || f.merged):
		if moved {
			err = c.check(c.path(DiskFile), c.below(current.Parent))
		} else if f.merging {
			err = c.check(c.path(mergingFile), c.snapshot(head))
		}
		if err != nil || deleting == head {
			return err
		}
		return fmt.Errorf("glov snapshot delete was interrupted while it merged the disk into snapshot %s: %s", head, c.dropAgain())
	case !f.disk && (f.merging || f.merged):
		return c.finishFreeze(f)
	}
	disk := c.path(DiskFile)
	if !f.disk {
		if disk, err = c.successor(f); err != nil {
			return err
		}
	}
	if disk != "" {
		if err := c.check(disk, c.below(head)); err != nil {
			return err
		}
	}

	// Nothing was changed until here.
	for _, s := range c.r.Snapshots {
		if c.halfDropped(s.Name) {
			if err := c.rename(c.dropped(s.Name), c.snapshot(s.Name)); err != nil {
				slog.Warn("put the disk of a snapshot back", "vm", c.r.Name, "snapshot", s.Name, "err", err)
			}
		}
	}
	if !f.disk && disk != "" {
		if err := c.rename(disk, c.path(DiskFile)); err != nil {
			return fmt.Errorf("put the VM's disk in place: %w", err)
		}
	}
	if err := c.clean(); err != nil {
		slog.Warn("disks that are no longer needed are left", "vm", c.r.Name, "err", err)
	}
	return nil
}

// clean drops what interrupted operations left beside DiskFile. One that
// moves DiskFile away calls it first: ready would take leftovers for its own.
func (c diskChain) clean() error {
	f, err := c.look()
	if err != nil || !f.disk {
		return err
	}
	for _, name := range append(f.next, mergedFile, replacedFile) {
		err = errors.Join(err, c.remove(c.path(name)))
	}
	for _, name := range f.unlisted {
		if err := c.remove(c.dropped(name)); err != nil {
			slog.Warn("remove a deleted snapshot's disk", "vm", c.r.Name, "snapshot", name, "err", err)
		}
		c.removeFolder(filepath.Dir(c.dropped(name)))
	}
	return err
}

// removeFolder removes folder, if it is an empty one of a snapshot.
func (c diskChain) removeFolder(folder string) {
	if filepath.Dir(folder) == c.path(SnapshotsDir) {
		os.Remove(folder)
		os.Remove(c.path(SnapshotsDir)) // only when empty
	}
}

// successor is the file to be DiskFile, which is missing: the next one of the
// record, or where an operation that did not get to save its own moved it. ""
// means there is none.
func (c diskChain) successor(f found) (string, error) {
	if next := nextFile(c.r); slices.Contains(f.next, next) {
		return c.path(next), nil
	}
	if f.replaced {
		return c.path(replacedFile), nil
	}
	var moved []string
	if f.template && c.r.Template == nil {
		moved = append(moved, c.path(TemplateFile))
	}
	for _, name := range f.unlisted {
		if ok, err := there(c.snapshot(name)); err != nil {
			return "", err
		} else if ok {
			moved = append(moved, c.snapshot(name))
		}
	}
	// An older glov may have left more: the disk of a snapshot it deleted,
	// which builds on another disk than the VM's did, or one that the VM's
	// disk builds on.
	unlisted, listed := slices.Clone(moved), []string{c.path(TemplateFile)}
	for _, s := range c.r.Snapshots {
		listed = append(listed, c.snapshot(s.Name))
	}
	moved = slices.DeleteFunc(moved, func(disk string) bool {
		onAnother := func(o string) bool { return o != disk && c.builds(disk, o) }
		belowAnother := func(o string) bool { return o != disk && c.builds(o, disk) }
		return !c.builds(disk, c.below(c.r.Head)) && !slices.ContainsFunc(unlisted, onAnother) ||
			slices.ContainsFunc(slices.Concat(unlisted, listed), belowAnother)
	})
	if len(unlisted) > 0 && len(moved) == 0 {
		slog.Warn("the VM has no disk, and disks that vm.json does not list are not taken for it", "vm", c.r.Name, "disks", unlisted)
	}
	switch len(moved) {
	case 0:
		return "", nil
	case 1:
		return moved[0], nil
	}
	for i := range moved {
		moved[i], _ = filepath.Rel(c.d.diskDir(c.r), moved[i])
	}
	return "", changed("there is no %s, and vm.json lists none of %s: one of them holds the VM's data, so keep them all", DiskFile, strings.Join(moved, ", "))
}

// finishFreeze finishes an interrupted merge into the template, whose record
// stays as it was: the VM's data is the same, in the template now.
func (c diskChain) finishFreeze(f found) error {
	if c.r.Template == nil {
		return changed("there is no %s, and vm.json has no template for %s or %s", DiskFile, mergingFile, mergedFile)
	}
	if f.merging {
		if err := c.check(c.path(mergingFile), c.path(TemplateFile)); err != nil {
			return err
		}
		if err := c.merge(); err != nil {
			return c.freezeFailed(err)
		}
	}
	if err := c.build(c.r); err != nil {
		return fmt.Errorf("finish the interrupted glov vm harness install: %w", err)
	}
	return c.place(c.r)
}

func (c diskChain) freezeFailed(err error) error {
	return fmt.Errorf("merge the disk into the template: %w (the VM's data is kept, but it cannot start until this finishes: free space on the drive if it is full, then glov vm start %s finishes it)", err, c.r.Name)
}

func (c diskChain) dropAgain() string {
	return fmt.Sprintf("the VM's data is kept, but it cannot start until this finishes: free space on the drive if it is full, then run glov snapshot delete %s %s", c.r.Name, c.r.Head)
}

// moveDisk moves DiskFile to path.
func (c diskChain) moveDisk(path string) error {
	err := c.rename(c.path(DiskFile), path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("VM %s has no %s: glov vm reset, glov snapshot revert, or glov snapshot delete of its current snapshot gives it one", c.r.Name, DiskFile)
	}
	return err
}

// prepare drops leftovers and makes sure that DiskFile is as large as the
// record says, for the disk it is merged into or that is built on it to fit.
func (c diskChain) prepare() error {
	if err := c.clean(); err != nil {
		return err
	}
	if ok, err := there(c.path(DiskFile)); err != nil || !ok {
		return err // moveDisk says what to do
	}
	if err := c.d.ResizeDisk(c.path(DiskFile), diskSize(c.r)); err != nil {
		return fmt.Errorf("make the disk the %d GiB of vm.json: %w (if a glov vm configure %s --disk-size failed before, run it again)", c.r.DiskGiB, err, c.r.Name)
	}
	return nil
}

// startMerge readies DiskFile for merge into the disk below it, parent, of
// the same size. Until it returns, nothing has changed.
func (c diskChain) startMerge(parent string) error {
	if err := c.prepare(); err != nil {
		return err
	}
	if err := c.d.ResizeDisk(parent, diskSize(c.r)); err != nil {
		return fmt.Errorf("grow the disk below: %w", err)
	}
	return c.moveDisk(c.path(mergingFile))
}

// merge writes mergingFile into its parent and marks it as done. Run again, it
// goes on from where glovd died. That may be after the merge but before the
// mark: Microsoft does not support merging a disk again, but with real disks
// it succeeds and the parent stays right.
func (c diskChain) merge() error {
	merging := c.path(mergingFile)
	if err := c.d.MergeDisk(merging); err != nil {
		return err
	}
	return c.rename(merging, c.path(mergedFile))
}

// build makes the empty disk that DiskFile becomes once to is saved.
func (c diskChain) build(to store.Record) error {
	next := c.path(nextFile(to))
	if err := c.remove(next); err != nil {
		return err
	}
	on := "template"
	if to.Head != "" {
		on = "snapshot"
	}
	if err := c.d.NewDisk(next, c.d.disks(to).below(to.Head), diskSize(to)); err != nil {
		return fmt.Errorf("start a disk on the %s: %w", on, err)
	}
	return nil
}

func diskSize(r store.Record) uint64 { return uint64(r.DiskGiB) << 30 }

// place puts the disk built for the saved record to in DiskFile's place.
func (c diskChain) place(to store.Record) error {
	if err := c.rename(c.path(nextFile(to)), c.path(DiskFile)); err != nil {
		return fmt.Errorf("put the VM's new disk in place: %w (the next glov vm start does it)", err)
	}
	c.d.disks(to).tidy()
	return nil
}

// tidy drops the disk that was merged or replaced. One that stays is dropped
// by the next ready.
func (c diskChain) tidy() {
	if err := c.clean(); err != nil {
		slog.Warn("disks that are no longer needed are left", "vm", c.r.Name, "err", err)
	}
}

// commit saves to, for which build made a disk or failed with err, and puts
// that disk in place, or puts DiskFile back from where it was moved.
func (c diskChain) commit(to store.Record, moved string, err error) (store.Record, error) {
	if err == nil {
		err = c.save(to)
	}
	if err == nil {
		return to, c.place(to)
	}
	if ok, _ := there(moved); ok {
		if undo := c.rename(moved, c.path(DiskFile)); undo != nil {
			return c.r, fmt.Errorf("%w (then, putting the disk back: %w; the next glov vm start tries again)", err, undo)
		}
	}
	c.tidy()
	return c.r, err
}

// take makes DiskFile the disk of new snapshot s, with an empty one on it.
func (c diskChain) take(s store.Snapshot) (store.Record, error) {
	snap := c.snapshot(s.Name)
	// One that vm.json does not list: DiskFile may build on it.
	if ok, err := there(snap); err != nil {
		return c.r, err
	} else if ok {
		return c.r, fmt.Errorf("VM %s has a %s but no such snapshot in vm.json: pick another name, and keep the folder, as the VM's disk may build on it", c.r.Name, filepath.Join(SnapshotsDir, s.Name))
	}
	to := c.r
	s.Parent = c.r.Head
	to.Snapshots, to.Head = append(slices.Clone(c.r.Snapshots), s), s.Name
	return c.keep(to, snap)
}

// keep makes DiskFile the disk at path, which the record to has below a new
// one.
func (c diskChain) keep(to store.Record, path string) (store.Record, error) {
	if err := c.prepare(); err != nil {
		return c.r, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return c.r, err
	}
	if err := c.moveDisk(path); err != nil {
		return c.r, err
	}
	return c.commit(to, path, c.build(to))
}

// startOver drops DiskFile for an empty disk on snapshot head, or on the
// template if head is empty.
func (c diskChain) startOver(head string) (store.Record, error) {
	if head != "" {
		// Outside the current chain, ready did not look for it.
		if _, err := os.Lstat(c.snapshot(head)); err != nil {
			return c.r, changed("%w", err)
		}
	}
	if err := c.clean(); err != nil {
		return c.r, err
	}
	to := c.r
	to.Head = head
	to.Disk++
	// Before the record is saved: a disk in use cannot be moved.
	replaced := c.path(replacedFile)
	err := c.build(to)
	if err == nil {
		if err = c.rename(c.path(DiskFile), replaced); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	}
	return c.commit(to, replaced, err)
}

// freeze makes DiskFile the template t, or merges it into the one there is,
// with an empty disk on it. The VM has no snapshots.
func (c diskChain) freeze(t store.Template) (store.Record, error) {
	to := c.r
	to.Template = &t
	template := c.path(TemplateFile)
	if c.r.Template == nil {
		if ok, err := there(template); err != nil {
			return c.r, err
		} else if ok {
			return c.r, fmt.Errorf("VM %s has a %s but no template in vm.json: keep the file, as the VM's disk may build on it, and use a new VM (glov vm create) for the template", c.r.Name, TemplateFile)
		}
		return c.keep(to, template)
	}
	if err := c.startMerge(template); err != nil {
		return c.r, err
	}
	if err := c.merge(); err != nil {
		return c.r, c.freezeFailed(err)
	}
	err := c.build(to)
	if err == nil {
		err = c.save(to)
	}
	if err != nil {
		if undo := c.ready(""); undo != nil {
			err = fmt.Errorf("%w (then, making the VM's new disk: %w; the next glov vm start tries again)", err, undo)
		}
		return c.r, err
	}
	return to, c.place(to)
}

// drop removes snapshot name, which no other one builds on. If DiskFile does,
// it is merged into the snapshot's disk, which takes its place. Run again
// after it was interrupted, it goes on from there.
func (c diskChain) drop(name string) (store.Record, error) {
	s, err := findSnapshot(c.r, name)
	if err != nil {
		return c.r, err
	}
	to := c.r
	to.Snapshots = slices.DeleteFunc(slices.Clone(c.r.Snapshots), func(o store.Snapshot) bool { return o.Name == name })
	if c.r.Head != name {
		return c.dropAside(to, name)
	}
	to.Head = s.Parent
	if err := c.mergeHead(); err != nil {
		return c.r, err
	}
	if err := c.save(to); err != nil {
		return c.r, fmt.Errorf("%w (%s)", err, c.dropAgain())
	}
	c.d.disks(to).tidy()
	return to, nil
}

// dropAside saves to, which lacks snapshot name, and removes its disk, which
// DiskFile does not build on and which may be gone already.
func (c diskChain) dropAside(to store.Record, name string) (store.Record, error) {
	// Under its own name, it would look like one that keep moved there.
	err := c.rename(c.snapshot(name), c.dropped(name))
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		err = c.save(to)
	}
	if err != nil {
		c.ready("") // which puts it back, or else the next one does
		return c.r, err
	}
	c.d.disks(to).tidy()
	return to, nil
}

// mergeHead merges DiskFile into the snapshot it builds on, which becomes
// DiskFile, from wherever an earlier try stopped.
func (c diskChain) mergeHead() error {
	f, err := c.look()
	if err != nil {
		return err
	}
	if !f.head {
		return nil // it is DiskFile already
	}
	snap := c.snapshot(c.r.Head)
	if f.disk {
		if err := c.startMerge(snap); err != nil {
			return err
		}
	}
	// Without any of them, an older glov had merged and removed DiskFile.
	if f.disk || f.merging {
		if err := c.merge(); err != nil {
			return fmt.Errorf("merge the disk into the snapshot: %w (%s)", err, c.dropAgain())
		}
	}
	if err := c.rename(snap, c.path(DiskFile)); err != nil {
		return fmt.Errorf("%w (%s)", err, c.dropAgain())
	}
	return nil
}
