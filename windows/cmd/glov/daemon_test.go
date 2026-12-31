package main

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/daemon"
	"github.com/akunzai/glov/windows/internal/provision"
	"github.com/akunzai/glov/windows/internal/rpc"
	"github.com/akunzai/glov/windows/internal/secret"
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
func (stubRunner) CheckStorage(context.Context) error { return nil }
func (stubRunner) NewID(context.Context) (string, error) {
	return uuid.New().String(), nil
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
func (stubRunner) StartCommand(string, vmrun.ExecParams, string, int) (*vmrun.Command, error) {
	return nil, vmrun.ErrNotRunning
}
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

// serveDaemon starts an in-process glovd in home whose VMs never run, with
// the anthropic secret stored, and returns a client of it.
func serveDaemon(t *testing.T, home, cache, baseDisk string) *rpc.Client {
	t.Helper()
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
	return client
}
