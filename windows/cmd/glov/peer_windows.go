package main

import (
	"context"
	"fmt"
	"os"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/peer"
	"github.com/akunzai/glov/windows/internal/recordlog"
)

// peerWarning is what a grant opens, said before it is given.
func peerWarning(vm, other string) string {
	return fmt.Sprintf(`This lets every program in %[1]s run any command on %[2]s as its signed-in user, and so reach, whatever %[1]s's egress allowlist says:
  - the network %[2]s has: the internet, this PC's LAN and VPN, and the services on this PC that Windows Firewall lets in
  - everything stored or signed in on %[2]s
Running as the user is no security boundary: glov's own user on a Windows VM is an administrator. Use a VM you keep for tests.

`, vm, other)
}

// runPeer runs glov peer list, allow, remove and log.
func runPeer(ctx context.Context, c caller, cmd command) error {
	p := api.PeerParams{VM: cmd.vm, Peer: cmd.peer}
	method := map[string]string{"peer list": api.MethodPeerList, "peer allow": api.MethodPeerAllow, "peer remove": api.MethodPeerRemove}[cmd.name]
	switch cmd.name {
	case "peer log":
		return followLog(ctx, cmd.watch, func(cursor string) (recordlog.Page[peer.Record], error) {
			var page recordlog.Page[peer.Record]
			err := call(ctx, c, api.MethodPeerLog, api.PeerLogParams{VM: cmd.vm, Cursor: cursor, Limit: cmd.lines}, &page)
			return page, err
		}, peer.Record.Summary)
	case "peer allow":
		// Full names in the question, whatever prefix was typed.
		for _, name := range []*string{&p.VM, &p.Peer} {
			var vm api.VMInfo
			if err := call(ctx, c, api.MethodVMStatus, api.VMParams{VM: *name}, &vm); err != nil {
				return err
			}
			*name = vm.Name
		}
		fmt.Fprint(os.Stderr, peerWarning(p.VM, p.Peer))
		if !cmd.yes {
			if !isConsole(os.Stdin) {
				return usageError("not allowed: confirm with --yes")
			}
			if !confirm(fmt.Sprintf("Allow %s to use %s? [y/N] ", p.VM, p.Peer)) {
				return usageError("not allowed")
			}
		}
	}
	var res api.Peers
	if err := call(ctx, c, method, p, &res); err != nil {
		return err
	}
	if len(res.Grants) == 0 {
		fmt.Println("no VM may use another")
	}
	for _, g := range res.Grants {
		state := g.State
		if state == api.PeerGone {
			state = "deleted; the grant allows nothing"
		}
		fmt.Printf("%s -> %s  (%s)\n", g.VM, g.Peer, state)
	}
	return nil
}
