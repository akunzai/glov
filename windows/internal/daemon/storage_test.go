package daemon

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/harness"
	"github.com/akunzai/glov/windows/internal/provision"
	"github.com/akunzai/glov/windows/internal/share"
	"github.com/akunzai/glov/windows/internal/store"
)

// fakeStorage is a drive whose root is the folder root, seen as E:\vms.
type fakeStorage struct {
	root    string
	missing atomic.Bool
	// disks are the parents CheckDisk is asked for, by path; bad fails it.
	disks map[string]string
	bad   error
	// watches are the ones open.
	watches atomic.Int32
}

func (f *fakeStorage) CheckDisk(path, parent string) error {
	if f.disks == nil {
		f.disks = map[string]string{}
	}
	f.disks[path] = parent
	if _, err := os.Stat(path); err != nil {
		return err
	}
	return f.bad
}

var errUnplugged = errors.New("no such device")

func (f *fakeStorage) Check(dir string) (store.Storage, string, error) {
	if sub, ok := strings.CutPrefix(dir, `G:\vms\`); ok {
		return store.Storage{Root: filepath.Join(f.root, sub), Path: dir}, "", nil
	}
	if f.missing.Load() {
		return store.Storage{}, "", errUnplugged
	}
	return store.Storage{Root: f.root, Path: `E:\vms`}, "a USB drive", nil
}
func (f *fakeStorage) Create(dir, _ string) error { return os.Mkdir(dir, 0o700) }
func (f *fakeStorage) Hold(dir, _ string) (func(), error) {
	if f.missing.Load() {
		return nil, errUnplugged
	}
	_, err := os.Stat(dir)
	return func() {}, err
}
func (f *fakeStorage) Path(dir string) (string, error) {
	if f.missing.Load() {
		return "", errUnplugged
	}
	if _, err := os.Stat(dir); err != nil {
		return "", err
	}
	rel, err := filepath.Rel(f.root, dir)
	if err != nil || strings.HasPrefix(rel, "..") {
		return dir, nil
	}
	return `G:\vms\` + strings.ReplaceAll(rel, "/", `\`), nil // its letter has changed since
}
func (f *fakeStorage) Watch(string) (func() bool, func(), error) {
	f.watches.Add(1)
	return f.missing.Load, sync.OnceFunc(func() { f.watches.Add(-1) }), nil
}

// stored gives VM dev storage on a fake drive.
func stored(t *testing.T) (*fakeStorage, *fakeRunner, func(string, any, any) error) {
	t.Helper()
	fs := &fakeStorage{root: t.TempDir()}
	dir := filepath.Join(fs.root, "dev")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, DiskFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f, call := lifecycle(t, func(d *Daemon) {
		d.Storage, d.storagePoll = fs, 10*time.Millisecond
		d.NewDisk = func(disk, _ string, _ uint64) error { return os.WriteFile(disk, nil, 0o600) }
		r, err := d.Store.Load(testOwner, "dev")
		if err != nil {
			t.Fatal(err)
		}
		r.Storage = &store.Storage{Root: fs.root, Path: `E:\vms`}
		if err := d.Store.Save(r); err != nil {
			t.Fatal(err)
		}
	})
	return fs, f, call
}

func TestCreateWithStorage(t *testing.T) {
	fs := &fakeStorage{root: t.TempDir()}
	cr := &creator{st: store.Store{Root: t.TempDir()}}
	d := cr.daemon(testOwner)
	d.Storage = fs
	addr, _ := serve(t, d)
	c, err := dial(t, addr, testOwner)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var vm api.VMInfo
	if err := c.Call(t.Context(), api.MethodVMCreate, api.CreateParams{VM: "dev", Storage: `E:\vms`}, &vm); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(fs.root, "dev", DiskFile)
	if cr.vm.Disk != disk || cr.vm.Storage != fs.root || cr.vm.Dir != cr.st.Dir("dev") {
		t.Errorf("provisioned %+v", cr.vm)
	}
	if _, err := os.Stat(filepath.Join(cr.st.Dir("dev"), DiskFile)); err == nil {
		t.Error("a disk in the glov home")
	}
	if vm.Storage != `G:\vms\dev` || !strings.Contains(vm.Describe(), `disks in G:\vms\dev`) {
		t.Errorf("vm.create = %+v", vm)
	}

	// The folder is taken, though the name is free.
	os.Mkdir(filepath.Join(fs.root, "taken"), 0o700)
	if err := c.Call(t.Context(), api.MethodVMCreate, api.CreateParams{VM: "taken", Storage: `E:\vms`}, nil); !isInvalid(err) || !strings.Contains(err.Error(), "already has") {
		t.Errorf("create over a folder = %v", err)
	}
	if _, err := os.Stat(filepath.Join(fs.root, "taken")); err != nil {
		t.Errorf("the user's folder: %v", err)
	}

	// A VM that fails to provision leaves nothing.
	cr.provErr = errors.New("no boot")
	if err := c.Call(t.Context(), api.MethodVMCreate, api.CreateParams{VM: "bad", Storage: `E:\vms`}, nil); err == nil {
		t.Error("created")
	}
	if _, err := os.Stat(filepath.Join(fs.root, "bad")); !os.IsNotExist(err) {
		t.Errorf("left the disk folder: %v", err)
	}
	cr.provErr = nil

	// Inside another VM's folder.
	if err := c.Call(t.Context(), api.MethodVMCreate, api.CreateParams{VM: "in", Storage: `G:\vms\dev`}, nil); !isInvalid(err) || !strings.Contains(err.Error(), "VM dev's disks") {
		t.Errorf("create in a VM's folder = %v", err)
	}

	// Another VM's guest would see the disks.
	r, _ := cr.st.Load(testOwner, "dev")
	r.Shares = []share.Share{{Name: "all", HostPath: `E:\vms`, Mode: share.RO}}
	if err := cr.st.Save(r); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(t.Context(), api.MethodVMCreate, api.CreateParams{VM: "seen", Storage: `E:\vms`}, nil); !isInvalid(err) || !strings.Contains(err.Error(), "share all") {
		t.Errorf("create in a shared folder = %v", err)
	}
	fs.missing.Store(true)
	if err := c.Call(t.Context(), api.MethodVMCreate, api.CreateParams{VM: "gone", Storage: `E:\vms`}, nil); !isInvalid(err) {
		t.Errorf("create without the drive = %v", err)
	}
	if _, err := os.Stat(cr.st.Dir("gone")); !os.IsNotExist(err) {
		t.Error("fell back to the glov home")
	}
}

func TestAShareAddedDuringACreateStopsIt(t *testing.T) {
	fs := &fakeStorage{root: t.TempDir()}
	cr := &creator{st: store.Store{Root: t.TempDir()}}
	d := cr.daemon(testOwner)
	d.Storage = fs
	if err := cr.st.Create(store.Record{Name: "old", ID: devID, Owner: testOwner}); err != nil {
		t.Fatal(err)
	}
	prepare := d.Prepare
	d.Prepare = func(ctx context.Context, distro string, progress func(string)) (Image, error) {
		r, err := cr.st.Load(testOwner, "old")
		if err != nil {
			return Image{}, err
		}
		r.Shares = []share.Share{{Name: "all", HostPath: `E:\vms`, Mode: share.RO}}
		if err := cr.st.Save(r); err != nil {
			return Image{}, err
		}
		return prepare(ctx, distro, progress)
	}
	addr, _ := serve(t, d)
	c, err := dial(t, addr, testOwner)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Call(t.Context(), api.MethodVMCreate, api.CreateParams{VM: "dev", Storage: `E:\vms`}, nil); err == nil || !strings.Contains(err.Error(), "share all") {
		t.Errorf("vm.create = %v", err)
	}
	for _, dir := range []string{filepath.Join(fs.root, "dev"), cr.st.Dir("dev")} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s left: %v", dir, err)
		}
	}
}

func TestMissingStorage(t *testing.T) {
	fs, f, call := stored(t)
	var vm api.VMInfo
	fs.missing.Store(true)
	var vms []api.VMInfo
	if err := call(api.MethodVMList, nil, &vms); err != nil || vms[0].Name != "dev" || vms[0].State != "storage unavailable" || vms[0].Storage != `E:\vms\dev` {
		t.Fatalf("vm.list = %+v, %v", vms, err)
	}
	for method, p := range map[string]any{
		api.MethodVMStart:        api.VMParams{VM: "dev"},
		api.MethodVMReboot:       api.RebootParams{VM: "dev"},
		api.MethodVMConfigure:    api.ConfigureParams{VM: "dev", CPUs: 1},
		api.MethodVMFreeze:       api.VMParams{VM: "dev"},
		api.MethodVMReset:        api.VMParams{VM: "dev"},
		api.MethodVMDelete:       api.DeleteParams{VM: "dev", Force: true},
		api.MethodSnapshotCreate: api.SnapshotParams{VM: "dev", Name: "s"},
		api.MethodSnapshotRevert: api.SnapshotParams{VM: "dev", Name: "s"},
		api.MethodSnapshotDelete: api.SnapshotParams{VM: "dev", Name: "s"},
	} {
		if err := call(method, p, nil); err == nil || !strings.Contains(err.Error(), `storage unavailable: E:\vms\dev`) {
			t.Errorf("%s = %v", method, err)
		}
	}
	if len(f.started) != 0 || len(f.released) != 0 {
		t.Errorf("started %v, released %v", f.started, f.released)
	}
	if es, err := os.ReadDir(f.st.Dir("dev")); err != nil || len(es) != 1 {
		t.Errorf("the VM's folder in the glov home holds %v, %v", es, err)
	}
	fs.missing.Store(false)
	if err := call(api.MethodVMStart, api.VMParams{VM: "dev"}, &vm); err != nil || vm.State != "running" || vm.Storage != `G:\vms\dev` {
		t.Fatalf("start once it is back = %+v, %v", vm, err)
	}
	if s := f.started[0]; s.Storage != fs.root || s.Disk != filepath.Join(fs.root, "dev", DiskFile) || s.Dir != f.st.Dir("dev") {
		t.Errorf("started %+v", s)
	}
}

func TestARunningVMIsTurnedOffWithoutItsStorage(t *testing.T) {
	fs, f, call := stored(t)
	if err := call(api.MethodVMStart, api.VMParams{VM: "dev"}, nil); err != nil {
		t.Fatal(err)
	}
	fs.missing.Store(true)
	for deadline := time.Now().Add(10 * time.Second); f.Running(devID); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("still running")
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.stops) != 1 || !f.stops[0] {
		t.Errorf("stops = %v, want one forced", f.stops)
	}
}

func TestSnapshotsAndDeleteUseTheStorage(t *testing.T) {
	fs, f, call := stored(t)
	if err := call(api.MethodSnapshotCreate, api.SnapshotParams{VM: "dev", Name: "s"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(fs.root, "dev", SnapshotsDir, "s", DiskFile)); err != nil {
		t.Error(err)
	}
	if err := call(api.MethodVMDelete, api.DeleteParams{VM: "dev"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(fs.root, "dev"), f.st.Dir("dev")} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s left: %v", dir, err)
		}
	}
	if _, err := os.Stat(fs.root); err != nil {
		t.Errorf("the storage folder: %v", err)
	}
}

func TestDisksThatChangedAreRefusedBeforeAnythingIsDone(t *testing.T) {
	fs, f, call := stored(t)
	disk := filepath.Join(fs.root, "dev", DiskFile)
	snap := func(name string) string { return filepath.Join(fs.root, "dev", SnapshotsDir, name, DiskFile) }
	for _, name := range []string{"a", "b"} {
		if err := call(api.MethodSnapshotCreate, api.SnapshotParams{VM: "dev", Name: name}, nil); err != nil {
			t.Fatal(err)
		}
	}
	fs.disks = nil
	if err := call(api.MethodVMConfigure, api.ConfigureParams{VM: "dev", CPUs: 1}, nil); err != nil {
		t.Fatal(err)
	}
	r, err := f.st.Load(testOwner, "dev")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{snap("a"): r.BaseDisk, snap("b"): snap("a"), disk: snap("b")}; !maps.Equal(fs.disks, want) {
		t.Errorf("checked %v, want %v", fs.disks, want)
	}
	refused := func(when, want string) {
		t.Helper()
		for method, p := range map[string]any{
			api.MethodVMStart:        api.VMParams{VM: "dev"},
			api.MethodVMConfigure:    api.ConfigureParams{VM: "dev", DiskGiB: r.DiskGiB + 1},
			api.MethodVMFreeze:       api.VMParams{VM: "dev"},
			api.MethodVMReset:        api.VMParams{VM: "dev"},
			api.MethodSnapshotCreate: api.SnapshotParams{VM: "dev", Name: "c"},
			api.MethodSnapshotRevert: api.SnapshotParams{VM: "dev", Name: "a"},
			api.MethodSnapshotDelete: api.SnapshotParams{VM: "dev", Name: "b"},
		} {
			if err := call(method, p, nil); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s, %s = %v", when, method, err)
			}
		}
		if now, err := f.st.Load(testOwner, "dev"); err != nil || now.Head != "b" || now.Disk != r.Disk || len(now.Snapshots) != 2 {
			t.Errorf("%s: record is now %+v, %v", when, now, err)
		}
		if _, err := os.Stat(disk); err != nil || len(f.started) != 0 {
			t.Errorf("%s: disk %v, started %v", when, err, f.started)
		}
	}
	fs.bad = errors.New("another parent")
	refused("a changed disk", "another parent")
	fs.bad = nil
	if err := os.Remove(snap("a")); err != nil {
		t.Fatal(err)
	}
	refused("a missing snapshot", "not as glov left them")
}

func TestDeleteLeavesFilesThatAreNotTheVMs(t *testing.T) {
	fs, f, call := stored(t)
	if err := call(api.MethodSnapshotCreate, api.SnapshotParams{VM: "dev", Name: "s"}, nil); err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(fs.root, "dev", "notes.txt")
	if err := os.WriteFile(mine, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var res api.VMDeleted
	if err := call(api.MethodVMDelete, api.DeleteParams{VM: "dev"}, &res); err != nil || res.LeftStorage != `G:\vms\dev` {
		t.Fatalf("vm.delete = %+v, %v", res, err)
	}
	if es, err := os.ReadDir(filepath.Dir(mine)); err != nil || len(es) != 1 {
		t.Errorf("left %v, %v", es, err)
	}
	if _, err := os.Stat(f.st.Dir("dev")); !os.IsNotExist(err) {
		t.Errorf("record left: %v", err)
	}
}

func TestAStoppedVMsDriveIsLetGo(t *testing.T) {
	fs, _, call := stored(t)
	open := func(want int32) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); fs.watches.Load() != want; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%d watches open, want %d", fs.watches.Load(), want)
			}
		}
	}
	for _, step := range []struct {
		method string
		params any
		want   int32
	}{
		{api.MethodVMStart, api.VMParams{VM: "dev"}, 1},
		{api.MethodVMReboot, api.RebootParams{VM: "dev"}, 1},
		{api.MethodVMStop, api.StopParams{VM: "dev"}, 0},
	} {
		if err := call(step.method, step.params, nil); err != nil {
			t.Fatalf("%s: %v", step.method, err)
		}
		open(step.want)
	}
}

func TestLosingTheDriveEndsProvisioning(t *testing.T) {
	fs := &fakeStorage{root: t.TempDir()}
	cr := &creator{st: store.Store{Root: t.TempDir()}}
	d := cr.daemon(testOwner)
	d.Storage, d.storagePoll = fs, 10*time.Millisecond
	d.Provision = func(ctx context.Context, _ provision.VM, _ func(string)) error {
		fs.missing.Store(true)
		<-ctx.Done()
		return ctx.Err()
	}
	addr, _ := serve(t, d)
	c, err := dial(t, addr, testOwner)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	err = c.Call(t.Context(), api.MethodVMCreate, api.CreateParams{VM: "dev", Storage: `E:\vms`}, nil)
	if err == nil || !strings.Contains(err.Error(), "went away") || !strings.Contains(err.Error(), `E:\vms\dev is left`) {
		t.Errorf("vm.create = %v", err)
	}
}

func TestDeleteRefusesDisksThatWereMoved(t *testing.T) {
	fs, f, call := stored(t)
	dir := filepath.Join(fs.root, "dev")
	if err := os.Rename(dir, dir+"2"); err != nil {
		t.Fatal(err)
	}
	if err := call(api.MethodVMDelete, api.DeleteParams{VM: "dev"}, nil); err == nil || !strings.Contains(err.Error(), "storage unavailable") {
		t.Errorf("vm.delete = %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.st.Dir("dev"), "vm.json")); err != nil || len(f.released) != 0 {
		t.Errorf("record %v, released %v", err, f.released)
	}
}

func TestDeleteFinishesOnceTheDisksAreGone(t *testing.T) {
	fs, f, call := stored(t)
	if err := os.RemoveAll(filepath.Join(fs.root, "dev")); err != nil {
		t.Fatal(err)
	}
	r, err := f.st.Load(testOwner, "dev")
	if err != nil {
		t.Fatal(err)
	}
	r.Storage.Removing = true
	if err := f.st.Save(r); err != nil {
		t.Fatal(err)
	}
	if err := call(api.MethodVMDelete, api.DeleteParams{VM: "dev"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.st.Dir("dev")); !os.IsNotExist(err) {
		t.Errorf("record left: %v", err)
	}
}

func TestNoShareReachesAVMsStorage(t *testing.T) {
	fs, f, call := stored(t)
	add := func(path string) error {
		return call(api.MethodShareAdd, api.ShareAddParams{VM: "dev", Share: share.Share{Name: "s", HostPath: path}}, nil)
	}
	for _, path := range []string{`G:\vms`, `G:\vms\dev`, `g:\VMS\dev\snapshots`} {
		if err := add(path); !isInvalid(err) || !strings.Contains(err.Error(), "disks are") {
			t.Errorf("share %s = %v", path, err)
		}
	}
	fs.missing.Store(true)
	if err := add(`E:\vms`); !isInvalid(err) {
		t.Errorf("share where the missing storage was = %v", err)
	}
	fs.missing.Store(false)

	// Added while the storage had another letter.
	r, _ := f.st.Load(testOwner, "dev")
	r.Shares = []share.Share{{Name: "old", HostPath: `G:\vms`, Mode: share.RW}}
	if err := f.st.Save(r); err != nil {
		t.Fatal(err)
	}
	if err := call(api.MethodVMStart, api.VMParams{VM: "dev"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := call(api.MethodShareSyncBegin, api.ShareSyncBeginParams{VM: "dev", Name: "old"}, nil); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("sync = %v", err)
	}
	var list []api.ShareInfo
	if err := call(api.MethodShareList, api.VMParams{VM: "dev"}, &list); err != nil || list[0].Refused == "" {
		t.Errorf("share.list = %+v, %v", list, err)
	}
}

// Where the disks of a VM with an unreadable vm.json are is not known, so no
// share can be told to stay clear of them.
func TestAnUnreadableVMRefusesEveryShare(t *testing.T) {
	_, f, call := stored(t)
	r, err := f.st.Load(testOwner, "dev")
	if err != nil {
		t.Fatal(err)
	}
	r.Shares = []share.Share{
		{Name: "copy", HostPath: `C:\src`, Mode: share.RW},
		{Name: "live", HostPath: `C:\live`, Mode: share.Live},
	}
	if err := f.st.Save(r); err != nil {
		t.Fatal(err)
	}
	if err := call(api.MethodVMStart, api.VMParams{VM: "dev"}, nil); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(f.st.Dir("broken"), "vm.json")
	if err := os.Mkdir(filepath.Dir(broken), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(broken, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	refusals := func() []string {
		t.Helper()
		var list []api.ShareInfo
		if err := call(api.MethodShareList, api.VMParams{VM: "dev"}, &list); err != nil || len(list) != 2 {
			t.Fatalf("share.list = %+v, %v", list, err)
		}
		return []string{list[0].Refused, list[1].Refused}
	}
	for _, msg := range refusals() {
		if !strings.Contains(msg, "VM broken") {
			t.Fatalf("share.list refuses with %q, want the VM named", msg)
		}
	}
	for method, p := range map[string]any{
		api.MethodShareSyncBegin: api.ShareSyncBeginParams{VM: "dev", Name: "copy"},
		api.MethodShareLiveBegin: api.ShareLiveBeginParams{VM: "dev", Name: "live", Agent: api.LiveAgent},
	} {
		if err := call(method, p, nil); err == nil || !strings.Contains(err.Error(), "VM broken") {
			t.Errorf("%s = %v, want a refusal that names the VM", method, err)
		}
	}

	if err := os.RemoveAll(filepath.Dir(broken)); err != nil {
		t.Fatal(err)
	}
	if got := refusals(); got[0] != "" || got[1] != "" {
		t.Errorf("still refused once every VM can be read: %q", got)
	}
}

// A share that was fine when it was added is checked against glovd's own
// folders at each use too: the image cache may have moved since.
func TestAShareIsCheckedLikeANewOneAtEachUse(t *testing.T) {
	_, f, call := stored(t)
	r, err := f.st.Load(testOwner, "dev")
	if err != nil {
		t.Fatal(err)
	}
	r.Shares = []share.Share{
		{Name: "home", HostPath: f.st.Root, Mode: share.RW},
		{Name: harness.SessionsShare, HostPath: filepath.Join(f.st.Root, harness.SessionsFolder, "dev"), Mode: share.Live},
		{Name: "src", HostPath: `C:\src`, Mode: share.RW},
	}
	if err := f.st.Save(r); err != nil {
		t.Fatal(err)
	}
	var list []api.ShareInfo
	if err := call(api.MethodShareList, api.VMParams{VM: "dev"}, &list); err != nil || len(list) != 3 {
		t.Fatalf("share.list = %+v, %v", list, err)
	}
	if !strings.Contains(list[0].Refused, "data directory") {
		t.Errorf("a share of the data directory: refused %q", list[0].Refused)
	}
	if list[1].Refused != "" || list[2].Refused != "" {
		t.Errorf("refused %q and %q", list[1].Refused, list[2].Refused)
	}
}
