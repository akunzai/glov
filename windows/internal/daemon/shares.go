package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/harness"
	"github.com/akunzai/glov/windows/internal/share"
)

// protected are the folders share s of VM vm may not touch, as a share is part
// of the copy allowlist: glovd's own directories, and where VMs' disks are.
// It fails while a VM's record cannot be read: where that VM's disks are is
// not known then. VM vm's conversation records share, which glov claude makes
// at <data>\sessions\<vm>, may lie in the data directory: that folder holds no
// VM's files.
func (d *Daemon) protected(vm string, s share.Share) ([]share.Protected, error) {
	recs, err := d.Store.AllRecords()
	if err != nil {
		return nil, fmt.Errorf("share %s is refused until every VM's vm.json can be read: %w", s.Name, err)
	}
	data := share.Protected{Path: d.Store.Root, Tree: true, Why: "glovd's data directory, which holds VM disks and secrets"}
	if records := filepath.Join(d.Store.Root, harness.SessionsFolder, vm); s.Name == harness.SessionsShare &&
		share.Within(s.HostPath, records) && share.Within(records, s.HostPath) {
		data.Path = ""
	}
	return append(d.storages(recs), data, share.Protected{Path: d.Cache, Tree: true, Why: "glovd's image cache"}), nil
}

// usable refuses share s of VM vm at each use for what share add refuses it
// for: one that was fine then may not be since a drive letter changed or the
// image cache moved.
func (d *Daemon) usable(vm string, s share.Share) error {
	p, err := d.protected(vm, s)
	if err != nil {
		return err
	}
	if err := share.Clear(s.HostPath, p); err != nil {
		return fmt.Errorf("share %s is refused: %w", s.Name, err)
	}
	return nil
}

// firstShares checks the shares a new VM starts with, as shareAdd would.
func (d *Daemon) firstShares(p api.CreateParams) ([]share.Share, error) {
	var shares []share.Share
	for _, s := range p.Shares {
		protected, err := d.protected(p.VM, s)
		if err != nil {
			return nil, err
		}
		checked, err := share.Check(s, shares, protected)
		if err != nil {
			return nil, proto.Errorf(proto.CodeInvalidParams, "share %s: %v", s.Name, err)
		}
		shares = append(shares, checked)
	}
	return shares, nil
}

// shareAdd records a share in the VM's vm.json. It may run while the VM
// does: nothing is attached, a sync reads the record when it starts.
func (d *Daemon) shareAdd(caller string, p api.ShareAddParams) (api.ShareInfo, error) {
	r, unlock, err := d.locked(caller, p.VM)
	if err != nil {
		return api.ShareInfo{}, err
	}
	unlock = sync.OnceFunc(unlock)
	defer unlock()
	protected, err := d.protected(r.Name, p.Share)
	if err != nil {
		return api.ShareInfo{}, err
	}
	s, err := share.Check(p.Share, r.Shares, protected)
	if err != nil {
		return api.ShareInfo{}, proto.Errorf(proto.CodeInvalidParams, "%v", err)
	}
	if r.OS == api.Windows {
		if s.Mode == share.Live || s.Mount || s.Guest != "" {
			return api.ShareInfo{}, proto.Errorf(proto.CodeInvalidParams, "VM %s runs Windows, which has no live or mounted shares: add it without --live or --mount and run glov share sync", r.Name)
		}
		if s.Guest, err = share.WindowsGuestPath(s.HostPath); err != nil {
			return api.ShareInfo{}, proto.Errorf(proto.CodeInvalidParams, "%v", err)
		}
	}
	r.Shares = append(slices.Clone(r.Shares), s)
	if err := d.Store.Save(r); err != nil {
		return api.ShareInfo{}, err
	}
	slog.Info("share added", "vm", r.Name, "share", s.Name, "hostPath", s.HostPath, "mode", s.Mode, "mount", s.Mount)
	if s.Mount {
		d.applySetting(caller, r.Name, mountedShares) // shareInfo says how it went
		unlock()                                      // the guest decides how long the rest takes
		d.waitMounts(context.Background(), r, s)
	}
	return d.shareInfo(r, s), nil
}

// shareRemove drops a share from vm.json; what a sync put in the guest stays.
func (d *Daemon) shareRemove(caller string, p api.ShareParams) error {
	r, unlock, err := d.locked(caller, p.VM)
	if err != nil {
		return err
	}
	defer unlock()
	s, err := share.Find(r.Shares, p.Name)
	if err != nil {
		return proto.Errorf(proto.CodeNotFound, "%v", err)
	}
	r.Shares = slices.DeleteFunc(slices.Clone(r.Shares), func(s share.Share) bool { return s.Name == p.Name })
	if err := d.Store.Save(r); err != nil {
		return err
	}
	if s.Mount {
		d.mounts.cut(syncKey{r.Name, s.Name})
		d.applySetting(caller, r.Name, mountedShares) // what is left is an empty mount
	}
	slog.Info("share removed", "vm", r.Name, "share", p.Name)
	return nil
}

func (d *Daemon) shareList(caller string, p api.VMParams) ([]api.ShareInfo, error) {
	r, err := d.load(caller, p.VM)
	if err != nil {
		return nil, err
	}
	list := make([]api.ShareInfo, 0, len(r.Shares))
	for _, s := range r.Shares {
		info := d.shareInfo(r, s)
		if err := d.usable(r.Name, s); err != nil {
			info.Refused = err.Error()
		}
		list = append(list, info)
	}
	return list, nil
}
