// Package files implements the file.* methods. File contents are never logged.
package files

import (
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/akunzai/glov/guest/proto"
)

// MaxRead is the largest length file.read accepts.
const MaxRead = 524288

type PathParams struct {
	Path string `json:"path"`
}

type StatResult struct {
	Exists bool       `json:"exists"`
	IsDir  bool       `json:"isDir"`
	Size   int64      `json:"size"`
	MTime  *time.Time `json:"mtime"` // null when the path does not exist
}

func Stat(p PathParams) (StatResult, error) {
	if err := needPath(p.Path); err != nil {
		return StatResult{}, err
	}
	fi, err := os.Stat(p.Path)
	if os.IsNotExist(err) {
		return StatResult{}, nil
	}
	if err != nil {
		return StatResult{}, proto.FromOS(err)
	}
	return StatResult{true, fi.IsDir(), fi.Size(), utc(fi.ModTime())}, nil
}

type Entry struct {
	Name  string    `json:"name"`
	IsDir bool      `json:"isDir"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
	// Other marks what file.read cannot give: a link to a folder or to
	// nothing, a special file, or a name that is not UTF-8.
	Other bool `json:"other,omitzero"`
}

type ListParams struct {
	Path string `json:"path"`
	// Limit is the most entries to answer with; 0 for all of them, which an
	// older host asks for.
	Limit int `json:"limit"`
	// After is the Next of the answer to go on from.
	After []byte `json:"after"`
}

type ListResult struct {
	Entries []Entry `json:"entries"`
	// Next is the last name when the limit left some out: not a count, as
	// entries may come and go meanwhile, and not text, as it may not be UTF-8.
	Next []byte `json:"next,omitempty"`
}

// List lists a directory. A name that is not UTF-8, which JSON cannot carry, has
// U+FFFD in place of what is wrong: it is seen, though not found by that name.
func List(p ListParams) (ListResult, error) {
	if err := needPath(p.Path); err != nil {
		return ListResult{}, err
	}
	if p.Limit < 0 {
		return ListResult{}, proto.Errorf(proto.CodeInvalidParams, "limit must be >= 0")
	}
	des, err := os.ReadDir(p.Path)
	if err != nil {
		return ListResult{}, proto.FromOS(err)
	}
	res := ListResult{Entries: []Entry{}}
	if len(p.After) > 0 { // ReadDir sorts by name
		i := sort.Search(len(des), func(i int) bool { return des[i].Name() > string(p.After) })
		des = des[i:]
	}
	if p.Limit > 0 && len(des) > p.Limit {
		des = des[:p.Limit]
		res.Next = []byte(des[p.Limit-1].Name())
	}
	for _, de := range des {
		fi, err := de.Info()
		if err != nil { // removed while listing
			continue
		}
		other := !utf8.ValidString(de.Name())
		if !fi.IsDir() && !fi.Mode().IsRegular() {
			to, err := os.Stat(filepath.Join(p.Path, de.Name()))
			other = other || err != nil || !to.Mode().IsRegular()
		}
		res.Entries = append(res.Entries, Entry{strings.ToValidUTF8(de.Name(), "\uFFFD"), fi.IsDir(), fi.Size(), *utc(fi.ModTime()), other})
	}
	return res, nil
}

type ReadParams struct {
	Path   string `json:"path"`
	Offset int64  `json:"offset"`
	Length int    `json:"length"`
}

type ReadResult struct {
	Data []byte `json:"data"`
	EOF  bool   `json:"eof"`
}

func Read(p ReadParams) (ReadResult, error) {
	if err := needPath(p.Path); err != nil {
		return ReadResult{}, err
	}
	if p.Offset < 0 || p.Length < 0 || p.Length > MaxRead {
		return ReadResult{}, proto.Errorf(proto.CodeInvalidParams, "offset must be >= 0 and length within 0..%d", MaxRead)
	}
	if err := notPipe(p.Path); err != nil {
		return ReadResult{}, err
	}
	f, err := os.Open(p.Path)
	if err != nil {
		return ReadResult{}, proto.FromOS(err)
	}
	defer f.Close()
	buf := make([]byte, p.Length)
	n, err := f.ReadAt(buf, p.Offset)
	if err != nil && err != io.EOF {
		return ReadResult{}, proto.FromOS(err)
	}
	fi, err := f.Stat()
	if err != nil {
		return ReadResult{}, proto.FromOS(err)
	}
	return ReadResult{buf[:n], p.Offset+int64(n) >= fi.Size()}, nil
}

type WriteParams struct {
	Path     string `json:"path"`
	Offset   int64  `json:"offset"`
	Data     []byte `json:"data"`
	Truncate bool   `json:"truncate"`
	Mkdirs   bool   `json:"mkdirs"`
}

type WriteResult struct {
	Size int64 `json:"size"`
}

func Write(p WriteParams) (WriteResult, error) {
	if err := needPath(p.Path); err != nil {
		return WriteResult{}, err
	}
	if p.Offset < 0 || p.Truncate && p.Offset != 0 {
		return WriteResult{}, proto.Errorf(proto.CodeInvalidParams, "truncate is only valid at offset 0")
	}
	if p.Mkdirs {
		if err := os.MkdirAll(filepath.Dir(p.Path), 0o755); err != nil {
			return WriteResult{}, proto.FromOS(err)
		}
	}
	if err := notPipe(p.Path); err != nil {
		return WriteResult{}, err
	}
	flags := os.O_WRONLY | os.O_CREATE
	if p.Truncate {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(p.Path, flags, 0o644)
	if err != nil {
		return WriteResult{}, proto.FromOS(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(p.Data, p.Offset); err != nil {
		return WriteResult{}, proto.FromOS(err)
	}
	fi, err := f.Stat()
	if err != nil {
		return WriteResult{}, proto.FromOS(err)
	}
	return WriteResult{fi.Size()}, nil
}

type RemoveParams struct {
	Path      string `json:"path"`
	Recursive bool   `json:"recursive"`
}

func Remove(p RemoveParams) (struct{}, error) {
	if err := needPath(p.Path); err != nil {
		return struct{}{}, err
	}
	if _, err := os.Lstat(p.Path); err != nil { // RemoveAll would report success for a missing path
		return struct{}{}, proto.FromOS(err)
	}
	remove := os.Remove
	if p.Recursive {
		remove = os.RemoveAll
	}
	if err := remove(p.Path); err != nil {
		return struct{}{}, proto.FromOS(err)
	}
	return struct{}{}, nil
}

// notPipe refuses a named pipe, whose opening waits for the other end, perhaps
// for ever, and a socket.
func notPipe(path string) error {
	if fi, err := os.Stat(path); err == nil && fi.Mode()&(os.ModeNamedPipe|os.ModeSocket) != 0 {
		return proto.Errorf(proto.CodeInvalidParams, "%s is a named pipe or a socket", path)
	}
	return nil
}

func needPath(path string) error {
	if path == "" {
		return proto.Errorf(proto.CodeInvalidParams, "path is required")
	}
	return nil
}

func utc(t time.Time) *time.Time { t = t.UTC(); return &t }
