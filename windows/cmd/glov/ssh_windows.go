package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/live"
	"github.com/akunzai/glov/windows/internal/rpc"
	"github.com/akunzai/glov/windows/internal/service"
	"github.com/akunzai/glov/windows/internal/store"
	"github.com/akunzai/glov/windows/internal/winsec"
)

// sshFilesFor is where glov keeps vm's SSH client files: vms\<vm> in the
// glov home.
func sshFilesFor(vm string) (sshFiles, error) {
	return sshFiles{store.Store{Root: service.Home()}.Dir(vm)}, nil
}

// openSSHTool finds one of Windows' OpenSSH client programs (ssh,
// ssh-keygen): the copy of Microsoft's installer first, which is newer than the
// optional feature's and may be what the user's ssh_config is written for, then
// the feature's, then PATH, where Git's may come first.
func openSSHTool(name string) (string, error) {
	for _, dir := range []string{
		filepath.Join(os.Getenv("ProgramFiles"), "OpenSSH"),
		filepath.Join(os.Getenv("SystemRoot"), "System32", "OpenSSH"),
	} {
		p := filepath.Join(dir, name+".exe")
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	p, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s not found: add Windows' OpenSSH Client (Settings > System > Optional features)", name)
	}
	return p, nil
}

// runSSH signs in to vm's guest as sshUser with ssh, or runs a command
// there, and exits with ssh's exit code.
func runSSH(ctx context.Context, c *rpc.Client, vm string, extra []string) error {
	var info api.VMInfo
	if err := call(ctx, c, api.MethodVMStatus, api.VMParams{VM: vm}, &info); err != nil {
		return err
	}
	if info.OS == api.Windows {
		return fmt.Errorf("VM %s runs Windows: glov ssh is for Linux VMs; use glov exec %s -- <command>", info.Name, info.Name)
	}
	if info.State != "running" {
		return fmt.Errorf("VM %s is %s: glov vm start %s", info.Name, info.State, info.Name)
	}
	ssh, err := openSSHTool("ssh")
	if err != nil {
		return err
	}
	files, err := sshFilesFor(info.Name)
	if err != nil {
		return err
	}
	pub, err := ensureKey(files, info.Name)
	if err != nil {
		return err
	}
	// The guest may be new, or newer than the key: set it up every time.
	code, out, err := guestRun(ctx, c, info.Name, []string{"/bin/sh", "-c", sshSetup, "sh", pub})
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("setting up SSH in the guest exited %d: %s", code, strings.TrimSpace(string(out)))
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(ssh, sshArgs(info.Name, files, sshRelayCommand(self, info.Name), info.Isolated, extra)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Ctrl+C belongs to ssh and the remote command now.
	signal.Ignore(os.Interrupt)
	err = cmd.Run()
	if e, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitCode(e.ExitCode())
	}
	return err
}

// ensureKey creates files' key pair with ssh-keygen unless it exists, and
// returns the public key's line.
func ensureKey(files sshFiles, vm string) (string, error) {
	if _, err := os.Stat(files.key()); errors.Is(err, os.ErrNotExist) {
		keygen, err := openSSHTool("ssh-keygen")
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(files.dir, 0o700); err != nil {
			return "", err
		}
		os.Remove(files.key() + ".pub")
		out, err := exec.Command(keygen, "-q", "-t", "ed25519", "-N", "", "-C", "glov@"+vm, "-f", files.key()).CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("ssh-keygen: %v: %s", err, strings.TrimSpace(string(out)))
		}
	}
	if _, err := os.Stat(files.key() + ".pub"); errors.Is(err, os.ErrNotExist) { // ssh-keygen was ended between the two
		keygen, err := openSSHTool("ssh-keygen")
		if err != nil {
			return "", err
		}
		pub, err := exec.Command(keygen, "-y", "-P", "", "-f", files.key()).Output()
		if err != nil {
			return "", fmt.Errorf("the public half of the SSH key %s: ssh-keygen -y: %w (delete that file to make a new key)", files.key(), err)
		}
		if err := os.WriteFile(files.key()+".pub", pub, 0o600); err != nil {
			return "", err
		}
	}
	// The key lives in the glov home, whose every file glovd checks at
	// start; ssh-keygen's own ACLs would stop it.
	me, err := winsec.CurrentSID()
	if err != nil {
		return "", err
	}
	for _, f := range []string{files.key(), files.key() + ".pub"} {
		if err := winsec.ProtectFile(f, me); err != nil {
			return "", err
		}
	}
	pub, err := os.ReadFile(files.key() + ".pub")
	if err != nil {
		return "", fmt.Errorf("the SSH key's public half: %w (delete %s to make a new key)", err, files.key())
	}
	return strings.TrimSpace(string(pub)), nil
}

// vmRemains reports a VM called vm in this shell's glov home.
func vmRemains(vm string) bool {
	_, err := os.Lstat(filepath.Join(store.Store{Root: service.Home()}.Dir(vm), "vm.json"))
	return !errors.Is(err, os.ErrNotExist)
}

// removeSSHFiles drops a deleted VM's SSH client files, so a new VM of the
// same name gets a new key and is not taken for a changed host, and its
// live shares' state. A live share's agent may hold its log open for a
// few seconds more, until it sees the VM gone (live.VMPoll). A folder that
// still has a vm.json is a VM's glovd did not delete: glovd's home is not
// this shell's then.
func removeSSHFiles(vm string) {
	files, err := sshFilesFor(vm)
	if err != nil {
		return
	}
	if vmRemains(vm) {
		return
	}
	for deadline := time.Now().Add(3 * live.VMPoll); os.RemoveAll(files.dir) != nil && time.Now().Before(deadline); {
		time.Sleep(200 * time.Millisecond)
	}
}

// runSSHRelay is ssh's ProxyCommand: it pipes stdin and stdout to vm's sshd
// through glovd.
func runSSHRelay(ctx context.Context, vm string) error {
	conn, err := dialGlovdSSH(ctx, vm)
	if err != nil {
		return err
	}
	defer conn.Close()
	var once sync.Once
	done := make(chan struct{})
	end := func() { once.Do(func() { close(done) }) }
	go func() { io.Copy(conn, os.Stdin); end() }()
	go func() { io.Copy(os.Stdout, conn); end() }()
	<-done
	return nil
}
