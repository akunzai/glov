package daemon

import (
	"slices"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
)

// projectSetup records which setup steps of a project's VM are pending and
// which are done. The steps are glov's: glovd only keeps their names.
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
