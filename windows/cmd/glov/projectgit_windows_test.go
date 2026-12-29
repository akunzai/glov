package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akunzai/glov/windows/internal/project"
)

// noGuest is a glovd whose guest runs nothing.
type noGuest struct{}

func (noGuest) Call(context.Context, string, any, any) error { return errors.New("no guest") }

// gitProject is a project's repository with one commit on main, and a bare
// one in place of VM p's guest repository, which has that commit too.
func gitProject(t *testing.T) (repo hostRepo, guest string, git func(dir string, args ...string) string) {
	t.Helper()
	config := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(config, []byte("[user]\n\tname = t\n\temail = t@example.com\n[protocol \"file\"]\n\tallow = always\n[init]\n\tdefaultBranch = main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	git = func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	repo, guest = hostRepo{dir: t.TempDir()}, t.TempDir()
	git(repo.dir, "init", "-q")
	git(repo.dir, "commit", "-q", "--allow-empty", "-m", "one")
	git(guest, "init", "-q", "--bare")
	git(repo.dir, "remote", "add", project.Remote("p"), filepath.ToSlash(guest))
	git(repo.dir, "push", "-q", project.Remote("p"), "main")
	return repo, guest, git
}

func TestPushesToTheGuestSkipThePrePushHook(t *testing.T) {
	repo, guest, git := gitProject(t)
	hook := filepath.Join(repo.dir, ".git", "hooks", "pre-push")
	if err := os.MkdirAll(filepath.Dir(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	git(repo.dir, "commit", "-q", "--allow-empty", "-m", "two")
	repo.push(t.Context(), noGuest{}, "p", "/work")
	if got, want := git(guest, "rev-parse", "main"), git(repo.dir, "rev-parse", "main"); got != want {
		t.Errorf("push: the guest is at %s, want %s", got, want)
	}

	sha := git(guest, "rev-parse", "main")
	git(repo.dir, "commit", "-q", "--amend", "--allow-empty", "-m", "two, landed")
	if err := repo.pushBack("p", "main", sha); err != nil {
		t.Errorf("pushBack: %v", err)
	}
}

func TestFetchesFromTheGuestLeaveSubmodulesAlone(t *testing.T) {
	repo, guest, git := gitProject(t)
	sub := t.TempDir()
	git(sub, "init", "-q")
	git(sub, "commit", "-q", "--allow-empty", "-m", "sub")
	git(repo.dir, "submodule", "--quiet", "add", filepath.ToSlash(sub), "sub")
	git(repo.dir, "commit", "-q", "-m", "add sub")
	git(repo.dir, "push", "-q", project.Remote("p"), "main")

	// The guest moves the submodule to a commit the host does not have.
	clone := t.TempDir()
	git(clone, "clone", "-q", filepath.ToSlash(guest), ".")
	git(clone, "update-index", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",sub")
	git(clone, "commit", "-q", "-m", "move sub")
	git(clone, "push", "-q", "origin", "main")

	git(repo.dir, "config", "fetch.recurseSubmodules", "true")
	git(filepath.Join(repo.dir, "sub"), "remote", "set-url", "origin", filepath.ToSlash(filepath.Join(sub, "gone")))
	if !repo.fetch("p", "") {
		t.Error("the fetch went into the submodule")
	}
}

func TestGitNeverPromptsInTheTerminal(t *testing.T) {
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	repo, _, git := gitProject(t)
	git(repo.dir, "config", "alias.prompt", `!echo "$GIT_TERMINAL_PROMPT"`)
	for _, ssh := range []string{"", "ssh"} {
		repo.sshCommand = ssh
		if got, err := repo.git("prompt"); err != nil || got != "0" {
			t.Errorf("GIT_TERMINAL_PROMPT = %q, %v with GIT_SSH_COMMAND %q, want 0", got, err, ssh)
		}
	}
}
