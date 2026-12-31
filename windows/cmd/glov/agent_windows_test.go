package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/harness"
	"github.com/akunzai/glov/windows/internal/project"
	"github.com/akunzai/glov/windows/internal/rpc"
	"github.com/akunzai/glov/windows/internal/share"
)

// projectDaemon starts an in-process glovd backed by a temporary %LOCALAPPDATA%\glov
// home, matching the production layout where conversation records live under
// <data>\sessions\<vm>, and returns an RPC client, home directory, and image cache directory.
func projectDaemon(t *testing.T) (*rpc.Client, string, string) {
	t.Helper()
	// Canonicalize TempDir so 8.3 short paths (such as RUNNER~1 on GitHub Actions)
	// match the canonical paths share.Check compares against glovd's data directory.
	local, err := share.Canonical(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOCALAPPDATA", local)
	t.Setenv("GLOV_HOME", "")

	home := filepath.Join(local, "glov")
	cache := filepath.Join(local, "glov-cache")
	baseDisk := filepath.Join(cache, "ubuntu", "base.vhdx")
	if err := os.MkdirAll(filepath.Dir(baseDisk), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(baseDisk, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	return serveDaemon(t, home, cache, baseDisk), home, cache
}

func initTestProjectRepo(t *testing.T, remoteURL string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "HelloFramework")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitRun("init", "-b", "main")
	if remoteURL != "" {
		gitRun("remote", "add", "origin", remoteURL)
	}
	root, err := share.Canonical(dir)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func testSetup(t *testing.T, c caller, cmd command, vm, root string) *projectSetup {
	t.Helper()
	setup, err := newProjectSetup(c, cmd, vm, root, newRepo(root, vm), map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	return setup
}

// A worktree whose repository glovd does not let it share is refused before
// the VM is created.
func TestALiveWorktreeWhoseRepositoryCannotBeSharedMakesNoVM(t *testing.T) {
	c, home, _ := projectDaemon(t)
	// glovd refuses a repository in its own data directory.
	main := filepath.Join(home, "main")
	root := filepath.Join(t.TempDir(), "wt")
	for _, args := range [][]string{
		{"init", "-b", "main", main},
		{"-C", main, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--allow-empty", "-m", "first"},
		{"-C", main, "worktree", "add", root},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	root, err := share.Canonical(root)
	if err != nil {
		t.Fatal(err)
	}
	vm := project.VMName(root)
	prof, _ := harness.Named("claude")
	cmd := command{name: "agent", agent: agentOptions{harness: "claude", sync: api.SyncLive}}
	if _, err := createProjectVM(t.Context(), c, cmd, testSetup(t, c, cmd, vm, root), prof, api.SyncLive, true); err == nil || !strings.Contains(err.Error(), "glovd's data directory") {
		t.Errorf("createProjectVM = %v, want the repository refused", err)
	}
	var vms []api.VMInfo
	if err := c.Call(t.Context(), api.MethodVMList, nil, &vms); err != nil || len(vms) != 0 {
		t.Errorf("VMs = %+v, %v; want none", vms, err)
	}
}

func TestCreateProjectVMThroughGitAllowsSessionsAndRefusesProtectedShares(t *testing.T) {
	c, home, cache := projectDaemon(t)
	root := initTestProjectRepo(t, "https://github.com/example/hello.git")
	vm := project.VMName(root)
	prof, err := harness.Named("claude")
	if err != nil {
		t.Fatal(err)
	}

	cmd := command{name: "agent", agent: agentOptions{harness: "claude", allowRemotes: true}}
	info, err := createProjectVM(t.Context(), c, cmd, testSetup(t, c, cmd, vm, root), prof, api.SyncGit, true)
	if err != nil {
		t.Fatalf("createProjectVM: %v", err)
	}

	if !info.Isolated || !slices.Contains(info.Harnesses, "claude") {
		t.Errorf("VM info = %+v, want isolated claude VM", info)
	}
	if info.Project == nil || !strings.EqualFold(info.Project.Path, root) || info.Project.Sync != api.SyncGit {
		t.Errorf("VM project = %+v, want path %q sync %q", info.Project, root, api.SyncGit)
	}

	var shares []api.ShareInfo
	if err := c.Call(t.Context(), api.MethodShareList, api.VMParams{VM: vm}, &shares); err != nil {
		t.Fatal(err)
	}
	wantSessions, err := share.Canonical(filepath.Join(home, harness.SessionsFolder, vm))
	if err != nil {
		t.Fatal(err)
	}
	idx := slices.IndexFunc(shares, func(s api.ShareInfo) bool { return s.Name == harness.SessionsShare })
	if idx < 0 {
		t.Fatalf("shares = %+v, missing %q", shares, harness.SessionsShare)
	}
	if s := shares[idx]; s.Mode != share.Live || s.GuestPath != harness.SessionsGuestPath || !strings.EqualFold(s.HostPath, wantSessions) {
		t.Errorf("sessions share = %+v, want live at %s -> %s", s, wantSessions, harness.SessionsGuestPath)
	}

	var grants api.SecretGrants
	if err := c.Call(t.Context(), api.MethodSecretGrants, api.SecretGrantParams{VM: vm}, &grants); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(grants.Names, "anthropic") {
		t.Errorf("grants = %v, want anthropic", grants.Names)
	}

	var repos api.SecretRepos
	if err := c.Call(t.Context(), api.MethodSecretRepos, api.SecretReposParams{VM: vm}, &repos); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(repos.Repos, "github.com/example/hello") {
		t.Errorf("repos = %v, want github.com/example/hello", repos.Repos)
	}

	// Project VMs cannot be frozen.
	if err := c.Call(t.Context(), api.MethodVMFreeze, api.VMParams{VM: vm}, nil); err == nil {
		t.Error("vm.freeze succeeded on a project VM")
	}

	// Disallowed host paths inside glovd's data directory, cache, or drive roots must still be refused.
	for _, bad := range []struct {
		s    share.Share
		want string
	}{
		{share.Share{Name: "data", HostPath: filepath.Join(home, "vms")}, "glovd's data directory"},
		{share.Share{Name: "records", HostPath: wantSessions}, "glovd's data directory"},
		{share.Share{Name: harness.SessionsShare, HostPath: filepath.Join(home, harness.SessionsFolder, "other-vm")}, "glovd's data directory"},
		{share.Share{Name: "imgcache", HostPath: cache}, "glovd's image cache"},
		{share.Share{Name: "root", HostPath: `C:\`}, "drive root"},
	} {
		err := c.Call(t.Context(), api.MethodShareAdd, api.ShareAddParams{VM: vm, Share: bad.s}, nil)
		if e, ok := errors.AsType[*proto.Error](err); !ok || e.Code != proto.CodeInvalidParams || !strings.Contains(e.Message, bad.want) {
			t.Errorf("share.add %+v = %v, want InvalidParams containing %q", bad.s, err, bad.want)
		}
	}
}

func TestCreateProjectVMLiveShareAddsSessionsAndProjectShares(t *testing.T) {
	c, _, _ := projectDaemon(t)
	root := initTestProjectRepo(t, "")
	vm := project.VMName(root)
	prof, err := harness.Named("claude")
	if err != nil {
		t.Fatal(err)
	}

	cmd := command{name: "agent", egress: "open", agent: agentOptions{harness: "claude", sync: api.SyncLive}}
	info, err := createProjectVM(t.Context(), c, cmd, testSetup(t, c, cmd, vm, root), prof, api.SyncLive, true)
	if err != nil {
		t.Fatalf("createProjectVM(--sync live): %v", err)
	}
	if info.Project == nil || info.Project.Sync != api.SyncLive {
		t.Errorf("VM project = %+v, want sync %q", info.Project, api.SyncLive)
	}

	var eg api.Egress
	if err := c.Call(t.Context(), api.MethodEgressList, api.EgressParams{VM: vm}, &eg); err != nil {
		t.Fatal(err)
	}
	if !eg.Open {
		t.Errorf("egress = %+v, want Open=true", eg)
	}

	var shares []api.ShareInfo
	if err := c.Call(t.Context(), api.MethodShareList, api.VMParams{VM: vm}, &shares); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(shares, func(s api.ShareInfo) bool { return s.Name == harness.SessionsShare && s.Mode == share.Live }) {
		t.Errorf("shares = %+v, missing live %s", shares, harness.SessionsShare)
	}
	if !slices.ContainsFunc(shares, func(s api.ShareInfo) bool {
		return s.Name == "project" && s.Mode == share.Live && strings.EqualFold(s.HostPath, root)
	}) {
		t.Errorf("shares = %+v, missing live project share for %s", shares, root)
	}
}
