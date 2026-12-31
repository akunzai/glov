package daemon

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/egress"
	"github.com/akunzai/glov/windows/internal/store"
)

// cloneEgress is a deep copy, so a template's recorded settings never share
// a slice or map with the live ones.
func cloneEgress(e *store.Egress) store.Egress {
	if e == nil {
		return store.Egress{Allow: []string{}}
	}
	c := *e
	c.Allow = slices.Clone(e.Allow)
	if c.Allow == nil {
		c.Allow = []string{}
	}
	c.Secrets = slices.Clone(e.Secrets)
	c.PrivateAllow = slices.Clone(e.PrivateAllow)
	c.Trust = slices.Clone(e.Trust)
	c.PlainSecrets = slices.Clone(e.PlainSecrets)
	c.Repos = slices.Clone(e.Repos)
	c.Subscriptions = slices.Clone(e.Subscriptions)
	return c
}

// stoppedIsolated loads caller's VM ref under its lock, which the caller
// releases: an isolated VM that is not running.
func (d *Daemon) stoppedIsolated(caller, ref, verb string) (store.Record, func(), error) {
	r, unlock, err := d.lockedIsolated(caller, ref)
	if err != nil {
		return store.Record{}, nil, err
	}
	if r.ID != "" && d.VMs.Running(r.ID) {
		unlock()
		return store.Record{}, nil, fmt.Errorf("VM %s is running: glov vm stop %s first, then %s", r.Name, r.Name, verb)
	}
	return d.withStorage(r, unlock, "")
}

// freeze makes the stopped VM's disk its template, with the egress
// settings of the moment, and starts a fresh child disk on it. A VM that
// is already frozen merges its child into the template first, so the
// template takes what the child holds (glov vm harness install again).
func (d *Daemon) freeze(caller string, p api.VMParams) (api.VMInfo, error) {
	r, unlock, err := d.stoppedIsolated(caller, p.VM, "glov vm harness install")
	if err != nil {
		return api.VMInfo{}, err
	}
	defer unlock()
	if len(r.Snapshots) > 0 {
		// Freezing merges the disk into its parent, which may be a snapshot.
		names := make([]string, len(r.Snapshots))
		for i, sn := range r.Snapshots {
			names[i] = sn.Name
		}
		return api.VMInfo{}, proto.Errorf(proto.CodeInvalidParams, "VM %s has snapshots (%s): glov snapshot delete them before glov vm harness install", r.Name, strings.Join(names, ", "))
	}
	if r.Project != nil {
		// Its work is on the disk: a reset would lose it.
		return api.VMInfo{}, proto.Errorf(proto.CodeInvalidParams, "VM %s is the VM of %s, which is never frozen", r.Name, r.Project.Path)
	}
	r, err = d.disks(r).freeze(store.Template{Egress: cloneEgress(r.Egress), Frozen: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		return api.VMInfo{}, err
	}
	slog.Info("VM frozen as its template", "vm", r.Name)
	return d.info(r), nil
}

// reset drops the stopped, frozen VM's child disk for a fresh one on the
// template and restores the template's egress settings. Shares stay; what
// was synced into the guest is gone with the disk.
func (d *Daemon) reset(caller string, p api.VMParams) (api.VMInfo, error) {
	r, unlock, err := d.stoppedIsolated(caller, p.VM, "glov vm reset")
	if err != nil {
		return api.VMInfo{}, err
	}
	defer unlock()
	if r.Template == nil {
		return api.VMInfo{}, proto.Errorf(proto.CodeInvalidParams, "VM %s has no template: glov vm harness install %s makes one", r.Name, r.Name)
	}
	e := restoredEgress(r.Name, r.Template.Egress, r.Egress)
	r.Egress = &e
	if r, err = d.disks(r).startOver(""); err != nil {
		return api.VMInfo{}, err
	}
	slog.Info("VM reset to its template", "vm", r.Name)
	return d.info(r), nil
}

// restoredEgress is the egress settings saved with a template or snapshot,
// as reverting to it restores them: the restrictions made since stay.
func restoredEgress(vm string, saved store.Egress, current *store.Egress) store.Egress {
	e := cloneEgress(&saved)
	// A secret revoked since it was saved stays revoked.
	var granted []string
	if current != nil {
		granted = current.Secrets
	}
	e.Secrets = slices.DeleteFunc(e.Secrets, func(n string) bool { return !slices.Contains(granted, n) })
	if len(e.Secrets) == 0 {
		e.Secrets = nil
	}
	// Likewise a VM restricted since stays restricted, and a tmpfs secret
	// the owner no longer lets it hold while open stays withheld.
	e.Open = e.Open && current != nil && current.Open
	if !e.Open {
		e.PlainSecrets = nil
	}
	// A certificate removed since stays removed: the saved disk still
	// holds it, and the next trust sync takes it out of the guest.
	// A repository removed since stays out of reach too.
	var trusted []egress.Trust
	var repos []string
	if current != nil {
		e.PlainSecrets = slices.DeleteFunc(e.PlainSecrets, func(n string) bool { return !slices.Contains(current.PlainSecrets, n) })
		trusted, repos = current.Trust, current.Repos
	}
	e.Trust = slices.DeleteFunc(e.Trust, func(t egress.Trust) bool { return !slices.Contains(trusted, t) })
	if len(e.Trust) == 0 {
		e.Trust = nil
	}
	e.Repos = slices.DeleteFunc(e.Repos, func(p string) bool { return !slices.Contains(repos, p) })
	if len(e.Repos) == 0 {
		e.Repos = nil
	}
	if len(e.PlainSecrets) == 0 {
		e.PlainSecrets = nil
	}
	// The subscriptions are vm.json's as they are now, with their tokens'
	// grants and runtime hosts: signing in and out is the owner's on the
	// host, so a template frozen before glov secret login keeps it, and one
	// frozen before a logout does not undo it. The guest is switched to
	// match at its next Guest Service session.
	e.Subscriptions = nil
	if current != nil {
		e.Subscriptions = slices.Clone(current.Subscriptions)
	}
	for _, h := range e.Subscriptions {
		prof, err := namedProfile(h)
		if err != nil || prof.Subscription == nil {
			continue
		}
		for _, n := range subscriptionNames(vm, prof) {
			if slices.Contains(granted, n) && !slices.Contains(e.Secrets, n) {
				e.Secrets = append(e.Secrets, n)
			}
		}
		for _, host := range prof.Subscription.Runtime {
			if !slices.Contains(e.Allow, host) {
				e.Allow = append(e.Allow, host)
			}
		}
	}
	return e
}
