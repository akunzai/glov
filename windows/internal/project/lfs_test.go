package project

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// lfsPair is a pair whose guest committed two versions of an LFS file.
func lfsPair(t *testing.T) *pair {
	t.Helper()
	if exec.Command("git", "lfs", "version").Run() != nil {
		t.Skip("no git-lfs")
	}
	p := newPair(t)
	p.guestCommits()
	for _, dir := range []string{p.Dir, p.guest} {
		p.in(dir, "lfs", "install", "--local")
	}
	p.write(p.guest, ".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	p.in(p.guest, "add", ".gitattributes")
	p.commit(p.guest, "x.bin", "first\n")
	p.commit(p.guest, "x.bin", strings.Repeat("second", 1000))
	return p
}

func TestLandBringsTheGuestsLFSFiles(t *testing.T) {
	t.Parallel()
	p := lfsPair(t)
	// As over SSH: the last argument runs in the guest's shell.
	ssh := filepath.Join(t.TempDir(), "my ssh")
	if err := os.WriteFile(ssh, []byte("#!/bin/sh\nfor c; do :; done\nexec sh -c \"$c\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	p.SSH = `"` + filepath.ToSlash(ssh) + `" -F "/no config"`
	p.in(p.Dir, "config", "ssh.variant", "ssh")
	p.in(p.Dir, "remote", "set-url", "glov-t", "glov-t:"+p.guest)
	if err := p.Land("", agree); err != nil {
		t.Fatal(err)
	}
	p.said("with 2 LFS files (1 MiB)")
	if got := p.read(p.Dir, "x.bin"); got != strings.Repeat("second", 1000) {
		t.Errorf("x.bin has %d bytes", len(got))
	}
	if got := p.in(p.Dir, "status", "--porcelain"); got != "" {
		t.Errorf("status %q", got)
	}
}

// A guest's content that is not what the commit points to is not taken for it.
func TestLandNamesLFSContentTheGuestLacks(t *testing.T) {
	t.Parallel()
	p := lfsPair(t)
	filepath.WalkDir(filepath.Join(p.guest, ".git", "lfs", "objects"), func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			os.Chmod(path, 0o600)
			os.WriteFile(path, []byte("other"), 0o600)
		}
		return nil
	})
	if err := p.Land("", agree); err == nil {
		t.Error("landed")
	}
	p.said("warning: the guest does not have the content of LFS file")
}
