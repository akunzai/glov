package daemon

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/peer"
	"github.com/akunzai/glov/windows/internal/recordlog"
	"github.com/akunzai/glov/windows/internal/store"
)

// peerGrants lists the grants of caller's VM vm, or of all of them for "".
func (d *Daemon) peerGrants(caller, vm string) (api.Peers, error) {
	res := api.Peers{Grants: []api.PeerGrant{}}
	names := []string{vm}
	if vm == "" {
		var err error
		if names, err = d.Store.Names(caller); err != nil {
			return res, err
		}
	}
	for _, name := range names {
		r, err := d.Store.Load(caller, name)
		if err != nil {
			continue
		}
		for _, p := range r.Peers {
			g := api.PeerGrant{VM: name, Peer: p.VM, State: api.PeerGone}
			if to, err := d.Store.Load(caller, p.VM); err == nil && to.ID == p.UUID {
				g.State = d.info(to).State
			}
			res.Grants = append(res.Grants, g)
		}
	}
	return res, nil
}

func (d *Daemon) peerList(caller string, p api.PeerParams) (api.Peers, error) {
	if p.VM == "" {
		return d.peerGrants(caller, "")
	}
	r, err := d.load(caller, p.VM)
	if err != nil {
		return api.Peers{}, err
	}
	return d.peerGrants(caller, r.Name)
}

var errPeerNames = proto.Errorf(proto.CodeInvalidParams, "name the isolated VM and the Windows VM")

func (d *Daemon) peerAllow(caller string, p api.PeerParams) (api.Peers, error) {
	if p.VM == "" || p.Peer == "" {
		return api.Peers{}, errPeerNames
	}
	to, err := d.load(caller, p.Peer)
	if err != nil {
		return api.Peers{}, err
	}
	r, unlock, err := d.locked(caller, p.VM)
	if err != nil {
		return api.Peers{}, err
	}
	defer unlock()
	if r.OS == api.Windows || !r.Isolated {
		return api.Peers{}, fmt.Errorf("VM %s is not an isolated Linux VM (glov vm create, or glov claude), the only kind that can use another VM", r.Name)
	}
	if to.OS != api.Windows || to.ID == "" {
		return api.Peers{}, fmt.Errorf("VM %s is not a Windows VM, the only kind another VM can use", to.Name)
	}
	r.Peers = append(withoutPeer(r.Peers, to.Name), store.Peer{VM: to.Name, UUID: to.ID})
	if err := d.Store.Save(r); err != nil {
		return api.Peers{}, err
	}
	slog.Info("VM allowed to use another", "vm", r.Name, "peer", to.Name)
	return d.peerGrants(caller, r.Name)
}

func withoutPeer(peers []store.Peer, name string) []store.Peer {
	return slices.DeleteFunc(peers, func(p store.Peer) bool { return p.VM == name })
}

// peerRemove also takes the name of a VM that is gone, whose grant was left
// behind.
func (d *Daemon) peerRemove(caller string, p api.PeerParams) (api.Peers, error) {
	if p.VM == "" || p.Peer == "" {
		return api.Peers{}, errPeerNames
	}
	r, err := d.load(caller, p.VM)
	if err != nil {
		return api.Peers{}, err
	}
	var granted, matches []string
	for _, g := range r.Peers {
		granted = append(granted, g.VM)
		if strings.HasPrefix(g.VM, p.Peer) {
			matches = append(matches, g.VM)
		}
	}
	if slices.Contains(granted, p.Peer) {
		matches = []string{p.Peer}
	}
	if len(matches) != 1 {
		has := ""
		if len(granted) > 0 {
			has = " (it has: " + strings.Join(granted, ", ") + ")"
		}
		return api.Peers{}, fmt.Errorf("VM %s has no grant for %s%s", r.Name, p.Peer, has)
	}
	// The VM's lock may be held for minutes, by an update of its Guest Service
	// for example: what runs through the grant ends now all the same.
	defer d.peers.revoke(r.Name, matches[0])()
	d.peers.end(r.Name, matches[0])
	r, unlock, err := d.locked(caller, r.Name)
	if err != nil {
		return api.Peers{}, err
	}
	defer unlock()
	if err := d.dropPeer(r, matches[0]); err != nil {
		return api.Peers{}, err
	}
	return d.peerGrants(caller, r.Name)
}

// dropPeer takes r's grant for other back and ends what runs through it; r's
// VM is locked.
func (d *Daemon) dropPeer(r store.Record, other string) error {
	r.Peers = withoutPeer(r.Peers, other)
	if err := d.Store.Save(r); err != nil {
		return err
	}
	d.peers.end(r.Name, other)
	slog.Info("VM no longer allowed to use another", "vm", r.Name, "peer", other)
	return nil
}

// dropPeersOf takes back every grant for gone, a VM that was deleted.
func (d *Daemon) dropPeersOf(gone store.Record) {
	names, err := d.Store.Names(gone.Owner)
	if err != nil {
		slog.Warn("removing the grants for a deleted VM", "vm", gone.Name, "err", err)
		return
	}
	to := store.Peer{VM: gone.Name, UUID: gone.ID}
	for _, name := range names {
		// Only a VM with such a grant is locked, and only a Linux VM has one:
		// the lock on gone, a Windows VM then, is not waited for in turn.
		if r, err := d.Store.Load(gone.Owner, name); err != nil || !slices.Contains(r.Peers, to) {
			continue
		}
		unlock := d.lock(name)
		if r, err := d.Store.Load(gone.Owner, name); err == nil && slices.Contains(r.Peers, to) {
			if err := d.dropPeer(r, gone.Name); err != nil {
				slog.Warn("removing the grant for a deleted VM", "vm", name, "peer", gone.Name, "err", err)
			}
		}
		unlock()
	}
}

func (d *Daemon) peerLog(caller string, p api.PeerLogParams) (recordlog.Page[peer.Record], error) {
	r, err := d.load(caller, p.VM)
	if err != nil {
		return recordlog.Page[peer.Record]{}, err
	}
	limit := p.Limit
	if limit == 0 {
		limit = api.DefaultEgressLogLimit
	}
	limit = min(max(limit, 1), api.MaxEgressLogLimit)
	return recordlog.Read[peer.Record](filepath.Join(d.Store.Dir(r.Name), peer.LogFile), p.Cursor, limit, nil), nil
}

// cleanPeerOutput removes the output of commands a glovd that crashed left.
func (d *Daemon) cleanPeerOutput() {
	if err := os.RemoveAll(filepath.Join(d.Store.Root, peerOutputDir)); err != nil {
		slog.Warn("removing the kept output of peer commands", "err", err)
	}
}
