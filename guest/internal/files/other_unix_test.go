//go:build !windows

package files

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestListMarksWhatReadCannotGive(t *testing.T) {
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	for _, err := range []error{
		os.WriteFile(at("file"), []byte("x"), 0o644), os.Mkdir(at("dir"), 0o755), syscall.Mkfifo(at("fifo"), 0o644),
		os.Symlink("file", at("to-file")), os.Symlink("dir", at("to-dir")), os.Symlink("gone", at("dangling")),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	res, err := List(ListParams{Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"file": false, "dir": false, "to-file": false, "fifo": true, "to-dir": true, "dangling": true}
	if len(res.Entries) != len(want) {
		t.Errorf("entries %+v", res.Entries)
	}
	for _, e := range res.Entries {
		if e.Other != want[e.Name] {
			t.Errorf("%s: other %v", e.Name, e.Other)
		}
	}
	done := make(chan error, 1)
	go func() { _, err := Read(ReadParams{at("fifo"), 0, 1}); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("read a named pipe")
		}
	case <-time.After(5 * time.Second):
		t.Error("reading a named pipe waits for a writer")
	}
}

func TestWriteRefusesANamedPipe(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := Write(WriteParams{Path: fifo, Data: []byte("x"), Truncate: true}); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("written")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still opening it")
	}
}
