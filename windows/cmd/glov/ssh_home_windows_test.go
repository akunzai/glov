package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeletingAVMLeavesAnotherHomesVM(t *testing.T) {
	local, moved := t.TempDir(), t.TempDir()
	t.Setenv("LOCALAPPDATA", local)
	put := func(path ...string) string {
		t.Helper()
		p := filepath.Join(path...)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	there := func(p string) bool {
		_, err := os.Stat(p)
		return err == nil
	}
	disk := put(local, "glov", "vms", "dev", "disk.vhdx")
	put(local, "glov", "vms", "dev", "vm.json")
	key := put(moved, "vms", "dev", "id_ed25519")

	t.Setenv("GLOV_HOME", moved)
	removeSSHFiles("dev")
	if !there(disk) {
		t.Fatal("deleted the VM of the same name in the default home")
	}
	if there(key) {
		t.Error("left the deleted VM's key")
	}

	// This shell names one home, the glovd that deleted its VM has another.
	t.Setenv("GLOV_HOME", "")
	removeSSHFiles("dev")
	if !there(disk) {
		t.Fatal("deleted a VM glovd did not")
	}
}

func TestSSHHostsAreOfTheHomeInUse(t *testing.T) {
	local, moved := t.TempDir(), filepath.Join(t.TempDir(), "home")
	t.Setenv("LOCALAPPDATA", local)
	hosts := func(home string) string {
		b, _ := os.ReadFile(filepath.Join(home, "ssh_config"))
		return string(b)
	}
	add := func() {
		t.Helper()
		files, err := sshFilesFor("dev")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writeSSHConfig("dev", files); err != nil {
			t.Fatal(err)
		}
	}
	standard := filepath.Join(local, "glov")
	t.Setenv("GLOV_HOME", "")
	add()
	before := hosts(standard)

	t.Setenv("GLOV_HOME", moved)
	add()
	if !strings.Contains(hosts(moved), "Host glov-dev\n") {
		t.Error("the VM's host is not in the home in use")
	}
	if err := new(hostRepo).useSSH("dev"); err != nil {
		t.Error(err)
	}
	removeSSHHost("dev")
	if strings.Contains(hosts(moved), "glov-dev") {
		t.Error("left the deleted VM's host")
	}
	if got := hosts(standard); got != before {
		t.Errorf("changed the default home's hosts to %q", got)
	}

	// As in removeSSHFiles: a VM that is still there keeps its host.
	t.Setenv("GLOV_HOME", "")
	vm := filepath.Join(standard, "vms", "dev")
	if err := os.MkdirAll(vm, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vm, "vm.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	removeSSHHost("dev")
	if got := hosts(standard); got != before {
		t.Errorf("dropped the host of a VM glovd did not delete: %q", got)
	}
}
