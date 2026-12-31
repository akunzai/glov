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
	// mergingFile is the VM's disk while it is merged into its parent, which
	// may hold half of it until then.
	mergingFile = "merging.vhdx"
	// mergedFile is mergingFile once its parent holds all of it.
	mergedFile = "merged.vhdx"
	// droppedFile is the disk, in its folder, of a snapshot being deleted
	// that DiskFile does not build on.
	droppedFile = "dropped.vhdx"
)

// nextFile is the empty disk that r's DiskFile is to be replaced with. Its
// name says which record it belongs to: once vm.json is that record, the disk
// takes DiskFile's place, and before, it is dropped.
func nextFile(r store.Record) string { return fmt.Sprintf("next-%d-%s.vhdx", r.Disk, r.Head) }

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
// An operation builds a new DiskFile aside, saves the record, then puts the
// disk in place. Whatever step it stops at, the file with the VM's data stays,
// and ready brings the files in line with vm.json, whichever was saved. Only a
// merge cannot be taken back: ready finishes one into the template, and
// drop, run again, one into a snapshot.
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

func (c diskChain) lists(name string) bool {
	return slices.ContainsFunc(c.r.Snapshots, func(s store.Snapshot) bool { return strings.EqualFold(s.Name, name) })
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
func (c diskChain) files() []string {
	files := []string{c.path(DiskFile), c.path(TemplateFile), c.path(mergingFile), c.path(mergedFile)}
	if es, err := os.ReadDir(c.d.diskDir(c.r)); err == nil {
		for _, e := range es {
			if isNextFile(e.Name()) {
				files = append(files, c.path(e.Name()))
			}
		}
	}
	for _, s := range c.r.Snapshots {
		files = append(files, c.snapshot(s.Name), c.dropped(s.Name))
	}
	return files
}

// found is which disk files are there.
type found struct {
	disk, template, merging, merged bool
	// head is whether the disk of the snapshot DiskFile builds on is.
	head bool
	next []string // see nextFile
	// unlisted are the snapshots with a disk that the record does not list.
	unlisted []string
	// dropped are the snapshots with a droppedFile.
	dropped []string
}

func exists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (c diskChain) look() (found, error) {
	var f found
	es, err := os.ReadDir(c.d.diskDir(c.r))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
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
		case isNextFile(name):
			f.next = append(f.next, name)
		}
	}
	es, err = os.ReadDir(c.path(SnapshotsDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return f, err
	}
	for _, e := range es {
		there, err := exists(c.snapshot(e.Name()))
		if err != nil {
			return f, err
		}
		if there && !c.lists(e.Name()) {
			f.unlisted = append(f.unlisted, e.Name())
		}
		if there, err = exists(c.dropped(e.Name())); err != nil {
			return f, err
		} else if there {
			f.dropped = append(f.dropped, e.Name())
		}
	}
	if c.r.Head == "" {
		return f, nil
	}
	f.head, err = exists(c.snapshot(c.r.Head))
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

// checkBelow checks the disks below DiskFile, and outside the data directory
// the other snapshots too. The one named but is left out.
func (c diskChain) checkBelow(but string) error {
	if c.r.Template != nil {
		if err := c.check(c.path(TemplateFile), c.r.BaseDisk); err != nil {
			return err
		}
	}
	current := c.snapshots()
	for _, s := range c.r.Snapshots {
		if s.Name == but || c.r.Storage == nil && !slices.Contains(current, s.Name) {
			continue
		}
		if err := c.check(c.snapshot(s.Name), c.below(s.Parent)); err != nil {
			return err
		}
	}
	return nil
}

func (d *Daemon) atDiskStep(name string) error {
	if d.diskStep == nil {
		return nil
	}
	return d.diskStep(name)
}

func (c diskChain) rename(from, to string) error {
	if err := c.d.atDiskStep("rename"); err != nil {
		return err
	}
	return os.Rename(from, to)
}

// remove deletes path, which may be gone already.
func (c diskChain) remove(path string) error {
	if err := c.d.atDiskStep("remove"); err != nil {
		return err
	}
	if err := os.Remove(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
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
	for _, name := range f.dropped {
		if c.lists(name) {
			if err := c.rename(c.dropped(name), c.snapshot(name)); err != nil {
				return fmt.Errorf("put the disk of snapshot %s back: %w", name, err)
			}
		}
	}
	head := c.r.Head
	moved := f.merged && f.disk && head != "" && !f.head // drop put it in DiskFile's place
	but := ""
	if moved {
		but = head
	}
	if err := c.checkBelow(but); err != nil {
		return err
	}
	switch {
	case f.merging && f.disk:
		return changed("there is a %s beside %s", mergingFile, DiskFile)
	case head != "" && (moved || f.merging || f.merged && !f.disk):
		if err := c.checkDropped(f, moved); err != nil {
			return err
		}
		if deleting == head {
			return nil
		}
		return fmt.Errorf("glov snapshot delete was interrupted while it merged the disk into snapshot %s: run glov snapshot delete %s %s to finish it", head, c.r.Name, head)
	case f.merging || f.merged && !f.disk:
		return c.finishFreeze(f)
	}

	// A next disk of this record was saved with it, but by a first freeze,
	// which the record does not tell from the VM before it.
	next := nextFile(c.r)
	if (head != "" || c.r.Template != nil) && slices.Contains(f.next, next) {
		if err := c.check(c.path(next), c.below(head)); err != nil {
			return err
		}
		if err := c.rename(c.path(next), c.path(DiskFile)); err != nil {
			return fmt.Errorf("put the VM's new disk in place: %w", err)
		}
		f.disk = true
	}
	taken := ""
	if !f.disk {
		if taken, err = c.moved(f); err != nil {
			return err
		}
	}
	if disk := c.path(DiskFile); taken != "" {
		err = c.check(taken, c.below(head))
	} else if f.disk {
		err = c.check(disk, c.below(head))
	}
	if err != nil {
		return err
	}
	// Before the disk is back: a first freeze's next disk would pass for one
	// that is to replace it.
	var left []string
	for _, name := range f.next {
		left = append(left, c.path(name))
	}
	if f.merged {
		left = append(left, c.path(mergedFile))
	}
	for _, name := range f.dropped {
		if !c.lists(name) {
			left = append(left, c.dropped(name))
		}
	}
	for _, path := range left {
		if err := c.remove(path); err != nil {
			return fmt.Errorf("remove what an interrupted command left: %w", err)
		}
		c.removeFolder(filepath.Dir(path))
	}
	if taken != "" {
		if err := c.rename(taken, c.path(DiskFile)); err != nil {
			return fmt.Errorf("put the VM's disk back: %w", err)
		}
		c.removeFolder(filepath.Dir(taken))
	}
	return nil
}

// removeFolder removes folder, if it is an empty one of a snapshot.
func (c diskChain) removeFolder(folder string) {
	if filepath.Dir(folder) == c.path(SnapshotsDir) {
		os.Remove(folder)
		os.Remove(c.path(SnapshotsDir)) // only when empty
	}
}

// moved is where a create or first freeze that did not get to save the record
// moved DiskFile, or "" if none did.
func (c diskChain) moved(f found) (string, error) {
	var names []string
	for _, s := range f.unlisted {
		names = append(names, filepath.Join(SnapshotsDir, s, DiskFile))
	}
	// A VM with snapshots is not frozen.
	if f.template && c.r.Template == nil && len(c.r.Snapshots) == 0 {
		names = append(names, TemplateFile)
	}
	switch len(names) {
	case 0:
		return "", nil
	case 1:
		return c.path(names[0]), nil
	}
	return "", changed("there is no %s, and vm.json lists none of %s: one of them holds the VM's data, so keep them all", DiskFile, strings.Join(names, ", "))
}

// checkDropped checks what is left of the disk that an interrupted drop was
// merging.
func (c diskChain) checkDropped(f found, moved bool) error {
	s, err := findSnapshot(c.r, c.r.Head)
	if err != nil {
		return changed("%w", err)
	}
	if moved {
		return c.check(c.path(DiskFile), c.below(s.Parent))
	}
	if f.merging {
		return c.check(c.path(mergingFile), c.snapshot(s.Name))
	}
	return nil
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
			return fmt.Errorf("finish the interrupted glov vm harness install: merge the disk into the template: %w", err)
		}
	}
	for _, name := range f.next {
		if err := c.remove(c.path(name)); err != nil {
			return err
		}
	}
	if err := c.build(c.r); err != nil {
		return fmt.Errorf("finish the interrupted glov vm harness install: %w", err)
	}
	return c.place(c.r)
}

// merge writes DiskFile into the disk below it, under other names meanwhile.
func (c diskChain) merge() error {
	merging := c.path(mergingFile)
	there, err := exists(merging)
	if err != nil {
		return err
	}
	if !there {
		if err := c.rename(c.path(DiskFile), merging); err != nil {
			return err
		}
	}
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

// place puts the disk built for the saved record to in DiskFile's place, and
// drops the one that was merged.
func (c diskChain) place(to store.Record) error {
	if err := c.rename(c.path(nextFile(to)), c.path(DiskFile)); err != nil {
		return fmt.Errorf("put the VM's new disk in place: %w (the next glov vm start does it)", err)
	}
	c.tidy()
	return nil
}

// tidy drops a merged disk. One that stays is dropped by the next ready.
func (c diskChain) tidy() {
	if err := c.remove(c.path(mergedFile)); err != nil {
		slog.Warn("remove a merged disk", "vm", c.r.Name, "err", err)
	}
}

// commit builds to's disk, saves to and puts the disk in place, or puts the
// files back as c's record says.
func (c diskChain) commit(to store.Record) (store.Record, error) {
	err := c.build(to)
	if err == nil {
		err = c.save(to)
	}
	if err != nil {
		return c.r, c.undo(err)
	}
	return to, c.place(to)
}

// undo puts the files back as c's record says and returns err, why, with what
// became of that.
func (c diskChain) undo(err error) error {
	if undo := c.ready(""); undo != nil {
		return fmt.Errorf("%w (then, putting the disks back: %w; the next glov vm start tries again)", err, undo)
	}
	return err
}

// take makes DiskFile the disk of new snapshot s, with an empty one on it.
func (c diskChain) take(s store.Snapshot) (store.Record, error) {
	snap := c.snapshot(s.Name)
	// One that vm.json does not list: DiskFile may build on it.
	if there, err := exists(snap); err != nil {
		return c.r, err
	} else if there {
		return c.r, fmt.Errorf("VM %s has a %s but no such snapshot in vm.json: pick another name, and keep the folder, as the VM's disk may build on it", c.r.Name, filepath.Join(SnapshotsDir, s.Name))
	}
	if err := os.MkdirAll(filepath.Dir(snap), 0o755); err != nil {
		return c.r, err
	}
	if err := c.rename(c.path(DiskFile), snap); err != nil {
		os.Remove(filepath.Dir(snap))
		return c.r, err
	}
	to := c.r
	s.Parent = c.r.Head
	to.Snapshots, to.Head = append(slices.Clone(c.r.Snapshots), s), s.Name
	return c.commit(to)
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
	to := c.r
	to.Head = head
	to.Disk++
	return c.commit(to)
}

// freeze makes DiskFile the template t, or merges it into the one there is,
// with an empty disk on it. The VM has no snapshots.
func (c diskChain) freeze(t store.Template) (store.Record, error) {
	to := c.r
	to.Template = &t
	template := c.path(TemplateFile)
	if c.r.Template == nil {
		if there, err := exists(template); err != nil {
			return c.r, err
		} else if there {
			return c.r, fmt.Errorf("VM %s has a %s but no template in vm.json: keep the file, as the VM's disk may build on it, and use a new VM (glov vm create) for the template", c.r.Name, TemplateFile)
		}
		if err := c.rename(c.path(DiskFile), template); err != nil {
			return c.r, err
		}
		return c.commit(to)
	}
	// DiskFile may have grown (glov vm configure); the template must be as
	// large to take it.
	if err := c.d.ResizeDisk(template, diskSize(c.r)); err != nil {
		return c.r, fmt.Errorf("grow the template: %w", err)
	}
	if err := c.merge(); err != nil {
		return c.r, fmt.Errorf("merge the disk into the template: %w (the disk is kept: the next glov vm start or glov vm harness install finishes this)", err)
	}
	return c.commit(to)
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
	if c.r.Head == name {
		to.Head = s.Parent
		if err := c.mergeHead(); err != nil {
			return c.r, err
		}
		if err := c.save(to); err != nil {
			return c.r, fmt.Errorf("%w (%s)", err, c.dropAgain())
		}
		c.tidy()
	} else {
		// Under its own name, it would look like one an interrupted take
		// moved there. It may be gone: nothing needs it.
		err := c.rename(c.snapshot(name), c.dropped(name))
		if err == nil || errors.Is(err, fs.ErrNotExist) {
			err = c.save(to)
		}
		if err != nil {
			return c.r, c.undo(err)
		}
		if err := c.remove(c.dropped(name)); err != nil {
			slog.Warn("remove a deleted snapshot's disk", "vm", c.r.Name, "snapshot", name, "err", err)
		}
	}
	c.removeFolder(filepath.Dir(c.snapshot(name)))
	return to, nil
}

func (c diskChain) dropAgain() string {
	return fmt.Sprintf("the disk is kept: run glov snapshot delete %s %s again to finish", c.r.Name, c.r.Head)
}

// mergeHead merges DiskFile into the snapshot it builds on, which becomes
// DiskFile, from wherever an earlier try stopped.
func (c diskChain) mergeHead() error {
	f, err := c.look()
	if err != nil {
		return err
	}
	snap := c.snapshot(c.r.Head)
	if !f.merged {
		// DiskFile may have grown since (glov vm configure); the snapshot
		// must be as large to take it.
		if err := c.d.ResizeDisk(snap, diskSize(c.r)); err != nil {
			return fmt.Errorf("grow the snapshot: %w", err)
		}
		if err := c.merge(); err != nil {
			return fmt.Errorf("merge the disk into the snapshot: %w (%s)", err, c.dropAgain())
		}
	}
	if f.head {
		if err := c.rename(snap, c.path(DiskFile)); err != nil {
			return fmt.Errorf("%w (%s)", err, c.dropAgain())
		}
	}
	return nil
}
