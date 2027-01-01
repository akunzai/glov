package live

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func sum(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

// memSide is a side in memory: files by path (content, mtime), directories.
type memSide struct {
	name    string
	files   map[string]string
	mtimes  map[string]int64
	dirs    map[string]bool
	other   map[string]bool
	held    map[string]bool
	hidden  map[string]bool // excluded files, in no list
	noRoot  bool
	fail    map[string]error // what the next change of a path fails with
	pending map[string]error
	ops     []string
}

func newSide(name string) *memSide {
	return &memSide{name: name, files: map[string]string{}, mtimes: map[string]int64{}, dirs: map[string]bool{},
		other: map[string]bool{}, held: map[string]bool{}, fail: map[string]error{}, pending: map[string]error{}}
}

func (m *memSide) Name() string { return m.name }

func (m *memSide) state(p string) (State, bool) {
	switch {
	case m.held[p]:
		return State{Other: true, Held: true}, true
	case m.other[p]:
		return State{Other: true}, true
	case m.dirs[p]:
		return State{Dir: true}, true
	}
	c, ok := m.files[p]
	return State{Hash: sum(c), Mtime: m.mtimes[p]}, ok
}

func (m *memSide) List(scope string) (Snapshot, error) {
	if m.noRoot {
		return nil, ErrRootMissing
	}
	out := Snapshot{}
	all := slices.Concat(slices.Collect(maps.Keys(m.files)), slices.Collect(maps.Keys(m.dirs)), slices.Collect(maps.Keys(m.other)), slices.Collect(maps.Keys(m.held)))
	for _, p := range all {
		if scope == "" || strings.HasPrefix(p, scope+"/") {
			out[p], _ = m.state(p)
		}
	}
	return out, nil
}

func (m *memSide) Stat(paths []string) (Snapshot, error) {
	out := Snapshot{}
	for _, p := range paths {
		if st, ok := m.state(p); ok {
			out[p] = st
		}
	}
	return out, nil
}

func (m *memSide) Open(p string) (io.ReadCloser, error) {
	c, ok := m.files[p]
	if !ok {
		return nil, fmt.Errorf("%s: no file", p)
	}
	return io.NopCloser(strings.NewReader(c)), nil
}

func (m *memSide) change(p, op string) error {
	m.ops = append(m.ops, op+" "+p)
	if err := m.fail[p]; err != nil {
		delete(m.fail, p)
		m.pending[p] = err
		return errDeferred
	}
	return nil
}

var errDeferred = errors.New("deferred")

func (m *memSide) holds(p, expect string) bool {
	c, ok := m.files[p]
	return expect == "" && !ok || ok && sum(c) == expect
}

func (m *memSide) Put(p string, r io.Reader, hash, expect string) error {
	b, _ := io.ReadAll(r)
	if err := m.change(p, "put"); err != nil {
		return nil // reported by Flush, as the guest side does
	}
	if !m.holds(p, expect) {
		m.pending[p] = ErrConflict
		return nil
	}
	if sum(string(b)) != hash {
		return ErrChanged
	}
	m.files[p] = string(b)
	return nil
}

func (m *memSide) Remove(p, expect string) error {
	if err := m.change(p, "remove"); err != nil {
		return nil
	}
	if !m.holds(p, expect) {
		return ErrConflict
	}
	delete(m.files, p)
	return nil
}

func (m *memSide) Mkdir(p string) error {
	if err := m.change(p, "mkdir"); err != nil {
		return nil
	}
	m.dirs[p] = true
	return nil
}

func (m *memSide) Rmdir(p string) error {
	if err := m.change(p, "rmdir"); err != nil {
		return nil
	}
	for q := range m.files {
		if strings.HasPrefix(q, p+"/") {
			return nil
		}
	}
	for q := range m.hidden {
		if strings.HasPrefix(q, p+"/") {
			return nil
		}
	}
	delete(m.dirs, p)
	return nil
}

func (m *memSide) Flush() map[string]error {
	out := m.pending
	m.pending = map[string]error{}
	return out
}

type pair struct {
	t           *testing.T
	host, guest *memSide
	e           *Engine
}

func newPair(t *testing.T) *pair {
	h, g := newSide("host"), newSide("guest")
	return &pair{t, h, g, &Engine{Host: h, Guest: g}}
}

func (p *pair) round(full bool, paths ...string) Result {
	p.t.Helper()
	r, err := p.e.Round(full, paths)
	if err != nil {
		p.t.Fatal(err)
	}
	return r
}

// inStep checks that both sides hold the same files and directories.
func (p *pair) inStep() {
	p.t.Helper()
	if !maps.Equal(p.host.files, p.guest.files) || !maps.Equal(p.host.dirs, p.guest.dirs) {
		p.t.Fatalf("out of step:\nhost  %v %v\nguest %v %v", p.host.files, p.host.dirs, p.guest.files, p.guest.dirs)
	}
}

func TestTheFirstRoundCopiesEachSideToTheOther(t *testing.T) {
	p := newPair(t)
	p.host.files["src/a.go"], p.host.dirs["src"] = "a", true
	p.guest.files["out.log"] = "log"
	r := p.round(true)
	p.inStep()
	if r.ToGuest != 2 || r.ToHost != 1 || len(r.Conflicts) != 0 {
		t.Errorf("result %+v", r)
	}
	// Directories are made before the files in them.
	if i, j := slices.Index(p.guest.ops, "mkdir src"), slices.Index(p.guest.ops, "put src/a.go"); i < 0 || i > j {
		t.Errorf("guest ops %v", p.guest.ops)
	}
	if r := p.round(true); r.ToGuest+r.ToHost != 0 {
		t.Errorf("a second round changed %+v", r)
	}
}

func TestAChangeOnOneSideReachesTheOther(t *testing.T) {
	p := newPair(t)
	p.host.files["a"], p.host.files["b"] = "1", "1"
	p.round(true)
	p.guest.files["a"] = "guest edit"
	delete(p.host.files, "b")
	p.round(false, "a", "b")
	p.inStep()
	if p.host.files["a"] != "guest edit" {
		t.Errorf("host a = %q", p.host.files["a"])
	}
	if _, ok := p.e.Base["b"]; ok {
		t.Error("b still in the base")
	}
}

func TestBothSidesChangedTheNewerWins(t *testing.T) {
	for _, c := range []struct {
		name               string
		hostMtime, guestMt int64
		want, winner       string
	}{
		{"guest newer", 1, 2, "guest", "guest"},
		{"host newer", 2, 1, "host", "host"},
		{"tie", 1, 1, "host", "host"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newPair(t)
			p.host.files["a"] = "base"
			p.round(true)
			p.host.files["a"], p.host.mtimes["a"] = "host", c.hostMtime
			p.guest.files["a"], p.guest.mtimes["a"] = "guest", c.guestMt
			r := p.round(false, "a")
			p.inStep()
			if p.host.files["a"] != c.want || len(r.Conflicts) != 1 || r.Conflicts[0].Winner != c.winner {
				t.Errorf("a = %q, conflicts %+v", p.host.files["a"], r.Conflicts)
			}
		})
	}
}

func TestAChangeBeatsADeletion(t *testing.T) {
	p := newPair(t)
	p.host.files["a"], p.host.files["b"] = "1", "1"
	p.round(true)
	delete(p.host.files, "a")
	p.guest.files["a"] = "edited"
	p.host.files["b"] = "edited"
	delete(p.guest.files, "b")
	r := p.round(true)
	p.inStep()
	if p.host.files["a"] != "edited" || p.host.files["b"] != "edited" || len(r.Conflicts) != 2 {
		t.Errorf("files %v, conflicts %+v", p.host.files, r.Conflicts)
	}
}

func TestAMovedDirectoryMovesWithItsFiles(t *testing.T) {
	p := newPair(t)
	p.guest.dirs["old"], p.guest.dirs["old/sub"] = true, true
	p.guest.files["old/sub/x"], p.guest.files["old/y"] = "x", "y"
	p.round(true)
	// The guest reports just the two directory names, as inotify does.
	for _, q := range []string{"old", "old/sub"} {
		delete(p.guest.dirs, q)
		p.guest.dirs["new"+strings.TrimPrefix(q, "old")] = true
	}
	for q, c := range maps.Clone(p.guest.files) {
		delete(p.guest.files, q)
		p.guest.files["new"+strings.TrimPrefix(q, "old")] = c
	}
	p.round(false, "old", "new")
	p.inStep()
	if p.host.files["new/sub/x"] != "x" || p.host.dirs["old"] {
		t.Errorf("host %v %v", p.host.files, p.host.dirs)
	}
	// Removed deepest first, after the files.
	if i, j := slices.Index(p.host.ops, "rmdir old/sub"), slices.Index(p.host.ops, "rmdir old"); i < 0 || i > j {
		t.Errorf("host ops %v", p.host.ops)
	}
}

func TestAFailedChangeIsRetriedAndKeepsTheBase(t *testing.T) {
	p := newPair(t)
	p.host.files["a"] = "1"
	p.guest.fail["a"] = errors.New("in use")
	r := p.round(true)
	if r.Retry["a"] == nil || r.ToGuest != 0 {
		t.Fatalf("result %+v", r)
	}
	if _, ok := p.e.Base["a"]; ok {
		t.Error("a failed write is in the base")
	}
	p.round(false, "a")
	p.inStep()
}

func TestAConflictingDestinationIsLeftAlone(t *testing.T) {
	p := newPair(t)
	p.host.files["a"] = "1"
	p.round(true)
	p.host.files["a"] = "2"
	// The guest changes a after the round looked: the guest side refuses.
	p.guest.fail["a"] = ErrConflict
	r := p.round(false, "a")
	if !errors.Is(r.Retry["a"], ErrConflict) {
		t.Fatalf("retry %v", r.Retry)
	}
}

func TestLinksAreNeverTouched(t *testing.T) {
	p := newPair(t)
	p.host.other["link"] = true
	p.guest.files["link"] = "guest file"
	r := p.round(true)
	if !slices.Equal(r.Skipped, []string{"link"}) || len(p.host.ops)+len(p.guest.ops) != 0 {
		t.Errorf("result %+v, ops %v %v", r, p.host.ops, p.guest.ops)
	}
}

func TestStateIsKeptOnlyForTheSameFolderRootAndDisk(t *testing.T) {
	file := filepath.Join(t.TempDir(), "s.live.json")
	base := Snapshot{"a.txt": {Hash: "h"}, ".git/index": {Hash: "i", Index: "staged"}}
	if err := Save(file, `C:\src\p`, "/mnt/c/src/p", 1, base, map[string]HostKey{"a.txt": {Key: "k", Hash: "h"}}); err != nil {
		t.Fatal(err)
	}
	if got, keys, err := Load(file, `c:\SRC\p`, "/mnt/c/src/p", 1); err != nil || len(got) != 2 || keys["a.txt"].Hash != "h" || got[".git/index"].Index != "staged" {
		t.Errorf("same pair = %v, %v, %v", got, keys, err)
	}
	// glov vm reset gave the VM an older disk: the base would delete what
	// the host gained since.
	for _, c := range []struct {
		host, guest string
		disk        int
	}{{`C:\src\p`, "/mnt/c/src/p", 2}, {`C:\src\q`, "/mnt/c/src/p", 1}, {`C:\src\p`, "/mnt/x", 1}} {
		if got, _, err := Load(file, c.host, c.guest, c.disk); err != nil || len(got) != 0 {
			t.Errorf("Load %+v = %v, %v", c, got, err)
		}
	}
}

func TestGitAtWorkOnOneSideHoldsItsDirectory(t *testing.T) {
	p := newPair(t)
	p.e.GitDirs = []string{".git"}
	p.host.files[".git/HEAD"], p.host.files["a.go"] = "ref: refs/heads/main", "a"
	p.round(true)
	p.guest.files[".git/index.lock"] = "half"
	p.guest.files[".git/index"], p.guest.files["a.go"] = "new", "guest edit"
	r := p.round(false, ".git/index", "a.go")
	if _, ok := p.host.files[".git/index"]; ok || !errors.Is(r.Retry[".git/index"], ErrBusy) {
		t.Errorf("index went while git was at work: %+v", r)
	}
	if p.host.files["a.go"] != "guest edit" {
		t.Error("the work tree waited for git too")
	}
	delete(p.guest.files, ".git/index.lock")
	r = p.round(false, ".git/index")
	if p.host.files[".git/index"] != "new" || len(r.Retry) != 0 {
		t.Errorf("index once git was done: %+v", r)
	}
	if _, ok := p.host.files[".git/index.lock"]; ok {
		t.Error("the lock file was copied")
	}
	// A lock seen once holds the directory in the rounds after, whatever
	// they look at.
	p.guest.files[".git/refs/heads/main.lock"] = "1"
	p.round(false, ".git/refs/heads/main.lock")
	p.guest.files[".git/HEAD"] = "ref: refs/heads/work"
	if r := p.round(false, ".git/HEAD"); !errors.Is(r.Retry[".git/HEAD"], ErrBusy) {
		t.Errorf("HEAD went while git was at work: %+v", r)
	}
	delete(p.guest.files, ".git/refs/heads/main.lock")
	if r := p.round(false, ".git/HEAD"); p.host.files[".git/HEAD"] != "ref: refs/heads/work" || len(r.Locks) != 0 {
		t.Errorf("HEAD once git was done: %+v", r)
	}
}

// ren dist dist.old, ren dist.new dist: the watch names directories only.
func TestADirectoryMovedOverAnotherIsLookedInto(t *testing.T) {
	p := newPair(t)
	p.host.dirs["dist"], p.host.files["dist/app"], p.host.files["dist/old"] = true, "old", "old"
	p.round(true)
	clear(p.e.made[1]) // its echo came
	p.host.files["dist/app"] = "new"
	delete(p.host.files, "dist/old")
	p.round(false, "dist")
	if p.guest.files["dist/app"] != "old" {
		t.Fatal("a directory as it was is looked into")
	}
	p.round(false, Below("dist"))
	p.inStep()
}

// The guest may forget a deletion too when it loses power.
func TestADeletionTakenFromTheGuestIsCommitted(t *testing.T) {
	p := newPair(t)
	p.host.files["f"] = "f"
	p.round(true)
	r := &reading{memSide: p.guest}
	p.e.Guest = r
	delete(p.guest.files, "f")
	p.round(false, "f")
	if !slices.Equal(r.read, []string{"f"}) {
		t.Errorf("read %v", r.read)
	}
}

type reading struct {
	*memSide
	read []string
}

func (r *reading) Read(p string) { r.read = append(r.read, p) }

// sync.apply makes the root, even to commit nothing.
func TestEveryGitDirectoryIsProtected(t *testing.T) {
	e := &Engine{GitDirs: []string{"bare"}}
	for p, want := range map[string]string{
		".git": ".git", ".git/index": ".git", "a/b/.git/refs/heads/x": "a/b/.git", "bare/HEAD": "bare",
		".git/modules/m/.git/x": ".git", ".gitignore": "-", "a/.github/x": "-", "a.git/x": "-", "a": "-",
	} {
		if g, ok := e.gitDir(p); ok != (want != "-") || ok && g != want {
			t.Errorf("gitDir(%q) = %q, %v, want %q", p, g, ok, want)
		}
	}
	// git holds a repository the share's owner never named.
	p := newPair(t)
	p.host.files["sub/.git/HEAD"] = "a"
	p.round(true)
	p.host.files["sub/.git/index.lock"], p.host.files["sub/.git/HEAD"] = "", "b"
	for _, full := range []bool{false, true} {
		if p.round(full, "sub/.git/HEAD"); p.guest.files["sub/.git/HEAD"] != "a" {
			t.Errorf("full %v: copied while git was at work", full)
		}
	}
	delete(p.host.files, "sub/.git/index.lock")
	p.round(false, "sub/.git/HEAD")
	p.inStep()
}

func TestARepositoryDeletedInTheGuestIsGoneWithItsWorktrees(t *testing.T) {
	p := newPair(t)
	for _, d := range []string{"repo", "repo/.git", "repo/.git/worktrees", "repo/.git/worktrees/a"} {
		p.host.dirs[d] = true
	}
	p.host.files["repo/.git/HEAD"] = "ref"
	p.host.files["repo/.git/worktrees/a/gitdir"] = `C:/src/a/.git`
	p.round(true)
	clear(p.guest.dirs)
	clear(p.guest.files)
	p.round(true)
	if len(p.host.files)+len(p.host.dirs)+len(p.guest.files)+len(p.guest.dirs) != 0 {
		t.Errorf("left: host %v %v, guest %v %v", p.host.files, p.host.dirs, p.guest.files, p.guest.dirs)
	}
}

type unsettled struct {
	*memSide
	err error
}

func (u *unsettled) Settle() error { return u.err }

// A full disk in the guest: what was sent before may not be on it, and a
// deletion is what gives it room.
func TestARoundGoesOnWhileTheGuestCannotCommit(t *testing.T) {
	p := newPair(t)
	p.host.files["old"] = "old"
	p.round(true)
	u := &unsettled{p.guest, errors.New("no space left on device")}
	p.e.Guest = u
	p.host.files["sent"], p.guest.files["sent"] = "x", "x"
	delete(p.host.files, "old")
	res, err := p.e.Round(true, nil)
	if err != nil || res.Retry["sent"] == nil || p.e.Base.at("sent") != nil || p.guest.files["old"] != "" {
		t.Errorf("%+v, %v; base %v, guest %v", res, err, p.e.Base, p.guest.files)
	}
	u.err = nil
	if p.round(true); p.e.Base.at("sent") == nil {
		t.Error("not in the base once committed")
	}
}

func TestAMissingGuestRootIsNotMadeByARound(t *testing.T) {
	p := newPair(t)
	p.host.files["a"] = "a"
	p.round(true)
	missing := true
	p.e.Guest = NewGuest(func(method string, params, result any) error {
		if method == "sync.apply" {
			missing = false
			return nil
		}
		return json.Unmarshal(fmt.Appendf(nil, `{"total":0,"entries":[],"rootMissing":%t}`, missing), result)
	}, nil)
	for _, full := range []bool{true, false} {
		if _, err := p.e.Round(full, []string{"a"}); !errors.Is(err, ErrRootMissing) {
			t.Errorf("full %v: %v, want ErrRootMissing", full, err)
		}
	}
	if p.host.files["a"] != "a" {
		t.Error("the host's file was deleted")
	}
}

func TestEchoesOfMadeDirectoriesAreNotLookedInto(t *testing.T) {
	p := newPair(t)
	p.round(true)
	var echoes []string
	for i := range 3 * maxLooks {
		d := "d" + strconv.Itoa(i)
		p.host.dirs[d], p.host.files[d+"/f"] = true, "f"
		echoes = append(echoes, Below(d))
	}
	p.round(false, echoes...)
	p.inStep()
	l := &listing{memSide: p.guest}
	p.e.Guest = l
	if p.round(false, echoes...); l.lists != 0 {
		t.Errorf("%d lists for the echoes", l.lists)
	}
	if p.round(false, echoes...); l.lists != 1 {
		t.Errorf("%d lists for many directories, want 1", l.lists)
	}
}

type listing struct {
	*memSide
	lists int
}

func (l *listing) List(scope string) (Snapshot, error) {
	l.lists++
	return l.memSide.List(scope)
}

func TestADirectoryKeptForExcludedFilesIsNotMadeAgain(t *testing.T) {
	p := newPair(t)
	p.host.dirs["pkg"], p.host.files["pkg/a"] = true, "a"
	p.round(true)
	p.guest.hidden = map[string]bool{"pkg/node_modules": true}
	delete(p.host.dirs, "pkg")
	delete(p.host.files, "pkg/a")
	p.round(false, "pkg")
	for range 2 {
		p.round(true)
		if p.host.dirs["pkg"] || !p.guest.dirs["pkg"] {
			t.Fatalf("host %v, guest %v", p.host.dirs, p.guest.dirs)
		}
	}
	p.guest.files["pkg/b"], p.host.dirs["pkg"] = "b", true // as Put makes it
	p.round(true)
	p.inStep()
}

// Until the guest has committed, a power cut there may undo what was sent,
// and what was read: the base must have neither.
func TestTheBaseWaitsForTheGuestsCommit(t *testing.T) {
	var commits int
	var fail error
	g := NewGuest(func(method string, params, result any) error {
		if method == "sync.read" {
			return json.Unmarshal([]byte(`{"data":"Yg==","key":"k","eof":true}`), result)
		}
		if method == "sync.apply" && params.(map[string]any)["commit"].(bool) {
			commits++
			return fail
		}
		return nil
	}, nil)
	read := func() { g.Read("b") }
	if read(); len(g.Flush()) != 0 || commits != 1 {
		t.Errorf("%d commits after a read, want 1", commits)
	}
	if g.Flush(); commits != 1 {
		t.Error("a commit of nothing")
	}
	fail = errors.New("the VM went away")
	read()
	g.Put("a", strings.NewReader("a"), sum("a"), "")
	g.send(false)
	if failed := g.Flush(); failed["a"] == nil || failed["b"] == nil {
		t.Errorf("failed = %v, want a and b", failed)
	}
	if g.Settle() == nil {
		t.Error("settled while the guest cannot commit")
	}
	fail = nil
	if commits = 0; g.Settle() != nil || g.Settle() != nil || commits != 1 {
		t.Errorf("%d commits to settle, want 1", commits)
	}
}

func TestAFullRoundSeesAnyLockInTheGitDirectory(t *testing.T) {
	p := newPair(t)
	p.e.GitDirs = []string{""}
	p.host.files["refs/heads/main"] = "1"
	p.round(true)
	p.host.files["refs/heads/main.lock"], p.host.files["refs/heads/main"] = "2", "2"
	if r := p.round(true); p.guest.files["refs/heads/main"] != "1" || !errors.Is(r.Retry["refs/heads/main"], ErrBusy) {
		t.Errorf("guest main = %q, %+v", p.guest.files["refs/heads/main"], r)
	}
}

func TestABranchBothSidesMovedKeepsTheLosersAsAnother(t *testing.T) {
	p := newPair(t)
	p.e.GitDirs = []string{".git"}
	p.host.files[".git/refs/heads/main"] = "base"
	p.round(true)
	p.host.files[".git/refs/heads/main"], p.host.mtimes[".git/refs/heads/main"] = "host", 2
	p.guest.files[".git/refs/heads/main"], p.guest.mtimes[".git/refs/heads/main"] = "guest", 1
	r := p.round(false, ".git/refs/heads/main")
	p.inStep()
	kept := ".git/refs/heads/main-glov-conflict-guest"
	if p.host.files[".git/refs/heads/main"] != "host" || p.host.files[kept] != "guest" {
		t.Errorf("host %v", p.host.files)
	}
	if len(r.Conflicts) != 1 || r.Conflicts[0].Kept != "main-glov-conflict-guest" {
		t.Errorf("conflicts %+v", r.Conflicts)
	}
	// A second conflict replaces the branch kept before.
	p.host.files[".git/refs/heads/main"], p.host.mtimes[".git/refs/heads/main"] = "host 2", 3
	p.guest.files[".git/refs/heads/main"], p.guest.mtimes[".git/refs/heads/main"] = "guest 2", 2
	r = p.round(false, ".git/refs/heads/main")
	p.inStep()
	if p.host.files[".git/refs/heads/main"] != "host 2" || p.host.files[kept] != "guest 2" || len(r.Retry) != 0 {
		t.Errorf("host %v, %+v", p.host.files, r)
	}
	if r := p.round(true); r.ToGuest+r.ToHost != 0 || len(r.Conflicts) != 0 {
		t.Errorf("a round after changed %+v", r)
	}
}

// worktrees is a repository two worktrees of the host and one of the guest
// belong to, in step.
func worktrees(t *testing.T, gitDir string) (p *pair, in func(string) string) {
	p = newPair(t)
	p.e.GitDirs = []string{gitDir}
	in = func(q string) string { return within(gitDir, q) }
	if gitDir != "" {
		p.host.dirs[gitDir] = true
	}
	p.host.dirs[in("worktrees")] = true
	for name, gitdir := range map[string]string{"a": "C:/src/a/.git\n", "b": "../../../b/.git\n", "guests": "/home/glov/w/.git\n"} {
		d := in("worktrees/" + name)
		p.host.dirs[d], p.host.dirs[d+"/logs"] = true, true
		p.host.files[d+"/gitdir"], p.host.files[d+"/commondir"] = gitdir, "../..\n"
		p.host.files[d+"/HEAD"], p.host.files[d+"/index"] = "ref: refs/heads/"+name, "staged "+name
		p.host.files[d+"/logs/HEAD"], p.host.files[d+"/MERGE_HEAD"] = "log", "1"
	}
	p.round(true)
	p.inStep()
	return p, in
}

// prune deletes a worktree's data in the guest, as git worktree prune does.
func (p *pair) prune(dir string) {
	below := func(q string) bool { return q == dir || strings.HasPrefix(q, dir+"/") }
	maps.DeleteFunc(p.guest.files, func(q, _ string) bool { return below(q) })
	maps.DeleteFunc(p.guest.dirs, func(q string, _ bool) bool { return below(q) })
}

// rm deletes a repository piece by piece, and a round can run meanwhile: what
// it gave back would keep rm from deleting the rest.
func TestARoundDuringARepositorysDeletionGivesNothingBack(t *testing.T) {
	for _, first := range []string{"HEAD", "refs"} {
		p := newPair(t)
		for _, d := range []string{"repo", "repo/.git", "repo/.git/objects", "repo/.git/refs", "repo/.git/worktrees", "repo/.git/worktrees/a"} {
			p.host.dirs[d] = true
		}
		p.host.files["repo/.git/HEAD"] = "ref"
		p.host.files["repo/.git/objects/x"] = "x"
		p.host.files["repo/.git/worktrees/a/gitdir"] = `C:/src/a/.git`
		p.round(true)
		delete(p.guest.files, "repo/.git/worktrees/a/gitdir")
		delete(p.guest.dirs, "repo/.git/worktrees/a")
		delete(p.guest.dirs, "repo/.git/worktrees")
		delete(p.guest.files, "repo/.git/"+first)
		delete(p.guest.dirs, "repo/.git/"+first)
		p.round(true)
		if p.guest.dirs["repo/.git/worktrees"] || p.host.dirs["repo/.git/worktrees"] {
			t.Errorf("without %s: guest %v, host %v", first, p.guest.dirs, p.host.dirs)
		}
	}
}

// The guest's git does not find the paths of the host's worktrees, so its
// prune deletes them all.
func TestAGuestsPruneLeavesTheHostsWorktrees(t *testing.T) {
	for _, gitDir := range []string{"", ".git"} {
		for _, full := range []bool{true, false} {
			p, in := worktrees(t, gitDir)
			before := maps.Clone(p.host.files)
			p.prune(in("worktrees"))
			r := p.round(full, in("worktrees"))
			p.inStep()
			for f, c := range before {
				got, ok := p.host.files[f]
				if mine := !strings.Contains(f, "/guests/"); ok != mine || ok && got != c {
					t.Errorf("git dir %q, full %v: %s = %q, %v", gitDir, full, f, got, ok)
				}
			}
			if len(r.Conflicts)+len(r.Retry) != 0 {
				t.Errorf("git dir %q, full %v: %+v", gitDir, full, r)
			}
			if r := p.round(true); r.ToGuest+r.ToHost != 0 {
				t.Errorf("a round after changed %+v", r)
			}
		}
	}
}

// A round may come while the prune deletes, or see only some of its paths.
func TestARoundDuringAPruneKeepsWhatAWorktreeNeeds(t *testing.T) {
	p, in := worktrees(t, "")
	a := in("worktrees/a")
	for _, f := range []string{"HEAD", "index", "commondir", "logs/HEAD"} {
		delete(p.guest.files, a+"/"+f)
		p.round(false, a+"/"+f)
		if _, ok := p.host.files[a+"/"+f]; !ok {
			t.Errorf("%s went", f)
		}
	}
	p.prune(a)
	p.round(false, a+"/MERGE_HEAD")
	if p.host.files[a+"/MERGE_HEAD"] != "1" {
		t.Error("MERGE_HEAD went with the worktree")
	}
	p.round(true)
	p.inStep()
}

func TestWorkInAWorktreeStillReachesTheHost(t *testing.T) {
	p, in := worktrees(t, "")
	a := in("worktrees/a")
	delete(p.guest.files, a+"/MERGE_HEAD") // a merge that ended
	p.guest.files[a+"/HEAD"] = "ref: refs/heads/other"
	p.round(false, a+"/MERGE_HEAD", a+"/HEAD")
	if _, ok := p.host.files[a+"/MERGE_HEAD"]; ok || p.host.files[a+"/HEAD"] != "ref: refs/heads/other" {
		t.Errorf("host %v", p.host.files)
	}
	// The host's own removal goes to the guest.
	for f := range maps.Clone(p.host.files) {
		if strings.HasPrefix(f, a+"/") {
			delete(p.host.files, f)
		}
	}
	delete(p.host.dirs, a+"/logs")
	delete(p.host.dirs, a)
	p.round(true)
	p.inStep()
}

func TestAHeldFileIsTriedAgainNotSkipped(t *testing.T) {
	p := newPair(t)
	p.host.held["a"] = true
	if r := p.round(true); !errors.Is(r.Retry["a"], ErrHeld) || len(r.Skipped) != 0 {
		t.Fatalf("result %+v", r)
	}
	delete(p.host.held, "a")
	p.host.files["a"] = "1"
	if r := p.round(false, "a"); p.guest.files["a"] != "1" || len(r.Retry) != 0 {
		t.Errorf("once let go: %+v, guest %v", r, p.guest.files)
	}
}

// Taken for deleted, a held file in step would be deleted in the guest too.
func TestAHeldPathInStepIsNotDeletedOnTheOtherSide(t *testing.T) {
	p := newPair(t)
	p.host.files["a"], p.host.dirs["d"], p.host.files["d/b"] = "1", true, "2"
	p.round(true)
	p.inStep()
	delete(p.host.files, "a")
	delete(p.host.dirs, "d")
	delete(p.host.files, "d/b")
	p.host.held["a"], p.host.held["d"] = true, true
	for _, full := range []bool{true, false} {
		r := p.round(full, "a", "d")
		for _, q := range []string{"a", "d", "d/b"} {
			if !errors.Is(r.Retry[q], ErrHeld) {
				t.Errorf("full %v: %s: %v", full, q, r.Retry[q])
			}
		}
		if p.guest.files["a"] != "1" || p.guest.files["d/b"] != "2" || !p.guest.dirs["d"] {
			t.Fatalf("full %v: the guest lost it: %v %v", full, p.guest.files, p.guest.dirs)
		}
	}
	p.host.held = map[string]bool{}
	p.host.files["a"], p.host.dirs["d"], p.host.files["d/b"] = "new", true, "2"
	p.round(false, "a", "d", "d/b")
	p.inStep()
}

func TestCoveredLooksAboveAnyName(t *testing.T) {
	s := Snapshot{"d": {Other: true, Held: true}}
	for p, want := range map[string]bool{"d": true, "d/a/b": true, "da": false, "": false, "/": false, "/d": false, "//x": false, "../d": false, "./g": false} {
		if got := covered(s, p, isHeld); got != want {
			t.Errorf("%q: %v", p, got)
		}
	}
}

// A folder replaced by a link is out of the sync: the other side keeps its own.
func TestAFolderReplacedByALinkKeepsTheOtherSidesCopy(t *testing.T) {
	for _, full := range []bool{true, false} {
		for _, side := range []string{"host", "guest"} {
			p := newPair(t)
			p.host.dirs["d"], p.host.files["d/a"] = true, "1"
			p.round(true)
			p.inStep()
			linked, other := p.host, p.guest
			if side == "guest" {
				linked, other = p.guest, p.host
			}
			delete(linked.dirs, "d")
			delete(linked.files, "d/a")
			linked.other["d"] = true
			r := p.round(full, "d", "d/a")
			if other.files["d/a"] != "1" || !other.dirs["d"] || len(r.Retry) != 0 {
				t.Errorf("full %v, a link on the %s: %+v, the other has %v", full, side, r, other.files)
			}
		}
	}
}

func TestTheGuestSaysWhatItDoesNotKnow(t *testing.T) {
	var page string
	g := NewGuest(func(method string, params, result any) error { return json.Unmarshal([]byte(page), result) }, nil)
	page = `{"total":4,"entries":[{"path":"d","dir":true,"error":"permission denied"},{"path":"f","error":"i/o error"},{"path":"l","other":true},{"path":"ok","dir":true}]}`
	held := State{Other: true, Held: true}
	want := Snapshot{"d": held, "f": held, "l": {Other: true}, "ok": {Dir: true}}
	list, err := g.List("")
	if err != nil || !maps.Equal(list, want) {
		t.Errorf("list %+v, %v", list, err)
	}
	if st, err := g.Stat([]string{"x"}); err != nil || !maps.Equal(st, want) {
		t.Errorf("stat %+v, %v", st, err)
	}
	page = `{"total":0,"entries":[],"missing":["x"],"rootMissing":true}`
	if _, err := g.List(""); !errors.Is(err, ErrRootMissing) {
		t.Errorf("list of a missing root: %v", err)
	}
	if _, err := g.Stat([]string{"x"}); !errors.Is(err, ErrRootMissing) {
		t.Errorf("stat below a missing root: %v", err)
	}
}

// foldHost is a side that finds names in any case, as a Windows folder does.
// hidden is what it holds and does not list.
type foldHost struct {
	*memSide
	hidden map[string]bool
}

func (f foldHost) real(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		at := strings.Join(parts[:i+1], "/")
		for _, m := range []map[string]bool{f.dirs, f.held, f.hidden} {
			for q := range m {
				if strings.EqualFold(q, at) {
					parts[i] = path.Base(q)
				}
			}
		}
		for q := range f.files {
			if strings.EqualFold(q, at) {
				parts[i] = path.Base(q)
			}
		}
	}
	return strings.Join(parts, "/")
}

func (f foldHost) refuse(p string) error {
	if f.real(p) != p {
		return ErrSpelling
	}
	return nil
}

func (f foldHost) Put(p string, r io.Reader, hash, expect string) error {
	return cmp.Or(f.refuse(p), f.memSide.Put(p, r, hash, expect))
}
func (f foldHost) Mkdir(p string) error { return cmp.Or(f.refuse(p), f.memSide.Mkdir(p)) }
func (f foldHost) Rmdir(p string) error {
	for q := range f.hidden {
		if strings.HasPrefix(q, p+"/") {
			return nil
		}
	}
	return f.memSide.Rmdir(p)
}

func (f foldHost) Respell(from, to string) (bool, error) {
	for q := range f.held { // an open file keeps every folder above it
		if q == from || strings.HasPrefix(q, from+"/") {
			return false, errors.New("in use")
		}
	}
	for _, m := range []map[string]bool{f.dirs, f.hidden} {
		moveBelow(m, from, to)
	}
	moveBelow(f.files, from, to)
	return true, nil
}

func moveBelow[V any](m map[string]V, from, to string) {
	for q, v := range maps.Clone(m) {
		if rest, ok := strings.CutPrefix(q, from); ok && (rest == "" || rest[0] == '/') {
			delete(m, q)
			m[to+rest] = v
		}
	}
}

func TestAFolderRenamedOnlyInCaseIsRenamedOnTheHost(t *testing.T) {
	for _, full := range []bool{false, true} {
		h, g := foldHost{newSide("host"), map[string]bool{"Src/node_modules": true}}, newSide("guest")
		e := &Engine{Host: h, Guest: g}
		round := func(full bool, paths ...string) Result {
			t.Helper()
			r, err := e.Round(full, paths)
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		h.dirs["Src"], h.dirs["Src/Lib"] = true, true
		h.files["Src/a"], h.files["Src/Lib/b"], h.files["Src/gone"] = "a", "b", "c"
		round(true)
		g.dirs = map[string]bool{"src": true, "src/lib": true}
		g.files = map[string]string{"src/a": "a2", "src/lib/b": "b", "src/new": "n"}
		g.mtimes["src/a"] = 9

		h.held["Src/a"] = true // a program has it open
		r := round(full, "Src", "src")
		if len(h.files) != 3 || h.files["Src/Lib/b"] != "b" || !errors.Is(r.Retry["src/lib/b"], ErrHeld) || len(g.files) != 3 {
			t.Fatalf("full %v: while in use: host %v, guest %v, retry %v", full, h.files, g.files, r.Retry)
		}
		delete(h.held, "Src/a")
		h.files["Src/Lib/b"], h.mtimes["Src/Lib/b"] = "b2", 9
		r = round(full, "Src", "Src/Lib/b") // what Windows tells of that change
		for range 2 {
			if !maps.Equal(h.files, g.files) || !maps.Equal(h.dirs, g.dirs) || !h.hidden["src/node_modules"] || len(r.Retry) != 0 || len(r.Conflicts) != 0 {
				t.Fatalf("full %v: host %v %v, guest %v %v, %+v", full, h.files, h.dirs, g.files, g.dirs, r)
			}
			r = round(true)
		}
	}
}

func TestAGitDirectoryIsNotRenamedOnlyInCase(t *testing.T) {
	h, g := foldHost{newSide("host"), map[string]bool{}}, newSide("guest")
	e := &Engine{Host: h, Guest: g, GitDirs: []string{"Sub/.git"}}
	h.dirs["Sub"], h.dirs["Sub/.git"] = true, true
	h.files["Sub/.git/HEAD"], h.files["Sub/.git/Refs"] = "ref", "r"
	if _, err := e.Round(true, nil); err != nil {
		t.Fatal(err)
	}
	want := maps.Clone(h.files)
	for _, to := range []string{"sub", "Sub/.GIT"} {
		moved := maps.Clone(g.files)
		dirs := maps.Clone(g.dirs)
		from := map[string]string{"sub": "Sub", "Sub/.GIT": "Sub/.git"}[to]
		moveBelow(g.files, from, to)
		moveBelow(g.dirs, from, to)
		for _, full := range []bool{false, true} {
			r, err := e.Round(full, []string{from, to})
			if err != nil || !maps.Equal(h.files, want) || !errors.Is(r.Retry[to], ErrHeld) {
				t.Errorf("%s, full %v: host %v, %+v, %v", to, full, h.files, r, err)
			}
		}
		g.files, g.dirs = moved, dirs
	}
	// Git at work on the host keeps its files' names too.
	h.files["Sub/.git/index.lock"] = ""
	moveBelow(g.files, "Sub/.git/Refs", "Sub/.git/refs")
	if _, err := e.Round(true, nil); err != nil || h.files["Sub/.git/Refs"] != "r" {
		t.Errorf("while git works: host %v, %v", h.files, err)
	}
}
