package peer

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/akunzai/glov/guest/internal/mirror"
)

// inProject resolves p, as typed after "vm:", from the current directory's
// counterpart on the other VM, to a path below the project's folder.
func inProject(sub, p string) (string, error) {
	p = strings.ReplaceAll(p, `\`, "/")
	rel := path.Join(sub, p)
	if strings.HasPrefix(p, "/") || strings.Contains(p, ":") || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("%s is outside the project's folder on the other VM, the only one glov-peer reaches", p)
	}
	if rel == "." {
		rel = ""
	}
	if gitDir(rel) != "" {
		return "", errGitDir
	}
	return rel, nil
}

var errGitDir = errors.New("a git repository is never copied: its config could name programs that git here would run")

// gitDir returns p up to its first component that git takes for a repository,
// in any case, or "".
func gitDir(p string) string {
	end := 0
	for part := range strings.SplitSeq(p, "/") {
		end += len(part)
		if strings.EqualFold(part, ".git") {
			return p[:end]
		}
		end++
	}
	return ""
}

// bareRepos returns the directories that may be a repository whatever their
// name, whose config git run there would use. Every one has a HEAD; the rest of
// it may be missing here and come with another copy.
// https://git-scm.com/docs/git-config#Documentation/git-config.txt-safebareRepository
func bareRepos(entries []mirror.Entry) map[string]bool {
	bare := map[string]bool{}
	for _, e := range entries {
		if dir, name := path.Split(e.Path); name == "HEAD" {
			bare[strings.TrimSuffix(dir, "/")] = true
		}
	}
	return bare
}

type copyResult struct {
	files  int
	bytes  int64
	failed []string
}

// copyBack copies rel (a file, or a directory and what is in it) from the
// other VM to dest, as cp -r does: into dest when that is a directory. The
// names come from the other VM, so every write goes through an os.Root on the
// folder copied into.
func copyBack(s *session, to target, rel, dest string) (*copyResult, error) {
	if err := s.call("peer.copy", to, nil); err != nil {
		return nil, err
	}
	base := rel
	if base == "" {
		base = to.Project
	}
	dir, name := filepath.Split(filepath.Clean(dest))
	if fi, err := os.Stat(dest); err == nil && fi.IsDir() {
		dir, name = dest, path.Base(base)
	}
	if dir == "" {
		dir = "."
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	entries, err := s.manifest(rel)
	if err != nil {
		return nil, err
	}
	res := &copyResult{}
	if len(entries) == 0 && rel != "" {
		n, err := s.fetch(root, rel, name)
		if err != nil {
			return nil, err
		}
		return &copyResult{files: 1, bytes: n}, nil
	}
	if err := root.MkdirAll(name, 0o755); err != nil {
		return nil, err
	}
	gitDirs := map[string]bool{}
	bare := bareRepos(entries)
	if bare[rel] {
		return nil, errGitDir
	}
	for _, e := range entries {
		below := e.Path
		if rel != "" {
			// The other VM spells the folder in its own case.
			if len(e.Path) <= len(rel) || !strings.EqualFold(e.Path[:len(rel)+1], rel+"/") {
				return nil, fmt.Errorf("the other VM listed %q, which is not below %s", e.Path, rel)
			}
			below = e.Path[len(rel)+1:]
		}
		if !fs.ValidPath(below) {
			return nil, fmt.Errorf("the other VM listed an invalid path %q", e.Path)
		}
		g := gitDir(e.Path)
		for d := e.Path; g == "" && d != "."; d = path.Dir(d) {
			if bare[d] {
				g = d
			}
		}
		if g != "" {
			if !gitDirs[g] {
				gitDirs[g] = true
				res.failed = append(res.failed, fmt.Sprintf("%s: %v", g, errGitDir))
			}
			continue
		}
		local := path.Join(filepath.ToSlash(name), below)
		if e.Error != "" {
			res.failed = append(res.failed, fmt.Sprintf("%s: %s", e.Path, e.Error))
			continue
		}
		if e.Dir {
			if err := root.MkdirAll(local, 0o755); err != nil {
				return nil, err
			}
			continue
		}
		n, err := s.fetch(root, e.Path, local)
		if err != nil {
			res.failed = append(res.failed, fmt.Sprintf("%s: %v", e.Path, err))
			if _, answered := errors.AsType[*remoteError](err); !answered {
				return res, err
			}
			continue
		}
		res.files++
		res.bytes += n
	}
	return res, nil
}

// remoteError is a refusal of one file, after which the others can still be
// copied.
type remoteError struct{ error }

// fetch copies one file, starting again when it changes between two chunks. It
// is written beside local and renamed at the end, so one cut short leaves an
// older file as it was.
func (s *session) fetch(root *os.Root, from, local string) (int64, error) {
	var f *os.File
	name, mode := path.Join(path.Dir(local), "."+rand.Text()[:12]+".glov-sync"), fs.FileMode(0o666)
	if fi, err := root.Lstat(local); err == nil {
		if mode = fi.Mode().Perm(); !fi.Mode().IsRegular() {
			name = local // a link is written through
		}
	}
	defer func() {
		if f != nil {
			f.Close()
			if name != local {
				root.Remove(name) // gone when it was renamed
			}
		}
	}()
	for range 3 {
		offset, key := int64(0), ""
		for {
			var c mirror.ReadResult
			err := s.call("sync.read", struct {
				Path   string `json:"path"`
				Offset int64  `json:"offset"`
			}{from, offset}, &c)
			if err != nil {
				return 0, asRemote(err)
			}
			if f == nil { // only once there is something to write
				f, err = root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, mode)
				if name != local && errors.Is(err, fs.ErrPermission) { // the folder takes no new file; the old one may take the content
					name = local
					f, err = root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, mode)
				}
				if err != nil {
					return 0, err
				}
			}
			if offset > 0 && c.Key != key {
				break
			}
			if _, err := f.WriteAt(c.Data, offset); err != nil {
				return 0, err
			}
			key, offset = c.Key, offset+int64(len(c.Data))
			if c.EOF {
				if err := f.Close(); err != nil || name == local {
					return offset, err
				}
				return offset, root.Rename(name, local)
			}
			if len(c.Data) == 0 {
				return 0, io.ErrUnexpectedEOF
			}
		}
		if err := f.Truncate(0); err != nil {
			return 0, err
		}
	}
	return 0, &remoteError{errors.New("it keeps changing while it is read")}
}
