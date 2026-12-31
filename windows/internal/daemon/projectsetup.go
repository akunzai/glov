package daemon

import (
	"slices"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/egress"
	"github.com/akunzai/glov/windows/internal/harness"
	"github.com/akunzai/glov/windows/internal/project"
	"github.com/akunzai/glov/windows/internal/secret"
	"github.com/akunzai/glov/windows/internal/store"
)

// projectSetup records which setup steps of a project's VM are pending and
// which are done. The steps are glov's; glovd keeps their names, and ends
// one when the owner takes back what it gives (endSetupSteps).
func (d *Daemon) projectSetup(caller string, p api.ProjectSetupParams) error {
	r, unlock, err := d.locked(caller, p.VM)
	if err != nil {
		return err
	}
	defer unlock()
	if r.Project == nil {
		return proto.Errorf(proto.CodeInvalidParams, "VM %s is no project's VM", r.Name)
	}
	pending := slices.DeleteFunc(r.Project.Pending, func(s string) bool { return slices.Contains(p.Done, s) })
	for _, s := range p.Add {
		if !slices.Contains(pending, s) {
			pending = append(pending, s)
		}
	}
	r.Project.Pending = pending
	return d.Store.Save(r)
}

// endSetupSteps ends each pending setup step of r that gives something the
// change from before took away: a secret of the step's harness, or for the
// git remotes a repository, a git secret or a host of one. The next run
// would give it again without asking. defs are the defined secrets.
func endSetupSteps(r *store.Record, before store.Egress, defs []secret.Definition) {
	if r.Project == nil || len(r.Project.Pending) == 0 {
		return
	}
	gone := func(old, now []string) []string {
		return slices.DeleteFunc(slices.Clone(old), func(s string) bool { return slices.Contains(now, s) })
	}
	secrets, hosts := gone(before.Secrets, r.Egress.Secrets), gone(before.Allow, r.Egress.Allow)
	remotes := len(gone(before.Repos, r.Egress.Repos)) > 0
	for _, d := range defs {
		remotes = remotes || d.Forge != "" && (slices.Contains(secrets, d.Name) || slices.ContainsFunc(hosts, func(h string) bool {
			c, ok := egress.Canonical(h)
			return ok && slices.Contains(d.Hosts, c)
		}))
	}
	r.Project.Pending = slices.DeleteFunc(r.Project.Pending, func(s string) bool {
		step := project.SetupStep(s)
		if step == project.RemotesStep {
			return remotes
		}
		name, ok := step.Harness()
		if !ok {
			return false
		}
		prof, err := namedProfile(name)
		return err == nil && slices.ContainsFunc(prof.Secrets, func(d harness.Secret) bool { return slices.Contains(secrets, d.Name) })
	})
}
