package peer

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/akunzai/glov/guest/internal/mirror"
)

// Bounds of one sync.apply call, as glovd's own share sync has them: under the
// 1 MiB frame with the data in base64.
const (
	applyBudget = 900 << 10
	applyChunk  = 512 << 10
	applyMaxOps = 256
)

type syncResult struct {
	path                        string
	written, deleted, unchanged int
	bytes                       int64
	failures                    []mirror.Failure
}

// syncTree makes the project's folder on the other VM a copy of t. What
// .gitignore excludes is neither sent nor deleted there.
func syncTree(s *session, t *tree, to target) (*syncResult, error) {
	var opened struct {
		Path string `json:"path"`
	}
	if err := s.call("peer.sync", to, &opened); err != nil {
		return nil, err
	}
	there, err := s.manifest("")
	if err != nil {
		return nil, err
	}
	res := &syncResult{path: opened.Path}

	// Windows finds names in any case, so both sides are compared that way.
	mine, dirs := map[string]string{}, map[string]bool{}
	for p := range t.files {
		mine[strings.ToLower(p)] = p
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			dirs[strings.ToLower(d)] = true
		}
	}
	found := map[string]mirror.Entry{} // by path here
	var extra []string
	for _, e := range there {
		low := strings.ToLower(e.Path)
		if e.Dir {
			if !dirs[low] {
				extra = append(extra, e.Path+"/")
			}
		} else if p, ok := mine[low]; ok {
			found[p] = e
		} else {
			extra = append(extra, e.Path)
		}
	}
	keep, err := t.ignored(extra)
	if err != nil {
		return nil, err
	}
	a := &applier{s: s}
	if err := a.add(mirror.Op{Op: "mkdir"}); err != nil {
		return nil, err
	}
	var rmdirs []string
	for _, p := range extra {
		if keep[p] || t.isSkipped(strings.TrimSuffix(p, "/")) {
			continue
		}
		if d, ok := strings.CutSuffix(p, "/"); ok {
			rmdirs = append(rmdirs, d)
			continue
		}
		res.deleted++
		if err := a.add(mirror.Op{Op: "delete", Path: p}); err != nil {
			return nil, err
		}
	}
	// Deepest first: a path sorts after every directory above it.
	slices.Sort(rmdirs)
	for _, d := range slices.Backward(rmdirs) {
		if err := a.add(mirror.Op{Op: "rmdir", Path: d}); err != nil {
			return nil, err
		}
	}
	for _, p := range slices.Sorted(maps.Keys(t.files)) {
		// The other side's spelling, under which it records what is written.
		as := p
		if e, ok := found[p]; ok {
			as = e.Path
		}
		if h := found[p].Hash; h != "" {
			same, err := hasHash(filepath.Join(t.top, p), h)
			if err != nil {
				return nil, err
			}
			if same {
				res.unchanged++
				continue
			}
		}
		if err := a.file(filepath.Join(t.top, p), as); err != nil {
			return nil, err
		}
		res.written++
	}
	if err := a.flush(true); err != nil {
		return nil, err
	}
	res.bytes, res.failures = a.bytes, a.failures
	return res, nil
}

func (t *tree) isSkipped(p string) bool {
	for ; p != "."; p = path.Dir(p) {
		if _, ok := t.skipped[p]; ok {
			return true
		}
	}
	return false
}

func hasHash(file, want string) (bool, error) {
	f, err := os.Open(file)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == want, nil
}

// applier sends operations in sync.apply calls of bounded size.
type applier struct {
	s        *session
	ops      []mirror.Op
	size     int
	bytes    int64
	failures []mirror.Failure
}

func cost(op mirror.Op) int { return 200 + 2*len(op.Path) + (len(op.Data)+2)/3*4 }

func (a *applier) add(op mirror.Op) error {
	if len(a.ops) > 0 && (a.size+cost(op) > applyBudget || len(a.ops) >= applyMaxOps) {
		if err := a.flush(false); err != nil {
			return err
		}
	}
	a.ops = append(a.ops, op)
	a.size += cost(op)
	return nil
}

func (a *applier) flush(commit bool) error {
	var res mirror.ApplyResult
	err := a.s.call("sync.apply", struct {
		Ops    []mirror.Op `json:"ops"`
		Commit bool        `json:"commit"`
	}{a.ops, commit}, &res)
	a.ops, a.size = nil, 0
	a.failures = append(a.failures, res.Failures...)
	return err
}

// file streams one file, to be called as. Its hash is of the bytes sent, so a file that changes
// meanwhile still arrives as it was read, and the next sync sends it again.
func (a *applier) file(local, as string) error {
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	for offset := int64(0); ; {
		buf := make([]byte, applyChunk)
		n, err := io.ReadFull(f, buf)
		end := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		if err != nil && !end {
			return fmt.Errorf("reading %s: %w", local, err)
		}
		h.Write(buf[:n])
		op := mirror.Op{Op: "write", Path: as, Offset: offset, Data: buf[:n], End: end}
		if end {
			op.Hash = hex.EncodeToString(h.Sum(nil))
		}
		if err := a.add(op); err != nil {
			return err
		}
		offset += int64(n)
		a.bytes += int64(n)
		if end {
			return nil
		}
	}
}
