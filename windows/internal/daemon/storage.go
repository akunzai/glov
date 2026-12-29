package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/share"
	"github.com/akunzai/glov/windows/internal/store"
	"github.com/akunzai/glov/windows/internal/vmrun"
)

// Storage is what keeping a VM's disks in a folder outside glovd's data
// directory takes of the host; storage.Host is the real one. The folders it
// takes but for Check's are store.Storage.Root and those below it.
type Storage interface {
	// Check returns dir, which a new VM's folder goes into, as the VM's
	// record names it, and what the user should know about its drive.
	Check(dir string) (st store.Storage, note string, err error)
	// Create makes the VM folder dir, which must not exist, for user only.
	Create(dir, user string) error
	// Hold keeps dir from being renamed or replaced until release. It fails
	// if dir is missing, a link or below one, or, with owner given, not
	// owner's alone with all that is in it.
	Hold(dir, owner string) (release func(), err error)
	// CheckDisk fails unless path is a disk file of its own whose parent
	// disk is parent, or which has none if parent is empty.
	CheckDisk(path, parent string) error
	// Path is dir with its volume's drive letter of now, "" without one.
	Path(dir string) (string, error)
	// Watch opens dir; lost then reports whether its volume went away.
	Watch(dir string) (lost func() bool, stop func(), err error)
}

// diskDir is the folder of r's disk, template and snapshots; the rest of
// the VM is always in Store.Dir.
func (d *Daemon) diskDir(r store.Record) string {
	if r.Storage == nil {
		return d.Store.Dir(r.Name)
	}
	return filepath.Join(r.Storage.Root, r.Name)
}

// storageRoot is the folder glov-broker checks r's disk against, empty for
// the glov home.
func storageRoot(r store.Record) string {
	if r.Storage == nil {
		return ""
	}
	return r.Storage.Root
}

// within is the Windows path of name in the folder dir, which may be a drive's
// root.
func within(dir, name string) string { return strings.TrimSuffix(dir, `\`) + `\` + name }

// storagePath is diskDir for the user, with a drive letter: the one its
// volume has now, or else had when the VM was created. ok is whether the
// folder is there.
func (d *Daemon) storagePath(r store.Record) (path string, ok bool) {
	path, err := d.Storage.Path(d.diskDir(r))
	if path == "" {
		path = within(r.Storage.Path, r.Name)
	}
	return path, err == nil
}

// unavailable is err, why r's disks cannot be worked on, for the user.
func (d *Daemon) unavailable(r store.Record, err error) error {
	path, ok := d.storagePath(r)
	why := strings.ReplaceAll(err.Error(), d.diskDir(r), path)
	if ok {
		return fmt.Errorf("VM %s: its --storage folder %s is refused: %s", r.Name, path, why)
	}
	return fmt.Errorf("VM %s: %s: %s (%s); connect its drive, then try again", r.Name, api.StateStorageUnavailable, path, why)
}

// holdStorage keeps the folder of r's disks in place while they are worked
// on, or says that it is missing. Every operation on the disks goes through
// it: what is on a drive may have changed while it was away. release is never nil and may
// be called twice.
func (d *Daemon) holdStorage(r store.Record) (release func(), err error) {
	if r.Storage == nil {
		return func() {}, nil
	}
	if release, err = d.Storage.Hold(d.diskDir(r), r.Owner); err != nil {
		return func() {}, d.unavailable(r, err)
	}
	if err := d.checkDisks(r); err != nil {
		release()
		return func() {}, d.unavailable(r, fmt.Errorf("the disks are not as glov left them: %w", err))
	}
	return sync.OnceFunc(release), nil
}

// checkDisks fails unless r's disks outside the data directory are all there
// and build on each other and the base image as r says. Only DiskFile may be
// missing: a revert or reset that failed is tried again without it.
func (d *Daemon) checkDisks(r store.Record) error {
	root := r.BaseDisk
	if r.Template != nil {
		template := filepath.Join(d.diskDir(r), TemplateFile)
		if err := d.Storage.CheckDisk(template, root); err != nil {
			return err
		}
		root = template
	}
	parent := func(snapshot string) string {
		if snapshot == "" {
			return root
		}
		return d.snapshotDisk(r, snapshot)
	}
	for _, s := range r.Snapshots {
		if err := d.Storage.CheckDisk(d.snapshotDisk(r, s.Name), parent(s.Parent)); err != nil {
			return err
		}
	}
	disk := filepath.Join(d.diskDir(r), DiskFile)
	if _, err := os.Lstat(disk); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return d.Storage.CheckDisk(disk, parent(r.Head))
}

// withStorage is locked's result with r's storage held too, until unlock.
func (d *Daemon) withStorage(r store.Record, unlock func()) (store.Record, func(), error) {
	release, err := d.holdStorage(r)
	if err != nil {
		unlock()
		return store.Record{}, nil, err
	}
	return r, func() { release(); unlock() }, nil
}

// newStorage checks the folder a new VM's disks go into, nil without one,
// before any download.
func (d *Daemon) newStorage(ctx context.Context, p api.CreateParams, report func(string)) (*store.Storage, error) {
	if p.Storage == "" {
		return nil, nil
	}
	bad := func(format string, args ...any) error {
		return proto.Errorf(proto.CodeInvalidParams, "--storage %s: %s", p.Storage, fmt.Sprintf(format, args...))
	}
	if d.Storage == nil {
		return nil, bad("this glovd keeps VMs in its own data directory only")
	}
	if err := d.VMs.CheckStorage(ctx); err != nil {
		return nil, err
	}
	st, note, err := d.Storage.Check(p.Storage)
	if err != nil {
		return nil, bad("%v", err)
	}
	if _, err := os.Lstat(filepath.Join(st.Root, p.VM)); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return nil, bad("%v", err)
		}
		return nil, bad("it already has a %s: move it away, or pick another name or folder", p.VM)
	}
	recs, err := d.Store.AllRecords()
	if err != nil {
		return nil, err
	}
	dir := within(st.Path, p.VM)
	for _, own := range []string{d.Store.Root, d.Cache} {
		if real, err := d.Storage.Path(own); err == nil && real != "" {
			own = real
		}
		if own != "" && share.Within(dir, own) {
			return nil, bad("it is in glovd's own directory %s", own)
		}
	}
	for _, r := range recs {
		if r.Storage != nil {
			if other, _ := d.storagePath(r); share.Within(dir, other) || share.Within(other, dir) {
				return nil, bad("%s is where VM %s's disks are", other, r.Name)
			}
		}
	}
	if err := shared(recs, dir); err != nil {
		return nil, bad("%v", err)
	}
	if note != "" {
		report("note: " + note)
	}
	return &st, nil
}

// shared fails if a share of recs' VMs holds dir, where a VM's disks go.
func shared(recs []store.Record, dir string) error {
	for _, r := range recs {
		for _, s := range r.Shares {
			if share.Within(dir, s.HostPath) {
				return fmt.Errorf("share %s of VM %s would give its guest the new VM's disks", s.Name, r.Name)
			}
		}
	}
	return nil
}

// createStorage makes the folder of new VM r's disks and holds it in place
// until release. undo removes it again, or says what it left. r is saved by now, so a share added
// from here on is checked against it; one added since newStorage is found.
func (d *Daemon) createStorage(r store.Record) (release func(), undo func() error, err error) {
	nothing, none := func() {}, func() error { return nil }
	if r.Storage == nil {
		return nothing, none, nil
	}
	recs, err := d.Store.AllRecords()
	if err != nil {
		return nothing, none, err
	}
	if err := shared(recs, within(r.Storage.Path, r.Name)); err != nil {
		return nothing, none, err
	}
	// The drive may have changed since newStorage, before the download.
	root, err := d.Storage.Hold(r.Storage.Root, "")
	if err != nil {
		return nothing, none, d.unavailable(r, err)
	}
	defer root()
	if err := d.Storage.Create(d.diskDir(r), r.Owner); err != nil {
		return nothing, none, fmt.Errorf("the folder for the VM's disks: %w", err)
	}
	undo = func() error {
		left, err := d.removeStorage(r)
		if err != nil {
			left, _ = d.storagePath(r)
		}
		if left != "" {
			slog.Warn("disks of a VM that was not created are left", "vm", r.Name, "path", left, "err", err)
			return fmt.Errorf("its folder %s is left: delete it before you create the VM there again", left)
		}
		return nil
	}
	if release, err = d.holdStorage(r); err != nil {
		return nothing, none, errors.Join(err, undo())
	}
	return release, undo, nil
}

// removeStorage deletes r's disks outside the data directory, and their
// folder unless it holds files that are not glov's: left is the folder then.
// A folder that is gone was deleted before only if r says so: it may have been
// moved.
func (d *Daemon) removeStorage(r store.Record) (left string, err error) {
	if r.Storage == nil {
		return "", nil
	}
	release, err := d.Storage.Hold(r.Storage.Root, "")
	if err != nil {
		return "", d.unavailable(r, err)
	}
	defer release()
	dir := d.diskDir(r)
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) && r.Storage.Removing {
		return "", nil
	}
	// Not holdStorage: disks that are damaged or missing can be deleted.
	held, err := d.Storage.Hold(dir, r.Owner)
	if err != nil {
		return "", d.unavailable(r, err)
	}
	held = sync.OnceFunc(held)
	defer held()
	r.Storage.Removing = true
	if err := d.Store.Save(r); err != nil {
		return "", err
	}
	files := []string{filepath.Join(dir, DiskFile), filepath.Join(dir, TemplateFile)}
	for _, s := range r.Snapshots {
		files = append(files, d.snapshotDisk(r, s.Name))
	}
	for _, f := range files {
		err := retryRemove(func() error {
			if err := os.Remove(f); !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	for _, s := range r.Snapshots {
		os.Remove(filepath.Dir(d.snapshotDisk(r, s.Name))) // folders only when empty
	}
	os.Remove(filepath.Join(dir, SnapshotsDir))
	held() // it cannot go while held
	if es, err := os.ReadDir(dir); err != nil || len(es) > 0 {
		left, _ = d.storagePath(r)
		return left, err
	}
	return "", retryRemove(func() error { return os.Remove(dir) })
}

// deletable refuses to delete a VM whose disks cannot be, before it is
// stopped.
func (d *Daemon) deletable(r store.Record) error {
	if r.Storage == nil {
		return nil
	}
	release, err := d.Storage.Hold(r.Storage.Root, "")
	if err != nil {
		return d.unavailable(r, err)
	}
	defer release()
	if _, err := os.Lstat(d.diskDir(r)); errors.Is(err, fs.ErrNotExist) && r.Storage.Removing {
		return nil
	}
	held, err := d.Storage.Hold(d.diskDir(r), r.Owner)
	if err != nil {
		return d.unavailable(r, err)
	}
	held()
	return nil
}

// storages are the folders of recs' disks outside the data directory, which
// no share may touch, under the drive letters they have or had.
func (d *Daemon) storages(recs []store.Record) []share.Protected {
	var p []share.Protected
	for _, r := range recs {
		if r.Storage != nil {
			path, _ := d.storagePath(r)
			p = append(p, share.Protected{Path: path, Tree: true, Why: "where VM " + r.Name + "'s disks are"})
		}
	}
	return p
}

// exposes refuses a share that holds or lies in a VM's disk folder: one that
// was fine when it was added may do so since a drive letter changed. A VM
// whose record cannot be read refuses every share, as in shareAdd: where its
// disks are is not known.
func (d *Daemon) exposes(s share.Share) error {
	recs, err := d.Store.AllRecords()
	if err != nil {
		return fmt.Errorf("share %s is refused until every VM's vm.json can be read: %w", s.Name, err)
	}
	for _, p := range d.storages(recs) {
		if share.Within(p.Path, s.HostPath) || share.Within(s.HostPath, p.Path) {
			return fmt.Errorf("share %s is refused: %s holds or lies inside %s, which is %s", s.Name, s.HostPath, p.Path, p.Why)
		}
	}
	return nil
}

// storagePoll is how often a running VM's storage is looked at.
const storagePoll = 2 * time.Second

// watchStorage turns running VM r off once the volume its disks are on is
// gone: HCS keeps such a VM running, with nowhere to write.
func (d *Daemon) watchStorage(r store.Record) {
	if r.Storage == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	w := &storageWatch{cancel}
	if old, ok := d.storageWatches.Swap(r.ID, w); ok {
		old.(*storageWatch).stop()
	}
	lost, stop, err := d.Storage.Watch(d.diskDir(r))
	if err != nil {
		lost, stop = func() bool { return true }, func() {}
	}
	go func() {
		defer d.storageWatches.CompareAndDelete(r.ID, w)
		defer cancel()
		defer stop()
		t := time.NewTicker(cmp.Or(d.storagePoll, storagePoll))
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if !d.VMs.Running(r.ID) {
				return
			}
			if !lost() {
				continue
			}
			path, _ := d.storagePath(r)
			slog.Error("storage lost: turning the VM off", "vm", r.Name, "path", path)
			sctx, scancel := context.WithTimeout(ctx, time.Minute)
			if err := d.VMs.Stop(sctx, r.ID, true); err != nil && !errors.Is(err, vmrun.ErrNotRunning) && ctx.Err() == nil {
				slog.Warn("turning off a VM without its storage", "vm", r.Name, "err", err)
			}
			scancel()
		}
	}()
}

// errStorageLost ends the provisioning of a VM whose volume went away.
var errStorageLost = errors.New("the drive of the VM's --storage folder went away")

// whileStored is ctx until the volume new VM r's disks are on is gone, with
// errStorageLost as its cause then.
func (d *Daemon) whileStored(ctx context.Context, r store.Record) (context.Context, func(), error) {
	if r.Storage == nil {
		return ctx, func() {}, nil
	}
	lost, stop, err := d.Storage.Watch(d.diskDir(r))
	if err != nil {
		return ctx, func() {}, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		defer stop()
		t := time.NewTicker(cmp.Or(d.storagePoll, storagePoll))
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if lost() {
					cancel(errStorageLost)
				}
			}
		}
	}()
	return ctx, func() { cancel(nil) }, nil
}

type storageWatch struct{ stop context.CancelFunc }

// endStorageWatch closes the watched folder once the VM has stopped, so the
// drive can be ejected.
func (d *Daemon) endStorageWatch(id string) {
	if w, ok := d.storageWatches.Load(id); ok {
		w.(*storageWatch).stop()
	}
}
