package main

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/harness"
	"github.com/akunzai/glov/windows/internal/project"
	"github.com/akunzai/glov/windows/internal/share"
	"github.com/akunzai/glov/windows/internal/store"
)

var errInterrupted = errors.New("interrupted")

// setupFixture is a project with a GitHub remote, and glovd.
type setupFixture struct {
	sync  string // live unless set
	t     *testing.T
	c     caller
	home  string
	root  string
	asked int
	said  strings.Builder
	calls int
	// stop interrupts a run at its nth call to glovd, before or after glovd
	// did it.
	stop  int
	after bool
	// old is a glovd without vm.projectSetup, Pending and Shares.
	old bool
	// refusal is glovd's answer to a grant without --allow-plain-secrets.
	refusal error
	// before, when set, runs before each call of a run: what somebody else
	// does meanwhile.
	before func(method string)
}

func newSetupFixture(t *testing.T) *setupFixture {
	t.Helper()
	dir := t.TempDir()
	home := filepath.Join(dir, "glov")
	c := serveDaemon(t, home, filepath.Join(dir, "cache"), filepath.Join(dir, "cache", "base.vhdx"))
	for _, p := range []api.SecretParams{
		{Name: "openai", Hosts: []string{"api.openai.com"}, Value: "v"},
		{Name: "gh", Hosts: []string{"github.com", "api.github.com"}, Value: "v", Forge: "github"},
	} {
		if err := c.Call(t.Context(), api.MethodSecretSet, p, nil); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(dir, "app")
	git := filepath.Join(root, ".git")
	for _, d := range []string{"objects", "refs"} {
		if err := os.MkdirAll(filepath.Join(git, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, text := range map[string]string{"HEAD": "ref: refs/heads/main\n", "config": "[remote \"origin\"]\n\turl = https://github.com/o/app.git\n"} {
		if err := os.WriteFile(filepath.Join(git, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return &setupFixture{t: t, c: c, home: home, root: root}
}

// Call is a run's connection to glovd.
func (f *setupFixture) Call(ctx context.Context, method string, params, result any) error {
	f.calls++
	if f.before != nil {
		f.before(method)
	}
	if f.calls == f.stop && !f.after {
		return errInterrupted
	}
	if f.old {
		if method == api.MethodVMProjectSetup {
			return proto.Errorf(proto.CodeNoMethod, "method not found: %s", method)
		}
		if p, ok := params.(api.CreateParams); ok {
			p.Shares, p.Project = nil, &api.Project{Path: p.Project.Path, Sync: p.Project.Sync}
			params = p
		}
	}
	if p, ok := params.(api.SecretGrantParams); ok && f.refusal != nil && !p.AllowPlainSecrets {
		return f.refusal
	}
	err := f.c.Call(ctx, method, params, result)
	if err == nil && f.calls == f.stop {
		return errInterrupted
	}
	return err
}

type runOptions struct {
	answer       string
	unanswered   bool
	noTerminal   bool
	allowRemotes bool
	stop         int
	after        bool
}

func (f *setupFixture) setup(o runOptions) *projectSetup {
	f.calls, f.asked, f.stop, f.after = 0, 0, o.stop, o.after
	f.said.Reset()
	return &projectSetup{
		c: f, vm: "app", root: f.root, repo: &project.Repo{Dir: f.root, VM: "app", Log: func(string) {}},
		remotes:      project.Remotes{Path: filepath.Join(f.home, "project-remotes.json")},
		allowRemotes: o.allowRemotes, terminal: !o.noTerminal, log: &f.said,
		ask: func(string) (string, bool) {
			f.asked++
			return o.answer + "\n", !o.unanswered
		},
		refresh: func(context.Context, api.Secret) error { return nil },
	}
}

// create is the first run.
func (f *setupFixture) create(o runOptions) error {
	return f.setup(o).create(f.t.Context(), f.params(), project.SetupSteps("claude", true))
}

func (f *setupFixture) params() api.CreateParams {
	return api.CreateParams{
		VM: "app", Isolated: true, Harnesses: []string{"claude"}, Project: &api.Project{Path: f.root, Sync: cmp.Or(f.sync, api.SyncLive)},
		Shares: []share.Share{
			{Name: harness.SessionsShare, HostPath: `C:\glov\sessions\app`, Mode: share.Live, Guest: harness.SessionsGuestPath},
			{Name: project.ShareName, HostPath: `C:\src\app`, Mode: share.Live, Exclude: []string{"/.git"}},
			{Name: project.GitShareName, HostPath: `C:\src\main\.git`, Mode: share.Live, GitDirs: []string{""}},
		},
	}
}

// again is a later run.
func (f *setupFixture) again(o runOptions) error {
	f.t.Helper()
	var info api.VMInfo
	if err := f.c.Call(f.t.Context(), api.MethodVMStatus, api.VMParams{VM: "app"}, &info); err != nil {
		f.t.Fatal(err)
	}
	return f.setup(o).resume(f.t.Context(), info, "claude")
}

// owner is a command of the owner's between runs.
func (f *setupFixture) owner(method string, params any) {
	f.t.Helper()
	if err := f.c.Call(f.t.Context(), method, params, nil); err != nil {
		f.t.Fatal(err)
	}
}

// addCodex is codex added to the VM with its install and grant undone.
func (f *setupFixture) addCodex() {
	f.t.Helper()
	if err := f.setup(runOptions{}).expect(f.t.Context(), project.SecretsStep("codex")); err != nil {
		f.t.Fatal(err)
	}
	r := f.record()
	r.Harnesses = append(r.Harnesses, "codex")
	if err := (store.Store{Root: f.home}).Save(r); err != nil {
		f.t.Fatal(err)
	}
}

func (f *setupFixture) record() store.Record {
	f.t.Helper()
	r, err := (store.Store{Root: f.home}).Load(testProjectOwner, "app")
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// outcome is what the setup is for, without what differs between fixtures.
func (f *setupFixture) outcome() string {
	f.t.Helper()
	r := f.record()
	confirmed, err := project.Remotes{Path: filepath.Join(f.home, "project-remotes.json")}.Confirmed(f.root)
	if err != nil {
		f.t.Fatal(err)
	}
	b, err := json.Marshal([]any{r.Shares, r.Egress, r.Harnesses, r.Project.Sync, r.Project.Pending, confirmed})
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func (f *setupFixture) wantPending(want ...string) {
	f.t.Helper()
	if got := f.record().Project.Pending; !slices.Equal(got, want) {
		f.t.Errorf("pending = %q, want %q", got, want)
	}
}

func TestAProjectSetupInterruptedAnywhereIsFinishedByTheNextRun(t *testing.T) {
	whole := newSetupFixture(t)
	if err := whole.create(runOptions{answer: "y"}); err != nil {
		t.Fatal(err)
	}
	want, calls := whole.outcome(), whole.calls
	r := whole.record()
	if len(r.Shares) != 3 || !slices.Equal(r.Egress.Secrets, []string{"anthropic", "gh"}) || !slices.Equal(r.Egress.Repos, []string{"github.com/o/app"}) || !slices.Contains(r.Egress.Allow, "api.github.com") {
		t.Fatalf("uninterrupted: %s", want)
	}
	whole.wantPending()
	if whole.asked != 1 || calls != 15 || strings.Contains(whole.said.String(), "finishing") {
		t.Fatalf("asked %d times in %d calls, said %q", whole.asked, calls, whole.said.String())
	}
	// From after the first call on, the VM exists.
	for stop := 1; stop <= calls; stop++ {
		for _, after := range []bool{false, true} {
			if stop == 1 && !after {
				continue
			}
			f := newSetupFixture(t)
			if err := f.create(runOptions{answer: "y", stop: stop, after: after}); !errors.Is(err, errInterrupted) {
				t.Fatalf("stop %d, after %v: %v", stop, after, err)
			}
			if len(f.record().Shares) != 3 {
				t.Errorf("stop %d, after %v: the VM exists without its shares", stop, after)
			}
			if err := f.again(runOptions{answer: "y"}); err != nil {
				t.Fatalf("stop %d, after %v: next run: %v", stop, after, err)
			}
			if got := f.outcome(); got != want {
				t.Errorf("stop %d, after %v: %s, want %s", stop, after, got, want)
			}
			if finished := stop == calls && after; !finished && !strings.HasPrefix(f.said.String(), "finishing the setup of app: ") {
				t.Errorf("stop %d, after %v: said %q", stop, after, f.said.String())
			}
		}
	}
}

func TestANoIsKeptAndNotAskedAgain(t *testing.T) {
	for _, answer := range []string{"n", ""} { // the default for a new remote is no
		f := newSetupFixture(t)
		if err := f.create(runOptions{answer: answer}); err != nil {
			t.Fatal(err)
		}
		f.wantPending()
		if err := f.again(runOptions{answer: "y"}); err != nil || f.asked+f.calls+f.said.Len() != 0 {
			t.Errorf("%q: the next run asked %d times, called %d times, said %q, %v", answer, f.asked, f.calls, f.said.String(), err)
		}
		if e := f.record().Egress; !slices.Equal(e.Secrets, []string{"anthropic"}) || e.Repos != nil {
			t.Errorf("%q: egress %+v", answer, e)
		}
	}
}

func TestNoAnswerIsAskedAgain(t *testing.T) {
	f := newSetupFixture(t)
	f.sync = api.SyncGit
	if err := f.create(runOptions{unanswered: true}); err != nil {
		t.Fatal(err)
	}
	f.wantPending("remotes")
	if err := f.again(runOptions{noTerminal: true}); err != nil || f.asked != 0 || !strings.Contains(f.said.String(), "--allow-remotes") {
		t.Errorf("without a terminal: %v, asked %d times, said %q", err, f.asked, f.said.String())
	}
	f.wantPending("remotes")
	if err := f.again(runOptions{noTerminal: true, allowRemotes: true}); err != nil {
		t.Fatal(err)
	}
	f.wantPending()
	if e := f.record().Egress; !slices.Equal(e.Repos, []string{"github.com/o/app"}) {
		t.Errorf("repos %q", e.Repos)
	}
}

// The guest of a live project may have added a remote since the first run.
func TestTheFlagCoversNoNewRemoteOfALiveProjectOnALaterRun(t *testing.T) {
	f := newSetupFixture(t)
	if err := f.create(runOptions{noTerminal: true}); err != nil {
		t.Fatal(err)
	}
	if err := f.again(runOptions{noTerminal: true, allowRemotes: true}); err != nil {
		t.Fatal(err)
	}
	f.wantPending("remotes")
	if e := f.record().Egress; e.Repos != nil || !strings.Contains(f.said.String(), "run in a terminal") {
		t.Errorf("repos %q, said %q", e.Repos, f.said.String())
	}
	if err := f.again(runOptions{answer: "n", allowRemotes: true}); err != nil || f.asked != 1 {
		t.Errorf("at a terminal: %v, asked %d times", err, f.asked)
	}
	f.wantPending()
	if e := f.record().Egress; e.Repos != nil {
		t.Errorf("after N: repos %q", e.Repos)
	}
}

func TestTheFlagCoversTheRemotesOfANewLiveProjectAndConfirmedOnes(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		f := newSetupFixture(t)
		if err := f.create(runOptions{noTerminal: true, allowRemotes: !confirmed}); err != nil {
			t.Fatal(err)
		}
		if confirmed {
			s := f.setup(runOptions{})
			if err := s.remotes.Confirm(f.root, []string{"github.com/o/app"}); err != nil {
				t.Fatal(err)
			}
			if err := f.again(runOptions{noTerminal: true, allowRemotes: true}); err != nil {
				t.Fatal(err)
			}
		}
		if e := f.record().Egress; !slices.Equal(e.Repos, []string{"github.com/o/app"}) {
			t.Errorf("confirmed %v: repos %q", confirmed, e.Repos)
		}
	}
}

func TestWhatTheOwnerTookBackStaysAway(t *testing.T) {
	f := newSetupFixture(t)
	if err := f.create(runOptions{answer: "y"}); err != nil {
		t.Fatal(err)
	}
	for method, p := range map[string]any{
		api.MethodSecretRevoke: api.SecretGrantParams{VM: "app", Names: []string{"anthropic"}},
		api.MethodSecretRepos:  api.SecretReposParams{VM: "app", Remove: []string{"github.com/o/app"}},
		api.MethodShareRemove:  api.ShareParams{VM: "app", Name: project.GitShareName},
	} {
		if err := f.c.Call(t.Context(), method, p, nil); err != nil {
			t.Fatal(err)
		}
	}
	before := f.outcome()
	if err := f.again(runOptions{answer: "y"}); err != nil || f.outcome() != before {
		t.Errorf("the next run made %s of %s, %v", f.outcome(), before, err)
	}
}

// The secrets of a second harness are pending from before it is added, and
// left alone until it is there.
func TestAHarnessAddedButNotGrantedItsSecretsGetsThem(t *testing.T) {
	f := newSetupFixture(t)
	if err := f.create(runOptions{answer: "n"}); err != nil {
		t.Fatal(err)
	}
	if err := f.setup(runOptions{}).expect(t.Context(), project.SecretsStep("codex")); err != nil {
		t.Fatal(err)
	}
	if err := f.again(runOptions{}); err != nil || f.calls != 0 {
		t.Errorf("before codex is there: %d calls, %v", f.calls, err)
	}
	f.wantPending("secrets:codex")
	r := f.record()
	r.Harnesses = append(r.Harnesses, "codex")
	if err := (store.Store{Root: f.home}).Save(r); err != nil {
		t.Fatal(err)
	}
	if err := f.again(runOptions{}); err != nil {
		t.Fatal(err)
	}
	f.wantPending()
	if got := f.record().Egress.Secrets; !slices.Equal(got, []string{"anthropic", "openai"}) {
		t.Errorf("secrets %q", got)
	}
}

// A glovd from before the record sets a VM up in one run, as it did, and
// leaves nothing to resume.
func TestAnOlderGlovdStillSetsTheVMUp(t *testing.T) {
	whole, f := newSetupFixture(t), newSetupFixture(t)
	f.old = true
	for _, x := range []*setupFixture{whole, f} {
		if err := x.create(runOptions{answer: "y"}); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := f.outcome(), whole.outcome(); got != want {
		t.Errorf("%s, want %s", got, want)
	}
	f = newSetupFixture(t)
	f.old = true
	if err := f.create(runOptions{unanswered: true}); err != nil {
		t.Fatal(err)
	}
	if err := f.again(runOptions{answer: "y"}); err != nil || f.asked+f.calls+f.said.Len() != 0 {
		t.Errorf("a VM without the record was asked %d times, %v", f.asked, err)
	}
	if err := f.setup(runOptions{}).expect(t.Context(), project.SecretsStep("codex")); err != nil {
		t.Errorf("recording in an older glovd: %v", err)
	}
}

// No built-in harness takes a secret in tmpfs, so glovd's refusal is made up.
func TestPlainSecretsDeclinedAreDoneButNotUnanswered(t *testing.T) {
	for _, c := range []struct {
		o       runOptions
		pending []string
	}{
		{runOptions{answer: "n"}, nil},
		{runOptions{answer: ""}, nil},
		{runOptions{unanswered: true}, []string{"secrets:claude"}},
		{runOptions{noTerminal: true}, []string{"secrets:claude"}},
	} {
		f := newSetupFixture(t)
		if err := f.create(runOptions{answer: "n"}); err != nil {
			t.Fatal(err)
		}
		f.refusal = proto.Errorf(api.CodePlainSecrets, "VM app would hold anthropic ...")
		s := f.setup(c.o)
		step := project.SecretsStep("claude")
		if err := s.expect(t.Context(), step); err != nil {
			t.Fatal(err)
		}
		if err := s.complete(t.Context(), step); (err != nil) != (c.pending != nil) {
			t.Errorf("%+v: %v", c.o, err)
		}
		f.wantPending(c.pending...)
	}
}

func TestResumableStepsAreTheOnesThisGlovKnows(t *testing.T) {
	got := project.Resumable([]string{"later", "secrets:codex", "secrets:claude", "remotes"}, []string{"claude"})
	if want := []project.SetupStep{"secrets:claude", "remotes"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Resumable = %q, want %q", got, want)
	}
}

// What the owner takes back while its step is pending stays away as well: the
// removal ends the step.
func TestTakingBackWhatAPendingStepGaveEndsIt(t *testing.T) {
	grant := func(names ...string) api.SecretGrantParams { return api.SecretGrantParams{VM: "app", Names: names} }
	// stoppedAfter stops the first run right after its nth call of method.
	stoppedAfter := func(method string, n int) func(*setupFixture) {
		return func(f *setupFixture) {
			seen := 0
			s := f.setup(runOptions{answer: "y"})
			f.before = func(m string) {
				if m == method {
					if seen++; seen == n {
						f.stop, f.after = f.calls, true
					}
				}
			}
			err := s.create(f.t.Context(), f.params(), project.SetupSteps("claude", true))
			f.before = nil
			if !errors.Is(err, errInterrupted) {
				f.t.Fatal(err)
			}
		}
	}
	for name, c := range map[string]struct {
		leave   func(*setupFixture)
		method  string
		params  any
		pending []string
	}{
		// Interrupted, or the grant saved and "saved, but ..." answered.
		"granted, not recorded": {stoppedAfter(api.MethodSecretGrant, 1), api.MethodSecretRevoke, grant("anthropic"), []string{"remotes"}},
		"the secret deleted":    {stoppedAfter(api.MethodSecretGrant, 1), api.MethodSecretRemove, api.SecretParams{Name: "anthropic"}, []string{"remotes"}},
		"granted by hand": {func(f *setupFixture) {
			if err := f.create(runOptions{answer: "n"}); err != nil {
				f.t.Fatal(err)
			}
			f.addCodex()
			f.owner(api.MethodSecretGrant, grant("openai"))
		}, api.MethodSecretRevoke, grant("openai"), nil},
		"a repository":           {stoppedAfter(api.MethodSecretRepos, 1), api.MethodSecretRepos, api.SecretReposParams{VM: "app", Remove: []string{"github.com/o/app"}}, nil},
		"the git secret":         {stoppedAfter(api.MethodSecretGrant, 2), api.MethodSecretRevoke, grant("gh"), nil},
		"the git secret deleted": {stoppedAfter(api.MethodSecretGrant, 2), api.MethodSecretRemove, api.SecretParams{Name: "gh"}, nil},
		// A host ends nothing: an install takes its own away as well.
		"the git secret's host": {stoppedAfter(api.MethodEgressAllow, 1), api.MethodEgressRemove, api.EgressParams{VM: "app", Hosts: []string{"api.github.com"}}, []string{"remotes"}},
		"another host":          {stoppedAfter(api.MethodEgressAllow, 1), api.MethodEgressRemove, api.EgressParams{VM: "app", Hosts: []string{"api.anthropic.com"}}, []string{"remotes"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSetupFixture(t)
			c.leave(f)
			f.owner(c.method, c.params)
			f.wantPending(c.pending...)
			before := f.record().Egress
			if err := f.again(runOptions{unanswered: true}); err != nil {
				t.Fatal(err)
			}
			if after := f.record().Egress; !reflect.DeepEqual(after, before) {
				t.Errorf("the next run made %+v of %+v", after, before)
			}
		})
	}
}

// Two runs at once: a step that ended after a run read the record, or while
// its question waited, is not done.
func TestAStepThatEndedMeanwhileIsNotDone(t *testing.T) {
	for _, during := range []string{api.MethodSecretList, "question"} {
		f := newSetupFixture(t)
		if err := f.create(runOptions{unanswered: true}); err != nil {
			t.Fatal(err)
		}
		f.owner(api.MethodSecretRevoke, api.SecretGrantParams{VM: "app", Names: []string{"anthropic"}})
		if err := f.setup(runOptions{}).expect(t.Context(), project.SecretsStep("claude")); err != nil {
			t.Fatal(err)
		}
		before := f.record().Egress
		s := f.setup(runOptions{answer: "y"})
		end := func() {
			f.owner(api.MethodVMProjectSetup, api.ProjectSetupParams{VM: "app", Done: []string{"remotes", "secrets:claude"}})
		}
		step := project.RemotesStep
		if during == "question" {
			ask := s.ask
			s.ask = func(q string) (string, bool) { end(); return ask(q) }
		} else {
			step = project.SecretsStep("claude")
			f.before = func(m string) {
				if m == during {
					end()
				}
			}
		}
		if err := s.complete(t.Context(), step); err != nil {
			t.Fatal(err)
		}
		if after := f.record().Egress; !reflect.DeepEqual(after, before) {
			t.Errorf("%s: %+v, want %+v", during, after, before)
		}
	}
}

// Another harness's step that fails is said and left; the asked-for one's
// ends the run.
func TestAnotherHarnesssFailingStepDoesNotStopTheRun(t *testing.T) {
	f := newSetupFixture(t)
	if err := f.create(runOptions{unanswered: true}); err != nil {
		t.Fatal(err)
	}
	f.addCodex()
	if err := f.c.Call(t.Context(), api.MethodVMProjectSetup, api.ProjectSetupParams{VM: "app", Done: []string{"remotes"}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.setup(runOptions{}).expect(t.Context(), project.RemotesStep); err != nil {
		t.Fatal(err)
	}
	f.refusal = errors.New("no value")
	if err := f.again(runOptions{answer: "n"}); err != nil {
		t.Fatal(err)
	}
	f.wantPending("secrets:codex")
	if said := f.said.String(); f.asked != 1 || !strings.Contains(said, "warning: codex's secrets: no value") {
		t.Errorf("asked %d times, said %q", f.asked, said)
	}
	var info api.VMInfo
	if err := f.c.Call(t.Context(), api.MethodVMStatus, api.VMParams{VM: "app"}, &info); err != nil {
		t.Fatal(err)
	}
	if err := f.setup(runOptions{}).resume(t.Context(), info, "codex"); err == nil {
		t.Error("the asked-for harness's failing step did not end the run")
	}
	f.wantPending("secrets:codex")
	// Ctrl+C ends the run whatever the step.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := f.setup(runOptions{}).resume(ctx, info, "claude"); err == nil {
		t.Error("an interrupted run went on")
	}
}

// The secrets are pending from before the harness is added, and granted
// after it.
func TestAddingAHarnessRecordsItsStepFirst(t *testing.T) {
	f := newSetupFixture(t)
	if err := f.create(runOptions{answer: "n"}); err != nil {
		t.Fatal(err)
	}
	for _, failure := range []error{errInterrupted, nil} {
		err := f.setup(runOptions{}).add(t.Context(), "codex", func() error {
			f.wantPending("secrets:codex")
			if slices.Contains(f.record().Egress.Secrets, "openai") {
				t.Error("granted before the harness was added")
			}
			return failure
		})
		if !errors.Is(err, failure) {
			t.Errorf("%v, want %v", err, failure)
		}
		if failure != nil {
			f.wantPending("secrets:codex")
		}
	}
	f.wantPending()
	if !slices.Contains(f.record().Egress.Secrets, "openai") {
		t.Error("not granted")
	}
}

// An install allows its hosts and takes them away, the git secret's among
// them: the owner took nothing back, so the question is still asked.
func TestAnInstallsHostsLeaveTheRemotesPending(t *testing.T) {
	tools, err := harness.SelectTools(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"claude", "codex"} {
		f := newSetupFixture(t)
		if err := f.create(runOptions{noTerminal: true}); err != nil {
			t.Fatal(err)
		}
		prof, err := harness.Named(name)
		if err != nil {
			t.Fatal(err)
		}
		var added []string
		for _, h := range append(slices.Clone(prof.Install), tools[0].Hosts...) {
			if !slices.Contains(f.record().Egress.Allow, h) && !slices.Contains(added, h) {
				added = append(added, h)
			}
		}
		if !slices.Contains(added, "github.com") {
			t.Fatalf("%s installs from %q, without the git secret's host", name, added)
		}
		f.owner(api.MethodEgressAllow, api.EgressParams{VM: "app", Hosts: added})
		f.owner(api.MethodEgressRemove, api.EgressParams{VM: "app", Hosts: added})
		f.wantPending("remotes")
		if err := f.again(runOptions{answer: "y"}); err != nil {
			t.Fatal(err)
		}
		if f.asked != 1 || !slices.Equal(f.record().Egress.Repos, []string{"github.com/o/app"}) {
			t.Errorf("%s: the next run asked %d times, repos %q", name, f.asked, f.record().Egress.Repos)
		}
	}
}

// The first run adds glov's own remote after the question, so a later run
// finds it in the project's config.
func TestGlovsOwnRemoteIsNotOffered(t *testing.T) {
	origin := "[remote \"origin\"]\n\turl = https://github.com/o/app.git\n"
	own := fmt.Sprintf("[remote %q]\n\turl = %s:/mnt/c/src/app\n", project.Remote("app"), project.Host("app"))
	for _, c := range []struct {
		config string
		repos  []string
	}{{origin + own, []string{"github.com/o/app"}}, {own, nil}} {
		f := newSetupFixture(t)
		if err := f.create(runOptions{unanswered: true}); err != nil {
			t.Fatal(err)
		}
		f.wantPending("remotes")
		if err := os.WriteFile(filepath.Join(f.root, ".git", "config"), []byte(c.config), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := f.again(runOptions{answer: "y"}); err != nil {
			t.Fatal(err)
		}
		if got := f.record().Egress.Repos; f.asked != len(c.repos) || !slices.Equal(got, c.repos) || strings.Contains(f.said.String(), "glov-app") {
			t.Errorf("asked %d times, repos %q, said %q", f.asked, got, f.said.String())
		}
		f.wantPending()
	}
}
