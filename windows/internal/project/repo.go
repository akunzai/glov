package project

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Repo is the project's repository on the host: git run in it, reaching the
// repository of the project in VM's guest over SSH. Nothing of the guest's
// runs here: fetches run no hooks of the guest's and copy no config.
type Repo struct {
	Dir, VM string
	// Limit bounds a fetch from the guest; 0 is a default.
	Limit time.Duration
	// SSH is GIT_SSH_COMMAND, if set.
	SSH string
	// Log gets warnings and progress, without a line end.
	Log func(line string)
}

// GuestRun runs argv in the guest as "system" or "user", and returns its exit
// code and output.
type GuestRun func(ctx context.Context, as string, argv []string) (code int, out string, err error)

// guestUser is the guest's user who owns the project there.
const guestUser = "glov"

func (r *Repo) say(format string, args ...any) { r.Log(plain(fmt.Sprintf(format, args...))) }

// plain drops all control and format characters but line ends and tabs from
// text that can quote the guest's, such as a commit's subject or author: it
// must not drive the terminal.
func plain(s string) string {
	return strings.Map(func(c rune) rune {
		if c != '\n' && c != '\t' && unicode.In(c, unicode.Cc, unicode.Cf) {
			return -1
		}
		return c
	}, s)
}

// git runs git in the repository and returns its trimmed output.
func (r *Repo) git(args ...string) (string, error) { return r.gitWithin(0, args...) }

// gitWithin is git that is ended after limit, if there is one.
func (r *Repo) gitWithin(limit time.Duration, args ...string) (string, error) {
	ctx := context.Background()
	if limit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", r.Dir}, args...)...)
	cmd.WaitDelay = time.Second // git's ssh holds its stderr
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if r.SSH != "" {
		cmd.Env = append(cmd.Env, "GIT_SSH_COMMAND="+r.SSH+" -o ConnectTimeout=20 -o ServerAliveInterval=15")
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	run := cmd.Run
	if limit > 0 {
		run = func() error { return runTree(cmd) }
	}
	if err := run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", errors.New("git not found: install Git for Windows")
		}
		msg := strings.TrimSpace(stderr.String())
		if ctx.Err() != nil {
			msg = fmt.Sprintf("the guest did not finish within %s", limit)
		}
		if msg == "" {
			msg = err.Error()
		}
		return strings.TrimSpace(stdout.String()), fmt.Errorf("git %s: %s", command(args), plain(msg))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// command is the git command that args run, after options of git's own.
func command(args []string) string {
	for len(args) > 2 && args[0] == "-c" {
		args = args[2:]
	}
	return args[0]
}

// fetchGuest fetches from the guest, whose branches land only under
// refs/remotes/glov-<vm>/*. It does not follow the guest's .gitmodules into
// submodule fetches.
func (r *Repo) fetchGuest() error {
	fetch := func() error {
		_, err := r.gitWithin(r.fetchLimit(), "fetch", "-q", "--no-recurse-submodules", "--no-prune", Remote(r.VM))
		return err
	}
	started := time.Now()
	err := fetch()
	// Not after the limit: whoever waits for this waited long enough.
	if err != nil && time.Since(started) < r.fetchLimit() && r.moveReplaced() {
		err = fetch()
	}
	return err
}

// fetchLimit is how long a guest may take over a fetch, which glov vm stop
// waits for.
func (r *Repo) fetchLimit() time.Duration {
	if r.Limit > 0 {
		return r.Limit
	}
	return 5 * time.Minute
}

// moveReplaced renames the fetched branches the guest no longer has whose
// names keep git from fetching others: feature, once it is feature/x. They
// stay, as they may hold the only copy of commits that were not landed.
func (r *Repo) moveReplaced() (moved bool) {
	remote := Remote(r.VM)
	prefix := "refs/remotes/" + remote + "/"
	listed, err := r.gitWithin(r.fetchLimit(), "ls-remote", "--heads", remote)
	if err != nil {
		return false
	}
	heads := map[string]bool{}
	for line := range strings.Lines(listed) {
		if _, ref, ok := strings.Cut(strings.TrimSpace(line), "\trefs/heads/"); ok {
			heads[ref] = true
		}
	}
	have, err := r.git("for-each-ref", "--format=%(objectname) %(refname)", prefix)
	if err != nil {
		return false
	}
	for line := range strings.Lines(have) {
		id, ref, _ := strings.Cut(strings.TrimSpace(line), " ")
		branch := strings.TrimPrefix(ref, prefix)
		blocks := false
		for h := range heads {
			blocks = blocks || strings.HasPrefix(h, branch+"/") || strings.HasPrefix(branch, h+"/")
		}
		if heads[branch] || !blocks || len(id) < 7 {
			continue
		}
		kept := strings.ReplaceAll(branch, "/", "-") + "-glov-replaced-" + id[:7]
		if _, err := r.git("update-ref", prefix+kept, id); err != nil {
			continue
		}
		if _, err := r.git("update-ref", "-d", ref, id); err != nil {
			continue
		}
		moved = true
		r.say("the guest replaced its branch %s with others; what was fetched of it is now %s/%s", branch, remote, kept)
	}
	return moved
}

// pushGuest pushes branch ref to the guest, without this PC's pre-push
// hooks: they are for its forges (git-lfs's would try to upload to the guest).
// Nor its submodules, whatever the owner's git config says: they have no such
// remote.
func (r *Repo) pushGuest(ref string, options ...string) error {
	// Nor signed or with push options: the guest's git takes neither.
	args := append([]string{"-c", "push.pushOption=", "push", "-q", "--no-verify", "--no-signed", "--no-recurse-submodules"}, options...)
	_, err := r.git(append(args, Remote(r.VM), ref+":"+ref)...)
	return err
}

// RemoteURLs are the URLs of the repository's remotes other than glov's.
func (r *Repo) RemoteURLs() []string {
	out, _ := r.git("config", "--get-regexp", `^remote\..*\.url$`)
	var urls []string
	for _, line := range strings.Split(out, "\n") {
		key, url, ok := strings.Cut(line, " ")
		if ok && !strings.HasPrefix(key, "remote.glov-") {
			urls = append(urls, url)
		}
	}
	return urls
}

// Branch is the checked-out branch, "" for a detached HEAD.
func (r *Repo) Branch() string {
	// Whole: git writes the short one longer when a tag has it too.
	ref, _ := r.git("symbolic-ref", "-q", "HEAD")
	branch, _ := strings.CutPrefix(ref, "refs/heads/")
	return branch
}

// ConfigTrue reports whether the git setting key is on.
func (r *Repo) ConfigTrue(key string) bool {
	v, _ := r.git("config", "--type=bool", "--get", key)
	return v == "true"
}

// guestRepoScript makes $1 the guest's repository of the project as the
// guest user: a new repository takes pushes to its checked-out branch
// ($2) into the working tree. It commits as the owner ($3, $4), unsigned:
// the owner's key stays on Windows. $5 is the host's origin, if any, $6 its
// object format, if not git's default. The host may be a shallow clone.
const guestRepoScript = `set -e
cd "$1"
if [ ! -e .git ]; then
	git init -q ${6:+"--object-format=$6"}
	git config receive.denyCurrentBranch updateInstead
	git symbolic-ref HEAD "refs/heads/$2"
fi
git config receive.shallowUpdate true
git config user.name "$3"
git config user.email "$4"
git config commit.gpgsign false
git config tag.gpgsign false
if [ -n "$5" ]; then
	git remote set-url origin "$5" 2>/dev/null || git remote add origin "$5"
fi
`

// Connect sets up the guest's repository at guest and the project's remote
// glov-<vm>.
func (r *Repo) Connect(ctx context.Context, guest string, run GuestRun) error {
	if code, out, err := run(ctx, "system", []string{"install", "-d", "-o", guestUser, "-g", guestUser, guest}); err != nil {
		return err
	} else if code != 0 {
		return fmt.Errorf("making %s in the guest exited %d: %s", guest, code, plain(strings.TrimSpace(out)))
	}
	branch := cmp.Or(r.Branch(), "main")
	name, _ := r.git("config", "user.name")
	email, _ := r.git("config", "user.email")
	// A sign-in written into the URL stays here: the guest gets the forge's
	// placeholder through glov secret instead.
	origin, _ := r.git("config", "--get", "remote.origin.url")
	origin = WithoutCredentials(origin)
	format, _ := r.git("rev-parse", "--show-object-format")
	if format == "sha1" {
		format = ""
	}
	if code, out, err := run(ctx, "user", []string{"/bin/sh", "-c", guestRepoScript, "sh", guest, branch, name, email, origin, format}); err != nil {
		return err
	} else if code != 0 {
		return fmt.Errorf("setting up the guest's repository exited %d: %s", code, plain(strings.TrimSpace(out)))
	}

	remote, url := Remote(r.VM), Host(r.VM)+":"+guest
	if got, err := r.git("remote", "get-url", remote); err != nil {
		if _, err := r.git("remote", "add", remote, url); err != nil {
			return err
		}
		r.say("added the remote %s (%s) to %s", remote, url, r.Dir)
	} else if got != url {
		if _, err := r.git("remote", "set-url", remote, url); err != nil {
			return err
		}
	}
	// The guest's tags stay out of the project's own.
	if _, err := r.git("config", "remote."+remote+".tagOpt", "--no-tags"); err != nil {
		return err
	}
	// A branch the guest deleted may be the only copy of its commits here,
	// whatever the owner's fetch.prune says.
	_, err := r.git("config", "remote."+remote+".prune", "false")
	return err
}

// guestBranchScript checks the guest's repository ($1) out on branch $2,
// unless it is there already.
const guestBranchScript = `cd "$1" || exit 1
[ "$(git symbolic-ref --short -q HEAD)" = "$2" ] && exit 0
git checkout -q "$2"
`

// Push sends the current branch to the guest and checks it out there, and
// returns the branch ("" for a detached HEAD). It fetches first and pushes
// only what the guest's branch lacks: a guest ahead keeps its commits, and
// one whose branch went another way, or with changes not committed, keeps
// its state and glov says so. It never forces.
func (r *Repo) Push(ctx context.Context, guest string, run GuestRun) string {
	branch := r.Branch()
	if branch == "" {
		r.say("warning: HEAD is detached on Windows; nothing pushed to the guest")
		return ""
	}
	// A push moves the guest's working tree (updateInstead), and a checkout
	// switches it: not under a harness at work.
	if code, busy, err := run(ctx, "user", []string{"/bin/sh", "-c", GuestBusyScript, "sh", guest}); err == nil && code == 0 {
		program := cmp.Or(strings.TrimSpace(busy), "a program")
		r.say("not pushed: %s runs in %s in the guest, whose tree stays as it is; end it (exit the harness, or detach and close what runs there), then run again to push %s", program, guest, branch)
		return branch
	}
	if status, err := r.git("status", "--porcelain"); err == nil && status != "" {
		r.say("warning: %d changes not committed stay on Windows; the guest gets only commits", len(strings.Split(status, "\n")))
	}
	remote := Remote(r.VM)
	if err := r.fetchGuest(); err != nil {
		r.say("warning: fetching from the guest failed: %v", err)
	}
	ref, theirs := "refs/heads/"+branch, "refs/remotes/"+remote+"/"+branch
	if _, err := r.git("rev-parse", "--verify", "-q", theirs); err == nil {
		if _, err := r.git("merge-base", "--is-ancestor", ref, theirs); err == nil {
			// The guest has all of it, and maybe more: nothing to send.
			return r.checkout(ctx, guest, branch, run)
		}
		if _, err := r.git("merge-base", "--is-ancestor", theirs, ref); err != nil {
			r.say("warning: %s and %s/%s have diverged; the guest keeps its own (git log %s...%s/%s)", branch, remote, branch, branch, remote, branch)
			return r.checkout(ctx, guest, branch, run)
		}
	}
	if err := r.pushGuest(ref); err != nil {
		r.say("warning: %s was not pushed to the guest, which keeps its own state: %v", branch, err)
		return branch
	}
	r.say("pushed %s to the guest", branch)
	return r.checkout(ctx, guest, branch, run)
}

// checkout puts the guest's repository on branch, unless changes not
// committed there keep it where it is.
func (r *Repo) checkout(ctx context.Context, guest, branch string, run GuestRun) string {
	if code, out, err := run(ctx, "user", []string{"/bin/sh", "-c", guestBranchScript, "sh", guest, branch}); err != nil || code != 0 {
		r.say("warning: the guest stays on its own branch, not %s: %s", branch, strings.TrimSpace(out))
	}
	return branch
}

// Fetch brings the guest's branches back as refs/remotes/glov-<vm>/* and
// says how far the guest's branch is ahead of the local one. It runs no
// hooks and copies no config: nothing of the guest's runs on Windows.
func (r *Repo) Fetch(branch string) bool {
	remote := Remote(r.VM)
	if err := r.fetchGuest(); err != nil {
		r.say("warning: fetching from the guest failed: %v", err)
		return false
	}
	if branch == "" {
		return true
	}
	if n, err := r.git("rev-list", "--count", "refs/heads/"+branch+"..refs/remotes/"+remote+"/"+branch); err == nil && n != "0" {
		commits := "commits"
		if n == "1" {
			commits = "commit"
		}
		r.say("%s/%s is %s %s ahead of %s; review with git log %s..%s/%s", remote, branch, n, commits, branch, branch, remote, branch)
	}
	return true
}

// landRef keeps, while glov vm land is under way, the guest's commit it
// lands: refs/glov-land/<vm>/<branch>. Fetches leave it alone, and the push
// back expects the guest's branch there still. landBase keeps the local
// branch as it was before: once the owner finished a stopped cherry-pick
// the branch is past it, and if they aborted it, it is there.
func (r *Repo) landRef(branch string) string { return "refs/glov-land/" + r.VM + "/" + branch }
func (r *Repo) landBase(branch string) string {
	return "refs/glov-land/" + r.VM + "/" + branch + ".base"
}

// landedRef is the guest's commit last landed whose push back the guest
// refused, having committed since: the next land takes only what follows
// it, since a commit whose conflict the owner resolved differs from the
// guest's. landedTip is the local branch then: one that lost it since, as
// after a git reset, may lack what was landed.
func (r *Repo) landedRef(branch string) string {
	return "refs/glov-land/" + r.VM + "/" + branch + ".landed"
}
func (r *Repo) landedTip(branch string) string { return r.landedRef(branch) + ".tip" }

// Land is glov vm land: the guest's new commits on branch (the current
// one by default) made again on the local branch, after the owner reviewed
// them, so they are the owner's commits, signed as the owner signs; then
// the branch goes back to the guest, which may push it and open a pull
// request with the signatures intact. confirm gets the question and the
// guest's commit it is about, and its error ends the land with nothing
// changed. The commit is "" when the question is whether the guest may lose
// commits, which having reviewed them does not answer.
func (r *Repo) Land(branch string, confirm func(question, commit string) error) error {
	vm, current := r.VM, r.Branch()
	if branch == "" {
		branch = current
	}
	if branch == "" || branch != current {
		return fmt.Errorf("check %s out in %s first: glov vm land makes the guest's commits again on the checked-out branch", cmp.Or(branch, "a branch"), r.Dir)
	}
	if r.pickInProgress() {
		return fmt.Errorf("a cherry-pick is under way in %s: resolve it and git cherry-pick --continue (or --abort), then glov vm land %s again", r.Dir, vm)
	}
	remote := Remote(r.VM)
	// Whole, as git takes a tag of the same name first.
	ours, theirs, pending := "refs/heads/"+branch, "refs/remotes/"+remote+"/"+branch, r.landRef(branch)

	// A land that stopped at a conflict, now finished: only the push back
	// is left. The guest loses a commit that was not landed only if the
	// owner says so; with none landed (an abort, or commits made again in
	// another way), the land starts anew otherwise.
	if sha, err := r.git("rev-parse", "--verify", "-q", pending); err == nil {
		base, _ := r.git("rev-parse", "--verify", "-q", r.landBase(branch))
		tip, _ := r.git("rev-parse", "HEAD")
		if _, err := r.git("merge-base", "--is-ancestor", base, tip); err == nil && base != "" {
			some, missing, err := r.landed(base, sha, r.landLimit(branch, sha))
			if err != nil {
				return err
			}
			if len(missing) == 0 {
				return r.pushBack(branch, sha)
			}
			r.say("the land that stopped left out %s of %s/%s:\n%s", count(len(missing), "commit"), remote, branch, r.describe(missing))
			err = confirm(fmt.Sprintf("give the guest your %s without %s? [y/N] ", branch, them(len(missing))), "")
			if err == nil {
				return r.pushBack(branch, sha)
			}
			if some {
				return fmt.Errorf("%w; to land %s too: git cherry-pick %s, then glov vm land %s", err, them(len(missing)), strings.Join(missing, " "), vm)
			}
		}
		r.git("update-ref", "-d", pending)
		r.git("update-ref", "-d", r.landBase(branch))
	}

	if !r.Fetch("") {
		return fmt.Errorf("fetching from %s failed", vm)
	}
	sha, err := r.git("rev-parse", "--verify", "-q", theirs)
	if err != nil {
		return fmt.Errorf("the guest has no branch %s", branch)
	}
	if heads, err := r.gitWithin(r.fetchLimit(), "ls-remote", remote, ours); err == nil && heads == "" {
		return fmt.Errorf("the guest no longer has a branch %s; what was last fetched of it is %s/%s", branch, remote, branch)
	}
	limit := r.landLimit(branch, sha)
	exclude := "^" + ours
	if limit != "" {
		exclude = "^" + limit
	}
	if merges, _ := r.git("rev-list", "--merges", sha, "^"+ours, exclude); merges != "" {
		return fmt.Errorf("%s/%s has merge commits that %s lacks: land them by hand (git log %s..%s)", remote, branch, branch, branch, theirs)
	}
	picks, err := r.unlanded(ours, sha, limit)
	if err != nil {
		return err
	}
	if len(picks) > 0 {
		// All from the first on: a later one whose content is there already may
		// make again what one before it reverts.
		all, err := r.git("rev-list", "--reverse", "--topo-order", picks[0]+".."+sha, "^"+ours)
		if err != nil {
			return err
		}
		picks = append(picks[:1], strings.Fields(all)...)
	}
	if len(picks) == 0 {
		if _, err := r.git("merge-base", "--is-ancestor", sha, ours); err == nil {
			r.say("%s/%s has nothing %s lacks", remote, branch, branch)
			return nil
		}
		// Landed before, under other hashes: give the guest the local ones. The
		// owner may have taken the same change for another reason, so without
		// asking only right after a land.
		if sha != limit {
			if replaced := r.commits(ours, sha, limit); len(replaced) > 0 {
				r.say("%s has the changes of %s of %s/%s already:\n%s", branch, count(len(replaced), "commit"), remote, branch, r.describe(replaced))
				if err := confirm(fmt.Sprintf("give the guest your %s in place of %s? [y/N] ", branch, them(len(replaced))), sha); err != nil {
					return err
				}
			}
		}
		return r.pushBack(branch, sha)
	}
	if status, _ := r.git("status", "--porcelain", "--untracked-files=no"); status != "" {
		return fmt.Errorf("%s has changes not committed: commit or stash them first", r.Dir)
	}
	r.say("%s/%s has %s for %s:\n%s", remote, branch, count(len(picks), "commit"), branch, r.describe(picks))
	if all := r.commits(ours, sha, limit); len(all) > len(picks) {
		left := slices.DeleteFunc(all, func(c string) bool { return slices.Contains(picks, c) })
		r.say("without %s, whose changes %s has already:\n%s", count(len(left), "commit"), branch, r.describe(left))
	}
	files := r.lfsFiles(ours, sha)
	if len(files) > 0 {
		r.say("with %s (%s), copied from the guest before the commits are made", count(len(files), "LFS file"), mib(lfsSize(files)))
	}
	r.say("review them first: git log -p %s..%s", branch, sha)
	if err := confirm(fmt.Sprintf("make them again on %s as your commits? [y/N] ", branch), sha); err != nil {
		return err
	}
	if err := r.copyLFS(files); err != nil {
		return err
	}
	tip, err := r.git("rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if _, err := r.git("update-ref", r.landBase(branch), tip); err != nil {
		return err
	}
	if _, err := r.git("update-ref", pending, sha); err != nil {
		return err
	}
	// cherry-pick keeps each author, makes the owner the committer and
	// signs as commit.gpgsign says; one already applied is dropped, one that
	// was empty from the start is not.
	if _, err := r.git(append([]string{"cherry-pick", "--allow-empty", "--empty=drop"}, picks...)...); err != nil {
		if r.pickStopped() {
			return fmt.Errorf("%v\nthe cherry-pick stopped: fix that in %s and git cherry-pick --continue (or --abort), then glov vm land %s again to give the guest the branch", err, r.Dir, vm)
		}
		// It could not start a commit, over an untracked file, say: git would
		// refuse the next one.
		r.git("cherry-pick", "--quit")
		r.git("update-ref", "-d", pending)
		r.git("update-ref", "-d", r.landBase(branch))
		return err
	}
	return r.pushBack(branch, sha)
}

// FullCommit reports whether s is a commit's full hash, SHA-1 or SHA-256: a
// shorter one, or a ref, may come to name another commit.
func FullCommit(s string) bool {
	return (len(s) == 40 || len(s) == 64) && strings.Trim(s, "0123456789abcdef") == ""
}

// Reviewed refuses to land the guest's branch at commit unless that is the
// commit the owner reviewed.
func Reviewed(reviewed, commit string) error {
	if reviewed == commit {
		return nil
	}
	return fmt.Errorf("not landed: the guest's branch is at %s, not at the commit you reviewed; see what differs (git log -p %s..%s), then run again with --yes=%s", commit, reviewed, commit, commit)
}

// unlanded are the commits of theirs not on branch, by content, oldest
// first, after limit if set: a commit landed before under another hash is
// not one of them.
func (r *Repo) unlanded(branch, theirs, limit string) ([]string, error) {
	out, err := r.cherry(branch, theirs, limit)
	if err != nil {
		return nil, err
	}
	var picks []string
	for _, line := range strings.Split(out, "\n") {
		if sha, ok := strings.CutPrefix(line, "+ "); ok {
			picks = append(picks, sha)
		}
	}
	return picks, nil
}

// patchIDs prints a line for each commit of the range $2 on the side $1 whose
// change the other side has too, with an ID of that change first.
const patchIDs = `!f() { git rev-list --no-merges --cherry-mark "$1" "$2" | sed -n 's/^=//p' |` +
	` git diff-tree --stdin -p --no-ext-diff --no-textconv --ignore-submodules=none | git patch-id --stable; }; f`

// cherry is git cherry, which marks a commit of theirs "-" when branch has one
// with its content. Unless both made each such change as often, none is taken to
// be there: one was reverted, and maybe made again, on one side only.
func (r *Repo) cherry(branch, theirs, limit string) (string, error) {
	args := []string{"cherry", branch, theirs}
	if limit != "" {
		args = append(args, limit)
	}
	out, err := r.git(args...)
	if err != nil {
		return "", err
	}
	if !strings.Contains(out, "- ") {
		return out, nil
	}
	more := map[string]int{} // of theirs than of branch's, by change
	for side, by := range map[string]int{"--left-only": -1, "--right-only": 1} {
		ids, err := r.git("-c", "alias.glov-patch-ids="+patchIDs, "glov-patch-ids", side, branch+"..."+theirs)
		if err != nil {
			return "", err
		}
		for line := range strings.Lines(ids) {
			id, _, _ := strings.Cut(line, " ")
			more[id] += by
		}
	}
	for _, n := range more {
		if n != 0 {
			return strings.ReplaceAll(out, "- ", "+ "), nil
		}
	}
	return out, nil
}

// landLimit is the commit of the guest's branch at sha up to which it was
// landed before (landedRef), or "".
func (r *Repo) landLimit(branch, sha string) string {
	limit, err := r.git("rev-parse", "--verify", "-q", r.landedRef(branch))
	if err != nil {
		return ""
	}
	if _, err := r.git("merge-base", "--is-ancestor", limit, sha); err != nil {
		return "" // the guest's branch went another way since
	}
	if _, err := r.git("merge-base", "--is-ancestor", r.landedTip(branch), "refs/heads/"+branch); err != nil {
		return "" // the local one did
	}
	return limit
}

// landed compares the guest's commits up to sha with those made since base:
// some reports whether any was landed, missing are the ones that were not.
// A commit is landed when its content is there, or, as resolving a conflict
// changes that, one with its author and author date, which cherry-pick keeps.
func (r *Repo) landed(base, sha, limit string) (some bool, missing []string, err error) {
	const format = "--format=%an%x09%ae%x09%at%x00%s"
	out, err := r.git("log", format, base+"..HEAD")
	if err != nil {
		return false, nil, err
	}
	var made []string
	for line := range strings.Lines(out) {
		made = append(made, strings.TrimSpace(line))
	}
	// take uses up the commit made from the guest's c, if there is one: the
	// one with its subject too, or any of its author and second.
	take := func(c string, subject bool) bool {
		i := slices.IndexFunc(made, func(m string) bool {
			if !subject {
				m, _, _ = strings.Cut(m, "\x00")
				c, _, _ = strings.Cut(c, "\x00")
			}
			return m == c
		})
		if i >= 0 {
			made = slices.Delete(made, i, i+1)
		}
		return i >= 0
	}
	if out, err = r.cherry("HEAD", sha, limit); err != nil {
		return false, nil, err
	}
	type commit struct {
		sha, key string
		there    bool // by content
		done     bool
	}
	var commits []commit
	lines := strings.Fields(out)
	for i := 0; i+1 < len(lines); i += 2 {
		key, err := r.git("log", "-1", format, lines[i+1])
		if err != nil {
			return false, nil, err
		}
		commits = append(commits, commit{sha: lines[i+1], key: strings.TrimSpace(key), there: lines[i] == "-"})
	}
	// The surest matches first, so that a commit does not count for another
	// of the same second.
	for _, subject := range []bool{true, false} {
		for _, there := range []bool{true, false} {
			for i := range commits {
				if c := &commits[i]; !c.done && c.there == there && take(c.key, subject) {
					c.done, some = true, true
				}
			}
		}
	}
	for _, c := range commits {
		if !c.done && !c.there {
			missing = append(missing, c.sha)
		}
	}
	return some, missing, nil
}

// commits are those of theirs that ours lacks, by hash, oldest first, after
// limit if set.
func (r *Repo) commits(ours, theirs, limit string) []string {
	args := []string{"rev-list", "--reverse", "--topo-order", theirs, "^" + ours}
	if limit != "" {
		args = append(args, "^"+limit)
	}
	out, _ := r.git(args...)
	return strings.Fields(out)
}

// describe is a line per commit, with what it changes.
func (r *Repo) describe(commits []string) string {
	log, _ := r.git(append([]string{"log", "--no-walk=unsorted", "--shortstat", "--format=%h %s (%an)"}, commits...)...)
	return indent(strings.ReplaceAll(log, "\n\n", "\n"))
}

// pickInProgress reports a cherry-pick that stopped at a conflict, or whose
// conflict was committed with commits still to pick.
func (r *Repo) pickInProgress() bool {
	todo, err := r.git("rev-parse", "--path-format=absolute", "--git-path", "sequencer/todo")
	if err == nil {
		_, err = os.Stat(todo)
	}
	return err == nil || r.pickStopped()
}

// pickStopped reports a cherry-pick stopped at a conflict.
func (r *Repo) pickStopped() bool {
	_, err := r.git("rev-parse", "--verify", "-q", "CHERRY_PICK_HEAD")
	return err == nil
}

// pushBack gives the guest the local branch, the landed commits in place
// of its own, unless its branch moved on since glov fetched sha.
func (r *Repo) pushBack(branch, sha string) error {
	ref := "refs/heads/" + branch
	err := r.pushGuest(ref, "--force-with-lease="+ref+":"+sha)
	r.git("update-ref", "-d", r.landRef(branch))
	r.git("update-ref", "-d", r.landBase(branch))
	if err != nil {
		r.git("update-ref", r.landedRef(branch), sha)
		r.git("update-ref", r.landedTip(branch), ref)
		return fmt.Errorf("%s is landed here, but the guest did not take it back (it committed since, or has changes not committed): glov vm land %s again lands what it added\n%v", branch, r.VM, err)
	}
	r.git("update-ref", "-d", r.landedRef(branch))
	r.git("update-ref", "-d", r.landedTip(branch))
	r.Fetch("")
	r.say("%s is yours now, here and in %s: the agent may push it and open the pull request (new commits there need another glov vm land)", branch, r.VM)
	return nil
}

// Unlanded is what glov vm delete would lose: a line per guest branch fetched
// with commits that, by content, the local branch of its name (else HEAD)
// lacks, or that cannot be compared.
func (r *Repo) Unlanded() ([]string, error) {
	remote := Remote(r.VM)
	// Whole names: git writes the short one longer when a local branch has it too.
	prefix := "refs/remotes/" + remote + "/"
	refs, err := r.git("for-each-ref", "--format=%(refname)", prefix)
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, full := range strings.Fields(refs) {
		base, ok := strings.CutPrefix(full, prefix)
		if !ok || base == "HEAD" {
			continue // the remote's HEAD names one of its branches
		}
		ref, local := remote+"/"+base, "refs/heads/"+base
		if _, err := r.git("rev-parse", "--verify", "-q", local); err != nil {
			base, local = "HEAD", "HEAD"
		}
		if picks, err := r.unlanded(local, full, ""); err != nil {
			lines = append(lines, fmt.Sprintf("%s: could not be compared with %s", ref, base)) // HEAD has no commit yet, say
		} else if len(picks) > 0 {
			lines = append(lines, fmt.Sprintf("%s: %s %s lacks", ref, count(len(picks), "commit"), base))
		}
	}
	return lines, nil
}

// Forget removes the VM's remote (its remote-tracking branches with it) and
// land state from the project.
func (r *Repo) Forget() {
	r.git("remote", "remove", Remote(r.VM))
	if refs, err := r.git("for-each-ref", "--format=%(refname)", "refs/glov-land/"+r.VM+"/"); err == nil {
		for _, ref := range strings.Fields(refs) {
			r.git("update-ref", "-d", ref)
		}
	}
}

func them(n int) string {
	if n == 1 {
		return "it"
	}
	return "them"
}

// count is n things, in the plural unless one.
func count(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return fmt.Sprintf("%d %ss", n, thing)
}

func indent(s string) string {
	if s == "" {
		return s
	}
	return "  " + strings.ReplaceAll(s, "\n", "\n  ")
}
