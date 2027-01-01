// Package live keeps a live share's two sides in step: the host folder and
// its copy in the guest's own file system. Each round compares, path by path, what each
// side holds now with what both held after the last round (the base): a
// change on one side is carried to the other, and when both changed the
// newer one wins and the conflict is reported. The sides are behind Side, so
// the decisions are tested without a VM.
package live

import (
	"cmp"
	"errors"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
	"time"
)

// State is what a side holds at a path: a directory, a file with its
// SHA-256 and last write time (Unix nanoseconds), or something a sync never
// touches (a link, a junction, a special or unreadable file).
type State struct {
	Dir   bool
	Other bool
	// Held, with Other: something that could not be read this time, as a
	// file while a program holds it without sharing it.
	Held  bool `json:"-"`
	Hash  string
	Mtime int64
	// Index, in the base, is what a git index stages (staged).
	Index string `json:"-"`
}

// same reports whether a and b hold the same thing (nil: nothing).
func same(a, b *State) bool {
	switch {
	case a == nil || b == nil:
		return a == nil && b == nil
	case a.Dir || b.Dir:
		return a.Dir && b.Dir
	}
	return !a.Other && !b.Other && a.Hash == b.Hash
}

// Snapshot is a side's states by path ('/'-separated, relative to the root).
type Snapshot map[string]State

func (s Snapshot) at(p string) *State {
	if st, ok := s[p]; ok {
		return &st
	}
	return nil
}

// Errors a Side reports for one path; the engine tries the path again.
var (
	// ErrConflict: the destination is not what the round saw, so it was
	// left alone (someone changed it meanwhile).
	ErrConflict = errors.New("changed since the round looked at it")
	// ErrChanged: the source changed while it was sent.
	ErrChanged = errors.New("the source changed while it was sent")
	// ErrBusy: git is at work on one side (a *.lock file in its
	// directory), so the path waits; it does not count as a failure.
	ErrBusy = errors.New("git is at work on one side")
	// ErrHeld: the file cannot be read, as while a program holds it without
	// sharing it.
	ErrHeld = errors.New("the file cannot be read; a program may hold it open")
	// ErrName: the path is not one a Windows folder can hold as itself (see
	// checkName), so the host refuses it untouched; it is not retried.
	ErrName = errors.New("not a name a Windows folder can hold as itself")
	// ErrSpelling: the host's folder holds the path's name in another case, or
	// as a short name, and cannot hold both.
	ErrSpelling = errors.New("the Windows folder holds this name spelled another way, and cannot hold both")
	// ErrExcluded: the path, or a directory above it, is one of the
	// share's --exclude paths, which stay out of the sync on both sides, so
	// the host refuses it untouched; it is not retried.
	ErrExcluded = errors.New("excluded from the share")
	// ErrRootMissing: the side has no root folder. Nothing says its files
	// were deleted, so a round stops at it (see Agent.Reroot).
	ErrRootMissing = errors.New("the share's folder does not exist")
)

// Side is one side of a share. Paths are relative to its root. Changes may
// be applied at once or batched: Flush applies what is pending and returns
// what failed, by path.
type Side interface {
	Name() string
	// List returns scope's contents below it, scope itself excluded (all
	// of the root for ""), leaving out excluded paths. The engine takes a
	// path left out for deleted, so a side never leaves out what it could
	// not look at: it is Other and Held (a directory: with whatever it
	// holds; scope itself is then listed too), or the call fails. Stat
	// keeps to the same.
	List(scope string) (Snapshot, error)
	// Stat returns the states of paths; a path absent from the result is
	// absent from the side (excluded ones are left out too).
	Stat(paths []string) (Snapshot, error)
	// Open reads a file whose state was hash.
	Open(p string) (io.ReadCloser, error)
	// Put makes p a file with content r, whose SHA-256 must be hash,
	// replacing expect (a hash, or "" for nothing).
	Put(p string, r io.Reader, hash, expect string) error
	// Remove deletes the file p, which must hold expect.
	Remove(p, expect string) error
	Mkdir(p string) error
	// Rmdir removes the directory p if empty; a non-empty one is kept.
	Rmdir(p string) error
	Flush() map[string]error
}

// Conflict is a path both sides changed since the last round.
type Conflict struct {
	Path string
	// Winner is the side whose version was kept: "host" or "guest".
	Winner string
	Why    string
	// Kept is the branch the other side's version of a branch ref was
	// kept as, on both sides.
	Kept string
}

// Engine runs rounds over two sides. Host wins ties.
type Engine struct {
	Host, Guest Side
	// Base is what both held after the last round; Save persists it.
	Base Snapshot
	// GitDirs are git directories in the share of another name than .git (""
	// for the root), which, like every .git, two sides' git must not change at once: their *.lock files are
	// never copied, and while either side holds one, the rest of that
	// directory waits (ErrBusy). A branch ref both sides changed keeps the
	// loser's as another branch (Conflict.Kept).
	GitDirs []string

	// held are the lock files in GitDirs the last round saw: a round that
	// only looks at changed paths looks at them again, until they go.
	held map[string]bool
	// respelling are the renames the host could not follow yet (respell), from
	// old to new name: a round that only looks at changed paths, and not at
	// these, would take the old name for deleted.
	respelling map[string]string
	// made are the directories made on the host and in the guest whose own
	// watch has yet to name them, and when: what they hold is known.
	made [2]map[string]time.Time
}

// echoWait is how long a watch may take to name a directory a round made;
// named later, it was moved there by someone else.
const echoWait = 5 * time.Second

// maxLooks is how many known directories marked Below a round lists one by
// one; with more it lists the share once, as each list costs about as much.
const maxLooks = 8

// gitLocks are the lock files git holds in its directory's top level
// while it changes the index, HEAD or the refs, which a round that only
// looks at changed paths might not see.
var gitLocks = []string{"index.lock", "HEAD.lock", "packed-refs.lock", "config.lock", "shallow.lock", "ORIG_HEAD.lock"}

// gitDir is the git directory p is in, if any: one of GitDirs, or a .git.
func (e *Engine) gitDir(p string) (string, bool) {
	for _, g := range e.GitDirs {
		if g == "" || p == g || strings.HasPrefix(p, g+"/") {
			return g, true
		}
	}
	// Any other repository in the share, by git's own name for it.
	if p == ".git" || strings.HasPrefix(p, ".git/") {
		return ".git", true
	}
	if i := strings.Index(p+"/", "/.git/"); i >= 0 {
		return p[:i+len("/.git")], true
	}
	return "", false
}

func within(g, p string) string {
	if g == "" {
		return p
	}
	return g + "/" + p
}

// Result is what a round did.
type Result struct {
	ToGuest, ToHost int
	Conflicts       []Conflict
	// Retry are the paths whose change failed this round, with why.
	Retry map[string]error
	// Skipped are paths one side holds something a sync never touches at.
	Skipped []string
	// Locks are the *.lock files in GitDirs, as "<side> <path>", that hold
	// their directory (ErrBusy).
	Locks []string
}

type action struct {
	path string
	// src is the path on from, if not path.
	src      string
	from, to Side
	want     *State // what to make path on to: nil removes it
	have     *State // what to currently holds
	wantBase *State // the base once done
}

// Round reconciles: everything with full; otherwise paths (one marked Below,
// or a directory whose kind differs anywhere, is reconciled with what lies
// below it).
func (e *Engine) Round(full bool, paths []string) (Result, error) {
	if e.Base == nil {
		e.Base = Snapshot{}
	}
	host, guest := Snapshot{}, Snapshot{}
	cands := map[string]bool{}
	if full {
		e.made = [2]map[string]time.Time{}
		var err error
		if host, err = e.Host.List(""); err != nil {
			return Result{}, err
		}
		if guest, err = e.Guest.List(""); err != nil {
			return Result{}, err
		}
		for p := range e.Base {
			cands[p] = true
		}
	} else {
		paths, below := belowPaths(paths)
		for from, to := range e.respelling {
			paths = append(paths, from, to)
		}
		paths = cleanPaths(paths)
		if err := e.stat(paths, host, guest); err != nil {
			return Result{}, err
		}
		looks := 0
		for p := range below {
			for _, made := range e.made {
				if at, ok := made[p]; ok {
					delete(made, p)
					if time.Since(at) < echoWait {
						delete(below, p)
					}
				}
			}
			if below[p] && allDirs(host.at(p), guest.at(p), e.Base.at(p)) {
				looks++
			}
		}
		if looks > maxLooks {
			return e.Round(true, nil)
		}
		last := ""
		for _, p := range paths {
			cands[p] = true
			h, g, b := host.at(p), guest.at(p), e.Base.at(p)
			if !anyDir(h, g, b) || allDirs(h, g, b) && !below[p] {
				continue
			}
			if last != "" && strings.HasPrefix(p, last+"/") {
				continue // paths are sorted: listed with last
			}
			last = p
			if err := e.subtree(p, host, guest, cands); err != nil {
				return Result{}, err
			}
		}
	}
	var unsettled error
	// Not before both were read: sync.apply makes a missing root, which would
	// pass for a share whose files were all deleted.
	if s, ok := e.Guest.(interface{ Settle() error }); ok && (full || len(cands) > 0) {
		// The round goes on without: a deletion may be what gives a full
		// guest disk room again.
		unsettled = s.Settle()
	}
	var res Result
	busy, locks, err := e.busyGitDirs(full, cands, host, guest)
	if err != nil {
		return Result{}, err
	}
	if err := e.respell(host, guest, cands, busy); err != nil {
		return Result{}, err
	}
	for p := range host {
		cands[p] = true
	}
	for p := range guest {
		cands[p] = true
	}
	res.Locks = locks
	var acts []action
	pruned := map[string]bool{}
	for _, p := range slices.Sorted(maps.Keys(cands)) {
		if gd, ok := e.gitDir(p); ok {
			if strings.HasSuffix(p, ".lock") {
				continue // git's own, for the side that holds it
			}
			if busy[gd] {
				if res.Retry == nil {
					res.Retry = map[string]error{}
				}
				res.Retry[p] = ErrBusy
				continue
			}
		}
		blocked := func(is func(State) bool) bool { return covered(host, p, is) || covered(guest, p, is) }
		if blocked(isHeld) {
			if res.Retry == nil {
				res.Retry = map[string]error{}
			}
			res.Retry[p] = ErrHeld
			continue
		}
		h, g, b := host.at(p), guest.at(p), e.Base.at(p)
		if blocked(isOther) {
			res.Skipped = append(res.Skipped, p)
			continue
		}
		if same(h, g) {
			if unsettled != nil && !same(h, b) {
				if res.Retry == nil {
					res.Retry = map[string]error{}
				}
				res.Retry[p] = unsettled
				continue
			}
			e.setBase(p, h)
			continue
		}
		if g == nil && h != nil {
			keep, err := e.keepWorktree(p, host, guest, pruned)
			if err != nil {
				return Result{}, err
			}
			if keep {
				acts = append(acts, action{path: p, from: e.Host, to: e.Guest, want: h, wantBase: h})
				continue
			}
		}
		hostChanged, guestChanged := !same(h, b), !same(g, b)
		toGuest := !guestChanged
		if hostChanged && guestChanged {
			hostChanged, guestChanged = e.indexChanged(p, h, g, b)
			toGuest = !guestChanged
		}
		if hostChanged && guestChanged {
			c := Conflict{Path: p}
			toGuest, c.Why = hostWins(h, g)
			c.Winner = "guest"
			if toGuest {
				c.Winner = "host"
			}
			if kept, a := e.keepBranch(p, h, g, toGuest); kept != "" {
				c.Kept = kept
				acts = append(acts, a...)
			}
			res.Conflicts = append(res.Conflicts, c)
		}
		if toGuest {
			acts = append(acts, action{path: p, from: e.Host, to: e.Guest, want: h, have: g, wantBase: h})
		} else {
			acts = append(acts, action{path: p, from: e.Guest, to: e.Host, want: g, have: h, wantBase: g})
		}
	}
	if err := e.keptHave(acts, host, guest); err != nil {
		return Result{}, err
	}
	for p, err := range e.run(acts) {
		if res.Retry == nil {
			res.Retry = map[string]error{}
		}
		res.Retry[p] = err
	}
	for _, a := range acts {
		if res.Retry[a.path] != nil {
			continue
		}
		if a.to == e.Guest {
			res.ToGuest++
		} else {
			res.ToHost++
		}
	}
	return res, nil
}

func isHeld(st State) bool  { return st.Held }
func isOther(st State) bool { return st.Other }

// covered reports whether p, or something above it, is what is says. Below
// what could not be read (Held) p is unknown, not absent; below a link (Other)
// it is out of the sync, and the other side's copy stays as it is.
func covered(s Snapshot, p string, is func(State) bool) bool {
	// Not path.Dir, which stays at "/": a hostile guest names what it likes.
	for {
		if st := s.at(p); st != nil && is(*st) {
			return true
		}
		i := strings.LastIndexByte(p, '/')
		if i < 0 {
			return false
		}
		p = p[:i]
	}
}

// worktreeFiles are what git needs of a worktree and deletes only with it.
var worktreeFiles = []string{"gitdir", "commondir", "HEAD", "index", "logs/HEAD"}

// keepWorktree reports whether p, which the guest does not have, is data of
// one of the host's worktrees that the guest deleted. The guest's git does
// not find the worktree at its Windows path, so a git worktree prune there
// deletes the data of all of them, shared or not: the guest gets it back.
// A worktree the guest made names its path in the guest, and may go. pruned
// remembers the worktrees looked at in this round.
func (e *Engine) keepWorktree(p string, host, guest Snapshot, pruned map[string]bool) (bool, error) {
	gd, ok := e.gitDir(p)
	if !ok {
		return false, nil
	}
	top := within(gd, "worktrees")
	if p != top && !strings.HasPrefix(p, top+"/") {
		return false, nil
	}
	if gd != "" { // the whole repository deleted or moved takes them along
		gone, seen := pruned[gd]
		if !seen {
			// Half deleted too: git takes it for no repository without these.
			needs := []string{gd, within(gd, "HEAD"), within(gd, "objects"), within(gd, "refs")}
			if err := e.stat(needs, host, guest); err != nil {
				return false, err
			}
			gone = !covered(guest, gd, isHeld) && slices.ContainsFunc(needs, func(n string) bool {
				return host.at(n) != nil && guest.at(n) == nil && !covered(guest, n, isHeld)
			})
			pruned[gd] = gone
		}
		if gone {
			return false, nil
		}
	}
	if p == top {
		return true, nil // git needs no empty one gone
	}
	rest, ok := strings.CutPrefix(p, top+"/")
	if !ok {
		return false, nil
	}
	name, file, _ := strings.Cut(rest, "/")
	dir := top + "/" + name
	gone, seen := pruned[dir]
	if !seen {
		if err := e.stat([]string{dir + "/gitdir"}, host, guest); err != nil {
			return false, err
		}
		gone = guest.at(dir+"/gitdir") == nil
		pruned[dir] = gone
	}
	if !gone && !slices.Contains(worktreeFiles, file) {
		return false, nil
	}
	if covered(host, dir+"/gitdir", isHeld) {
		return true, nil // unknown whose: a deletion can wait
	}
	if st := host.at(dir + "/gitdir"); st == nil || st.Dir || st.Other {
		return false, nil
	}
	r, err := e.Host.Open(dir + "/gitdir")
	if err != nil {
		return true, nil // unknown whose: a deletion can wait
	}
	defer r.Close()
	first := make([]byte, 1)
	if _, err := io.ReadFull(r, first); err != nil {
		return true, nil
	}
	return first[0] != '/', nil
}

// busyGitDirs are the git directories with a *.lock file on either side, and
// those files.
func (e *Engine) busyGitDirs(full bool, cands map[string]bool, host, guest Snapshot) (map[string]bool, []string, error) {
	if !full {
		dirs := map[string]bool{}
		for _, g := range e.GitDirs {
			dirs[g] = true
		}
		for p := range cands {
			if g, ok := e.gitDir(p); ok {
				dirs[g] = true
			}
		}
		paths := slices.Collect(maps.Keys(e.held))
		for g := range dirs {
			for _, l := range gitLocks {
				paths = append(paths, within(g, l))
			}
		}
		if len(paths) > 0 {
			if err := e.stat(paths, host, guest); err != nil {
				return nil, nil, err
			}
		}
	}
	busy, held := map[string]bool{}, map[string]bool{}
	var locks []string
	for _, s := range []struct {
		name string
		snap Snapshot
	}{{"host", host}, {"guest", guest}} {
		for p, st := range s.snap {
			if g, ok := e.gitDir(p); ok && !st.Dir && strings.HasSuffix(p, ".lock") {
				busy[g], held[p] = true, true
				locks = append(locks, s.name+" "+p)
			}
		}
	}
	slices.Sort(locks)
	e.held = held
	return busy, locks, nil
}

// keepBranch, for a branch ref (refs/heads/...) both sides changed, keeps
// the losing side's as <branch>-glov-conflict-<side> on both sides, so no
// commits are lost: it returns that branch and the actions making it.
func (e *Engine) keepBranch(p string, h, g *State, hostWon bool) (string, []action) {
	gd, ok := e.gitDir(p)
	if !ok || h == nil || g == nil || h.Dir || g.Dir || h.Other || g.Other {
		return "", nil
	}
	branch, ok := strings.CutPrefix(p, within(gd, "refs/heads/"))
	if !ok {
		return "", nil
	}
	loser, side, st := e.Guest, "guest", g
	if !hostWon {
		loser, side, st = e.Host, "host", h
	}
	kept := p + "-glov-conflict-" + side
	// These come before the action replacing p, so they read the loser's
	// p first.
	return branch + "-glov-conflict-" + side, []action{
		{path: kept, src: p, from: loser, to: e.Host, want: st, wantBase: st},
		{path: kept, src: p, from: loser, to: e.Guest, want: st, wantBase: st},
	}
}

// keptHave fills in what the branches keepBranch makes hold now: a
// conflict kept before has made them already.
func (e *Engine) keptHave(acts []action, host, guest Snapshot) error {
	var paths []string
	for _, a := range acts {
		if a.src != "" {
			paths = append(paths, a.path)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	if err := e.stat(paths, host, guest); err != nil {
		return err
	}
	for i, a := range acts {
		if a.src == "" {
			continue
		}
		if a.to == e.Host {
			acts[i].have = host.at(a.path)
		} else {
			acts[i].have = guest.at(a.path)
		}
	}
	return nil
}

// hostWins decides a conflict: a change beats a deletion, a directory beats
// a file, otherwise the newer file wins, the host on a tie.
func hostWins(h, g *State) (bool, string) {
	switch {
	case h == nil:
		return false, "deleted on the host, changed in the guest"
	case g == nil:
		return true, "changed on the host, deleted in the guest"
	case h.Dir != g.Dir:
		return h.Dir, "a directory on one side, a file on the other"
	case g.Mtime > h.Mtime:
		return false, "changed on both sides; the guest's is newer"
	}
	return true, "changed on both sides; the host's is newer"
}

func (e *Engine) setBase(p string, st *State) {
	if st == nil {
		delete(e.Base, p)
		return
	}
	e.Base[p] = State{Dir: st.Dir, Hash: st.Hash, Index: e.stagedBase(p, st)}
}

func (e *Engine) stat(paths []string, host, guest Snapshot) error {
	h, err := e.Host.Stat(paths)
	if err != nil {
		return err
	}
	g, err := e.Guest.Stat(paths)
	if err != nil {
		return err
	}
	for p, st := range h {
		host[p] = st
	}
	for p, st := range g {
		guest[p] = st
	}
	return nil
}

// subtree adds what lies below the directory p on either side or in the base.
func (e *Engine) subtree(p string, host, guest Snapshot, cands map[string]bool) error {
	for _, s := range []struct {
		side Side
		snap Snapshot
	}{{e.Host, host}, {e.Guest, guest}} {
		if st := s.snap.at(p); st == nil || !st.Dir {
			continue
		}
		list, err := s.side.List(p)
		if err != nil {
			return err
		}
		for q, st := range list {
			s.snap[q] = st
		}
	}
	for q := range e.Base {
		if strings.HasPrefix(q, p+"/") {
			cands[q] = true
		}
	}
	return nil
}

// run carries out acts: file removals, then directories removed deepest
// first, made shallowest first, then files written. It returns what failed.
func (e *Engine) run(acts []action) map[string]error {
	kind := func(a action) int {
		switch {
		case a.want == nil && (a.have == nil || !a.have.Dir):
			return 0
		case a.want == nil:
			return 1
		case a.want.Dir:
			return 2
		}
		return 3
	}
	slices.SortStableFunc(acts, func(a, b action) int {
		if c := cmp.Compare(kind(a), kind(b)); c != 0 {
			return c
		}
		if kind(a) == 1 { // deepest first
			return cmp.Compare(strings.Count(b.path, "/"), strings.Count(a.path, "/"))
		}
		return cmp.Compare(strings.Count(a.path, "/"), strings.Count(b.path, "/"))
	})
	failed := map[string]error{}
	reader, _ := e.Guest.(interface{ Read(p string) })
	for _, a := range acts {
		if err := e.do(a); err != nil {
			failed[a.path] = err
			continue
		}
		if a.want != nil && a.want.Dir {
			i := 0
			if a.to == e.Guest {
				i = 1
			}
			if e.made[i] == nil {
				e.made[i] = map[string]time.Time{}
			}
			e.made[i][a.path] = time.Now()
		}
		if a.to != e.Guest && reader != nil {
			reader.Read(a.path)
		}
	}
	for _, s := range []Side{e.Host, e.Guest} {
		for p, err := range s.Flush() {
			failed[p] = err
		}
	}
	kept := e.keptDirs(acts, failed)
	for _, a := range acts {
		if failed[a.path] == nil && !kept[a.path] {
			e.setBase(a.path, a.wantBase)
		}
	}
	return failed
}

// keptDirs are the directories acts removed that are still there, for the
// excluded files in them. They stay in the base as deleted on the other side
// only: without that, the next full round would make them there again.
func (e *Engine) keptDirs(acts []action, failed map[string]error) map[string]bool {
	kept := map[string]bool{}
	for _, inGuest := range []bool{false, true} {
		side := e.Host
		if inGuest {
			side = e.Guest
		}
		var removed []string
		for _, a := range acts {
			if (a.to == e.Guest) == inGuest && a.want == nil && a.have != nil && a.have.Dir && failed[a.path] == nil {
				removed = append(removed, a.path)
			}
		}
		if len(removed) == 0 {
			continue
		}
		left, err := side.Stat(removed)
		for _, p := range removed {
			if st := left.at(p); err != nil || st != nil && (st.Dir || st.Held) {
				kept[p] = true
			}
		}
	}
	return kept
}

func (e *Engine) do(a action) error {
	expect := ""
	if a.have != nil && !a.have.Dir {
		expect = a.have.Hash
	}
	switch {
	case a.want == nil && a.have != nil && a.have.Dir:
		return a.to.Rmdir(a.path)
	case a.want == nil:
		return a.to.Remove(a.path, expect)
	case a.want.Dir:
		if a.have != nil && !a.have.Dir {
			if err := a.to.Remove(a.path, expect); err != nil {
				return err
			}
		}
		return a.to.Mkdir(a.path)
	}
	if a.have != nil && a.have.Dir {
		if err := a.to.Rmdir(a.path); err != nil {
			return err
		}
	}
	r, err := a.from.Open(cmp.Or(a.src, a.path))
	if err != nil {
		return err
	}
	defer r.Close()
	return a.to.Put(a.path, r, a.want.Hash, expect)
}

func anyDir(s ...*State) bool {
	return slices.ContainsFunc(s, func(st *State) bool { return st != nil && st.Dir })
}

func allDirs(s ...*State) bool {
	return !slices.ContainsFunc(s, func(st *State) bool { return st == nil || !st.Dir })
}

// Below is the path of a directory that was made or moved there, for Round:
// what it holds may all be different, and the watch names only the directory.
func Below(p string) string { return p + "/" }

// belowPaths is paths without Below, and those that had it.
func belowPaths(paths []string) ([]string, map[string]bool) {
	out, below := make([]string, 0, len(paths)), map[string]bool{}
	for _, p := range paths {
		if d, ok := strings.CutSuffix(p, "/"); ok {
			p = d
			below[p] = true
		}
		out = append(out, p)
	}
	return out, below
}

func cleanPaths(paths []string) []string {
	var out []string
	for _, p := range paths {
		if p = path.Clean(p); p != "." && p != "" && !strings.HasPrefix(p, "../") && p != ".." {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
