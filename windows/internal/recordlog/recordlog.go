// Package recordlog keeps records as JSON lines in a file, which past a size
// is renamed to <path>.1, replacing that.
package recordlog

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
)

// locks serialise every append and read of one path: on Windows a file that
// is open cannot be renamed, so a read must not overlap a rotation.
var locks sync.Map // path -> *sync.Mutex

func lock(path string) (unlock func()) {
	m, _ := locks.LoadOrStore(path, &sync.Mutex{})
	m.(*sync.Mutex).Lock()
	return m.(*sync.Mutex).Unlock
}

// Append adds r to the log at path, rotating it past limit bytes. A failure
// to write is dropped.
func Append(path string, limit int64, r any) {
	data, err := json.Marshal(r, json.Deterministic(true))
	if err != nil {
		return
	}
	data = append(data, '\n')
	defer lock(path)()
	if st, err := os.Stat(path); err == nil && st.Size() >= limit {
		os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(data)
}

// Page is what Read returns; pass Cursor back to read only what comes after.
type Page[R any] struct {
	Records []R    `json:"records"`
	Cursor  string `json:"cursor"`
}

// Read returns the records after cursor (all of them), or without one the
// last limit, of those keep takes (nil takes all). The cursor names the file
// (by its file ID) and offset read up to, so it survives one rotation.
func Read[R any](path, cursor string, limit int, keep func(R) bool) Page[R] {
	defer lock(path)()
	var records []R
	var current chunk[R]
	if id, offset, ok := parseCursor(cursor); ok {
		if same := readLines[R](path, offset, &id); same.id == id {
			current = same
		} else {
			// Rotated since: finish the file the cursor was in, then read
			// the new one from its start.
			records = readLines[R](path+".1", offset, &id).records
			current = readLines[R](path, 0, nil)
		}
	} else {
		cursor = ""
		records = readLines[R](path+".1", 0, nil).records
		current = readLines[R](path, 0, nil)
	}
	records = append(records, current.records...)
	if keep != nil {
		kept := records[:0]
		for _, r := range records {
			if keep(r) {
				kept = append(kept, r)
			}
		}
		records = kept
	}
	if cursor == "" && len(records) > limit {
		records = records[len(records)-limit:]
	}
	if records == nil {
		records = []R{}
	}
	return Page[R]{Records: records, Cursor: fmt.Sprintf("%d:%d", current.id, current.end)}
}

type chunk[R any] struct {
	records []R
	// id is of the file actually read (0: none), so a rotation during the
	// read cannot pair it with another file's offset.
	id  uint64
	end int64
}

func parseCursor(s string) (uint64, int64, bool) {
	a, b, ok := strings.Cut(s, ":")
	if !ok {
		return 0, 0, false
	}
	id, err1 := strconv.ParseUint(a, 10, 64)
	offset, err2 := strconv.ParseInt(b, 10, 64)
	return id, offset, err1 == nil && err2 == nil && offset >= 0
}

// readLines reads the complete lines of path from offset on, and the offset
// after the last one (a line still being written waits). With ifID, only
// when the file is that one (else just its ID, offset 0, nothing read).
func readLines[R any](path string, offset int64, ifID *uint64) chunk[R] {
	f, err := os.Open(path)
	if err != nil {
		return chunk[R]{}
	}
	defer f.Close()
	id, err := fileID(f)
	if err != nil {
		return chunk[R]{}
	}
	st, err := f.Stat()
	if err != nil {
		return chunk[R]{}
	}
	c := chunk[R]{id: id, end: offset}
	if ifID != nil && *ifID != id || st.Size() < offset {
		c.end = 0
		return c
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return c
	}
	data, err := io.ReadAll(f)
	last := bytes.LastIndexByte(data, '\n')
	if err != nil || last < 0 {
		return c
	}
	for line := range bytes.SplitSeq(data[:last], []byte{'\n'}) {
		var r R
		if json.Unmarshal(line, &r) == nil {
			c.records = append(c.records, r)
		}
	}
	c.end = offset + int64(last+1)
	return c
}
