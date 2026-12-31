package daemon

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/store"
)

// fakeDisk is a disk file of the tests: what was written to it, or, while
// Data is empty, what its parent holds.
type fakeDisk struct {
	Parent, Data string
	Size         uint64
}

func readDisk(path string) (fakeDisk, error) {
	var f fakeDisk
	b, err := os.ReadFile(path)
	if err != nil {
		return f, err
	}
	return f, json.Unmarshal(b, &f)
}

func writeDisk(path string, f fakeDisk) error {
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

const testBase = `C:\cache\base.vhdx`

// holds is what a guest would read from the disk at path.
func holds(path string) (string, error) {
	for range 20 {
		f, err := readDisk(path)
		if err != nil || f.Data != "" {
			return f.Data, err
		}
		if f.Parent == testBase {
			return "base", nil
		}
		path = f.Parent
	}
	return "", errors.New("the disks build on each other in a loop")
}

// linkStorage checks the parents of the fake disks.
type linkStorage struct{ *fakeStorage }

func (linkStorage) CheckDisk(path, parent string) error {
	f, err := readDisk(path)
	if err == nil && f.Parent != parent {
		err = fmt.Errorf("%s builds on %s, not %s", path, f.Parent, parent)
	}
	return err
}

var (
	errStep = errors.New("injected failure")
	// errCrash is glovd dying, which nothing after it runs in; errTorn is
	// that halfway through making or merging a disk.
	errCrash = errors.New("glovd died")
	errTorn  = errors.New("glovd died halfway")
)

// diskVM is VM dev with disks that track their content and parent.
type diskVM struct {
	t   *testing.T
	d   *Daemon
	dir string // of the disks
	// hit is called before each step of an operation and may fail it.
	hit func(step string) error
}

func newDiskVM(t *testing.T, stored bool) *diskVM {
	t.Helper()
	st := store.Store{Root: t.TempDir()}
	v := &diskVM{t: t, dir: st.Dir("dev")}
	var onDrive *store.Storage
	if stored {
		onDrive = &store.Storage{Root: t.TempDir(), Path: `E:\vms`}
		v.dir = filepath.Join(onDrive.Root, "dev")
	}
	r := store.Record{Name: "dev", ID: devID, Owner: testOwner, CPUs: 2, MemoryMiB: 1024, DiskGiB: 8, BaseDisk: testBase,
		Provisioned: true, Isolated: true, Egress: &store.Egress{Allow: []string{}}, Storage: onDrive}
	if err := st.Create(r); err != nil {
		t.Fatal(err)
	}
	v.d = &Daemon{Owner: testOwner, Store: st, Version: "test", VMs: newFakeRunner(), storagePoll: time.Millisecond, Callers: testCallers{},
		NewDisk: func(disk, parent string, size uint64) error {
			if err := v.step("new disk"); err == errTorn {
				os.WriteFile(disk, []byte("half a disk"), 0o600)
				panic(errCrash)
			} else if err != nil {
				return err
			}
			if _, err := os.Stat(disk); err == nil {
				return fmt.Errorf("%s exists", disk)
			}
			if p, err := readDisk(parent); parent != testBase && (err != nil || p.Size > size) {
				return fmt.Errorf("parent %s: %w", parent, errors.Join(err, errors.New("cannot be built on")))
			}
			return writeDisk(disk, fakeDisk{Parent: parent, Size: size})
		},
		MergeDisk: func(child string) error {
			torn := v.step("merge")
			if torn != nil && torn != errTorn {
				return torn
			}
			c, err := readDisk(child)
			if err != nil {
				return err
			}
			p, err := readDisk(c.Parent)
			if err != nil {
				return err
			}
			if torn != nil {
				p.Data = "half merged"
				if err := writeDisk(c.Parent, p); err != nil {
					return err
				}
				panic(errCrash)
			}
			if p.Size < c.Size {
				return errors.New("the parent is smaller")
			}
			if c.Data != "" {
				p.Data = c.Data
			}
			return writeDisk(c.Parent, p)
		},
		ResizeDisk: func(disk string, size uint64) error {
			if err := v.step("resize"); err != nil {
				return err
			}
			f, err := readDisk(disk)
			if err != nil {
				return err
			}
			f.Size = size
			return writeDisk(disk, f)
		},
	}
	v.d.diskStep = v.step
	if stored {
		v.d.Storage = linkStorage{&fakeStorage{root: onDrive.Root}}
	}
	if err := os.MkdirAll(v.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeDisk(v.disk(), fakeDisk{Parent: testBase, Data: "live", Size: 8 << 30}); err != nil {
		t.Fatal(err)
	}
	return v
}

func (v *diskVM) step(name string) error {
	if v.hit == nil {
		return nil
	}
	return v.hit(name)
}

func (v *diskVM) disk() string { return filepath.Join(v.dir, DiskFile) }

func (v *diskVM) snap(name string) string {
	return filepath.Join(v.dir, SnapshotsDir, name, DiskFile)
}

func (v *diskVM) record() store.Record {
	v.t.Helper()
	r, err := v.d.Store.Load(testOwner, "dev")
	if err != nil {
		v.t.Fatal(err)
	}
	return r
}

// write is the guest writing data to its disk.
func (v *diskVM) write(data string) {
	v.t.Helper()
	f, err := readDisk(v.disk())
	if err != nil {
		v.t.Fatal(err)
	}
	f.Data = data
	if err := writeDisk(v.disk(), f); err != nil {
		v.t.Fatal(err)
	}
}

// run runs op ("create", "revert", "delete", "freeze", "reset", "start" or
// "grow") as its caller does.
func (v *diskVM) run(op, snapshot string) (err error) {
	vm, sn := api.VMParams{VM: "dev"}, api.SnapshotParams{VM: "dev", Name: snapshot}
	switch op {
	case "create":
		_, err = v.d.snapshotCreate(testOwner, sn)
	case "revert":
		_, err = v.d.snapshotRevert(testOwner, sn)
	case "delete":
		_, err = v.d.snapshotDelete(testOwner, sn)
	case "freeze":
		_, err = v.d.freeze(testOwner, vm)
	case "reset":
		_, err = v.d.reset(testOwner, vm)
	case "start":
		if _, err = v.d.start(testOwner, "dev"); err == nil {
			err = v.d.VMs.Stop(v.t.Context(), devID, true)
		}
	case "grow":
		_, err = v.d.configure(testOwner, api.ConfigureParams{VM: "dev", DiskGiB: 9})
	default:
		v.t.Fatalf("no operation %q", op)
	}
	return err
}

func (v *diskVM) must(op, snapshot string) {
	v.t.Helper()
	if err := v.run(op, snapshot); err != nil {
		v.t.Fatalf("%s %s: %v", op, snapshot, err)
	}
}

// failSaves makes every save of vm.json fail until the result is called.
func (v *diskVM) failSaves() func() {
	v.t.Helper()
	tmp := filepath.Join(v.d.Store.Dir("dev"), "vm.json.tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		v.t.Fatal(err)
	}
	return func() { os.Remove(tmp) }
}

// somewhere reports whether any disk of the VM holds data.
func (v *diskVM) somewhere(data string) bool {
	found := false
	filepath.WalkDir(v.dir, func(path string, e fs.DirEntry, err error) error {
		if err == nil && filepath.Ext(path) == ".vhdx" {
			got, err := holds(path)
			found = found || err == nil && got == data
		}
		return nil
	})
	return found
}

func TestAFailedSaveKeepsTheDisk(t *testing.T) {
	t.Run("snapshot delete, then revert to it", func(t *testing.T) {
		v := newDiskVM(t, false)
		v.must("create", "a")
		v.write("work")
		save := v.failSaves()
		if err := v.run("delete", "a"); err == nil {
			t.Fatal("deleted")
		}
		save()
		t.Log("revert:", v.run("revert", "a"))
		if !v.somewhere("work") {
			t.Error("the VM's data is gone")
		}
		v.must("delete", "a")
		if got, err := holds(v.disk()); got != "work" {
			t.Errorf("the disk holds %q, %v", got, err)
		}
	})
	t.Run("freeze, then freeze", func(t *testing.T) {
		v := newDiskVM(t, false)
		save := v.failSaves()
		if err := v.run("freeze", ""); err == nil {
			t.Fatal("frozen")
		}
		save()
		v.must("freeze", "")
		if got, err := holds(v.disk()); got != "live" {
			t.Errorf("the disk holds %q, %v", got, err)
		}
	})
	t.Run("revert", func(t *testing.T) {
		v := newDiskVM(t, false)
		v.must("create", "a")
		v.write("work")
		defer v.failSaves()()
		if err := v.run("revert", "a"); err == nil {
			t.Fatal("reverted")
		}
		if got, err := holds(v.disk()); got != "work" {
			t.Errorf("the disk holds %q, %v", got, err)
		}
	})
}

// crash runs op and reports whether glovd died in it.
func (v *diskVM) crash(op, snapshot string) (died bool, err error) {
	defer func() {
		if p := recover(); p != nil {
			if p != errCrash {
				panic(p)
			}
			died = true
			v.d.locks.Clear() // glovd starts anew
		}
	}()
	return false, v.run(op, snapshot)
}

// stopAt makes step n from now on fail with errStep, die before it (errCrash)
// or halfway through it (errTorn). steps are those reached.
func (v *diskVM) stopAt(n int, how error) (steps *[]string) {
	steps = new([]string)
	v.hit = func(name string) error {
		*steps = append(*steps, name)
		if len(*steps) != n+1 {
			return nil
		}
		if how == errCrash {
			panic(errCrash)
		}
		return how
	}
	return steps
}

type diskOp struct{ op, snapshot string }

func (o diskOp) String() string { return strings.TrimSpace(o.op + " " + o.snapshot) }

// Whatever step an operation fails or dies at, what the VM's disk holds stays,
// and so does what its snapshots and template hold. The next operation, which
// may die too, works from there or refuses, naming what to run.
func TestAnInterruptedDiskOperationLosesNothing(t *testing.T) {
	layouts := map[string]struct {
		setup []diskOp // after each, the guest writes the operation's name
		ops   []diskOp
	}{
		"plain":                {nil, []diskOp{{"create", "new"}, {"freeze", ""}}},
		"snapshots a, b":       {[]diskOp{{"create", "a"}, {"create", "b"}}, []diskOp{{"create", "new"}, {"revert", "a"}, {"revert", "b"}, {"delete", "b"}}},
		"a, beside b":          {[]diskOp{{"create", "a"}, {"create", "b"}, {"revert", "a"}}, []diskOp{{"create", "new"}, {"revert", "b"}, {"delete", "b"}}},
		"template":             {[]diskOp{{"freeze", ""}}, []diskOp{{"create", "new"}, {"freeze", ""}, {"reset", ""}}},
		"template, snapshot a": {[]diskOp{{"freeze", ""}, {"create", "a"}}, []diskOp{{"create", "new"}, {"revert", "a"}, {"delete", "a"}, {"reset", ""}}},
	}
	next := []diskOp{{"start", ""}, {"grow", ""}, {"create", "new"}, {"create", "later"}, {"revert", "a"}, {"revert", "b"},
		{"delete", "a"}, {"delete", "b"}, {"freeze", ""}, {"reset", ""}}
	// once are those that are not made to die too, being much like another.
	once := []diskOp{{"grow", ""}, {"create", "later"}, {"revert", "a"}}
	for name, l := range layouts {
		for _, stored := range []bool{false, true} {
			setup := func(t *testing.T) *diskVM {
				v := newDiskVM(t, stored)
				for _, o := range l.setup {
					v.must(o.op, o.snapshot)
					v.write("after " + o.String())
				}
				return v
			}
			for _, op := range l.ops {
				t.Run(fmt.Sprintf("%s, stored %v, %s", name, stored, op), func(t *testing.T) {
					t.Parallel()
					whole := setup(t)
					steps := whole.stopAt(-1, nil)
					whole.must(op.op, op.snapshot)
					for n, step := range append(slices.Clone(*steps), "end") {
						hows := []error{errStep, errCrash}
						switch step {
						case "new disk", "merge":
							hows = append(hows, errTorn)
						case "end":
							hows = []error{nil}
						}
						for _, how := range hows {
							for _, then := range next {
								// Then dies at step again, or not at all.
								for again := -1; again < 0 || how == errCrash && !stored && !slices.Contains(once, then); again++ {
									v := setup(t)
									ran := v.interrupted(op, n, step, how, then, again)
									if t.Failed() {
										return
									}
									if again >= ran {
										break
									}
								}
							}
						}
					}
				})
			}
		}
	}
}

// contents are what the disks of r's snapshots, by name, and of its template
// ("") hold.
func (v *diskVM) contents(r store.Record) map[string]string {
	v.t.Helper()
	m := map[string]string{}
	add := func(name, path string) {
		var err error
		if m[name], err = holds(path); err != nil {
			m[name] = err.Error()
		}
	}
	for _, s := range r.Snapshots {
		add(s.Name, v.snap(s.Name))
	}
	if r.Template != nil {
		add("", filepath.Join(v.dir, TemplateFile))
	}
	return m
}

// interrupted stops op at step n, runs then, which dies at its step again
// unless that is negative, and checks the disks after each. It returns how
// many steps then has.
func (v *diskVM) interrupted(op diskOp, n int, step string, how error, then diskOp, again int) int {
	t := v.t
	t.Helper()
	before := v.record()
	saved := v.contents(before)
	live, err := holds(v.disk())
	if err != nil {
		t.Fatal(err)
	}
	what := fmt.Sprintf("%s stopped at step %d, %s (%v)", op, n, step, how)
	v.stopAt(n, how)
	died, err := v.crash(op.op, op.snapshot)
	v.hit = nil
	if how == errStep && err == nil && v.record().Head == before.Head && step != "remove" {
		t.Errorf("%s: no error", what)
	}
	if how != errStep && how != nil && !died {
		t.Fatalf("%s: did not die: %v", what, err)
	}

	// after is what the disk is to hold after o, begun when the record was
	// was: a revert or reset that was saved gives up what it held, want.
	after := func(o diskOp, was store.Record, want string) string {
		now := v.record()
		if now.Disk == was.Disk {
			return want
		}
		return v.contents(now)[o.snapshot]
	}
	want := after(op, before, live)
	// A freeze that got to its merge leaves the template with the disk's
	// data, though the record may be the one from before.
	refrozen := op.op == "freeze"
	kept := func(when string) {
		t.Helper()
		if !v.somewhere(want) {
			t.Errorf("%s: %q is gone", when, want)
		}
	}
	kept(what)

	if again >= 0 {
		was := v.record()
		v.stopAt(again, errCrash)
		if died, _ := v.crash(then.op, then.snapshot); died {
			what += fmt.Sprintf(", then %s died at step %d", then, again)
		}
		v.hit = nil
		want = after(then, was, want)
		kept(what)
		refrozen = refrozen || then.op == "freeze"
	}

	was := v.record()
	steps := v.stopAt(-1, nil)
	err = v.run(then.op, then.snapshot)
	v.hit = nil
	what = fmt.Sprintf("%s, then %s = %v", what, then, err)
	if err != nil {
		kept(what)
		_, cmd, named := strings.Cut(err.Error(), "run glov snapshot delete dev ")
		if named {
			name, _, _ := strings.Cut(cmd, " ")
			if err := v.run("delete", name); err != nil {
				t.Errorf("%s; delete %s: %v", what, name, err)
			}
		}
		// Only what makes no sense for the VM may be refused otherwise.
		if !named && !slices.ContainsFunc([]string{"has no snapshot", "already has a snapshot", "has later snapshots", "has snapshots", "has no template", "cannot shrink",
			"no such snapshot in vm.json: pick another name"}, func(s string) bool { return strings.Contains(err.Error(), s) }) {
			t.Error(what)
		}
	} else if then.op == "revert" || then.op == "reset" {
		want = v.contents(v.record())[then.snapshot]
	}
	refrozen = refrozen || then.op == "freeze"

	r := v.record()
	if got, err := holds(v.disk()); got != want {
		t.Errorf("%s: the disk holds %q, %v; want %q", what, got, err, want)
	}
	if f, err := readDisk(v.disk()); err != nil || f.Parent != v.d.disks(r).below(r.Head) {
		t.Errorf("%s: the disk builds on %s, %v; vm.json has head %q", what, f.Parent, err, r.Head)
	}
	for name, got := range v.contents(r) {
		if want, ok := saved[name]; ok && got != want && (name != "" || !refrozen || got != live) {
			t.Errorf("%s: snapshot or template %q holds %q, want %q", what, name, got, want)
		}
	}
	if (then.op == "revert" || then.op == "reset") && err == nil && r.Disk != was.Disk+1 {
		t.Errorf("%s: disk count %d after %d", what, r.Disk, was.Disk)
	}
	for _, name := range []string{mergingFile, mergedFile} {
		if there, _ := exists(filepath.Join(v.dir, name)); there {
			t.Errorf("%s: left %s", what, name)
		}
	}
	return len(*steps)
}

// States glov does not leave, or an older one did, are refused without a
// change, and without advice that would lose the VM's data.
func TestDisksInAnUnknownStateAreLeftAlone(t *testing.T) {
	stray := fakeDisk{Parent: testBase, Data: "stray", Size: 8 << 30}
	for name, tt := range map[string]struct {
		setup []diskOp
		files map[string]fakeDisk // by path in the VM's folder
		gone  string
		run   []diskOp
		want  string
	}{
		"a merging disk beside the disk": {files: map[string]fakeDisk{mergingFile: stray},
			run: []diskOp{{"start", ""}, {"create", "a"}, {"freeze", ""}}, want: "merging.vhdx beside disk.vhdx"},
		"a merging disk of no template": {files: map[string]fakeDisk{mergingFile: stray}, gone: DiskFile,
			run: []diskOp{{"start", ""}, {"create", "a"}, {"freeze", ""}}, want: "no template"},
		"two disks to put back": {files: map[string]fakeDisk{TemplateFile: stray, SnapshotsDir + "/x/" + DiskFile: stray}, gone: DiskFile,
			run: []diskOp{{"start", ""}, {"create", "a"}, {"freeze", ""}}, want: "keep them all"},
		"a snapshot without its disk": {setup: []diskOp{{"create", "a"}}, gone: SnapshotsDir + "/a/" + DiskFile,
			run: []diskOp{{"start", ""}, {"create", "b"}, {"revert", "a"}, {"delete", "a"}}, want: "not as glov left them"},
		"a revert to a snapshot without its disk": {setup: []diskOp{{"create", "a"}, {"create", "b"}, {"revert", "a"}}, gone: SnapshotsDir + "/b/" + DiskFile,
			run: []diskOp{{"revert", "b"}}, want: "not as glov left them"},
		"a snapshot's folder": {files: map[string]fakeDisk{SnapshotsDir + "/a/" + DiskFile: stray},
			run: []diskOp{{"create", "a"}}, want: "pick another name, and keep the folder"},
		"a template": {files: map[string]fakeDisk{TemplateFile: stray},
			run: []diskOp{{"freeze", ""}}, want: "keep the file"},
	} {
		t.Run(name, func(t *testing.T) {
			v := newDiskVM(t, false)
			for _, o := range tt.setup {
				v.must(o.op, o.snapshot)
			}
			for path, f := range tt.files {
				path = filepath.Join(v.dir, filepath.FromSlash(path))
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := writeDisk(path, f); err != nil {
					t.Fatal(err)
				}
			}
			if tt.gone != "" {
				if err := os.Remove(filepath.Join(v.dir, filepath.FromSlash(tt.gone))); err != nil {
					t.Fatal(err)
				}
			}
			was := v.tree()
			for _, o := range tt.run {
				if err := v.run(o.op, o.snapshot); err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("%s = %v, want %q", o, err, tt.want)
				}
				if now := v.tree(); !maps.Equal(now, was) {
					t.Errorf("%s changed the files from %v to %v", o, was, now)
				}
			}
		})
	}
}

// tree is every file in the folder of the VM's disks, with its content.
func (v *diskVM) tree() map[string]string {
	v.t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(v.dir, func(path string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			b, err := os.ReadFile(path)
			files[path] = string(b)
			return err
		}
		return err
	})
	if err != nil {
		v.t.Fatal(err)
	}
	return files
}

// A snapshot that the disk does not build on can be deleted after its disk
// was.
func TestDeleteASnapshotWhoseDiskIsGone(t *testing.T) {
	v := newDiskVM(t, false)
	v.must("create", "a")
	v.must("create", "b")
	v.must("revert", "a")
	if err := os.Remove(v.snap("b")); err != nil {
		t.Fatal(err)
	}
	v.must("delete", "b")
	if r := v.record(); len(r.Snapshots) != 1 {
		t.Errorf("snapshots %v", r.Snapshots)
	}
}

// Deleting a VM on another drive takes what an interrupted operation left.
func TestDeleteAVMWithAnInterruptedDiskOperation(t *testing.T) {
	v := newDiskVM(t, true)
	v.must("create", "a")
	v.stopAt(2, errTorn) // the merge
	if died, err := v.crash("delete", "a"); !died {
		t.Fatalf("did not die: %v", err)
	}
	v.hit = nil
	res, err := v.d.delete(t.Context(), testOwner, api.DeleteParams{VM: "dev"})
	if err != nil || res.LeftStorage != "" {
		t.Errorf("vm.delete = %+v, %v", res, err)
	}
	if _, err := os.Stat(v.dir); !os.IsNotExist(err) {
		t.Errorf("the folder is left: %v", err)
	}
}
