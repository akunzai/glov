package live

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// gitRepo runs git in a repository of its own.
type gitRepo struct {
	t   *testing.T
	dir string
}

func newRepo(t *testing.T, config ...string) gitRepo {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	r := gitRepo{t, t.TempDir()}
	r.git("init", "-q", "-b", "main")
	for i := 0; i < len(config); i += 2 {
		r.git("config", config[i], config[i+1])
	}
	for _, f := range []string{"a.txt", "dir/b.txt", "dir/long-name.txt"} {
		r.write(f, f)
	}
	r.git("add", ".")
	r.git("commit", "-qm", "1")
	return r
}

func (r gitRepo) git(args ...string) {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=none"}, args...)...)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func (r gitRepo) write(f, text string) {
	r.t.Helper()
	p := filepath.Join(r.dir, filepath.FromSlash(f))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r gitRepo) index() string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dir, ".git", "index"))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

// refreshed is the index once git status has seen new file times.
func (r gitRepo) refreshed() string {
	r.t.Helper()
	before := r.index()
	at := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(r.dir, "a.txt"), at, at); err != nil {
		r.t.Fatal(err)
	}
	r.git("status")
	if r.index() == before {
		r.t.Fatal("git status left the index alone")
	}
	return r.index()
}

func TestStagedIgnoresFileTimesOnly(t *testing.T) {
	for _, config := range [][]string{nil, {"index.version", "4"}, {"index.skipHash", "true"}} {
		r := newRepo(t, config...)
		first := staged([]byte(r.index()))
		if first == unknownIndex {
			t.Errorf("%v: the index cannot be read", config)
		}
		if got := staged([]byte(r.refreshed())); got != first {
			t.Errorf("%v: new file times changed what is staged", config)
		}
		r.write("dir/b.txt", "changed")
		r.git("add", ".")
		if got := staged([]byte(r.index())); got == first || got == unknownIndex {
			t.Errorf("%v: git add did not change what is staged: %s", config, got)
		}
	}
	split := newRepo(t, "core.splitIndex", "true")
	split.write("c.txt", "c")
	split.git("add", "c.txt")
	if got := staged([]byte(split.index())); got != unknownIndex {
		t.Error("a split index was taken for a whole one")
	}
	b := []byte(newRepo(t).index())
	for n := range b { // a hostile guest's
		staged(b[:n])
		staged(append(b[:n:n], make([]byte, 20)...))
	}
}

// git status on one side writes the index again, which must not undo what
// the other side's git did meanwhile.
func TestARefreshedIndexIsNoChange(t *testing.T) {
	r := newRepo(t)
	base := r.index()
	refreshed := r.refreshed()
	r.write("a.txt", "one")
	r.git("add", ".")
	one := r.index()
	r.write("a.txt", "two")
	r.git("add", ".")
	two := r.index()

	for _, full := range []bool{true, false} {
		for _, hostWrote := range []bool{true, false} {
			p := newPair(t)
			const index = "sub/.git/index"   // as in a plain live share, whose GitDirs is empty
			worker, other := p.guest, p.host // git add, and git status
			if !hostWrote {
				worker, other = p.host, p.guest
			}
			set := func(s *memSide, text string, at int64) { s.files[index], s.mtimes[index] = text, at }
			set(p.host, base, 1)
			p.round(true)

			set(worker, one, 2)
			set(other, refreshed, 3)
			if res := p.round(full, index); len(res.Conflicts) != 0 {
				t.Errorf("a conflict: %+v", res.Conflicts)
			}
			p.inStep()
			if p.host.files[index] != one {
				t.Errorf("full %v, host wrote %v: git add was undone", full, hostWrote)
			}

			// The newer of two git adds, as of any file.
			set(p.host, base, 4)
			p.round(true)
			set(worker, one, 6)
			set(other, two, 5)
			if res := p.round(full, index); len(res.Conflicts) != 1 {
				t.Errorf("conflicts: %+v", res.Conflicts)
			}
			p.inStep()
			if p.host.files[index] != one {
				t.Errorf("full %v, host wrote %v: the older git add won", full, hostWrote)
			}

			// git status while the round writes: the next one still knows.
			set(worker, two, 7)
			other.fail[index] = ErrConflict
			p.round(full, index)
			rr := refreshedAgain(one)
			set(other, rr, 8)
			p.round(full, index)
			p.inStep()
			if p.host.files[index] != two {
				t.Errorf("full %v, host wrote %v: git add was undone after a retry", full, hostWrote)
			}
		}
	}
}

// refreshedAgain is the index b with another time for its first entry, and
// without its checksum, as index.skipHash leaves it.
func refreshedAgain(b string) string {
	out := []byte(b)
	out[12] ^= 1
	clear(out[len(out)-20:])
	return string(out)
}
