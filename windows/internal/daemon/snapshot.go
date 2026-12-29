package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/store"
)

// SnapshotsDir holds a VM's snapshots, one folder each, inside its
// directory. A snapshot's disk is the VM's disk as it was, moved there;
// the VM's disk then differences it, so the chain is the cache's base
// disk, the template (a frozen VM), the snapshots from the oldest the
// current one builds on, then DiskFile. No disk another one names as its
// parent is ever moved.
const SnapshotsDir = "snapshots"

// snapshotName is macOS glov's rule: 1 to 64 characters from A-Z a-z 0-9
// . _ -, not starting with a dot.
var snapshotName = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}$`)

func validSnapshotName(name string) error {
	if !snapshotName.MatchString(name) {
		return proto.Errorf(proto.CodeInvalidParams, "invalid snapshot name %q: use 1 to 64 characters from A-Z a-z 0-9 . _ -, not starting with .", name)
	}
	return nil
}

// snapshotDisk is the disk of r's snapshot name.
func (d *Daemon) snapshotDisk(r store.Record, name string) string {
	return filepath.Join(d.diskDir(r), SnapshotsDir, name, DiskFile)
}

func findSnapshot(r store.Record, name string) (store.Snapshot, error) {
	i := slices.IndexFunc(r.Snapshots, func(s store.Snapshot) bool { return s.Name == name })
	if i < 0 {
		names := make([]string, len(r.Snapshots))
		for j, s := range r.Snapshots {
			names[j] = s.Name
		}
		known := "it has none"
		if len(names) > 0 {
			known = "it has " + strings.Join(names, ", ")
		}
		return store.Snapshot{}, proto.Errorf(proto.CodeNotFound, "VM %s has no snapshot %q: %s", r.Name, name, known)
	}
	return r.Snapshots[i], nil
}

// chain is the snapshot disks r's disk builds on, newest first.
func (d *Daemon) chain(r store.Record) []string {
	var disks []string
	for name, seen := r.Head, 0; name != "" && seen <= len(r.Snapshots); seen++ {
		s, err := findSnapshot(r, name)
		if err != nil {
			break
		}
		disks = append(disks, d.snapshotDisk(r, name))
		name = s.Parent
	}
	return disks
}

func snapshotList(r store.Record) api.SnapshotList {
	l := api.SnapshotList{VM: r.Name, Snapshots: []api.Snapshot{}}
	for _, s := range r.Snapshots {
		l.Snapshots = append(l.Snapshots, api.Snapshot{Name: s.Name, Created: s.Created, Current: s.Name == r.Head})
	}
	return l
}

func (d *Daemon) snapshotListVM(caller string, p api.VMParams) (api.SnapshotList, error) {
	r, unlock, err := d.locked(caller, p.VM)
	if err != nil {
		return api.SnapshotList{}, err
	}
	defer unlock()
	return snapshotList(r), nil
}

// stoppedForSnapshot is stoppedIsolated for Windows VMs too, with the Windows
// edition's reason: it snapshots disks only.
func (d *Daemon) stoppedForSnapshot(caller, ref, verb string) (store.Record, func(), error) {
	r, unlock, err := d.locked(caller, ref)
	if err != nil {
		return store.Record{}, nil, err
	}
	if err = startable(r); err != nil {
		unlock()
		return store.Record{}, nil, err
	}
	if r.ID != "" && d.VMs.Running(r.ID) {
		unlock()
		return store.Record{}, nil, fmt.Errorf("VM %s is running: the Windows edition takes and reverts disk-only snapshots, so glov vm stop %s first, then %s", r.Name, r.Name, verb)
	}
	return d.withStorage(r, unlock)
}

// snapshotCreate moves the stopped VM's disk into a new snapshot and
// starts a fresh disk on it, recording the egress settings of the moment.
func (d *Daemon) snapshotCreate(caller string, p api.SnapshotParams) (api.SnapshotList, error) {
	if err := validSnapshotName(p.Name); err != nil {
		return api.SnapshotList{}, err
	}
	r, unlock, err := d.stoppedForSnapshot(caller, p.VM, "glov snapshot create")
	if err != nil {
		return api.SnapshotList{}, err
	}
	defer unlock()
	if slices.ContainsFunc(r.Snapshots, func(s store.Snapshot) bool { return s.Name == p.Name }) {
		return api.SnapshotList{}, proto.Errorf(proto.CodeInvalidParams, "VM %s already has a snapshot %q", r.Name, p.Name)
	}
	disk, snap := filepath.Join(d.diskDir(r), DiskFile), d.snapshotDisk(r, p.Name)
	folder := filepath.Dir(snap)
	// A folder left by a create that failed before saving the record would
	// be overwritten; refuse rather than guess.
	if _, err := os.Stat(folder); !errors.Is(err, fs.ErrNotExist) {
		if r.Storage != nil {
			path, _ := d.storagePath(r)
			folder = filepath.Join(path, SnapshotsDir, p.Name)
		}
		return api.SnapshotList{}, fmt.Errorf("VM %s has a %s but no such snapshot in vm.json: remove the folder, or pick another name", r.Name, folder)
	}
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return api.SnapshotList{}, err
	}
	undo := func() {
		os.Remove(disk)
		os.Rename(snap, disk)
		os.Remove(folder)
	}
	if err := os.Rename(disk, snap); err != nil {
		os.Remove(folder)
		return api.SnapshotList{}, err
	}
	if err := d.NewDisk(disk, snap, uint64(r.DiskGiB)<<30); err != nil {
		undo()
		return api.SnapshotList{}, fmt.Errorf("start a disk on the snapshot: %w", err)
	}
	r.Snapshots = append(r.Snapshots, store.Snapshot{Name: p.Name, Parent: r.Head,
		Created: time.Now().UTC().Format(time.RFC3339), Egress: cloneEgress(r.Egress)})
	r.Head = p.Name
	if err := d.Store.Save(r); err != nil {
		undo()
		return api.SnapshotList{}, err
	}
	slog.Info("snapshot created", "vm", r.Name, "snapshot", p.Name)
	return snapshotList(r), nil
}

// snapshotRevert drops the stopped VM's disk for a fresh one on the
// snapshot and restores its egress settings as glov vm reset restores a
// template's. Shares stay.
func (d *Daemon) snapshotRevert(caller string, p api.SnapshotParams) (api.VMInfo, error) {
	r, unlock, err := d.stoppedForSnapshot(caller, p.VM, "glov snapshot revert")
	if err != nil {
		return api.VMInfo{}, err
	}
	defer unlock()
	s, err := findSnapshot(r, p.Name)
	if err != nil {
		return api.VMInfo{}, err
	}
	disk := filepath.Join(d.diskDir(r), DiskFile)
	if err := d.newChild(disk, d.snapshotDisk(r, s.Name), uint64(r.DiskGiB)<<30); err != nil {
		return api.VMInfo{}, err
	}
	r.Head = s.Name
	r.Disk++
	if r.OS != api.Windows {
		e := restoredEgress(r.Name, s.Egress, r.Egress)
		if p.MCP {
			narrowForMCP(&e, r.Egress)
		}
		r.Egress = &e
	}
	if err := d.Store.Save(r); err != nil {
		return api.VMInfo{}, err
	}
	slog.Info("VM reverted to its snapshot", "vm", r.Name, "snapshot", s.Name)
	return d.info(r), nil
}

// narrowForMCP keeps an MCP client's revert from giving the VM hosts,
// private hosts or MCP edits it does not have now: the owner may have
// taken them away since the snapshot.
func narrowForMCP(e *store.Egress, current *store.Egress) {
	var cur store.Egress
	if current != nil {
		cur = *current
	}
	e.Allow = slices.DeleteFunc(e.Allow, func(h string) bool { return !slices.Contains(cur.Allow, h) })
	if e.Allow == nil {
		e.Allow = []string{}
	}
	e.PrivateAllow = slices.DeleteFunc(e.PrivateAllow, func(h string) bool { return !slices.Contains(cur.PrivateAllow, h) })
	if len(e.PrivateAllow) == 0 {
		e.PrivateAllow = nil
	}
	e.MCPEdits = e.MCPEdits && cur.MCPEdits
}

// snapshotDelete removes a snapshot no other one builds on. When the VM's
// disk builds on it, the disk is merged into it and takes its place, so
// the disk keeps what it holds.
func (d *Daemon) snapshotDelete(caller string, p api.SnapshotParams) (api.SnapshotList, error) {
	r, unlock, err := d.stoppedForSnapshot(caller, p.VM, "glov snapshot delete")
	if err != nil {
		return api.SnapshotList{}, err
	}
	defer unlock()
	s, err := findSnapshot(r, p.Name)
	if err != nil {
		return api.SnapshotList{}, err
	}
	var later []string
	for _, o := range r.Snapshots {
		if o.Parent == s.Name {
			later = append(later, o.Name)
		}
	}
	if len(later) > 0 {
		return api.SnapshotList{}, proto.Errorf(proto.CodeInvalidParams, "snapshot %s of VM %s has later snapshots built on it: %s; delete those first", s.Name, r.Name, strings.Join(later, ", "))
	}
	snap := d.snapshotDisk(r, s.Name)
	if r.Head == s.Name {
		disk := filepath.Join(d.diskDir(r), DiskFile)
		// The disk may have grown since (glov vm configure); the snapshot
		// must be as large to take it.
		if err := d.ResizeDisk(snap, uint64(r.DiskGiB)<<30); err != nil {
			return api.SnapshotList{}, fmt.Errorf("grow the snapshot: %w", err)
		}
		if err := d.MergeDisk(disk); err != nil {
			return api.SnapshotList{}, fmt.Errorf("merge the disk into the snapshot: %w", err)
		}
		if err := os.Remove(disk); err != nil {
			return api.SnapshotList{}, err
		}
		if err := os.Rename(snap, disk); err != nil {
			return api.SnapshotList{}, fmt.Errorf("%w (the VM's disk is %s until this is fixed)", err, snap)
		}
		r.Head = s.Parent
	}
	r.Snapshots = slices.DeleteFunc(r.Snapshots, func(o store.Snapshot) bool { return o.Name == s.Name })
	if err := d.Store.Save(r); err != nil {
		return api.SnapshotList{}, err
	}
	if err := os.RemoveAll(filepath.Dir(snap)); err != nil {
		slog.Warn("remove a deleted snapshot's folder", "vm", r.Name, "snapshot", s.Name, "err", err)
	}
	if len(r.Snapshots) == 0 {
		os.Remove(filepath.Join(d.diskDir(r), SnapshotsDir)) // only when empty
	}
	slog.Info("snapshot deleted", "vm", r.Name, "snapshot", s.Name)
	return snapshotList(r), nil
}
