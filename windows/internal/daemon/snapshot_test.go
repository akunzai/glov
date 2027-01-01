package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/store"
)

func TestSnapshots(t *testing.T) {
	var made []string
	f, call := lifecycle(t, func(d *Daemon) {
		d.NewDisk = func(disk, parent string, size uint64) error {
			rel, _ := filepath.Rel(filepath.Dir(disk), parent)
			made = append(made, filepath.Base(disk)+"<"+filepath.ToSlash(rel))
			return os.WriteFile(disk, nil, 0o600)
		}
		// A merge writes what the child holds into its parent: here the
		// parent is the file the child's name says it builds on.
		d.MergeDisk = func(child string) error {
			r, _ := d.Store.Load(testOwner, "dev")
			b, _ := os.ReadFile(child)
			return os.WriteFile(d.disks(r).snapshot(r.Head), b, 0o600)
		}
	})
	me := testOwner
	dir := f.st.Dir("dev")
	disk := filepath.Join(dir, DiskFile)
	snapDisk := func(name string) string { return filepath.Join(dir, SnapshotsDir, name, DiskFile) }
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	list := func() api.SnapshotList {
		t.Helper()
		var l api.SnapshotList
		if err := call(api.MethodSnapshotList, api.VMParams{VM: "dev"}, &l); err != nil {
			t.Fatal(err)
		}
		return l
	}
	names := func(l api.SnapshotList) (out []string) {
		for _, s := range l.Snapshots {
			n := s.Name
			if s.Current {
				n += "*"
			}
			out = append(out, n)
		}
		return out
	}
	setAllow := func(hosts ...string) {
		r, _ := f.st.Load(me, "dev")
		r.Egress = &store.Egress{Allow: hosts}
		if err := f.st.Save(r); err != nil {
			t.Fatal(err)
		}
	}
	write := func(s string) {
		if err := os.WriteFile(disk, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if l := list(); len(l.Snapshots) != 0 || l.Describe() != "no snapshots" {
		t.Errorf("new VM's snapshots = %+v", l)
	}
	for _, bad := range []string{"", ".hidden", "a/b", "a b", "a.", strings.Repeat("x", 65)} {
		if err := call(api.MethodSnapshotCreate, api.SnapshotParams{VM: "dev", Name: bad}, nil); !isInvalid(err) {
			t.Errorf("create %q err = %v", bad, err)
		}
	}

	setAllow("a.example")
	write("one")
	if err := call(api.MethodSnapshotCreate, api.SnapshotParams{VM: "dev", Name: "before"}, nil); err != nil {
		t.Fatal(err)
	}
	if read(snapDisk("before")) != "one" || read(disk) != "" || !slices.Equal(made, []string{"next-0-before.vhdx<snapshots/before/disk.vhdx"}) {
		t.Errorf("create: snapshot %q, disk %q, made %v", read(snapDisk("before")), read(disk), made)
	}
	if err := call(api.MethodSnapshotCreate, api.SnapshotParams{VM: "dev", Name: "before"}, nil); !isInvalid(err) {
		t.Errorf("a second snapshot of one name err = %v", err)
	}

	setAllow("a.example", "b.example")
	write("two")
	if err := call(api.MethodSnapshotCreate, api.SnapshotParams{VM: "dev", Name: "after"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := names(list()); !slices.Equal(got, []string{"before", "after*"}) {
		t.Errorf("snapshots = %v", got)
	}

	// Starting grants the VM every disk of its chain, newest first.
	if err := call(api.MethodVMStart, api.VMParams{VM: "dev"}, nil); err != nil {
		t.Fatal(err)
	}
	if s := f.started[0]; !slices.Equal(s.Snapshots, []string{snapDisk("after"), snapDisk("before")}) {
		t.Errorf("started with snapshots %v", s.Snapshots)
	}
	for _, m := range []string{api.MethodSnapshotCreate, api.MethodSnapshotRevert, api.MethodSnapshotDelete} {
		if err := call(m, api.SnapshotParams{VM: "dev", Name: "x"}, nil); err == nil || !strings.Contains(err.Error(), "disk-only") {
			t.Errorf("%s while running err = %v", m, err)
		}
	}
	if err := call(api.MethodVMStop, api.VMParams{VM: "dev"}, nil); err != nil {
		t.Fatal(err)
	}

	// Revert: a fresh disk on the snapshot, its allowlist back.
	write("three")
	setAllow("a.example", "b.example", "c.example")
	added, _ := f.st.Load(me, "dev")
	added.Harnesses = []string{"codex"}
	f.st.Save(added)
	made = nil
	var vm api.VMInfo
	if err := call(api.MethodSnapshotRevert, api.SnapshotParams{VM: "dev", Name: "before"}, &vm); err != nil || vm.Name != "dev" {
		t.Fatalf("revert = %+v, %v", vm, err)
	}
	r, _ := f.st.Load(me, "dev")
	if len(r.Harnesses) != 0 {
		t.Errorf("a harness the disk no longer has is still listed: %v", r.Harnesses)
	}
	if read(disk) != "" || !slices.Equal(made, []string{"next-1-before.vhdx<snapshots/before/disk.vhdx"}) || r.Head != "before" || r.Disk != 1 ||
		!slices.Equal(r.Egress.Allow, []string{"a.example"}) {
		t.Errorf("after revert: disk %q, made %v, head %q, disk count %d, allow %v", read(disk), made, r.Head, r.Disk, r.Egress.Allow)
	}
	if err := call(api.MethodSnapshotRevert, api.SnapshotParams{VM: "dev", Name: "nope"}, nil); err == nil || !strings.Contains(err.Error(), "it has before, after") {
		t.Errorf("revert to a missing snapshot err = %v", err)
	}

	// Through MCP, a revert only narrows: the owner narrowed the allowlist
	// and turned MCP edits off after "after" was taken with both wider.
	r.Egress = &store.Egress{Allow: []string{"b.example"}, PrivateAllow: []string{"nas.lan"}}
	f.st.Save(r)
	{
		rr, _ := f.st.Load(me, "dev")
		for i := range rr.Snapshots {
			if rr.Snapshots[i].Name == "after" {
				rr.Snapshots[i].Egress.MCPEdits = true
				rr.Snapshots[i].Egress.PrivateAllow = []string{"nas.lan", "old.lan"}
			}
		}
		f.st.Save(rr)
	}
	if err := call(api.MethodSnapshotRevert, api.SnapshotParams{VM: "dev", Name: "after", MCP: true}, nil); err != nil {
		t.Fatal(err)
	}
	r, _ = f.st.Load(me, "dev")
	if !slices.Equal(r.Egress.Allow, []string{"b.example"}) || !slices.Equal(r.Egress.PrivateAllow, []string{"nas.lan"}) || r.Egress.MCPEdits {
		t.Errorf("MCP revert widened egress: %+v", *r.Egress)
	}
	// The owner's revert restores the snapshot in full.
	if err := call(api.MethodSnapshotRevert, api.SnapshotParams{VM: "dev", Name: "after"}, nil); err != nil {
		t.Fatal(err)
	}
	if r, _ = f.st.Load(me, "dev"); !slices.Equal(r.Egress.Allow, []string{"a.example", "b.example"}) || !r.Egress.MCPEdits {
		t.Errorf("owner revert = %+v", *r.Egress)
	}
	if err := call(api.MethodSnapshotRevert, api.SnapshotParams{VM: "dev", Name: "before"}, nil); err != nil {
		t.Fatal(err)
	}

	// before has a later snapshot: refused. after is a leaf the disk does
	// not build on: removed.
	if err := call(api.MethodSnapshotDelete, api.SnapshotParams{VM: "dev", Name: "before"}, nil); !isInvalid(err) || !strings.Contains(err.Error(), "after") {
		t.Errorf("delete a snapshot with a later one err = %v", err)
	}
	if err := call(api.MethodSnapshotDelete, api.SnapshotParams{VM: "dev", Name: "after"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(snapDisk("after"))); !os.IsNotExist(err) {
		t.Errorf("deleted snapshot's folder: %v", err)
	}
	// Deleting the snapshot the disk builds on keeps what the disk holds.
	write("four")
	if err := call(api.MethodSnapshotDelete, api.SnapshotParams{VM: "dev", Name: "before"}, nil); err != nil {
		t.Fatal(err)
	}
	r, _ = f.st.Load(me, "dev")
	if read(disk) != "four" || r.Head != "" || len(r.Snapshots) != 0 {
		t.Errorf("after deleting the head: disk %q, head %q, snapshots %v", read(disk), r.Head, r.Snapshots)
	}
	if _, err := os.Stat(filepath.Join(dir, SnapshotsDir)); !os.IsNotExist(err) {
		t.Errorf("snapshots folder after deleting the last one: %v", err)
	}
}

func TestSnapshotsAndTemplate(t *testing.T) {
	f, call := lifecycle(t, func(d *Daemon) {
		d.NewDisk = func(disk, parent string, size uint64) error { return os.WriteFile(disk, nil, 0o600) }
		d.MergeDisk = func(string) error { return nil }
	})
	r, _ := f.st.Load(testOwner, "dev")
	r.Egress = &store.Egress{Allow: []string{}}
	f.st.Save(r)
	os.WriteFile(filepath.Join(f.st.Dir("dev"), DiskFile), []byte("installed"), 0o600)
	if err := call(api.MethodVMFreeze, api.VMParams{VM: "dev"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := call(api.MethodSnapshotCreate, api.SnapshotParams{VM: "dev", Name: "tools"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := call(api.MethodVMFreeze, api.VMParams{VM: "dev"}, nil); !isInvalid(err) || !strings.Contains(err.Error(), "tools") {
		t.Errorf("freeze with snapshots err = %v", err)
	}
	// A reset goes back to the template; the snapshot stays to revert to.
	if err := call(api.MethodVMReset, api.VMParams{VM: "dev"}, nil); err != nil {
		t.Fatal(err)
	}
	if r, _ = f.st.Load(testOwner, "dev"); r.Head != "" || len(r.Snapshots) != 1 {
		t.Errorf("after reset: head %q, snapshots %v", r.Head, r.Snapshots)
	}
	if err := call(api.MethodVMStart, api.VMParams{VM: "dev"}, nil); err != nil {
		t.Fatal(err)
	}
	if s := f.started[0]; len(s.Snapshots) != 0 || s.Template == "" {
		t.Errorf("started after reset with %+v", s)
	}
}
