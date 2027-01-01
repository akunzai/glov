package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// chunk is the most file.read returns at once (docs/guest-protocol.md).
const chunk = 512 << 10

// guestFS is a VM's file system through the Guest Service's file methods.
type guestFS interface {
	call(method string, params, result any) error
	// mkdirs creates directories, with their parents.
	mkdirs(dirs []string) error
}

type fileStat struct {
	Exists bool  `json:"exists"`
	IsDir  bool  `json:"isDir"`
	Size   int64 `json:"size"`
}

type fileEntry struct {
	Name  string `json:"name"`
	IsDir bool   `json:"isDir"`
	Other bool   `json:"other"` // nothing file.read can give
}

// copied counts what glov cp moved; skipped lists what it left out.
type copied struct {
	files   int
	bytes   int64
	skipped []string
}

// toGuest copies the host file or tree src to the guest path dst; a
// directory's contents land in dst.
func toGuest(g guestFS, src, dst string) (copied, error) {
	var c copied
	fi, err := os.Stat(src)
	if err != nil {
		return c, err
	}
	if !fi.IsDir() {
		return c, putFile(g, src, dst, &c)
	}
	var dirs []string
	err = filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		to := path.Join(dst, filepath.ToSlash(rel))
		switch {
		case d.IsDir():
			dirs = append(dirs, to)
		case d.Type().IsRegular():
			return putFile(g, p, to, &c)
		default:
			c.skipped = append(c.skipped, p)
		}
		return nil
	})
	if err != nil {
		return c, err
	}
	// file.write creates a file's parents; this also creates the empty
	// directories.
	return c, g.mkdirs(dirs)
}

// psQuote doubles what ends a single-quoted PowerShell string: ' and its
// typographic forms.
var psQuote = strings.NewReplacer("'", "''", "\u2018", "\u2018\u2018", "\u2019", "\u2019\u2019", "\u201A", "\u201A\u201A", "\u201B", "\u201B\u201B")

// mkdirScripts are the PowerShell commands that create dirs, with their
// parents, each short enough for a Windows command line (32,767 characters).
func mkdirScripts(dirs []string) []string {
	var scripts []string
	var b strings.Builder
	for _, d := range dirs {
		if b.Len() > 0 && b.Len()+len(d) > 16<<10 {
			scripts = append(scripts, b.String())
			b.Reset()
		}
		if b.Len() == 0 {
			b.WriteString("$ErrorActionPreference='Stop';")
		}
		b.WriteString("[void][IO.Directory]::CreateDirectory('" + psQuote.Replace(d) + "');")
	}
	if b.Len() > 0 {
		scripts = append(scripts, b.String())
	}
	return scripts
}

func putFile(g guestFS, src, dst string, c *copied) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, chunk)
	var off int64
	for {
		n, err := io.ReadFull(f, buf)
		if n > 0 || off == 0 {
			p := map[string]any{"path": dst, "offset": off, "data": buf[:n], "mkdirs": true}
			if off == 0 {
				p["truncate"] = true
			}
			if werr := g.call("file.write", p, nil); werr != nil {
				return fmt.Errorf("%s: %w", dst, werr)
			}
			off += int64(n)
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	c.files++
	c.bytes += off
	return nil
}

// fromGuest copies the guest file or tree src to the host path dst; a
// directory's contents land in dst.
func fromGuest(g guestFS, src, dst string) (copied, error) {
	var c copied
	var st fileStat
	if err := g.call("file.stat", map[string]string{"path": src}, &st); err != nil {
		return c, err
	}
	if !st.Exists {
		return c, fmt.Errorf("%s does not exist in the guest", src)
	}
	if !st.IsDir {
		return c, getFile(g, src, dst, &c)
	}
	return c, getTree(g, src, dst, &c)
}

// listPart entries fit in an answer, which holds 1 MiB; listParts bounds what
// a hostile guest can go on answering with.
const (
	listPart  = 500
	listParts = 400
)

// listDir lists a guest folder in parts. An older Guest Service answers with
// all of it at once.
func listDir(g guestFS, dir string) ([]fileEntry, error) {
	var all []fileEntry
	var after []byte
	for range listParts {
		var list struct {
			Entries []fileEntry `json:"entries"`
			Next    []byte      `json:"next"`
		}
		if err := g.call("file.list", map[string]any{"path": dir, "after": after, "limit": listPart}, &list); err != nil {
			return nil, err
		}
		all = append(all, list.Entries...)
		if len(list.Next) == 0 {
			return all, nil
		}
		after = list.Next
	}
	return nil, fmt.Errorf("the folder has more than %d entries", listPart*listParts)
}

func getTree(g guestFS, src, dst string, c *copied) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := listDir(g, src)
	if err != nil {
		return fmt.Errorf("%s: %w", src, err)
	}
	for _, e := range entries {
		if e.Other || e.Name == "" || e.Name == "." || e.Name == ".." || filepath.Base(e.Name) != e.Name {
			c.skipped = append(c.skipped, path.Join(src, e.Name))
			continue
		}
		from, to := path.Join(src, e.Name), filepath.Join(dst, e.Name)
		// Never write through a link or junction already in the host tree:
		// it could lead out of the folder the copy allowlist let in.
		if fi, err := os.Lstat(to); err == nil && !(e.IsDir && fi.IsDir() || !e.IsDir && fi.Mode().IsRegular()) {
			c.skipped = append(c.skipped, to)
			continue
		}
		var err error
		if e.IsDir {
			err = getTree(g, from, to, c)
		} else {
			err = getFile(g, from, to, c)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// getFile copies the guest's file src to dst. It writes beside dst and
// renames at the end, so a copy cut short leaves an older dst as it was.
func getFile(g guestFS, src, dst string, c *copied) (err error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(dst); err == nil {
		dst = real // written through, not replaced
	}
	fi, err := os.Stat(dst)
	direct := err == nil && !fi.IsDir() && !fi.Mode().IsRegular() // a device, such as NUL
	var f *os.File
	if direct {
		f, err = os.OpenFile(dst, os.O_WRONLY, 0)
	} else {
		// The name is one a live share leaves out.
		f, err = os.CreateTemp(filepath.Dir(dst), ".*.glov-sync")
	}
	if err != nil {
		return err
	}
	if !direct {
		defer func() {
			if err == nil {
				err = os.Rename(f.Name(), dst)
			}
			if err != nil {
				os.Remove(f.Name())
				return
			}
			c.files++
		}()
	}
	var off int64
	for {
		var r struct {
			Data []byte `json:"data"`
			EOF  bool   `json:"eof"`
		}
		if err := g.call("file.read", map[string]any{"path": src, "offset": off, "length": chunk}, &r); err != nil {
			f.Close()
			return fmt.Errorf("%s: %w", src, err)
		}
		if _, err := f.Write(r.Data); err != nil {
			f.Close()
			return err
		}
		off += int64(len(r.Data))
		if r.EOF || len(r.Data) == 0 {
			break
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if direct {
		c.files++
	}
	c.bytes += off
	return nil
}
