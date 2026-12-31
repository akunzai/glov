package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/egress"
	"github.com/akunzai/glov/windows/internal/gitsignin"
	"github.com/akunzai/glov/windows/internal/harness"
	"github.com/akunzai/glov/windows/internal/project"
)

// projectSetup creates a project's VM and does the steps of its setup,
// recording each as done in glovd. A step that fails, is interrupted or
// gets no answer stays pending; it may have taken effect in part, so every
// step can be done again.
type projectSetup struct {
	c        caller
	vm, root string
	repo     *project.Repo
	remotes  project.Remotes
	// allowPlain is --allow-plain-secrets, allowRemotes --allow-remotes.
	allowPlain, allowRemotes bool
	// terminal is whether the owner can be asked, by ask: it prints a
	// question and reads the answer, ok false when there is none.
	terminal bool
	ask      func(question string) (answer string, ok bool)
	// resuming is set by resume: an earlier run created the VM.
	resuming bool
	// refresh runs a source secret's command again.
	refresh func(ctx context.Context, s api.Secret) error
	log     io.Writer
}

func (s *projectSetup) say(format string, args ...any) { fmt.Fprintf(s.log, format+"\n", args...) }

// create creates the VM with its shares and steps, which glovd records with
// it, then does the steps.
func (s *projectSetup) create(ctx context.Context, p api.CreateParams, steps []project.SetupStep) error {
	for _, step := range steps {
		p.Project.Pending = append(p.Project.Pending, string(step))
	}
	if err := call(ctx, s.c, api.MethodVMCreate, p, nil); err != nil {
		return err
	}
	// A glovd older than CreateParams.Shares made the VM without them.
	var have []api.ShareInfo
	if err := call(ctx, s.c, api.MethodShareList, api.VMParams{VM: s.vm}, &have); err != nil {
		return err
	}
	for _, sh := range p.Shares {
		if !slices.ContainsFunc(have, func(h api.ShareInfo) bool { return h.Name == sh.Name }) {
			if err := call(ctx, s.c, api.MethodShareAdd, api.ShareAddParams{VM: s.vm, Share: sh}, nil); err != nil {
				return fmt.Errorf("the share %s: %w", sh.Name, err)
			}
		}
		switch sh.Name {
		case harness.SessionsShare:
			s.say("%s: conversation records are kept in %s", s.vm, sh.HostPath)
		case project.ShareName:
			s.say("shared %s live with %s", sh.HostPath, s.vm)
		case project.GitShareName:
			s.say("shared its repository %s live too (a worktree's git data lives there)", sh.HostPath)
		}
	}
	for _, step := range steps {
		if err := s.complete(ctx, step); err != nil {
			return err
		}
	}
	return nil
}

// resume does the steps an earlier run left pending in the VM of info. A
// failure ends the run, except for the secrets of a harness other than
// wanted, the one asked for: those are left pending with a warning.
func (s *projectSetup) resume(ctx context.Context, info api.VMInfo, wanted string) error {
	if info.Project == nil {
		return nil
	}
	steps := project.Resumable(info.Project.Pending, info.Harnesses)
	if len(steps) == 0 {
		return nil
	}
	var what []string
	for _, step := range steps {
		what = append(what, step.Summary())
	}
	s.say("finishing the setup of %s: %s", s.vm, strings.Join(what, ", "))
	s.resuming = true
	for _, step := range steps {
		err := s.complete(ctx, step)
		if name, ok := step.Harness(); err != nil && ok && name != wanted && ctx.Err() == nil {
			s.say("warning: %s: %v; the next run tries again", step.Summary(), err)
		} else if err != nil {
			return err
		}
	}
	return nil
}

// expect records step as pending.
func (s *projectSetup) expect(ctx context.Context, step project.SetupStep) error {
	return s.record(ctx, api.ProjectSetupParams{VM: s.vm, Add: []string{string(step)}})
}

// add adds the harness called name with do and grants its secrets, pending
// from before: do may fail or be interrupted after the harness is there.
func (s *projectSetup) add(ctx context.Context, name string, do func() error) error {
	step := project.SecretsStep(name)
	if err := s.expect(ctx, step); err != nil {
		return err
	}
	if err := do(); err != nil {
		return err
	}
	return s.complete(ctx, step)
}

// complete does step, and records it as done unless nobody answered its
// question or the step ended meanwhile (stillPending).
func (s *projectSetup) complete(ctx context.Context, step project.SetupStep) error {
	if ok, err := s.stillPending(ctx, step); err != nil || !ok {
		return err
	}
	do := s.allowProjectRepos
	if name, ok := step.Harness(); ok {
		do = func(ctx context.Context) (bool, error) { return s.grantStoredSecrets(ctx, name) }
	}
	done, err := do(ctx)
	if err != nil {
		return err
	}
	if !done {
		return ctx.Err() // Ctrl+C ends the question
	}
	return s.record(ctx, api.ProjectSetupParams{VM: s.vm, Done: []string{string(step)}})
}

// stillPending is whether step is still to do: another run may have done it,
// or the owner may have taken back what it gives, which ends it. A VM
// without the record, as an older glovd leaves it, cannot tell.
func (s *projectSetup) stillPending(ctx context.Context, step project.SetupStep) (bool, error) {
	var info api.VMInfo
	if err := call(ctx, s.c, api.MethodVMStatus, api.VMParams{VM: s.vm}, &info); err != nil {
		return false, err
	}
	if info.Project == nil || info.Project.Pending == nil || slices.Contains(info.Project.Pending, string(step)) {
		return true, nil
	}
	s.say("%s: done or taken back meanwhile, so left as it is", step.Summary())
	return false, nil
}

// record changes the VM's pending steps. A glovd without vm.projectSetup
// keeps none, and the VM counts as set up.
func (s *projectSetup) record(ctx context.Context, p api.ProjectSetupParams) error {
	err := s.c.Call(ctx, api.MethodVMProjectSetup, p, nil)
	if pe, ok := errors.AsType[*proto.Error](err); ok && pe.Code == proto.CodeNoMethod {
		return nil
	}
	return unwrapped(err)
}

// grantStoredSecrets grants the secrets of the harness called name that the
// owner has stored, running the commands of the source ones again first,
// and says which are not stored. done is false when the step ended
// meanwhile.
func (s *projectSetup) grantStoredSecrets(ctx context.Context, name string) (done bool, err error) {
	prof, err := harness.Named(name)
	if err != nil {
		return false, err
	}
	secrets, err := secretList(ctx, s.c)
	if err != nil {
		return false, err
	}
	var grant, missing []string
	for _, d := range prof.Secrets {
		if slices.ContainsFunc(secrets, func(s api.Secret) bool { return s.Name == d.Name }) {
			grant = append(grant, d.Name)
		} else {
			missing = append(missing, d.Name)
		}
	}
	// A source secret's value is as fresh as its command's last run.
	for _, src := range commandSourcesIn(secrets, grant) {
		if err := s.refresh(ctx, src); err != nil {
			return false, err
		}
	}
	if len(grant) > 0 {
		if ok, err := s.stillPending(ctx, project.SecretsStep(name)); err != nil || !ok {
			return false, err
		}
		var answered, allowed bool
		err := confirmingPlainSecrets(s.allowPlain, s.terminal, func(warning string) string {
			var line string
			if line, answered = s.ask(fmt.Sprintf("warning: %s\nallow that? [y/N] ", warning)); !answered {
				return ""
			}
			return line
		}, func(allow bool) error {
			allowed = allow
			return s.c.Call(ctx, api.MethodSecretGrant, api.SecretGrantParams{VM: s.vm, Names: grant, AllowPlainSecrets: allow}, nil)
		})
		switch {
		case err == nil:
			s.say("granted %s to %s", strings.Join(grant, ", "), s.vm)
		case answered && !allowed:
			s.say("not granted; glov secret grant %s %s --allow-plain-secrets does it by hand", s.vm, strings.Join(grant, " "))
		default:
			return false, err
		}
	}
	if len(missing) > 0 {
		s.say("not stored yet: %s; glov secret set <name> --host <host>, then glov secret grant %s <name> (or glov secret login %s %s for a subscription)",
			strings.Join(missing, ", "), s.vm, s.vm, prof.Name)
	}
	return true, nil
}

// allowProjectRepos lets the VM reach the repositories the project's
// remotes name, grants the git secrets of their hosts and allows those
// hosts, once the owner confirms (project.Remotes). done is false when
// nobody answered or the step ended meanwhile.
func (s *projectSetup) allowProjectRepos(ctx context.Context) (done bool, err error) {
	var repos []egress.RepoPattern
	for _, url := range s.repo.RemoteURLs() {
		if p, ok := project.RepoOf(url); ok && !slices.Contains(repos, p) {
			repos = append(repos, p)
		}
	}
	if len(repos) == 0 {
		return true, nil
	}
	known, err := s.remotes.Confirmed(s.root)
	if err != nil {
		return false, err
	}
	secrets, err := secretList(ctx, s.c)
	if err != nil {
		return false, err
	}
	var git, allow, texts []string
	anyNew := false
	for _, r := range repos {
		texts = append(texts, r.String())
		anyNew = anyNew || !slices.Contains(known, r.String())
	}
	for _, d := range secrets {
		if d.Forge == "" {
			continue
		}
		e := gitsignin.Entry{Name: d.Name, Forge: egress.Forge(d.Forge), Hosts: d.Hosts}
		if slices.ContainsFunc(e.GitHosts(), func(h string) bool {
			return slices.ContainsFunc(repos, func(r egress.RepoPattern) bool { return r.Host == h })
		}) {
			git = append(git, d.Name)
			for _, h := range d.Hosts {
				if !slices.Contains(allow, h) {
					allow = append(allow, h)
				}
			}
		}
	}
	note := ""
	if anyNew {
		note = " (new: not confirmed for this project before; a guest may have added it)"
	}
	s.say("the project's git remotes name%s:", note)
	for _, t := range texts {
		mark := ""
		if !slices.Contains(known, t) {
			mark = "new: "
		}
		s.say("  %s%s", mark, t)
	}
	if len(git) > 0 {
		s.say("  git sign-in %s, allowing %s", strings.Join(git, ", "), strings.Join(allow, ", "))
	}
	choice := "Y/n"
	if anyNew {
		choice = "y/N"
	}
	// The guest of a live project writes its .git/config, and an earlier run
	// started it: only an answer to this list covers a new remote then, not a
	// flag typed without seeing it.
	guestMayHaveAdded := false
	if anyNew {
		var info api.VMInfo
		if err := call(ctx, s.c, api.MethodVMStatus, api.VMParams{VM: s.vm}, &info); err != nil {
			return false, err
		}
		guestMayHaveAdded = info.Project != nil && info.Project.Sync == api.SyncLive
	}
	allowed := s.allowRemotes && !(s.resuming && guestMayHaveAdded)
	apply, answered := project.ApplyRemotes(anyNew, s.terminal, allowed, func() (string, bool) {
		return s.ask(fmt.Sprintf("let %s reach them? [%s] ", s.vm, choice))
	})
	switch {
	case !answered && s.terminal:
		s.say("not answered; the next run asks again")
		return false, nil
	case !answered && guestMayHaveAdded:
		s.say("not applied without a terminal; run in a terminal, where glov asks again (--allow-remotes does not cover a new remote once the guest of a live project has run)")
		return false, nil
	case !answered:
		s.say("not applied without a terminal; run with --allow-remotes, or in a terminal, where glov asks again")
		return false, nil
	case !apply:
		s.say("not applied; glov secret repos %s add <repo> and glov secret grant %s <secret> do it by hand", s.vm, s.vm)
		return true, nil
	}
	if ok, err := s.stillPending(ctx, project.RemotesStep); err != nil || !ok {
		return false, err
	}
	if err := call(ctx, s.c, api.MethodSecretRepos, api.SecretReposParams{VM: s.vm, Add: texts}, nil); err != nil {
		return false, err
	}
	if len(git) > 0 {
		if err := call(ctx, s.c, api.MethodSecretGrant, api.SecretGrantParams{VM: s.vm, Names: git}, nil); err != nil {
			return false, err
		}
		if err := call(ctx, s.c, api.MethodEgressAllow, api.EgressParams{VM: s.vm, Hosts: allow}, nil); err != nil {
			return false, err
		}
	}
	if err := s.remotes.Confirm(s.root, texts); err != nil {
		return false, err
	}
	s.say("%s may reach %s (glov secret repos %s to change)", s.vm, strings.Join(texts, ", "), s.vm)
	return true, nil
}
