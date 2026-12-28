package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/daemon"
	"github.com/akunzai/glov/windows/internal/relay"
	"github.com/akunzai/glov/windows/internal/rpc"
	"github.com/akunzai/glov/windows/internal/viewer"
	"github.com/akunzai/glov/windows/internal/viewer/window"
	"github.com/akunzai/glov/windows/internal/winsec"
)

// runRelay is glov relay: what --remote runs on the computer that has the VMs.
func runRelay() error {
	me, err := winsec.CurrentSID()
	if err != nil {
		return err
	}
	return relay.Serve(context.Background(), os.Stdin, os.Stdout, relay.Host{Version: version, Dial: func(ctx context.Context) (*rpc.Client, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		c, err := daemon.Dial(ctx, api.Pipe(me), me, nil)
		if errors.Is(err, daemon.ErrNotRunning) {
			return nil, proto.Errorf(relay.CodeNotRunning, "it runs while its user is signed in to Windows; there, any glov command starts it")
		}
		return c, err
	}})
}

const (
	remoteTimeout = 30 * time.Second
	// askTimeout is for a user whom ssh asks for a password.
	askTimeout = 2 * time.Minute
)

// runRemote runs one of remoteCommands on the glovd of another computer.
func runRemote(cmd command) error {
	if err := endWithChildren(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	o := relay.Options{Host: cmd.remote.host, Home: cmd.remote.home, Batch: !isConsole(os.Stdin)}
	wait := askTimeout
	if o.Batch {
		wait = remoteTimeout
	}
	dialCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	c, err := relay.Dial(dialCtx, o)
	if err != nil {
		return err
	}
	defer c.Close()
	callCtx, cancel := context.WithTimeout(ctx, remoteTimeout)
	defer cancel()
	switch cmd.name {
	case "vm list":
		vms, err := c.List(callCtx)
		if err != nil {
			return err
		}
		for i := range vms {
			vms[i] = cleanVM(vms[i])
		}
		printVMs(vms, "no VMs on "+o.Host)
	case "vm status":
		var vm api.VMInfo
		if err := call(callCtx, c, api.MethodVMStatus, api.VMParams{VM: cmd.vm}, &vm); err != nil {
			return err
		}
		fmt.Println(relay.Clean(vm.Describe()))
	case "vm screenshot":
		p := api.ScreenshotParams{VM: cmd.vm}
		if cmd.maxWidth > 0 {
			p.MaxWidth = &cmd.maxWidth
		}
		var shot api.Screenshot
		if err := call(callCtx, c, api.MethodScreenshot, p, &shot); err != nil {
			return err
		}
		if err := relay.CheckPicture(shot.PNG); err != nil {
			return err
		}
		if err := os.WriteFile(cmd.output, shot.PNG, 0o666); err != nil {
			return err
		}
		fmt.Printf("%s: %dx%d\n", cmd.output, shot.Width, shot.Height)
	case "view":
		return viewRemote(ctx, callCtx, c, o, cmd)
	}
	return nil
}

func cleanVM(vm api.VMInfo) api.VMInfo {
	vm.Name, vm.Engine, vm.State = relay.Clean(vm.Name), relay.Clean(vm.Engine), relay.Clean(vm.State)
	return vm
}

// viewRemote is runView over a relay, beginning with the connection c.
func viewRemote(ctx, callCtx context.Context, c *relay.Conn, o relay.Options, cmd command) error {
	var vm api.VMInfo
	if err := call(callCtx, c, api.MethodVMStatus, api.VMParams{VM: cmd.vm}, &vm); err != nil {
		return err
	}
	// A Linux VM of a Mac has a screen, and a Mac tells no OS.
	if c.Hello.OS == relay.Windows && vm.OS != api.Windows {
		return fmt.Errorf("VM %s on %s runs Linux and has no screen", relay.Clean(vm.Name), o.Host)
	}
	conn := &viewer.Redialer{Dial: func(ctx context.Context) (viewer.Client, error) {
		if first := c; first != nil {
			c = nil
			return first, nil
		}
		// Nobody looks at the terminal behind a window for a password prompt.
		o.Batch = true
		again, err := relay.Dial(ctx, o)
		if err != nil {
			return nil, err
		}
		return again, nil
	}}
	defer conn.Close()
	return window.Run(ctx, viewer.Title(relay.Clean(vm.Name), o.Host), window.Icon(vm), func(changed func()) *viewer.Viewer {
		fmt.Fprintln(os.Stderr, viewer.Hint(relay.Clean(vm.Name), o.Host, cmd.readOnly))
		return viewer.New(conn, viewer.Options{VM: vm.Name, ReadOnly: cmd.readOnly, LogFPS: cmd.logFPS, Log: os.Stderr, Changed: changed})
	})
}

// endWithChildren has Windows end what glov starts, ssh and what that runs,
// when glov ends, also when it is killed: glov is in a job whose only handle it
// has. https://learn.microsoft.com/en-us/windows/win32/procthread/job-objects
func endWithChildren() error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("CreateJobObject: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE}}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return fmt.Errorf("SetInformationJobObject: %w", err)
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		return fmt.Errorf("AssignProcessToJobObject: %w", err)
	}
	return nil
}
