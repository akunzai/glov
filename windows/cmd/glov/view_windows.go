package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/daemon"
	"github.com/akunzai/glov/windows/internal/viewer"
	"github.com/akunzai/glov/windows/internal/viewer/window"
	"github.com/akunzai/glov/windows/internal/winsec"
)

// runView is glov view: a window onto a Windows VM until it is closed or
// Ctrl+C.
func runView(cmd command) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	me, err := winsec.CurrentSID()
	if err != nil {
		return err
	}
	// Started once if need be. After that the window waits for glovd rather
	// than start one that glov host install or uninstall has just stopped.
	dialCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c, err := dialGlovd(dialCtx, nil)
	if err != nil {
		return err
	}
	vm, err := viewable(dialCtx, c, cmd.vm)
	c.Close()
	if err != nil {
		return err
	}
	conn := &viewer.Redialer{Dial: func(ctx context.Context) (viewer.Client, error) {
		c, err := daemon.Dial(ctx, api.Pipe(me), me, nil)
		if err != nil {
			return nil, err
		}
		return c, nil
	}}
	defer conn.Close()
	return window.Run(ctx, viewer.Title(vm.Name, ""), window.Icon(vm), func(changed func()) *viewer.Viewer {
		fmt.Fprintln(os.Stderr, viewer.Hint(vm.Name, "", cmd.readOnly))
		return viewer.New(conn, viewer.Options{VM: vm.Name, ReadOnly: cmd.readOnly, Local: true, LogFPS: cmd.logFPS, Log: os.Stderr, Changed: changed})
	})
}

// viewable returns the VM ref, which need not run yet, and refuses a Linux VM.
func viewable(ctx context.Context, c caller, ref string) (api.VMInfo, error) {
	var vm api.VMInfo
	if err := call(ctx, c, api.MethodVMStatus, api.VMParams{VM: ref}, &vm); err != nil {
		return vm, err
	}
	if vm.OS != api.Windows {
		return vm, fmt.Errorf("VM %s runs Linux and has no screen: see its console with glov vm console %s", vm.Name, vm.Name)
	}
	return vm, nil
}
