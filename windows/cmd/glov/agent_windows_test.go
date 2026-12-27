package main

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Microsoft/go-winio/pkg/guid"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/daemon"
	"github.com/akunzai/glov/windows/internal/harness"
	"github.com/akunzai/glov/windows/internal/project"
	"github.com/akunzai/glov/windows/internal/provision"
	"github.com/akunzai/glov/windows/internal/rpc"
	"github.com/akunzai/glov/windows/internal/secret"
	"github.com/akunzai/glov/windows/internal/share"
	"github.com/akunzai/glov/windows/internal/store"
	"github.com/akunzai/glov/windows/internal/vmrun"
)

const testProjectOwner = "S-1-5-21-1-2-3-1001"

type fixedCaller string

func (u fixedCaller) User(net.Conn) (string, error) { return string(u), nil }

// stubRunner satisfies daemon.Runner without calling HCS or glov-broker.
type stubRunner struct{}

func (stubRunner) GuestEnds(string) int               { return 0 }
func (stubRunner) CheckWindows(context.Context) error { return nil }
func (stubRunner) NewID(context.Context) (string, error) {
	id, err := guid.NewV4()
	return id.String(), err
}

func (stubRunner) Start(vmrun.Spec) error                   { return nil }
func (stubRunner) Adopt(vmrun.Spec)                         {}
func (stubRunner) Stop(context.Context, string, bool) error { return nil }
func (stubRunner) Running(string) bool                      { return false }
func (stubRunner) Info(string) (string, *api.GuestService)  { return "stopped", nil }
func (stubRunner) WaitGuest(context.Context, string) error  { return vmrun.ErrNotRunning }
func (stubRunner) Release(vmrun.Spec) error                 { return nil }
func (stubRunner) ExecStart(context.Context, string, vmrun.ExecParams) (string, error) {
	return "", vmrun.ErrNotRunning
}
func (stubRunner) ExecRead(string, string, int, int) (vmrun.Read, error) {
	return vmrun.Read{}, vmrun.ErrNotRunning
}
func (stubRunner) ExecKill(context.Context, string, string) error { return vmrun.ErrNotRunning }
func (stubRunner) ExecSpool(context.Context, string, vmrun.ExecParams, vmrun.Spool) (string, bool, error) {
	return "", false, vmrun.ErrNotRunning
}
func (stubRunner) ExecEnd(context.Context, string, string) error { return vmrun.ErrNotRunning }
func (stubRunner) GuestCall(context.Context, string, string, any, any) error {
	return vmrun.ErrNotRunning
}
func (stubRunner) DialSSH(context.Context, string) (io.ReadWriteCloser, error) {
	return nil, vmrun.ErrNotRunning
}
func (stubRunner) DialDisplay(context.Context, string) (net.Conn, error) {
	return nil, vmrun.ErrNotRunning
}
func (stubRunner) ExecRunning(string) int            { return 0 }
func (stubRunner) ExecLost(string)                   {}
func (stubRunner) Usage(string) (vmrun.Usage, error) { return vmrun.Usage{}, vmrun.ErrNotRunning }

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

	secrets := &secret.Store{Dir: filepath.Join(home, "secrets"), Values: &secret.Memory{}}
	if _, err := secrets.Set("anthropic", []string{"api.anthropic.com"}, "test-anthropic-token-0123456789", nil, ""); err != nil {
		t.Fatal(err)
	}

	d := &daemon.Daemon{
		Owner:   testProjectOwner,
		Store:   store.Store{Root: home},
		Cache:   cache,
		Version: "test",
		CADir:   filepath.Join(home, "egress-ca"),
		Secrets: secrets,
		VMs:     stubRunner{},
		Callers: fixedCaller(testProjectOwner),
		Prepare: func(context.Context, string, func(string)) (daemon.Image, error) {
			return daemon.Image{Release: "ubuntu-test", BaseDisk: baseDisk}, nil
		},
		NewDisk: func(disk, _ string, _ uint64) error {
			return os.WriteFile(disk, nil, 0o600)
		},
		Provision: func(context.Context, provision.VM, func(string)) error { return nil },
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("daemon.Serve: %v", err)
		}
	})

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	client := rpc.New(conn, nil)
	t.Cleanup(func() { client.Close() })
	var info api.Info
	if err := client.Call(t.Context(), api.MethodInfo, nil, &info); err != nil {
		t.Fatal(err)
	}
	return client, home, cache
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

func TestCreateProjectVMThroughGitAllowsSessionsAndRefusesProtectedShares(t *testing.T) {
	c, home, cache := projectDaemon(t)
	root := initTestProjectRepo(t, "https://github.com/example/hello.git")
	vm := project.VMName(root)
	prof, err := harness.Named("claude")
	if err != nil {
		t.Fatal(err)
	}

	cmd := command{name: "agent", agent: agentOptions{harness: "claude", allowRemotes: true}}
	refreshed := map[string]bool{}
	info, err := createProjectVM(t.Context(), c, cmd, vm, root, hostRepo{dir: root}, prof, api.SyncGit, true, refreshed)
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
	info, err := createProjectVM(t.Context(), c, cmd, vm, root, hostRepo{dir: root}, prof, api.SyncLive, true, map[string]bool{})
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
