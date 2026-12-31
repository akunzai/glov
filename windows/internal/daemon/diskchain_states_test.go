package daemon

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/akunzai/glov/windows/internal/api"
)

// failAt makes every step called name fail.
func (v *diskVM) failAt(name string) {
	v.hit = func(step string) error {
		if step == name {
			return errStep
		}
		return nil
	}
}

func (v *diskVM) refuses(op, snapshot string, want ...string) {
	v.t.Helper()
	err := v.run(op, snapshot)
	for _, w := range want {
		if err == nil || !strings.Contains(err.Error(), w) {
			v.t.Errorf("%s %s = %v, want %q", op, snapshot, err, w)
		}
	}
}

func (v *diskVM) wants(data string) {
	v.t.Helper()
	if got, err := holds(v.disk()); got != data {
		v.t.Errorf("the disk holds %q, %v; want %q", got, err, data)
	}
}

// A disk that glov vm configure grew without saving its record is merged into
// nothing until the command is run again.
func TestADiskLargerThanItsRecordIsNotMerged(t *testing.T) {
	for op, setup := range map[string]string{"delete": "create", "freeze": "freeze", "create": "create"} {
		t.Run(op, func(t *testing.T) {
			v := newDiskVM(t, false)
			v.must(setup, "a")
			v.write("work")
			save := v.failSaves()
			v.refuses("grow", "", "")
			save()
			name := "a"
			if op == "create" {
				name = "b"
			}
			was := v.tree()
			v.refuses(op, name, "glov vm configure")
			if _, err := os.Stat(v.disk()); err != nil {
				t.Errorf("disks were %v, are %v", was, v.tree())
			}
			v.must("start", "")
			v.must("grow", "")
			v.must(op, name)
			v.wants("work")
		})
	}
}

// oldFreeze and oldCreate leave what an older glov did when it could not save
// the record: a template or snapshot it does not list, with the disk on it.
func (v *diskVM) oldFreeze() { v.orphan(filepath.Join(v.dir, TemplateFile)) }
func (v *diskVM) oldCreate() { v.orphan(v.snap("x")) }

func (v *diskVM) orphan(path string) {
	v.t.Helper()
	v.under = path
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.Rename(v.disk(), path),
		writeDisk(v.disk(), fakeDisk{Parent: path, Data: "newer", Size: 8 << 30})); err != nil {
		v.t.Fatal(err)
	}
}

// An older glov's snapshot delete put the merged snapshot in the disk's place,
// or only removed the disk, and did not save the record.
func TestAnOlderGlovsSnapshotDeleteIsFinished(t *testing.T) {
	for _, stored := range []bool{false, true} {
		for _, gap := range []bool{false, true} {
			for _, step := range []string{"", "rename", "save", "remove"} {
				v := newDiskVM(t, stored)
				v.must("freeze", "")
				v.must("create", "a")
				v.write("work")
				if err := errors.Join(v.d.MergeDisk(v.disk()), os.Remove(v.disk())); err != nil {
					t.Fatal(err)
				}
				if !gap {
					if err := os.Rename(v.snap("a"), v.disk()); err != nil {
						t.Fatal(err)
					}
					for _, op := range []string{"start", "grow", "reset", "revert"} {
						v.refuses(op, "a", "run glov snapshot delete dev a")
					}
				} else {
					v.refuses("create", "b", "glov snapshot revert", "glov snapshot delete")
				}
				if step != "" {
					v.failAt(step)
					t.Logf("gap %v, failing %s: %v", gap, step, v.run("delete", "a"))
					v.hit = nil
				}
				if len(v.record().Snapshots) > 0 {
					v.must("delete", "a")
				}
				v.wants("work")
				v.must("start", "")
				v.must("reset", "")
			}
		}
	}
}

// A disk another program holds is found out before the record is saved.
func TestAHeldDiskIsNotReverted(t *testing.T) {
	v := newDiskVM(t, false)
	v.must("freeze", "")
	v.must("create", "a")
	v.write("work")
	was := v.record()
	for op, name := range map[string]string{"revert": "a", "reset": ""} {
		v.failAt("rename")
		v.refuses(op, name, errStep.Error())
		v.hit = nil
		if r := v.record(); r.Disk != was.Disk || r.Head != was.Head {
			t.Errorf("%s saved %+v", op, r)
		}
		v.must("start", "")
		v.wants("work")
	}
}

func TestAMergeThatFailsSaysWhatToDo(t *testing.T) {
	v := newDiskVM(t, false)
	v.must("create", "a")
	v.write("work")
	v.failAt("merge")
	for range 2 {
		v.refuses("delete", "a", "cannot start until", "free", "run glov snapshot delete dev a")
	}
	v.refuses("start", "", "cannot start until", "free", "run glov snapshot delete dev a")
	v.hit = nil
	v.must("delete", "a")
	v.wants("work")

	v.must("freeze", "")
	v.write("more")
	v.failAt("merge")
	v.refuses("freeze", "", "cannot start until", "free", "glov vm start dev")
	v.refuses("start", "", "cannot start until", "free", "glov vm start dev")
	v.hit = nil
	v.must("start", "")
	v.wants("more")
}

// A leftover that cannot be deleted stops no start, but does what would
// mistake it for its own.
func TestALeftoverThatStaysDoesNotStopAStart(t *testing.T) {
	for _, op := range []diskOp{{"delete", "a"}, {"delete", "b"}, {"freeze", ""}, {"revert", "a"}} {
		t.Run(op.String(), func(t *testing.T) {
			v := newDiskVM(t, false)
			if op.op == "freeze" {
				v.must("freeze", "")
			} else {
				v.must("create", "a")
			}
			if op.snapshot == "b" {
				v.must("create", "b")
				v.must("revert", "a")
			}
			v.write("work")
			v.failAt("remove")
			t.Log(v.run(op.op, op.snapshot))
			v.must("start", "")
			if op.op != "revert" {
				v.wants("work")
			}
			v.hit = nil
			v.must("start", "")
			v.leftovers()
		})
	}
}

// Files are moved only once all are known to be right.
func TestRefusedDisksStayWhereTheyAre(t *testing.T) {
	v := newDiskVM(t, false)
	v.must("create", "a")
	v.must("create", "b")
	v.must("revert", "a")
	v.stopAt(1, errCrash)
	if died, err := v.crash("delete", "b"); !died {
		t.Fatal(err)
	}
	v.hit = nil
	if err := os.Remove(v.snap("a")); err != nil {
		t.Fatal(err)
	}
	was := v.tree()
	v.refuses("start", "", "not as glov left them")
	if now := v.tree(); len(now) != len(was) || now[v.disk()] != was[v.disk()] || !slices.Contains(keys(now), filepath.Join(v.dir, SnapshotsDir, "b", droppedFile)) {
		t.Errorf("the files were %v, are %v", was, now)
	}
}

func keys(m map[string]string) (ks []string) {
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

// Windows names the folder of snapshot "a." "a". An older glov made such
// snapshots.
func TestASnapshotWhoseNameEndsInADot(t *testing.T) {
	v := newDiskVM(t, false)
	v.refuses("create", "a.", "ends in a dot")
	v.must("create", "a")
	if runtime.GOOS != "windows" {
		if err := os.Symlink("a", filepath.Join(v.dir, SnapshotsDir, "a.")); err != nil {
			t.Fatal(err)
		}
	}
	r := v.record()
	r.Snapshots[0].Name, r.Head = "a.", "a."
	f, err := readDisk(v.disk())
	f.Parent = v.snap("a.")
	if err := errors.Join(err, writeDisk(v.disk(), f), v.d.Store.Save(r)); err != nil {
		t.Fatal(err)
	}
	v.must("create", "b")
	v.write("work")
	v.stopAt(1, errCrash)
	if died, err := v.crash("create", "c"); !died {
		t.Fatal(err)
	}
	v.hit = nil
	v.must("start", "")
	v.wants("work")

	// Without the disk, the snapshot is not taken for one that lost its entry.
	v.must("revert", "a.")
	v.must("delete", "b")
	if err := os.Remove(v.disk()); err != nil {
		t.Fatal(err)
	}
	v.must("start", "")
	if _, err := os.Stat(v.snap("a.")); err != nil {
		t.Error(err)
	}
	v.must("revert", "a.")
	v.write("kept")
	v.must("delete", "a.")
	v.wants("kept")
}

// The disk of a snapshot that an older glov deleted from vm.json but not from
// the drive is not taken for the VM's, which a failed revert of that glov
// removed.
func TestADeletedSnapshotDoesNotBecomeTheDisk(t *testing.T) {
	for _, stored := range []bool{false, true} {
		v := newDiskVM(t, stored)
		v.must("create", "a")
		v.write("deleted")
		v.must("create", "s")
		v.must("revert", "s")
		orphan, err := os.ReadFile(v.snap("s"))
		if err != nil {
			t.Fatal(err)
		}
		v.must("revert", "a")
		v.must("delete", "s")
		v.must("create", "b") // so that s builds on another than the current one
		v.write("live")
		if err := errors.Join(os.MkdirAll(filepath.Dir(v.snap("s")), 0o700), os.WriteFile(v.snap("s"), orphan, 0o600)); err != nil {
			t.Fatal(err)
		}

		// Beside a disk that create moved, it is told by its parent.
		v.stopAt(2, errCrash)
		if died, err := v.crash("create", "c"); !died {
			t.Fatal(err)
		}
		v.hit = nil
		v.must("start", "")
		v.wants("live")

		if err := os.Remove(v.disk()); err != nil {
			t.Fatal(err)
		}
		was := v.tree()
		v.run("start", "")
		if now := v.tree(); !maps.Equal(now, was) {
			t.Errorf("the files were %v, are %v", was, now)
		}
		v.must("revert", "b")
		if _, err := os.Stat(v.snap("s")); err != nil {
			t.Error(err)
		}
	}
}

// Deleting a VM on another drive takes all that glov left there, listed or not.
func TestDeletingAVMTakesUnlistedDisks(t *testing.T) {
	for _, tt := range []struct {
		setup []diskOp
		op    diskOp
		step  int
	}{
		{nil, diskOp{"create", "a"}, 1}, // moved to a snapshot not listed yet
		{[]diskOp{{"create", "a"}, {"create", "b"}, {"revert", "a"}}, diskOp{"delete", "b"}, 1}, // dropped, still listed
		{[]diskOp{{"create", "a"}, {"create", "b"}, {"revert", "a"}}, diskOp{"delete", "b"}, 2}, // dropped, not listed
	} {
		v := newDiskVM(t, true)
		for _, o := range tt.setup {
			v.must(o.op, o.snapshot)
		}
		v.stopAt(tt.step, errCrash)
		if died, err := v.crash(tt.op.op, tt.op.snapshot); !died {
			t.Fatal(err)
		}
		v.hit = nil
		if res, err := v.d.delete(t.Context(), testOwner, api.DeleteParams{VM: "dev"}); err != nil || res.LeftStorage != "" {
			t.Errorf("after %s: %+v, %v", tt.op, res, err)
		}
		if _, err := os.Stat(v.dir); !os.IsNotExist(err) {
			t.Errorf("after %s: left %v", tt.op, v.tree())
		}
	}
}

// leftovers fails on any file an operation leaves only when interrupted.
func (v *diskVM) leftovers() {
	v.t.Helper()
	for path := range v.tree() {
		name := filepath.Base(path)
		if name != DiskFile && name != TemplateFile && filepath.Ext(name) == ".vhdx" {
			v.t.Errorf("left %s", path)
		}
	}
}
