package daemon

import (
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/store"
)

// snapshotName is macOS glov's rule: 1 to 64 characters from A-Z a-z 0-9
// . _ -, not starting with a dot. A new snapshot's name does not end in one
// either: Windows leaves it out of the folder's name, or, by the volume path
// of --storage, does not find the disk in it.
var snapshotName = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}$`)

// validSnapshotName is for a new snapshot.
func validSnapshotName(name string) error {
	if !snapshotName.MatchString(name) {
		return proto.Errorf(proto.CodeInvalidParams, "invalid snapshot name %q: use 1 to 64 characters from A-Z a-z 0-9 . _ -, not starting with .", name)
	}
	if strings.HasSuffix(name, ".") {
		return proto.Errorf(proto.CodeInvalidParams, "invalid snapshot name %q: it ends in a dot, which Windows leaves out of folder names", name)
	}
	return nil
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
// edition's reason: it snapshots disks only. deleting is the snapshot to be
// deleted, if any (see diskChain.ready).
func (d *Daemon) stoppedForSnapshot(caller, ref, verb, deleting string) (store.Record, func(), error) {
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
	return d.withStorage(r, unlock, deleting)
}

// snapshotCreate moves the stopped VM's disk into a new snapshot and
// starts a fresh disk on it, recording the egress settings of the moment.
func (d *Daemon) snapshotCreate(caller string, p api.SnapshotParams) (api.SnapshotList, error) {
	if err := validSnapshotName(p.Name); err != nil {
		return api.SnapshotList{}, err
	}
	r, unlock, err := d.stoppedForSnapshot(caller, p.VM, "glov snapshot create", "")
	if err != nil {
		return api.SnapshotList{}, err
	}
	defer unlock()
	if slices.ContainsFunc(r.Snapshots, func(s store.Snapshot) bool { return s.Name == p.Name }) {
		return api.SnapshotList{}, proto.Errorf(proto.CodeInvalidParams, "VM %s already has a snapshot %q", r.Name, p.Name)
	}
	r, err = d.disks(r).take(store.Snapshot{Name: p.Name, Created: time.Now().UTC().Format(time.RFC3339), Egress: cloneEgress(r.Egress), Harnesses: new(append([]string{}, r.Harnesses...))})
	if err != nil {
		return api.SnapshotList{}, err
	}
	slog.Info("snapshot created", "vm", r.Name, "snapshot", p.Name)
	return snapshotList(r), nil
}

// snapshotRevert drops the stopped VM's disk for a fresh one on the
// snapshot and restores its egress settings as glov vm reset restores a
// template's. Shares stay.
func (d *Daemon) snapshotRevert(caller string, p api.SnapshotParams) (api.VMInfo, error) {
	r, unlock, err := d.stoppedForSnapshot(caller, p.VM, "glov snapshot revert", "")
	if err != nil {
		return api.VMInfo{}, err
	}
	defer unlock()
	s, err := findSnapshot(r, p.Name)
	if err != nil {
		return api.VMInfo{}, err
	}
	if r.OS != api.Windows {
		e := restoredEgress(r.Name, s.Egress, r.Egress)
		if p.MCP {
			narrowForMCP(&e, r.Egress)
		}
		r.Egress = &e
		// The disk loses what glov vm harness add did since; glov <harness>
		// adds again what the list does not have.
		if s.Harnesses != nil {
			r.Harnesses = slices.Clone(*s.Harnesses)
		}
	}
	if r, err = d.disks(r).startOver(s.Name); err != nil {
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
	r, unlock, err := d.stoppedForSnapshot(caller, p.VM, "glov snapshot delete", p.Name)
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
	if r, err = d.disks(r).drop(s.Name); err != nil {
		return api.SnapshotList{}, err
	}
	slog.Info("snapshot deleted", "vm", r.Name, "snapshot", s.Name)
	return snapshotList(r), nil
}
