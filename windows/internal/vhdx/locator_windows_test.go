package vhdx

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestParents(t *testing.T) {
	dir := t.TempDir()
	base, disk := filepath.Join(dir, "base.vhdx"), filepath.Join(dir, "disk.vhdx")
	if err := New(base, 1<<30); err != nil {
		t.Fatal(err)
	}
	if err := Differencing(disk, base, 1<<30); err != nil {
		t.Fatal(err)
	}
	if ps, err := Parents(base); err != nil || len(ps) != 0 {
		t.Errorf("Parents of a disk without one = %q, %v", ps, err)
	}
	absolute := func(ps []string) string {
		for _, p := range ps {
			if len(p) > 2 && p[1] == ':' && strings.EqualFold(filepath.Base(p), "base.vhdx") {
				return p
			}
		}
		return ""
	}
	ps, err := Parents(disk)
	if err != nil || absolute(ps) == "" {
		t.Fatalf("Parents = %q, %v", ps, err)
	}
	raw, err := os.ReadFile(disk)
	if err != nil {
		t.Fatal(err)
	}
	with := func(edit func([]byte)) ([]string, error) {
		b := bytes.Clone(raw)
		edit(b)
		if err := os.WriteFile(disk, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return Parents(disk)
	}

	// Whatever it names is returned as it is, and nothing is looked for. The
	// log, before the metadata, may hold an old copy.
	wide := func(s string) (b []byte) {
		for _, c := range utf16.Encode([]rune(s)) {
			b = le.AppendUint16(b, c)
		}
		return b
	}
	ps, err = with(func(b []byte) { copy(b[bytes.LastIndex(b, wide(absolute(ps))):], wide(`\\host\`)) })
	if err != nil || !slices.ContainsFunc(ps, func(p string) bool { return strings.HasPrefix(p, `\\host\`) }) {
		t.Errorf("Parents of a disk that names another computer = %q, %v", ps, err)
	}

	// A log left by a power cut may write anywhere but where that is.
	guid := bytes.Repeat([]byte{7}, 16)
	metadata := bytes.LastIndex(raw, []byte("metadata"))
	for _, tt := range []struct {
		name, kind string
		off, size  uint64
		at         int // where in the log
		guid       []byte
		ok         bool
	}{
		{"data", "desc", 64 << 20, 0, 0, guid, true},
		{"another log's entry", "desc", uint64(metadata), 0, 0, bytes.Repeat([]byte{8}, 16), true},
		{"the metadata", "desc", uint64(metadata) + 64<<10, 0, 0, guid, false},
		{"zeros over the metadata", "zero", 0, 1 << 30, 0, guid, false},
		{"the region table", "desc", 192 << 10, 0, 0, guid, false},
		{"the metadata, past the log's end", "desc", uint64(metadata), 0, -1, guid, false},
	} {
		_, err := with(func(b []byte) {
			for _, h := range headers {
				copy(b[h+48:], guid)
			}
			log, size := int(le.Uint64(b[headers[0]+72:])), int(le.Uint32(b[headers[0]+68:]))
			clear(b[log : log+size])
			e := make([]byte, 64+200*32)
			copy(e, "loge")
			copy(e[32:], tt.guid)
			le.PutUint32(e[8:], 8<<10)
			le.PutUint32(e[24:], 200) // more than fit the last 4 KiB
			for d := e[64:]; len(d) > 0; d = d[32:] {
				copy(d, "desc")
				le.PutUint64(d[16:], 64<<20)
			}
			d := e[len(e)-32:]
			copy(d, tt.kind)
			le.PutUint64(d[8:], tt.size)
			le.PutUint64(d[16:], tt.off)
			at := (tt.at*4<<10 + size) % size
			n := copy(b[log+at:log+size], e)
			copy(b[log:], e[n:])
		})
		if (err == nil) != tt.ok {
			t.Errorf("a log that writes %s: %v, want ok %v", tt.name, err, tt.ok)
		}
	}
	if _, err := with(func(b []byte) { copy(b, "x") }); err == nil {
		t.Error("read a file that is no disk")
	}
}
