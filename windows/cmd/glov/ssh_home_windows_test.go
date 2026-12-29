package main

import (
	"os"
	"path/filepath"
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
