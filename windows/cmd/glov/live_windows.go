package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/live"
	"github.com/akunzai/glov/windows/internal/service"
	"github.com/akunzai/glov/windows/internal/share"
	"golang.org/x/sys/windows"
)

// liveLogMax is how large an agent's log grows before it starts anew (the
// previous one kept as .old).
const liveLogMax = 4 << 20

// liveFiles are where glov keeps a live share's state and its agent's log:
// vms\<vm>\sync\<name>.live.json and .live.log in the glov home.
func liveFiles(vm, name string) (state, logFile string, err error) {
	dir, err := syncCacheDir(vm)
	if err != nil {
		return "", "", err
	}
	return filepath.Join(dir, name+".live.json"), filepath.Join(dir, name+".live.log"), nil
}

// runShareAgent keeps a live share in step (glov share agent, which glov
// starts in the background; see startShareAgent).
func runShareAgent(vm, name string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	k := &live.Keeper{
		VM: vm, Share: name,
		Log:  slog.New(slog.NewTextHandler(os.Stderr, nil)).With("vm", vm, "share", name),
		Dial: dialGlovd,
		StateFile: func(vm string) (string, error) {
			state, _, err := liveFiles(vm, name)
			return state, err
		},
		OpenHost: openLiveHost,
	}
	return k.Run(ctx)
}

// openLiveHost opens the host folder of live share sh.
func openLiveHost(sh api.ShareInfo, ex share.Excludes, keys map[string]live.HostKey) (*live.HostFolder, error) {
	hostPath, err := share.Canonical(sh.HostPath)
	if err != nil {
		return nil, fmt.Errorf("the host folder of share %s: %w", sh.Name, err)
	}
	if !strings.EqualFold(hostPath, sh.HostPath) {
		return nil, fmt.Errorf("the host folder of share %s, %s, is now %s (remove and add the share again)", sh.Name, sh.HostPath, hostPath)
	}
	root, err := os.OpenRoot(hostPath)
	if err != nil {
		return nil, err
	}
	host := live.NewHost(root, ex, keys)
	return &live.HostFolder{
		Side: host, Keys: host.Keys,
		Watch: func(changed func([]string), overflow func()) (func(), error) {
			w, err := live.WatchHost(hostPath, changed, overflow)
			if err != nil {
				return nil, err
			}
			return w.Close, nil
		},
		Close: func() { root.Close() },
	}, nil
}

// startShareAgent starts glov share agent for a live share in the
// background, detached from this console, logging to the share's agent
// log. An agent already running for it keeps the share, and the new one
// exits.
func startShareAgent(vm, name string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return startShareAgentOf(exe, vm, name)
}

// startShareAgentOf is startShareAgent with the glov at exe.
func startShareAgentOf(exe, vm, name string) error {
	_, logFile, err := liveFiles(vm, name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(logFile), 0o700); err != nil {
		return err
	}
	if fi, err := os.Stat(logFile); err == nil && fi.Size() > liveLogMax {
		os.Rename(logFile, logFile+".old")
	}
	out, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	start := func(flags uint32) error {
		cmd := exec.Command(exe, "share", "agent", vm, name)
		cmd.Stdout, cmd.Stderr = out, out
		cmd.Dir = filepath.Dir(exe) // not the shell's, which it would keep from being deleted
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	}
	// Out of the console's job, so that closing the terminal leaves it
	// running; a job that allows no breakaway keeps it.
	const detached = windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP
	if err := start(detached | windows.CREATE_BREAKAWAY_FROM_JOB); err != nil {
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return err
		}
		return start(detached)
	}
	return nil
}

// renewShareAgents starts the installed glov's agents for the live shares of
// the running VMs, after an install: glovd refuses those of an older revision
// (api.LiveAgent), and one that it takes back keeps its share.
func renewShareAgents(ctx context.Context) {
	c, err := dialGlovd(ctx, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "note: live shares may not be kept in step until their VMs are restarted: %v\n", err)
		return
	}
	defer c.Close()
	var vms []api.VMInfo
	if err := call(ctx, c, api.MethodVMList, nil, &vms); err != nil {
		fmt.Fprintf(os.Stderr, "note: live shares may not be kept in step until their VMs are restarted: %v\n", err)
		return
	}
	exe := filepath.Join(service.BinDir(), "glov.exe") // not the unpacked one, whose folder goes away
	for _, vm := range vms {
		if vm.State != "stopped" && vm.State != api.StateStorageUnavailable {
			ensureShareAgentsOf(ctx, c, exe, vm.Name)
		}
	}
}

// ensureShareAgents starts the agents of vm's live shares that run none.
func ensureShareAgents(ctx context.Context, c caller, vm string) {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "live shares not kept in step: %v\n", err)
		return
	}
	ensureShareAgentsOf(ctx, c, exe, vm)
}

func ensureShareAgentsOf(ctx context.Context, c caller, exe, vm string) {
	var list []api.ShareInfo
	var running []api.SyncProgress
	if call(ctx, c, api.MethodShareList, api.VMParams{VM: vm}, &list) != nil ||
		call(ctx, c, api.MethodShareStatus, api.ShareStatusParams{VM: vm}, &running) != nil {
		return
	}
	for _, s := range list {
		if s.Mode != share.Live || slices.ContainsFunc(running, func(p api.SyncProgress) bool { return p.Share == s.Name && p.Stage == api.StageLive }) {
			continue
		}
		if err := startShareAgentOf(exe, vm, s.Name); err != nil {
			fmt.Fprintf(os.Stderr, "live share %s not kept in step: %v\n", s.Name, err)
		}
	}
}
