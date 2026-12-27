package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/akunzai/glov/windows/internal/store"
)

// guestSetting is something in an isolated VM's guest that glovd keeps as the
// VM's record says: when its Guest Service answers, and at once when the
// record changes while it runs.
type guestSetting struct {
	name    string
	timeout time.Duration
	// apply brings the guest of the running VM r in line, and does nothing
	// where it is or where r has nothing to set. Its error says what glovd
	// could not do.
	apply func(d *Daemon, ctx context.Context, r store.Record) error
}

var (
	tmpfsSecrets = &guestSetting{"tmpfs secrets", 30 * time.Second, (*Daemon).applyTmpfsSecrets}
	harnessMode  = &guestSetting{"harness sign-ins", 60 * time.Second, func(d *Daemon, ctx context.Context, r store.Record) error {
		return d.applyHarnessMode(ctx, r, false)
	}}
	// harnessSignIn is harnessMode, written again even if it looks unchanged:
	// a harness signed in or out.
	harnessSignIn = &guestSetting{harnessMode.name, harnessMode.timeout, func(d *Daemon, ctx context.Context, r store.Record) error {
		return d.applyHarnessMode(ctx, r, true)
	}}
	gitSignIns    = &guestSetting{"git sign-ins", 30 * time.Second, (*Daemon).applyGitSignIns}
	mountedShares = &guestSetting{"mounted shares", 60 * time.Second, (*Daemon).applyMounts}
	trustedCerts  = &guestSetting{"trusted certificates", 60 * time.Second, (*Daemon).applyTrust}
)

// sessionSettings are applied, in this order, when a Guest Service answers.
var sessionSettings = []*guestSetting{mountedShares, tmpfsSecrets, harnessMode, gitSignIns, trustedCerts}

// lockSettings keeps others from changing the settings in the VM's guest
// until unlock: two of them may edit one file, and an older value must not
// land after a newer one. Who also needs the VM's lock takes that first.
func (d *Daemon) lockSettings(name string) (unlock func()) {
	m, _ := d.settings.LoadOrStore(name, &sync.Mutex{})
	m.(*sync.Mutex).Lock()
	return m.(*sync.Mutex).Unlock
}

// applySetting applies s to the VM as its record is now. A stopped VM is left
// for its next Guest Service session.
func (d *Daemon) applySetting(owner, name string, s *guestSetting) error {
	defer d.lockSettings(name)()
	r, err := d.Store.Load(owner, name)
	if err != nil || !r.Isolated || r.ID == "" || !d.VMs.Running(r.ID) {
		return nil
	}
	// Cut off halfway, some would not be redone: update-ca-certificates not
	// after the certificates are in place.
	defer d.work.hold(name, s.name+" being set")()
	ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
	defer cancel()
	if err := s.apply(d, ctx, r); err != nil {
		slog.Warn(err.Error(), "vm", name)
		return err
	}
	return nil
}

// guestReady applies the settings of a VM whose Guest Service answers. One
// that fails is logged, and applied again at the next session.
func (d *Daemon) guestReady(owner, name string) {
	for _, s := range sessionSettings {
		d.applySetting(owner, name, s)
	}
}

// guestsFollow applies settings to each running VM in names after a change to
// it, and says what failed, after done, what the change did.
func (d *Daemon) guestsFollow(owner, done string, names []string, settings ...*guestSetting) error {
	var problems []string
	hint := ""
	for _, n := range names {
		for _, s := range settings {
			if err := d.applySetting(owner, n, s); err != nil {
				problems = append(problems, n+": "+err.Error())
				if s == tmpfsSecrets {
					hint = ", or stop the VM to clear its tmpfs"
				}
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%s, but %s; the next Guest Service session retries%s", done, strings.Join(problems, "; "), hint)
}

// secretsFollow is guestsFollow for a change to secrets or to who has them.
func (d *Daemon) secretsFollow(owner string, names []string) error {
	return d.guestsFollow(owner, "saved", names, tmpfsSecrets, gitSignIns)
}
