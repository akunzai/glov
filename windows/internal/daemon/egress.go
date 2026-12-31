package daemon

import (
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/egress"
	"github.com/akunzai/glov/windows/internal/secret"
	"github.com/akunzai/glov/windows/internal/store"
)

// proxy is the egress proxy of r's isolated VM: its settings are vm.json's,
// re-read for every connection, and its records go to the VM's egress.log
// and glovd's log. It puts granted secrets in place of placeholders, on
// connections it intercepts with the egress CA.
func (d *Daemon) proxy(r store.Record) *egress.Proxy {
	owner, name := r.Owner, r.Name
	p := &egress.Proxy{
		VM: name,
		Settings: func() (egress.Settings, error) {
			cur, err := d.Store.Load(owner, name)
			if err != nil {
				return egress.Settings{}, err
			}
			if !cur.Isolated || cur.Egress == nil {
				return egress.Settings{}, nil
			}
			return *cur.Egress, nil
		},
		Log: egress.LogTo(name, filepath.Join(d.Store.Dir(name), egress.LogFile)),
	}
	if d.Secrets != nil {
		p.Secrets, p.Value = d.Secrets.Egress, d.Secrets.Value
		p.TokenEndpoints = func(subscriptions []string) []egress.TokenEndpoint { return tokenEndpoints(name, subscriptions) }
		p.Keep = func(secret string, hosts []string, value string) error {
			_, err := d.Secrets.Set(secret, hosts, value, nil, "")
			return err
		}
		if t, err := d.egressTLS(); err != nil {
			slog.Warn("egress CA: the VM's secrets stay placeholders", "vm", name, "err", err)
		} else {
			p.TLS = t
		}
	}
	return p
}

// isolated loads caller's VM ref, which must be isolated.
func (d *Daemon) isolated(caller, ref string) (store.Record, error) {
	r, err := d.load(caller, ref)
	if err != nil {
		return store.Record{}, err
	}
	return r, notIsolated(r)
}

// lockedIsolated is isolated under the VM's lock, as locked; unlock is nil
// on error.
func (d *Daemon) lockedIsolated(caller, ref string) (store.Record, func(), error) {
	r, unlock, err := d.locked(caller, ref)
	if err != nil {
		return store.Record{}, nil, err
	}
	if err := notIsolated(r); err != nil {
		unlock()
		return store.Record{}, nil, err
	}
	return r, unlock, nil
}

func notIsolated(r store.Record) error {
	if r.OS == api.Windows {
		return proto.Errorf(proto.CodeInvalidParams, "VM %s runs Windows, which reaches the internet directly, not through glov's egress proxy: egress rules, certificates, secrets, coding agents and glov vm reset are for Linux VMs", r.Name)
	}
	if !r.Isolated {
		return fmt.Errorf("VM %s is not isolated: egress policy applies only to VMs created with glov vm create --isolated", r.Name)
	}
	return nil
}

func egressOf(r store.Record) api.Egress {
	e := api.Egress{VM: r.Name, Allow: []string{}}
	if r.Egress != nil {
		e.Allow, e.MCPEdits, e.Private, e.Open = r.Egress.Allow, r.Egress.MCPEdits, r.Egress.PrivateAllow, r.Egress.Open
	}
	if e.Allow == nil {
		e.Allow = []string{}
	}
	return e
}

func (d *Daemon) egressList(caller string, p api.EgressParams) (api.Egress, error) {
	r, err := d.isolated(caller, p.VM)
	if err != nil {
		return api.Egress{}, err
	}
	return egressOf(r), nil
}

// editEgress changes caller's isolated VM's policy under its lock; the
// running proxy sees the change on its next connection. What the edit takes
// away ends the setup step that gives it, in the same write (endSetupSteps);
// deleted are secrets whose definitions are gone already.
func (d *Daemon) editEgress(caller, ref string, edit func(name string, e *store.Egress) error, deleted ...secret.Definition) (api.Egress, error) {
	r, unlock, err := d.lockedIsolated(caller, ref)
	if err != nil {
		return api.Egress{}, err
	}
	defer unlock()
	e := store.Egress{Allow: []string{}}
	if r.Egress != nil {
		e = *r.Egress
	}
	// The edit may write into e's lists.
	before := store.Egress{Allow: slices.Clone(e.Allow), Secrets: slices.Clone(e.Secrets), Repos: slices.Clone(e.Repos)}
	if err := edit(r.Name, &e); err != nil {
		return api.Egress{}, err
	}
	r.Egress = &e
	defs := deleted
	if d.Secrets != nil {
		stored, err := d.Secrets.List()
		if err != nil {
			slog.Warn("cannot read the secrets, so a git secret taken away ends no setup step", "vm", r.Name, "err", err)
		}
		defs = append(stored, deleted...)
	}
	endSetupSteps(&r, before, defs)
	if err := d.Store.Save(r); err != nil {
		return api.Egress{}, err
	}
	return egressOf(r), nil
}

func (d *Daemon) egressEdit(caller string, p api.EgressParams, allow bool) (api.Egress, error) {
	if len(p.Hosts) == 0 {
		return api.Egress{}, proto.Errorf(proto.CodeInvalidParams, "hosts: name at least one host")
	}
	return d.editEgress(caller, p.VM, func(name string, e *store.Egress) error {
		if _, err := e.Applying(egress.Edit{Kind: egress.EditAllowlist, Allow: allow, MCP: p.MCP, Private: p.Private}, name, nil); err != nil {
			return refused(err)
		}
		edit := egress.Removing
		if allow {
			edit = egress.Allowing
		}
		list, err := edit(e.Allow, p.Hosts)
		marked := e.PrivateAllow
		switch {
		case err != nil:
		case !allow:
			marked = egress.Unmarking(marked, p.Hosts)
		case p.Private:
			marked, err = egress.MarkingPrivate(marked, p.Hosts)
		}
		if errors.Is(err, egress.ErrInvalid) || errors.Is(err, egress.ErrPrivateSuffix) {
			return proto.Errorf(proto.CodeInvalidParams, "%v", err)
		}
		if err != nil {
			return err
		}
		e.Allow, e.PrivateAllow = list, marked
		return nil
	})
}

// egressMode opens caller's isolated VM to any public host, or restricts it
// to its allowlist again. Opening a VM that holds tmpfs secrets needs
// AllowPlainSecrets; restricting forgets that permission.
func (d *Daemon) egressMode(caller string, p api.EgressModeParams) (api.Egress, error) {
	res, err := d.editEgress(caller, p.VM, func(name string, e *store.Egress) error {
		var tmpfs []string
		if p.Open {
			var err error
			if tmpfs, err = d.tmpfsOf(caller, name); err != nil {
				return err
			}
		}
		next, err := e.Applying(egress.Edit{Kind: egress.EditMode, Open: p.Open, AllowPlainSecrets: p.AllowPlainSecrets}, name, tmpfs)
		if err != nil {
			return refused(err)
		}
		*e = next
		return nil
	})
	if err != nil {
		return api.Egress{}, err
	}
	return res, d.secretsFollow(caller, []string{res.VM})
}

// refused is err, an egress.EditRefusal as the caller gets it: a plain
// secrets refusal carries api.CodePlainSecrets, which a terminal glov asks
// about before repeating the call with AllowPlainSecrets.
func refused(err error) error {
	if r, ok := errors.AsType[*egress.EditRefusal](err); ok && r.Code == egress.EditRefusedPlainSecrets {
		return proto.Errorf(api.CodePlainSecrets, "%s", r.Msg)
	}
	return err
}

func (d *Daemon) egressMCP(caller string, p api.EgressMCPParams) (api.Egress, error) {
	return d.editEgress(caller, p.VM, func(_ string, e *store.Egress) error {
		e.MCPEdits = p.Enabled
		return nil
	})
}

func (d *Daemon) egressLog(caller string, p api.EgressLogParams) (egress.Page, error) {
	r, err := d.isolated(caller, p.VM)
	if err != nil {
		return egress.Page{}, err
	}
	limit := p.Limit
	if limit == 0 {
		limit = api.DefaultEgressLogLimit
	}
	limit = min(max(limit, 1), api.MaxEgressLogLimit)
	return egress.Read(filepath.Join(d.Store.Dir(r.Name), egress.LogFile), p.Cursor, p.Denied, limit), nil
}
