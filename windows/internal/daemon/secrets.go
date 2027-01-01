package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"strings"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/egress"
	"github.com/akunzai/glov/windows/internal/harness"
	"github.com/akunzai/glov/windows/internal/provision"
	"github.com/akunzai/glov/windows/internal/secret"
	"github.com/akunzai/glov/windows/internal/store"
)

// errNoSecrets reports a glovd without a secret store, as tests build it.
var errNoSecrets = errors.New("glovd has no secret store")

// egressTLS is the TLS interception every isolated VM's proxy shares, its
// CA made in CADir on first use.
func (d *Daemon) egressTLS() (*egress.TLS, error) {
	d.tlsMu.Lock()
	defer d.tlsMu.Unlock()
	if d.tls != nil {
		return d.tls, nil
	}
	if d.CADir == "" {
		return nil, errors.New("glovd has no egress CA directory")
	}
	ca, err := egress.LoadOrCreateCA(d.CADir)
	if err != nil {
		return nil, err
	}
	d.tls = &egress.TLS{CA: ca}
	return d.tls, nil
}

func summary(def secret.Definition) api.Secret {
	return api.Secret{Name: def.Name, Source: def.Source, Command: def.Command, Hosts: def.Hosts, Length: def.Length, Ending: def.Ending, Forge: string(def.Forge)}
}

func (d *Daemon) secretSet(caller string, p api.SecretParams, source bool) (api.Secret, error) {
	if p.Name == "" {
		return api.Secret{}, proto.Errorf(proto.CodeInvalidParams, "name: name the secret")
	}
	if d.Secrets == nil {
		return api.Secret{}, errNoSecrets
	}
	var command []string
	if source {
		if len(p.Command) == 0 {
			return api.Secret{}, proto.Errorf(proto.CodeInvalidParams, "command: give the command that prints the secret")
		}
		command = p.Command
	}
	forge := egress.Forge(p.Forge)
	if forge != "" && !slices.Contains(egress.Forges, forge) {
		return api.Secret{}, proto.Errorf(proto.CodeInvalidParams, "forge %s: use github or gitlab", p.Forge)
	}
	def, err := d.Secrets.Set(p.Name, p.Hosts, p.Value, command, forge)
	if err != nil {
		return api.Secret{}, err
	}
	slog.Info("secret stored", "name", def.Name, "source", def.Source, "hosts", def.Hosts)
	holders, err := d.holders(caller, def.Name)
	if err != nil {
		return summary(def), err
	}
	return summary(def), d.secretsFollow(caller, holders)
}

func (d *Daemon) secretRefresh(caller string, p api.SecretParams) (api.Secret, error) {
	if p.Name == "" {
		return api.Secret{}, proto.Errorf(proto.CodeInvalidParams, "name: name the secret")
	}
	if d.Secrets == nil {
		return api.Secret{}, errNoSecrets
	}
	def, err := d.Secrets.Refresh(p.Name, p.Value, p.Command)
	if errors.Is(err, secret.ErrNotFound) {
		return api.Secret{}, proto.Errorf(proto.CodeNotFound, "no secret named %s", p.Name)
	}
	if err != nil {
		return api.Secret{}, err
	}
	slog.Info("secret refreshed", "name", def.Name)
	holders, err := d.holders(caller, def.Name)
	if err != nil {
		return summary(def), err
	}
	return summary(def), d.secretsFollow(caller, holders)
}

func (d *Daemon) secretList() (api.Secrets, error) {
	if d.Secrets == nil {
		return api.Secrets{}, errNoSecrets
	}
	all, err := d.Secrets.List()
	res := api.Secrets{Secrets: []api.Secret{}}
	for _, def := range all {
		res.Secrets = append(res.Secrets, summary(def))
	}
	return res, err
}

// secretRemove takes the secret from every VM granted it, then deletes it:
// one that fails halfway can be run again, and no VM keeps a grant that a
// later secret of the same name would fill.
func (d *Daemon) secretRemove(caller string, p api.SecretParams) (err error) {
	if p.Name == "" {
		return proto.Errorf(proto.CodeInvalidParams, "name: name the secret")
	}
	if d.Secrets == nil {
		return errNoSecrets
	}
	defs, err := d.Secrets.List()
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(defs, func(def secret.Definition) bool { return def.Name == p.Name }) {
		return proto.Errorf(proto.CodeNotFound, "no secret named %s", p.Name)
	}
	holders, err := d.holders(caller, p.Name)
	if err != nil {
		return err
	}
	// The guests follow whatever happens next: a VM already without the
	// grant must not go on holding the value.
	var revoked []string
	defer func() { err = errors.Join(err, d.secretsFollow(caller, revoked)) }()
	for _, vm := range holders {
		if _, err := d.editEgress(caller, vm, func(_ string, e *store.Egress) error {
			e.Secrets = slices.DeleteFunc(e.Secrets, func(n string) bool { return n == p.Name })
			if len(e.Secrets) == 0 {
				e.Secrets = nil
			}
			return nil
		}); err != nil {
			return fmt.Errorf("the secret was kept: taking it from VM %s: %w", vm, err)
		}
		revoked = append(revoked, vm)
	}
	if _, err := d.Secrets.Remove(p.Name); err != nil {
		return err
	}
	slog.Info("secret removed", "name", p.Name)
	return nil
}

func (d *Daemon) secretGrant(caller string, p api.SecretGrantParams, grant bool) (api.SecretGrants, error) {
	if len(p.Names) == 0 {
		return api.SecretGrants{}, proto.Errorf(proto.CodeInvalidParams, "names: name at least one secret")
	}
	if grant {
		defined, err := d.definedNames()
		if err != nil {
			return api.SecretGrants{}, err
		}
		if unknown := slices.DeleteFunc(slices.Clone(p.Names), func(n string) bool { return slices.Contains(defined, n) }); len(unknown) > 0 {
			return api.SecretGrants{}, fmt.Errorf("no secret named %s: define it with glov secret set or glov secret source", strings.Join(unknown, ", "))
		}
	}
	e, err := d.editEgress(caller, p.VM, func(name string, e *store.Egress) error {
		edit := egress.Edit{Kind: egress.EditRevoke, Names: p.Names}
		var tmpfs []string
		if grant {
			edit = egress.Edit{Kind: egress.EditGrant, Names: p.Names, AllowPlainSecrets: p.AllowPlainSecrets}
			if e.Open {
				var err error
				if tmpfs, err = d.tmpfsOf(caller, name); err != nil {
					return err
				}
			}
		}
		next, err := e.Applying(edit, name, tmpfs)
		if err != nil {
			return refused(err)
		}
		*e = next
		return nil
	})
	if err != nil {
		return api.SecretGrants{}, err
	}
	if err := d.secretsFollow(caller, []string{e.VM}); err != nil {
		return api.SecretGrants{}, err
	}
	return d.secretGrants(caller, api.SecretGrantParams{VM: e.VM})
}

func (d *Daemon) secretGrants(caller string, p api.SecretGrantParams) (api.SecretGrants, error) {
	r, err := d.isolated(caller, p.VM)
	if err != nil {
		return api.SecretGrants{}, err
	}
	res := api.SecretGrants{VM: r.Name, Names: []string{}, Missing: []string{}}
	if r.Egress != nil && len(r.Egress.Secrets) > 0 {
		res.Names = r.Egress.Secrets
		defined, err := d.definedNames()
		if err != nil {
			return api.SecretGrants{}, err
		}
		for _, n := range res.Names {
			if !slices.Contains(defined, n) {
				res.Missing = append(res.Missing, n)
			}
		}
	}
	return res, nil
}

// secretRepos changes and answers the repositories an isolated VM may
// reach with its git secrets.
func (d *Daemon) secretRepos(caller string, p api.SecretReposParams) (api.SecretRepos, error) {
	patterns := func(texts []string) ([]string, error) {
		var out []string
		for _, text := range texts {
			pattern, ok := egress.ParseRepoPattern(text)
			if !ok {
				return nil, proto.Errorf(proto.CodeInvalidParams, "repository %s: give <host>/<owner>/<repo> or <host>/<group>/*", text)
			}
			out = append(out, pattern.String())
		}
		return out, nil
	}
	add, err := patterns(p.Add)
	if err != nil {
		return api.SecretRepos{}, err
	}
	remove, err := patterns(p.Remove)
	if err != nil {
		return api.SecretRepos{}, err
	}
	reposOf := func(name string, e *store.Egress) api.SecretRepos {
		res := api.SecretRepos{VM: name, Repos: []string{}}
		if e != nil && len(e.Repos) > 0 {
			res.Repos = e.Repos
		}
		return res
	}
	if len(add) == 0 && len(remove) == 0 {
		r, err := d.isolated(caller, p.VM)
		if err != nil {
			return api.SecretRepos{}, err
		}
		return reposOf(r.Name, r.Egress), nil
	}
	var res api.SecretRepos
	_, err = d.editEgress(caller, p.VM, func(name string, e *store.Egress) error {
		if missing := slices.DeleteFunc(slices.Clone(remove), func(r string) bool { return slices.Contains(e.Repos, r) }); len(missing) > 0 {
			return fmt.Errorf("VM %s has no repository %s", name, strings.Join(missing, ", "))
		}
		e.Repos = slices.DeleteFunc(e.Repos, func(r string) bool { return slices.Contains(remove, r) })
		for _, r := range add {
			if !slices.Contains(e.Repos, r) {
				e.Repos = append(e.Repos, r)
			}
		}
		if len(e.Repos) == 0 {
			e.Repos = nil
		}
		res = reposOf(name, e)
		return nil
	})
	return res, err
}

func (d *Daemon) definedNames() ([]string, error) {
	if d.Secrets == nil {
		return nil, errNoSecrets
	}
	all, err := d.Secrets.List()
	var names []string
	for _, def := range all {
		names = append(names, def.Name)
	}
	return names, err
}

// holders are caller's VMs granted the secret called name.
func (d *Daemon) holders(caller, name string) ([]string, error) {
	names, err := d.Store.Names(caller)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, vm := range names {
		r, err := d.Store.Load(caller, vm)
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted since
		}
		if err != nil {
			return nil, err
		}
		if r.Egress != nil && slices.Contains(r.Egress.Secrets, name) {
			out = append(out, vm)
		}
	}
	return out, nil
}

// namedProfile is harness.Named, which tests replace.
var namedProfile = harness.Named

// tmpfsDeclared are the secrets r's harnesses take as real values in tmpfs.
func tmpfsDeclared(r store.Record) []string {
	var out []string
	for _, h := range r.Harnesses {
		p, err := namedProfile(h)
		if err != nil {
			continue
		}
		for _, s := range p.Secrets {
			if s.Delivery == harness.Tmpfs && !slices.Contains(out, s.Name) {
				out = append(out, s.Name)
			}
		}
	}
	return out
}

// tmpfsOf are the secrets that caller's VM name's harnesses take as real
// values in tmpfs.
func (d *Daemon) tmpfsOf(caller, name string) ([]string, error) {
	r, err := d.Store.Load(caller, name)
	if err != nil {
		return nil, err
	}
	return tmpfsDeclared(r), nil
}

// guestSecret is one secrets.sync entry; Data is base64 on the wire.
type guestSecret struct {
	Name string `json:"name"`
	Data []byte `json:"data"`
}

// applyTmpfsSecrets makes the guest's /run/glov/secrets hold exactly r's
// granted tmpfs secrets. A VM whose harnesses declare none is left alone. Its
// error names secrets, never a value.
func (d *Daemon) applyTmpfsSecrets(ctx context.Context, r store.Record) error {
	declared := tmpfsDeclared(r)
	if len(declared) == 0 || d.Secrets == nil {
		return nil
	}
	defined, err := d.definedNames()
	if granted := r.Egress != nil && len(r.Egress.Secrets) > 0; err != nil && granted {
		return fmt.Errorf("cannot read the secrets, so the guest keeps the ones it has: %w", err)
	}
	list := []guestSecret{}
	var names []string
	var failed error
	if r.Egress != nil {
		deliver, withheld := r.Egress.TmpfsSecrets(declared)
		for _, n := range withheld {
			if slices.Contains(defined, n) {
				slog.Warn("tmpfs secret withheld: the VM is open and the owner did not allow it (--allow-plain-secrets)", "vm", r.Name, "secret", n)
			}
		}
		for _, n := range deliver {
			if !slices.Contains(defined, n) {
				continue
			}
			v, err := d.Secrets.Value(n)
			if err != nil {
				failed = errors.Join(failed, fmt.Errorf("tmpfs secret left out: %w", err))
				continue
			}
			list = append(list, guestSecret{Name: n, Data: []byte(v)})
			names = append(names, n)
		}
	}
	params := struct {
		Owner   string        `json:"owner"`
		Secrets []guestSecret `json:"secrets"`
	}{provision.User, list}
	if err := d.VMs.GuestCall(ctx, r.ID, "secrets.sync", params, nil); err != nil {
		return fmt.Errorf("cannot deliver tmpfs secrets (%s): %w", strings.Join(names, ", "), tooOld(r, "tmpfs secrets", err))
	}
	slog.Info("tmpfs secrets synced", "vm", r.Name, "secrets", names)
	return failed
}
