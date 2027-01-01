package peer

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// project is the git working tree the command runs in.
type project struct {
	top  string // "" outside a repository
	name string // of its folder on the other VM
	sub  string // the current directory below top, '/'-separated
}

var notName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func findProject(dir, name string) (project, error) {
	out, err := git(dir, nil, "rev-parse", "--show-toplevel", "--show-prefix")
	if err != nil {
		if name != "" {
			return project{name: name}, nil
		}
		return project{}, fmt.Errorf("run this in the project's git repository (%w)", err)
	}
	lines := strings.Split(string(out), "\n")
	p := project{top: lines[0], name: name, sub: strings.TrimSuffix(lines[1], "/")}
	if p.name == "" {
		p.name = strings.Trim(notName.ReplaceAllString(filepath.Base(p.top), "-"), ".")
	}
	return p, nil
}

func git(dir string, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{
		// A repository below may have come from the other VM (cp): its config must not name a program to run.
		// https://git-scm.com/docs/git-config#Documentation/git-config.txt-corefsmonitor
		"-c", "core.fsmonitor=false", "-c", "safe.bareRepository=explicit", "-C", dir}, args...)...)
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stderr = bytes.NewReader(stdin), &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
		return out, fmt.Errorf("git %s: %w", args[0], err)
	}
	return out, nil
}

// tree is what a sync sends: every file git tracks or would add, as it is in
// the working tree now.
type tree struct {
	top     string
	files   map[string]int64 // size by path
	skipped map[string]string
	repos   []string // paths of the nested repositories, "" for the top
	gone    []string // submodules not checked out here
}

func readTree(top string) (*tree, error) {
	t := &tree{top: top, files: map[string]int64{}, skipped: map[string]string{}}
	if err := t.add(""); err != nil {
		return nil, err
	}
	// Windows finds names in any case: of two that differ only there, one file
	// can exist.
	seen := map[string]string{}
	for _, p := range slices.Sorted(maps.Keys(t.files)) {
		if first, ok := seen[strings.ToLower(p)]; ok {
			t.skipped[p] = "differs from " + first + " only in case"
			delete(t.files, p)
			continue
		}
		seen[strings.ToLower(p)] = p
	}
	return t, nil
}

// add lists the repository at rel, and those nested in it (submodules, and
// untracked clones), which git lists as one entry.
func (t *tree) add(rel string) error {
	t.repos = append(t.repos, rel)
	dir := filepath.Join(t.top, rel)
	out, err := git(dir, nil, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return err
	}
	missing := false // something tracked is no file or repository now
	for name := range strings.SplitSeq(string(out), "\x00") {
		if name == "" {
			continue
		}
		p := path.Join(rel, name)
		if _, dup := t.files[p]; dup {
			continue // an unmerged file is listed once per side
		}
		fi, err := os.Lstat(filepath.Join(t.top, p))
		switch {
		case errors.Is(err, fs.ErrNotExist): // deleted, not committed yet
			missing = true
		case err != nil:
			return err
		case !windowsPath(p):
			t.skipped[p] = "not a name Windows allows"
		case fi.Mode()&fs.ModeSymlink != 0:
			t.skipped[p] = "a symbolic link"
		case fi.IsDir():
			if _, err := os.Lstat(filepath.Join(t.top, p, ".git")); err == nil && !slices.Contains(t.repos, p) {
				if err := t.add(p); err != nil {
					return err
				}
			} else if err != nil {
				missing = true
			}
		case fi.Mode().IsRegular():
			t.files[p] = fi.Size()
		default:
			t.skipped[p] = "not a regular file"
		}
	}
	if !missing {
		return nil
	}
	if out, err = git(dir, nil, "ls-files", "-z", "--stage"); err != nil {
		return err
	}
	for line := range strings.SplitSeq(string(out), "\x00") {
		if rest, ok := strings.CutPrefix(line, "160000 "); ok {
			_, name, _ := strings.Cut(rest, "\t")
			if p := path.Join(rel, name); !slices.Contains(t.repos, p) {
				t.gone = append(t.gone, p)
			}
		}
	}
	return nil
}

// ignored returns those of paths that .gitignore excludes, whether or not they
// exist here; a directory's path ends in '/'. A path below a symbolic link here
// counts too, since git cannot tell: it is left alone. So does one below a
// submodule that is not checked out here, about which git refuses to answer.
func (t *tree) ignored(paths []string) (map[string]bool, error) {
	out := map[string]bool{}
	links := map[string]bool{}
	byRepo := map[string][]string{}
	for _, p := range paths {
		if t.belowLink(strings.TrimSuffix(p, "/"), links) {
			out[p] = true
			continue
		}
		if slices.ContainsFunc(t.gone, func(g string) bool { return strings.HasPrefix(p, g+"/") }) {
			out[p] = true
			continue
		}
		repo := ""
		for _, r := range t.repos {
			if strings.HasPrefix(p, r+"/") && len(r) > len(repo) {
				repo = r
			}
		}
		// The nested repository's own folder is its parent's to judge.
		if p == repo+"/" {
			continue
		}
		byRepo[repo] = append(byRepo[repo], strings.TrimPrefix(strings.TrimPrefix(p, repo), "/"))
	}
	for repo, list := range byRepo {
		// core.ignorecase: the paths are a Windows folder's, where a pattern
		// bin/ means Bin too.
		res, err := git(filepath.Join(t.top, repo), []byte(strings.Join(list, "\x00")+"\x00"),
			"-c", "core.ignorecase=true", "check-ignore", "-z", "--stdin")
		if ee, ok := errors.AsType[*exec.ExitError](err); err != nil && !(ok && ee.ExitCode() == 1) { // 1: none is
			return nil, err
		}
		for p := range strings.SplitSeq(string(res), "\x00") {
			if p != "" {
				if repo != "" {
					p = repo + "/" + p
				}
				out[p] = true
			}
		}
	}
	return out, nil
}

// belowLink reports whether p or a directory above it is a symbolic link here.
func (t *tree) belowLink(p string, known map[string]bool) bool {
	if p == "." || p == "" {
		return false
	}
	if v, ok := known[p]; ok {
		return v
	}
	v := t.belowLink(path.Dir(p), known)
	if !v {
		fi, err := os.Lstat(filepath.Join(t.top, p))
		v = err == nil && fi.Mode()&fs.ModeSymlink != 0
	}
	known[p] = v
	return v
}

var reserved = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9¹²³]|lpt[0-9¹²³]|conin\$|conout\$) *(\.|$)`)

// windowsPath reports whether Windows can hold every name of p.
func windowsPath(p string) bool {
	for name := range strings.SplitSeq(p, "/") {
		if strings.ContainsAny(name, `<>:"\|?*`) || strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 }) ||
			strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") || reserved.MatchString(name) {
			return false
		}
	}
	return true
}
