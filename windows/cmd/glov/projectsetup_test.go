package main

import (
	"context"
	"encoding/json/v2"
	"errors"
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
	return f.setup(o).create(f.t.Context(), api.CreateParams{
		VM: "app", Isolated: true, Harnesses: []string{"claude"}, Project: &api.Project{Path: f.root, Sync: api.SyncLive},
		Shares: []share.Share{
			{Name: harness.SessionsShare, HostPath: `C:\glov\sessions\app`, Mode: share.Live, Guest: harness.SessionsGuestPath},
			{Name: project.ShareName, HostPath: `C:\src\app`, Mode: share.Live, Exclude: []string{"/.git"}},
			{Name: project.GitShareName, HostPath: `C:\src\main\.git`, Mode: share.Live, GitDirs: []string{""}},
		},
	}, project.SetupSteps("claude", true))
}

// again is a later run.
func (f *setupFixture) again(o runOptions) error {
	f.t.Helper()
	var info api.VMInfo
	if err := f.c.Call(f.t.Context(), api.MethodVMStatus, api.VMParams{VM: "app"}, &info); err != nil {
		f.t.Fatal(err)
	}
	return f.setup(o).resume(f.t.Context(), info)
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
	if whole.asked != 1 || calls != 10 || strings.Contains(whole.said.String(), "finishing") {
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
