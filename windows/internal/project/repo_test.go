package project

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// pair is a project's repository and, as the remote glov-t, the guest's in
// another folder: a path in place of the SSH host.
type pair struct {
	*testing.T
	*Repo
	guest string
	// busy is the program at work in the guest's tree, if any.
	busy string
	log  []string
}

// TestMain keeps the user's git settings out of the tests.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "glov-project")
	if err != nil {
		panic(err)
	}
	config := filepath.Join(dir, "gitconfig")
	text := "[user]\n\tname = Owner\n\temail = owner@example.com\n[core]\n\tautocrlf = false\n[protocol \"file\"]\n\tallow = always\n[init]\n\tdefaultBranch = main\n"
	if err := os.WriteFile(config, []byte(text), 0o600); err != nil {
		panic(err)
	}
	os.Setenv("GIT_CONFIG_GLOBAL", config)
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func newPair(t *testing.T) *pair {
	t.Helper()
	p := &pair{T: t, guest: filepath.ToSlash(t.TempDir())}
	p.Repo = &Repo{Dir: t.TempDir(), VM: "t", Log: func(line string) { p.log = append(p.log, line) }}
	p.in(p.Dir, "init", "-q")
	p.commit(p.Dir, "a.txt", "one\n")
	if code, out, err := p.run(t.Context(), "user", []string{"/bin/sh", "-c", guestRepoScript, "sh", p.guest, "main", "Owner", "owner@example.com", ""}); err != nil || code != 0 {
		t.Fatalf("the guest's repository: %d, %s, %v", code, out, err)
	}
	p.in(p.Dir, "remote", "add", "glov-t", p.guest)
	return p
}

// run is a GuestRun that runs the guest's scripts here, in the shell git
// brings: Windows has no /bin/sh of its own.
func (p *pair) run(ctx context.Context, _ string, argv []string) (int, string, error) {
	if slices.Contains(argv, GuestBusyScript) {
		if p.busy == "" {
			return 1, "", nil
		}
		return 0, p.busy + "\n", nil
	}
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", `alias.guest=!f() { "$@"; }; f`, "guest"}, argv...)...)
	cmd.Dir = filepath.Dir(p.guest)
	out, err := cmd.CombinedOutput()
	if e, ok := errors.AsType[*exec.ExitError](err); ok {
		return e.ExitCode(), string(out), nil
	}
	return 0, string(out), err
}

// in runs git in dir.
func (p *pair) in(dir string, args ...string) string {
	p.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		p.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (p *pair) write(dir, file, text string) {
	p.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o600); err != nil {
		p.Fatal(err)
	}
}

func (p *pair) read(dir, file string) string {
	b, _ := os.ReadFile(filepath.Join(dir, file))
	return string(b)
}

// commit commits file in dir as the agent.
func (p *pair) commit(dir, file, text string) {
	p.Helper()
	p.write(dir, file, text)
	p.in(dir, "add", file)
	p.in(dir, "-c", "user.name=agent", "-c", "user.email=agent@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", file)
}

func (p *pair) push() string {
	p.log = nil
	return p.Push(p.Context(), p.guest, p.run)
}

// guestCommits pushes the branch to the guest and commits files there.
func (p *pair) guestCommits(files ...string) {
	p.Helper()
	p.push()
	for _, f := range files {
		p.commit(p.guest, f, f+"\n")
	}
}

func (p *pair) said(want string) {
	p.Helper()
	if text := strings.Join(p.log, "\n"); !strings.Contains(text, want) {
		p.Errorf("said %q, want %q", text, want)
	}
}

func (p *pair) landRefs() string {
	return p.in(p.Dir, "for-each-ref", "--format=%(refname)", "refs/glov-land/")
}

// refused checks that a land fails with want in its error.
func (p *pair) refused(err error, want string) {
	p.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		p.Errorf("land = %v, want %q", err, want)
	}
}

func agree(string, string) error { return nil }

// unasked is the confirm of a land that has nothing to ask.
func (p *pair) unasked(q, _ string) error {
	p.Errorf("asked %q", q)
	return errors.New("not landed")
}

func TestTheBranchGoesToTheGuestAndItsCommitsComeBack(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	if got := p.push(); got != "main" {
		t.Errorf("Push = %q", got)
	}
	p.said("pushed main to the guest")
	if got := p.read(p.guest, "a.txt"); got != "one\n" {
		t.Errorf("the guest's a.txt = %q", got)
	}
	p.commit(p.guest, "b.txt", "two\n")
	if !p.Fetch("main") {
		t.Error("Fetch failed")
	}
	p.said("glov-t/main is 1 commit ahead of main; review with git log main..glov-t/main")
	if got := p.in(p.Dir, "log", "-1", "--format=%s", "glov-t/main"); got != "b.txt" {
		t.Errorf("fetched %q", got)
	}
	if got := p.read(p.Dir, "b.txt"); got != "" {
		t.Error("the guest's commit landed on the local branch")
	}
}

func TestConnectMakesTheGuestsRepositoryAndTheRemote(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.in(p.Dir, "remote", "set-url", "glov-t", "elsewhere")
	p.in(p.Dir, "remote", "add", "origin", "https://me:hunter2@example.com/a/b.git")
	run := func(ctx context.Context, as string, argv []string) (int, string, error) {
		if argv[0] == "install" { // it makes the folder, which is there
			if as != "system" {
				t.Errorf("install as %s", as)
			}
			return 0, "", nil
		}
		return p.run(ctx, as, argv)
	}
	if err := p.Connect(t.Context(), p.guest, run); err != nil {
		t.Fatal(err)
	}
	if got, want := p.in(p.Dir, "remote", "get-url", "glov-t"), "glov-t:"+p.guest; got != want {
		t.Errorf("remote = %q, want %q", got, want)
	}
	if got := p.in(p.guest, "remote", "get-url", "origin"); got != "https://example.com/a/b.git" {
		t.Errorf("the guest's origin = %q", got)
	}
	if got := p.RemoteURLs(); len(got) != 1 || !strings.Contains(got[0], "example.com") {
		t.Errorf("RemoteURLs = %q", got)
	}
}

func TestAGuestAheadOrDivergedKeepsItsOwn(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.guestCommits("b.txt")
	ahead := p.in(p.guest, "rev-parse", "HEAD")
	if got := p.push(); got != "main" || len(p.log) != 0 {
		t.Errorf("Push = %q, said %q", got, p.log)
	}
	p.commit(p.Dir, "c.txt", "three\n")
	p.push()
	p.said("main and glov-t/main have diverged; the guest keeps its own")
	if got := p.in(p.guest, "rev-parse", "HEAD"); got != ahead {
		t.Errorf("the guest moved to %s", got)
	}
}

func TestUncommittedChangesStayAndADetachedHeadSendsNothing(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.write(p.Dir, "a.txt", "dirty\n")
	p.push()
	p.said("not committed stay on Windows")
	if got := p.read(p.guest, "a.txt"); got != "one\n" {
		t.Errorf("the guest's a.txt = %q", got)
	}
	p.in(p.Dir, "checkout", "-q", "--detach")
	if got := p.push(); got != "" {
		t.Errorf("Push = %q", got)
	}
	p.said("HEAD is detached on Windows; nothing pushed")
}

func TestNoPushWhileAProgramWorksInTheGuestsTree(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.push()
	p.commit(p.Dir, "b.txt", "b\n")
	before := p.in(p.guest, "rev-parse", "HEAD")
	p.busy = "claude"
	p.push()
	p.said("not pushed: claude runs in " + p.guest)
	if got := p.in(p.guest, "rev-parse", "HEAD"); got != before {
		t.Error("the guest's tree moved")
	}
	p.busy = ""
	p.push()
	if got := p.in(p.guest, "rev-parse", "HEAD"); got != p.in(p.Dir, "rev-parse", "main") {
		t.Error("not pushed once the program ended")
	}
}

func TestPushesToTheGuestSkipThePrePushHook(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	hooks := filepath.Join(p.Dir, ".git", "hooks")
	if err := os.MkdirAll(hooks, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "pre-push"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	p.push()
	p.said("pushed main to the guest")
	p.commit(p.guest, "b.txt", "b\n")
	if err := p.Land("", agree); err != nil {
		t.Errorf("land = %v", err)
	}
}

func TestFetchesFromTheGuestLeaveSubmodulesAlone(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	sub := t.TempDir()
	p.in(sub, "init", "-q")
	p.commit(sub, "s.txt", "s\n")
	p.in(p.Dir, "submodule", "--quiet", "add", filepath.ToSlash(sub), "sub")
	p.in(p.Dir, "commit", "-q", "-m", "add sub")
	p.push()

	// The guest moves the submodule to a commit the host does not have.
	p.in(p.guest, "update-index", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",sub")
	p.in(p.guest, "commit", "-q", "-m", "move sub")

	p.in(p.Dir, "config", "fetch.recurseSubmodules", "true")
	p.in(filepath.Join(p.Dir, "sub"), "remote", "set-url", "origin", filepath.ToSlash(filepath.Join(sub, "gone")))
	if !p.Fetch("") {
		t.Errorf("the fetch went into the submodule: %q", p.log)
	}
}

func TestGitNeverPromptsInTheTerminal(t *testing.T) {
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	p := newPair(t)
	p.in(p.Dir, "config", "alias.prompt", `!echo "$GIT_TERMINAL_PROMPT"`)
	for _, ssh := range []string{"", "ssh"} {
		p.SSH = ssh
		if got, err := p.git("prompt"); err != nil || got != "0" {
			t.Errorf("GIT_TERMINAL_PROMPT = %q, %v with GIT_SSH_COMMAND %q, want 0", got, err, ssh)
		}
	}
}

func TestLandMakesTheGuestsCommitsTheOwnersSignedAndGivesTheBranchBack(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.guestCommits("b.txt", "c.txt")
	keygen, err := exec.LookPath("ssh-keygen")
	if err == nil {
		key := filepath.Join(t.TempDir(), "signing")
		if out, err := exec.Command(keygen, "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v: %s", err, out)
		}
		p.in(p.Dir, "config", "gpg.format", "ssh")
		p.in(p.Dir, "config", "gpg.ssh.program", filepath.ToSlash(keygen))
		p.in(p.Dir, "config", "user.signingkey", filepath.ToSlash(key))
		p.in(p.Dir, "config", "commit.gpgsign", "true")
	}
	asked, about, tip := "", "", p.in(p.guest, "rev-parse", "HEAD")
	if err := p.Land("", func(q, commit string) error { asked, about = q, commit; return nil }); err != nil {
		t.Fatal(err)
	}
	if about != tip {
		t.Errorf("asked about %s, want %s", about, tip)
	}
	if asked != "make them again on main as your commits? [y/N] " {
		t.Errorf("asked %q", asked)
	}
	p.said("glov-t/main has 2 commits for main:")
	if n := strings.Count(strings.Join(p.log, "\n"), "(agent)\n   1 file changed"); n != 2 {
		t.Errorf("%d commits listed with their changes: %q", n, p.log)
	}
	p.said("review them first: git log -p main.." + tip)
	p.said("main is yours now, here and in t")
	if got := p.in(p.Dir, "log", "-2", "--format=%s|%an|%cn", "main"); got != "c.txt|agent|Owner\nb.txt|agent|Owner" {
		t.Errorf("landed %q", got)
	}
	if keygen != "" && !strings.Contains(p.in(p.Dir, "cat-file", "commit", "main"), "gpgsig -----BEGIN SSH SIGNATURE-----") {
		t.Error("the landed commit is not signed")
	}
	if got := p.in(p.guest, "rev-parse", "HEAD"); got != p.in(p.Dir, "rev-parse", "main") || p.read(p.guest, "c.txt") != "c.txt\n" {
		t.Error("the guest did not get the branch back")
	}
	if got := p.landRefs(); got != "" {
		t.Errorf("left %q", got)
	}
	p.log = nil
	if err := p.Land("", p.unasked); err != nil {
		t.Error(err)
	}
	p.said("glov-t/main has nothing main lacks")
}

func TestARefusedLandChangesNothing(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.guestCommits("b.txt")
	before := p.in(p.Dir, "rev-parse", "main")
	p.refused(p.Land("", func(string, string) error { return errors.New("not landed") }), "not landed")
	p.refused(p.Land("other", p.unasked), "check other out in "+p.Dir+" first")
	p.write(p.Dir, "a.txt", "dirty\n")
	p.refused(p.Land("", p.unasked), "has changes not committed")
	if got := p.in(p.Dir, "rev-parse", "main"); got != before || p.landRefs() != "" {
		t.Errorf("main is at %s, land state %q", got, p.landRefs())
	}
}

func TestAConflictStopsAndTheNextLandOnlyGivesTheBranchBack(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.push()
	p.commit(p.guest, "a.txt", "guest\n")
	p.commit(p.Dir, "a.txt", "host\n")
	p.refused(p.Land("", agree), "the cherry-pick stopped: fix that in "+p.Dir)
	p.refused(p.Land("", p.unasked), "a cherry-pick is under way")
	p.write(p.Dir, "a.txt", "both\n")
	p.in(p.Dir, "add", "a.txt")
	p.in(p.Dir, "-c", "core.editor=true", "cherry-pick", "--continue")
	if err := p.Land("", p.unasked); err != nil {
		t.Fatal(err)
	}
	p.said("main is yours now")
	if got := p.read(p.guest, "a.txt"); got != "both\n" || p.landRefs() != "" {
		t.Errorf("the guest's a.txt = %q, land state %q", got, p.landRefs())
	}
}

// conflicted is a land of three guest commits, the second of which stopped.
func conflicted(t *testing.T) *pair {
	p := newPair(t)
	p.push()
	p.commit(p.guest, "b.txt", "b\n")
	p.commit(p.guest, "a.txt", "guest\n")
	p.commit(p.guest, "c.txt", "c\n")
	p.commit(p.Dir, "a.txt", "host\n")
	p.refused(p.Land("", agree), "the cherry-pick stopped")
	return p
}

// Work of the owner's own on the branch does not finish an aborted land.
func TestAnAbortedLandAsksAgainAfterACommitOfTheOwners(t *testing.T) {
	t.Parallel()
	p := conflicted(t)
	p.in(p.Dir, "cherry-pick", "--abort")
	p.write(p.Dir, "own.txt", "own\n")
	p.in(p.Dir, "add", "own.txt")
	p.in(p.Dir, "commit", "-q", "-m", "own")
	before := p.in(p.guest, "rev-parse", "main")
	var asked []string
	p.refused(p.Land("", func(q, _ string) error { asked = append(asked, q); return errors.New("not landed") }), "not landed")
	if len(asked) != 2 || !strings.Contains(asked[0], "without them") || !strings.Contains(asked[1], "make them again on main") {
		t.Errorf("asked %q", asked)
	}
	if got := p.in(p.guest, "rev-parse", "main"); got != before || p.landRefs() != "" {
		t.Errorf("the guest's main moved: %v, land state %q", got != before, p.landRefs())
	}
}

func TestASkippedCommitIsNamedBeforeTheGuestLosesIt(t *testing.T) {
	t.Parallel()
	p := conflicted(t)
	p.in(p.Dir, "cherry-pick", "--skip")
	before, asked, about := p.in(p.guest, "rev-parse", "main"), "", "-"
	p.log = nil
	p.refused(p.Land("", func(q, c string) error { asked, about = q, c; return errors.New("not landed") }), "not landed; to land it too: git cherry-pick ")
	p.said("left out 1 commit of glov-t/main")
	p.said(" a.txt (agent)")
	if !strings.Contains(asked, "without it") || about != "" || p.in(p.guest, "rev-parse", "main") != before {
		t.Errorf("asked %q about %q", asked, about)
	}
	if err := p.Land("", agree); err != nil {
		t.Fatal(err)
	}
	if got := p.in(p.guest, "log", "--format=%s", "-2"); got != "c.txt\nb.txt" || p.read(p.guest, "a.txt") != "host\n" || p.landRefs() != "" {
		t.Errorf("the guest has %q, land state %q", got, p.landRefs())
	}
}

// The only commit, skipped or made again as the owner's own: the owner can
// say that the guest is to have the branch as it is.
func TestALandWhoseCommitsAreNotRecognisedCanEnd(t *testing.T) {
	t.Parallel()
	for _, own := range []bool{false, true} {
		p := newPair(t)
		p.push()
		p.commit(p.guest, "a.txt", "guest\n")
		p.commit(p.Dir, "a.txt", "host\n")
		p.refused(p.Land("", agree), "the cherry-pick stopped")
		if own {
			p.write(p.Dir, "a.txt", "both\n")
			p.in(p.Dir, "commit", "-q", "-a", "--reset-author", "-m", "mine")
		} else {
			p.in(p.Dir, "cherry-pick", "--skip")
		}
		if err := p.Land("", func(q, _ string) error {
			if !strings.Contains(q, "without it") {
				return errors.New(q)
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
		if p.in(p.guest, "rev-parse", "main") != p.in(p.Dir, "rev-parse", "main") || p.landRefs() != "" {
			t.Errorf("own %v: the guest did not get main, land state %q", own, p.landRefs())
		}
	}
}

func TestAGuestThatCommittedMeanwhileKeepsItsBranch(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.guestCommits("b.txt")
	p.refused(p.Land("", func(string, string) error { p.commit(p.guest, "c.txt", "c\n"); return nil }),
		"main is landed here, but the guest did not take it back")
	if got := p.landRefs(); got != "refs/glov-land/t/main.landed\nrefs/glov-land/t/main.landed.tip" {
		t.Errorf("land state %q", got)
	}
	p.log = nil
	if err := p.Land("", agree); err != nil {
		t.Fatal(err)
	}
	p.said("glov-t/main has 1 commit for main:")
	if got := p.in(p.Dir, "log", "--format=%s", "main"); got != "c.txt\nb.txt\na.txt" || p.landRefs() != "" {
		t.Errorf("main has %q, land state %q", got, p.landRefs())
	}
}

func TestMergeCommitsFromTheGuestAreLandedByHand(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.push()
	p.in(p.guest, "checkout", "-q", "-b", "side")
	p.commit(p.guest, "b.txt", "b\n")
	p.in(p.guest, "checkout", "-q", "main")
	p.commit(p.guest, "c.txt", "c\n")
	p.in(p.guest, "merge", "-q", "--no-edit", "side")
	p.refused(p.Land("", p.unasked), "glov-t/main has merge commits that main lacks: land them by hand")
}

func TestUnlandedAreTheGuestsCommitsNoLocalBranchHas(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	unlanded := func(want ...string) {
		t.Helper()
		if got, err := p.Unlanded(); err != nil || !slices.Equal(got, want) {
			t.Errorf("Unlanded = %q, %v, want %q", got, err, want)
		}
	}
	unlanded() // nothing fetched yet
	p.guestCommits("b.txt", "c.txt")
	p.in(p.guest, "checkout", "-q", "-b", "side")
	p.commit(p.guest, "d.txt", "d\n")
	p.Fetch("")
	unlanded("glov-t/main: 2 commits main lacks", "glov-t/side: 3 commits HEAD lacks")
	p.in(p.guest, "checkout", "-q", "main")
	if err := p.Land("", agree); err != nil {
		t.Fatal(err)
	}
	unlanded("glov-t/side: 1 commit HEAD lacks")
}

func TestCommitsThatCannotBeComparedAreNotCalledLanded(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.guestCommits("b.txt")
	p.Fetch("")
	p.in(p.Dir, "checkout", "-q", "--orphan", "empty")
	p.in(p.Dir, "branch", "-q", "-D", "main")
	if got, err := p.Unlanded(); err != nil || len(got) != 1 || !strings.Contains(got[0], "glov-t/main: could not be compared") {
		t.Errorf("Unlanded = %q, %v", got, err)
	}
	p.Dir += "/moved"
	if got, err := p.Unlanded(); err == nil {
		t.Errorf("Unlanded of a folder that is gone = %q", got)
	}
}

func TestForgetRemovesTheRemoteAndTheLandState(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.guestCommits("b.txt")
	p.Fetch("")
	p.in(p.Dir, "update-ref", "refs/glov-land/t/main.landed", "HEAD")
	p.Forget()
	if got := p.in(p.Dir, "remote") + p.in(p.Dir, "for-each-ref", "refs/remotes/", "refs/glov-land/"); got != "" {
		t.Errorf("left %q", got)
	}
}

func TestTheGuestsTextIsShownPlain(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.push()
	p.write(p.guest, "c.txt", "c\n")
	p.in(p.guest, "add", "c.txt")
	p.in(p.guest, "-c", "user.name=a\x1b[2Jgent", "-c", "user.email=a@example.com", "commit", "-q", "-m", "ok\x1b[1A\u202e\rdone")
	if err := p.Land("", agree); err != nil {
		t.Fatal(err)
	}
	p.said("ok[1Adone")
	if text := strings.Join(p.log, "\n"); strings.ContainsAny(text, "\x1b\r\u202e") {
		t.Errorf("said %q", text)
	}
}

func TestAReviewLandsOnlyTheCommitReviewed(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.guestCommits("b.txt")
	reviewed, before := p.in(p.guest, "rev-parse", "HEAD"), p.in(p.Dir, "rev-parse", "main")
	yes := func(commit string) func(string, string) error {
		return func(_, now string) error { return Reviewed(commit, now) }
	}
	p.commit(p.guest, "c.txt", "c\n")
	now := p.in(p.guest, "rev-parse", "HEAD")
	p.refused(p.Land("", yes(reviewed)), "run again with --yes="+now)
	if got := p.in(p.Dir, "rev-parse", "main"); got != before || p.landRefs() != "" {
		t.Errorf("main is at %s, land state %q", got, p.landRefs())
	}
	if err := p.Land("", yes(now)); err != nil {
		t.Error(err)
	}
}

func TestABranchTheGuestDeletedStaysWhateverTheOwnerPrunes(t *testing.T) {
	p := newPair(t)
	p.in(p.Dir, "config", "fetch.prune", "true")
	p.in(p.guest, "fetch", "-q", filepath.ToSlash(p.Dir), "main")
	p.in(p.guest, "branch", "feature", "FETCH_HEAD")
	p.Fetch("")
	p.in(p.guest, "branch", "-D", "feature")
	if !p.Fetch("") || p.in(p.Dir, "for-each-ref", "refs/remotes/glov-t/feature") == "" {
		t.Errorf("the fetched branch is gone: %v", p.log)
	}
}

func TestABranchReplacedByOnesBelowItIsKeptAside(t *testing.T) {
	p := newPair(t)
	p.in(p.guest, "fetch", "-q", filepath.ToSlash(p.Dir), "main")
	p.in(p.guest, "branch", "feature", "FETCH_HEAD")
	if !p.Fetch("") {
		t.Fatalf("fetch: %v", p.log)
	}
	p.in(p.guest, "branch", "-D", "feature")
	p.in(p.guest, "branch", "feature/x", "FETCH_HEAD")
	if !p.Fetch("") {
		t.Fatalf("fetch after the guest replaced a branch: %v", p.log)
	}
	refs := p.in(p.Dir, "for-each-ref", "--format=%(refname)", "refs/remotes/glov-t/")
	if !strings.Contains(refs, "refs/remotes/glov-t/feature/x") || !strings.Contains(refs, "refs/remotes/glov-t/feature-glov-replaced-") {
		t.Errorf("refs: %s", refs)
	}
}

func TestAFetchEndsWithAGuestThatDoesNotAnswer(t *testing.T) {
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip("no sleep")
	}
	p := newPair(t)
	p.in(p.Dir, "remote", "set-url", "glov-t", "silent:/repo")
	p.SSH, p.Limit = "sleep 30; :", 300*time.Millisecond
	started := time.Now()
	if p.Fetch("") || time.Since(started) > 15*time.Second {
		t.Errorf("fetched, or took %s: %v", time.Since(started), p.log)
	}
}

func TestATagNamedAsTheBranchChangesNothing(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.in(p.Dir, "tag", "main")
	p.commit(p.Dir, "m.txt", "m\n")
	p.guestCommits("b.txt")
	p.said("pushed main to the guest")
	p.Fetch("main")
	p.said("glov-t/main is 1 commit ahead of main")
	if err := p.Land("main", agree); err != nil {
		t.Fatal(err)
	}
	p.said("has 1 commit for main")
	p.log = nil
	if err := p.Land("", agree); err != nil {
		t.Fatal(err)
	}
	p.said("has nothing main lacks")
}

func TestUnlandedSeesABranchWhoseNameALocalOneHasToo(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.guestCommits("b.txt")
	p.Fetch("")
	p.in(p.Dir, "branch", "glov-t/main", "main")
	if got, err := p.Unlanded(); err != nil || !slices.Equal(got, []string{"glov-t/main: 1 commit main lacks"}) {
		t.Errorf("Unlanded = %q, %v", got, err)
	}
}

// A submodule's commit that is on none of its remotes fails a push that checks.
func TestPushesToTheGuestLeaveSubmodulesAlone(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	sub := t.TempDir()
	p.in(sub, "init", "-q")
	p.commit(sub, "s.txt", "s\n")
	p.in(p.Dir, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", filepath.ToSlash(sub), "sub")
	p.commit(filepath.Join(p.Dir, "sub"), "t.txt", "t\n")
	p.in(p.Dir, "add", "sub")
	p.commit(p.Dir, "b.txt", "two\n") // with the submodule's new commit
	p.in(p.Dir, "config", "push.recurseSubmodules", "check")
	p.push()
	p.said("pushed main to the guest")
}

// The owner undid a land that the guest had not taken back.
func TestALandAfterAResetAsksForTheCommitsAgain(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.guestCommits("b.txt", "c.txt")
	p.write(p.guest, "a.txt", "dirty\n")
	p.refused(p.Land("", agree), "the guest did not take it back")
	p.in(p.Dir, "reset", "-q", "--hard", "HEAD~2")
	p.in(p.guest, "checkout", "-q", "a.txt")
	before := p.in(p.guest, "rev-parse", "main")
	p.log = nil
	asked := false
	p.Land("", func(string, string) error { asked = true; return errors.New("no") })
	p.said("glov-t/main has 2 commits for main:")
	if !asked || p.in(p.guest, "rev-parse", "main") != before {
		t.Errorf("asked %v, guest at %s", asked, p.in(p.guest, "log", "--oneline", "main"))
	}
	if err := p.Land("", agree); err != nil {
		t.Fatal(err)
	}
	if got := p.read(p.Dir, "c.txt"); got == "" || p.landRefs() != "" {
		t.Errorf("c.txt %q, land state %q", got, p.landRefs())
	}
}

func TestACommitRevertedAndMadeAgainLandsWhole(t *testing.T) {
	t.Parallel()
	again := func(p *pair) {
		p.Helper()
		for range 2 {
			p.in(p.guest, "-c", "user.name=agent", "-c", "user.email=agent@example.com", "revert", "--no-edit", "HEAD")
		}
		if err := p.Land("", agree); err != nil {
			p.Fatal(err)
		}
		for _, dir := range []string{p.Dir, p.guest} {
			if _, err := os.Stat(filepath.Join(dir, "b.txt")); err != nil {
				p.Error(err)
			}
		}
	}
	picked := newPair(t)
	picked.guestCommits("b.txt")
	picked.Fetch("")
	picked.commit(picked.Dir, "own.txt", "own\n")
	picked.in(picked.Dir, "cherry-pick", "glov-t/main")
	again(picked)

	refused := newPair(t)
	refused.guestCommits("b.txt")
	refused.write(refused.guest, "a.txt", "dirty\n")
	refused.refused(refused.Land("", agree), "the guest did not take it back")
	refused.in(refused.guest, "checkout", "-q", "a.txt")
	again(refused)
}

func TestAnEmptyCommitLands(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.guestCommits()
	p.in(p.guest, "commit", "-q", "--allow-empty", "-m", "trigger CI")
	p.commit(p.guest, "b.txt", "b\n")
	if err := p.Land("", agree); err != nil {
		t.Fatal(err)
	}
	if got := p.in(p.Dir, "log", "--format=%s", "main"); got != "b.txt\ntrigger CI\na.txt" {
		t.Errorf("main has %q", got)
	}
}

func TestAPushToTheGuestNeedsNothingItsGitLacks(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.in(p.Dir, "config", "push.pushOption", "ci.skip")
	p.in(p.Dir, "config", "push.gpgSign", "true")
	p.push()
	p.said("pushed main to the guest")
}

func TestAShallowOrSHA256ProjectReachesTheGuest(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.commit(p.Dir, "b.txt", "b\n")
	shallow := filepath.Join(t.TempDir(), "shallow")
	p.in(p.Dir, "clone", "-q", "--depth", "1", "file://"+filepath.ToSlash(p.Dir), shallow)
	sha256 := t.TempDir()
	p.in(sha256, "init", "-q", "-b", "main", "--object-format=sha256")
	p.commit(sha256, "b.txt", "b\n")
	for _, dir := range []string{shallow, sha256} {
		p.Dir, p.guest = dir, filepath.ToSlash(t.TempDir())
		if err := p.Connect(t.Context(), p.guest, func(ctx context.Context, as string, argv []string) (int, string, error) {
			if as == "system" {
				return 0, "", nil
			}
			return p.run(ctx, as, argv)
		}); err != nil {
			t.Fatal(err)
		}
		p.in(dir, "remote", "set-url", "glov-t", p.guest)
		p.guestCommits("c.txt")
		p.said("pushed main to the guest")
		if err := p.Land("", agree); err != nil {
			t.Error(err)
		}
	}
}

// The first was landed, with its revert, and a later commit by hand.
func TestACommitMadeAgainAfterItsRevertWasLandedIsNotLost(t *testing.T) {
	t.Parallel()
	for _, later := range []bool{false, true} {
		p := newPair(t)
		revert := func() {
			p.in(p.guest, "-c", "user.name=agent", "-c", "user.email=agent@example.com", "revert", "--no-edit", "HEAD")
		}
		p.guestCommits("b.txt")
		revert()
		p.write(p.guest, "a.txt", "dirty\n")
		p.refused(p.Land("", agree), "the guest did not take it back")
		p.in(p.guest, "checkout", "-q", "a.txt")
		revert()
		if later {
			p.commit(p.guest, "c.txt", "c\n")
		}
		p.Fetch("")
		if later {
			p.in(p.Dir, "cherry-pick", "glov-t/main")
		}
		if lines, err := p.Unlanded(); err != nil || len(lines) != 1 {
			t.Errorf("Unlanded = %q, %v", lines, err)
		}
		if err := p.Land("", agree); err != nil {
			t.Fatal(err)
		}
		if p.read(p.Dir, "b.txt") == "" || p.read(p.guest, "b.txt") == "" {
			t.Errorf("later %v: b.txt is gone", later)
		}
	}
}

func TestALandAnUntrackedFileStoppedCanGoOn(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.guestCommits("b.txt", "c.txt", "d.txt")
	p.write(p.Dir, "c.txt", "mine\n")
	p.refused(p.Land("", agree), "overwritten")
	os.Remove(filepath.Join(p.Dir, "c.txt"))
	if err := p.Land("", agree); err != nil {
		t.Fatal(err)
	}
	if got := p.in(p.Dir, "log", "--format=%s", "main"); got != "d.txt\nc.txt\nb.txt\na.txt" {
		t.Errorf("main has %q", got)
	}
}

func TestAConflictCommittedByHandLeavesTheRestToPick(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.guestCommits()
	p.commit(p.guest, "a.txt", "guest\n")
	p.commit(p.guest, "b.txt", "b\n")
	p.commit(p.guest, "c.txt", "c\n")
	p.commit(p.Dir, "a.txt", "owner\n")
	p.refused(p.Land("", agree), "the cherry-pick stopped")
	p.write(p.Dir, "a.txt", "both\n")
	p.in(p.Dir, "add", "a.txt")
	p.in(p.Dir, "commit", "-q", "--no-edit")
	p.refused(p.Land("", agree), "a cherry-pick is under way")
	p.in(p.Dir, "cherry-pick", "--continue")
	if err := p.Land("", p.unasked); err != nil {
		t.Fatal(err)
	}
}

func TestABranchTheGuestRenamedIsNotLanded(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.guestCommits("b.txt")
	p.Fetch("")
	p.in(p.guest, "branch", "-m", "feature")
	p.refused(p.Land("", agree), "no longer has a branch main")
}

// The owner undid and redid what the guest then undid, or another change than
// the one the guest made again.
func TestAGuestsChangeIsNotTakenForAnotherOfTheOwners(t *testing.T) {
	t.Parallel()
	for _, other := range []bool{false, true} {
		p := newPair(t)
		revert := func(dir, commit string) {
			p.in(dir, "-c", "user.name=agent", "-c", "user.email=agent@example.com", "revert", "--no-edit", commit)
		}
		p.guestCommits("q.txt")
		if other {
			revert(p.guest, "HEAD")
			p.commit(p.guest, "w.txt", "w\n")
		}
		p.write(p.guest, "a.txt", "dirty\n")
		p.refused(p.Land("", agree), "the guest did not take it back")
		p.in(p.guest, "checkout", "-q", "a.txt")
		revert(p.Dir, "HEAD")
		revert(p.Dir, "HEAD")
		if other {
			revert(p.guest, "HEAD~1")
		} else {
			revert(p.guest, "HEAD")
		}
		p.log = nil
		if err := p.Land("", agree); err != nil {
			t.Fatal(err)
		}
		p.said("has 1 commit for main")
		for _, dir := range []string{p.Dir, p.guest} {
			if _, err := os.Stat(filepath.Join(dir, "q.txt")); (err == nil) != other {
				t.Errorf("other %v: q.txt: %v", other, err)
			}
		}
	}
}

func TestTheGuestsCommitsAreReplacedOnlyAfterAsking(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.guestCommits("b.txt")
	p.Fetch("")
	p.commit(p.Dir, "own.txt", "own\n")
	p.in(p.Dir, "cherry-pick", "glov-t/main")
	before := p.in(p.guest, "rev-parse", "main")
	p.refused(p.Land("", func(q, _ string) error { return errors.New(q) }), "give the guest your main in place of it?")
	if got := p.in(p.guest, "rev-parse", "main"); got != before {
		t.Errorf("the guest is at %s", got)
	}
	p.commit(p.guest, "c.txt", "c\n")
	p.log = nil
	if err := p.Land("", agree); err != nil {
		t.Fatal(err)
	}
	p.said("has 1 commit for main")
	p.said("without 1 commit, whose changes main has already")
}

// git's own comparison sees no change at all in either.
func TestAnotherCommitOfAnIgnoredSubmoduleIsAnotherChange(t *testing.T) {
	t.Parallel()
	p := newPair(t)
	p.write(p.Dir, ".gitmodules", "[submodule \"sub\"]\n\tpath = sub\n\turl = ../sub\n\tignore = all\n")
	p.in(p.Dir, "add", ".gitmodules")
	bump := func(dir, to string) {
		p.in(dir, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat(to, 40)+",sub")
		p.in(dir, "-c", "user.name=agent", "-c", "user.email=agent@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "sub "+to)
	}
	bump(p.Dir, "1")
	p.guestCommits()
	bump(p.guest, "2")
	bump(p.Dir, "3")
	p.Fetch("")
	if got, err := p.Unlanded(); err != nil || !slices.Equal(got, []string{"glov-t/main: 1 commit main lacks"}) {
		t.Errorf("Unlanded = %q, %v", got, err)
	}
}
