package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/share"
	"github.com/akunzai/glov/windows/internal/store"
	"github.com/akunzai/glov/windows/internal/unattend"
	"github.com/akunzai/glov/windows/internal/winmedia"
)

// winHost is lifecycle with what a Windows VM's install takes, and what the
// install did.
type winHost struct {
	*fakeRunner
	call func(method string, params, result any) error
	d    *Daemon
	// asked is Media's language and edition; staged the files the unattend
	// image was made of, by name.
	asked    string
	unattend map[string]string
}

func windowsHost(t *testing.T) *winHost {
	t.Helper()
	h := &winHost{unattend: map[string]string{}}
	msi := filepath.Join(t.TempDir(), "PowerShell.msi")
	if err := os.WriteFile(msi, []byte("msi"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.fakeRunner, h.call = lifecycle(t, func(d *Daemon) {
		h.d = d
		d.NewDisk = func(disk, parent string, _ uint64) error { return os.WriteFile(disk, []byte(parent), 0o600) }
		d.Windows = WindowsSetup{
			Poll: time.Millisecond, Limit: 5 * time.Second,
			Media: func(_ context.Context, language, edition string, progress func(string)) (winmedia.Media, error) {
				h.asked = language + " " + edition
				return winmedia.Media{ISO: "windows.iso", PowerShell: msi}, nil
			},
			NewDisk: func(disk string, size uint64) error { return os.WriteFile(disk, nil, 0o600) },
			WriteISO: func(_ context.Context, dir, iso, label string) error {
				entries, err := os.ReadDir(dir)
				for _, e := range entries {
					b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
					h.unattend[e.Name()] = string(b)
				}
				return errors.Join(err, os.WriteFile(iso, []byte(label), 0o600))
			},
			TimeZone: func(id string) (string, error) {
				if id == "Nowhere" {
					return "", errors.New("unknown Windows time zone Nowhere")
				}
				return "Host Standard Time", nil
			},
		}
	})
	return h
}

// guest puts a file in the guest.
func (h *winHost) guest(path, text string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.guestFiles == nil {
		h.guestFiles = map[string]string{}
	}
	h.guestFiles[path] = text
}

func (h *winHost) record(t *testing.T, name string) store.Record {
	t.Helper()
	r, err := h.st.Load(testOwner, name)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCreateInstallsWindows(t *testing.T) {
	h := windowsHost(t)
	h.guest(unattend.DoneMarker, "now")
	var vm api.VMInfo
	if err := h.call(api.MethodVMCreate, api.CreateParams{VM: "win", OS: api.Windows, Language: "zh-tw", Edition: "core", CPUs: 2, MemoryMiB: 4096}, &vm); err != nil {
		t.Fatal(err)
	}
	if vm.OS != api.Windows || vm.State != "stopped" || vm.Isolated {
		t.Errorf("vm.create = %+v", vm)
	}
	if h.asked != "zh-TW Core" {
		t.Errorf("media asked for: %s", h.asked)
	}
	r := h.record(t, "win")
	if !r.Provisioned || r.Install != nil || r.Egress != nil || r.CPUs != 2 || r.DiskGiB != api.DefaultWindowsDiskGiB {
		t.Errorf("record %+v", r)
	}
	secrets := filepath.Join(h.st.Dir("win"), secretsDir)
	password, err := os.ReadFile(filepath.Join(secrets, adminPassword))
	if err != nil || len(password) < 20 || !strings.Contains(h.unattend[unattend.AnswerFile], string(password)) ||
		!strings.Contains(h.unattend[unattend.AnswerFile], "Host Standard Time") {
		t.Errorf("password of %d characters, %v, or not in the answer file", len(password), err)
	}
	if h.unattend[unattend.GuestFile] != newGuest || h.unattend[unattend.PowerShellInstaller] != "msi" || h.unattend[unattend.ScriptFile] != string(unattend.Script) {
		t.Error("the unattend image lacks a file")
	}
	// The answer file holds the password: only it stays.
	if left, _ := os.ReadDir(secrets); len(left) != 1 {
		t.Errorf("left in %s: %v", secrets, left)
	}
	install := h.started[0]
	if want := []string{"windows.iso", filepath.Join(secrets, unattendISO)}; !slices.Equal(install.Media, want) || install.OS != api.Windows || install.Egress != nil {
		t.Errorf("installed with %+v", install)
	}
	if err := h.call(api.MethodVMStart, api.VMParams{VM: "win"}, nil); err != nil {
		t.Fatal(err)
	}
	if again := h.started[1]; len(again.Media) != 0 || again.OS != api.Windows {
		t.Errorf("started with %+v", again)
	}
}

func TestCreateChecksAWindowsVMBeforeDownloading(t *testing.T) {
	h := windowsHost(t)
	for want, p := range map[string]api.CreateParams{
		"unknown os":      {VM: "win", OS: "plan9"},
		"for Linux VMs":   {VM: "win", OS: api.Windows, Harnesses: []string{"claude"}},
		"directly":        {VM: "win", OS: api.Windows, Open: true},
		"distro":          {VM: "win", OS: api.Windows, Distro: "debian"},
		"cpus must be 2":  {VM: "win", OS: api.Windows, CPUs: 1},
		"4096 MiB":        {VM: "win", OS: api.Windows, MemoryMiB: 2048},
		"64 to":           {VM: "win", OS: api.Windows, DiskGiB: 32},
		"edition":         {VM: "win", OS: api.Windows, Edition: "Enterprise"},
		"time zone":       {VM: "win", OS: api.Windows, TimeZone: "Nowhere"},
		"exists":          {VM: "dev", OS: api.Windows},
		"--os windows":    {VM: "win", Language: "zh-TW"},
		"invalid VM name": {VM: "No Name", OS: api.Windows},
	} {
		if err := h.call(api.MethodVMCreate, p, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("create %+v err = %v, want %q", p, err, want)
		}
	}
	h.tooOld = errors.New("too old for Windows VMs")
	if err := h.call(api.MethodVMCreate, api.CreateParams{VM: "win", OS: api.Windows}, nil); err == nil || !strings.Contains(err.Error(), "too old") {
		t.Errorf("create with an old broker err = %v", err)
	}
	if h.asked != "" {
		t.Error("media were prepared")
	}
	if _, err := os.Stat(h.st.Dir("win")); !os.IsNotExist(err) {
		t.Errorf("a VM directory was left: %v", err)
	}
}

func TestFailedWindowsInstallIsKeptWithItsReason(t *testing.T) {
	h := windowsHost(t)
	h.guest(unattend.FailedMarker, "Guest Service: no space")
	h.guest(unattend.LogFile, "\xff\xfel\x00a\x00s\x00t\x00")
	err := h.call(api.MethodVMCreate, api.CreateParams{VM: "win", OS: api.Windows}, nil)
	if err == nil || !strings.Contains(err.Error(), "setup.ps1 failed at Guest Service: no space") || !strings.Contains(err.Error(), "\n    last") {
		t.Fatalf("create err = %v", err)
	}
	r := h.record(t, "win")
	if h.Running(r.ID) || r.Provisioned {
		t.Error("the VM runs, or counts as installed")
	}
	if _, err := os.Stat(filepath.Join(h.st.Dir("win"), secretsDir, unattendISO)); !os.IsNotExist(err) {
		t.Errorf("the unattend image is still there: %v", err)
	}
	var vm api.VMInfo
	if err := h.call(api.MethodVMStatus, api.VMParams{VM: "win"}, &vm); err != nil || vm.State != api.StateInstallFailed || !strings.Contains(vm.Describe(), "no space") {
		t.Errorf("status = %q, %v", vm.Describe(), err)
	}
	for method, p := range map[string]any{
		api.MethodVMStart:        api.VMParams{VM: "win"},
		api.MethodVMReboot:       api.RebootParams{VM: "win"},
		api.MethodVMWait:         api.WaitParams{VM: "win", State: api.WaitGuestReady},
		api.MethodSnapshotCreate: api.SnapshotParams{VM: "win", Name: "s"},
	} {
		if err := h.call(method, p, nil); err == nil || !strings.Contains(err.Error(), "no space") || !strings.Contains(err.Error(), "glov vm delete win") {
			t.Errorf("%s err = %v", method, err)
		}
	}
	if err := h.call(api.MethodVMDelete, api.DeleteParams{VM: "win"}, nil); err != nil {
		t.Error(err)
	}
}

func TestWindowsInstallEndsWithTheVMTheTimeOrGlov(t *testing.T) {
	for want, end := range map[string]func(h *winHost, id string, interrupt func()){
		"the VM stopped":  func(h *winHost, id string, _ func()) { h.Stop(context.Background(), id, true) },
		"not done within": func(h *winHost, _ string, _ func()) { h.d.Windows.Limit = 20 * time.Millisecond },
		"interrupted":     func(_ *winHost, _ string, interrupt func()) { interrupt() },
	} {
		t.Run(want, func(t *testing.T) {
			h := windowsHost(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			rec := store.Record{Name: "win", ID: "9f1c2a9e-0c5d-4b8e-9a3f-1d2e3f4a5b6c", Owner: testOwner, OS: api.Windows, Install: &store.Install{}}
			if err := h.st.Create(rec); err != nil {
				t.Fatal(err)
			}
			h.Start(h.d.spec(rec))
			end(h, rec.ID, cancel)
			if _, err := h.d.endInstall(rec, h.d.waitInstalled(ctx, rec, func(string) {})); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v", err)
			}
			if r := h.record(t, "win"); r.Install == nil || !strings.Contains(r.Install.Failure, want) || h.Running(rec.ID) {
				t.Errorf("record %+v", r.Install)
			}
		})
	}
}

func TestInstallGlovdLeftIsReportedAsInterrupted(t *testing.T) {
	h := windowsHost(t)
	rec := store.Record{Name: "win", ID: "9f1c2a9e-0c5d-4b8e-9a3f-1d2e3f4a5b6c", Owner: testOwner, OS: api.Windows, Install: &store.Install{}}
	if err := h.st.Create(rec); err != nil {
		t.Fatal(err)
	}
	iso := filepath.Join(h.st.Dir("win"), secretsDir, unattendISO)
	if err := errors.Join(os.Mkdir(filepath.Dir(iso), 0o700), os.WriteFile(iso, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := h.call(api.MethodVMStart, api.VMParams{VM: "win"}, nil); err == nil || !strings.Contains(err.Error(), "still being installed") {
		t.Errorf("start during the install err = %v", err)
	}
	h.d.Adopt()
	if err := h.call(api.MethodVMStart, api.VMParams{VM: "win"}, nil); err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Errorf("start err = %v", err)
	}
	if _, err := os.Stat(iso); !os.IsNotExist(err) {
		t.Errorf("the unattend image is still there: %v", err)
	}
	if slices.Contains(h.adopted, "win") {
		t.Error("an interrupted install was adopted")
	}
}

func TestWaitFollowsAnInstallToTheStartAfterIt(t *testing.T) {
	h := windowsHost(t)
	rec := store.Record{Name: "win", ID: "9f1c2a9e-0c5d-4b8e-9a3f-1d2e3f4a5b6c", Owner: testOwner, OS: api.Windows, Install: &store.Install{}}
	if err := h.st.Create(rec); err != nil {
		t.Fatal(err)
	}
	h.Start(h.d.spec(rec)) // the Guest Service answers before the install is done
	go func() {
		time.Sleep(50 * time.Millisecond)
		if r, err := h.d.endInstall(rec, nil); err == nil {
			h.Start(h.d.spec(r))
		}
	}()
	var vm api.VMInfo
	if err := h.call(api.MethodVMWait, api.WaitParams{VM: "win", State: api.WaitGuestReady, Timeout: 10}, &vm); err != nil || vm.State != "running" || len(h.started) != 2 {
		t.Fatalf("wait = %+v, %v, %d starts", vm, err, len(h.started))
	}
}

// installedWindows is a windowsHost with an installed, stopped Windows VM win.
func installedWindows(t *testing.T) *winHost {
	t.Helper()
	h := windowsHost(t)
	h.guest(unattend.DoneMarker, "now")
	if err := h.call(api.MethodVMCreate, api.CreateParams{VM: "win", OS: api.Windows}, nil); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestWindowsVMRefusesWhatOnlyLinuxVMsHave(t *testing.T) {
	h := installedWindows(t)
	before := h.record(t, "win")
	for method, p := range map[string]any{
		api.MethodEgressList:   api.EgressParams{VM: "win"},
		api.MethodEgressAllow:  api.EgressParams{VM: "win", Hosts: []string{"example.com"}},
		api.MethodEgressMode:   api.EgressModeParams{VM: "win", Open: true},
		api.MethodEgressLog:    api.EgressLogParams{VM: "win"},
		api.MethodTrustList:    api.TrustParams{VM: "win"},
		api.MethodSecretGrants: api.SecretGrantParams{VM: "win"},
		api.MethodVMHarnessAdd: api.HarnessAddParams{VM: "win", Harness: "claude"},
		api.MethodVMFreeze:     api.VMParams{VM: "win"},
		api.MethodVMReset:      api.VMParams{VM: "win"},
		api.MethodVMConsole:    api.ConsoleParams{VM: "win"},
		api.MethodShareAdd:     api.ShareAddParams{VM: "win", Share: share.Share{Name: "s", HostPath: `C:\src\proj`, Mode: share.Live}},
	} {
		if err := h.call(method, p, nil); err == nil || !strings.Contains(err.Error(), "runs Windows") {
			t.Errorf("%s err = %v", method, err)
		}
	}
	if after := h.record(t, "win"); after.Egress != nil || len(after.Shares) != len(before.Shares) {
		t.Errorf("record %+v", after)
	}
	if err := h.call(api.MethodVMConfigure, api.ConfigureParams{VM: "win", MemoryMiB: 1024}, nil); err == nil {
		t.Error("1 GiB of memory was accepted")
	}
}

func TestWindowsVMSharesAndSnapshots(t *testing.T) {
	h := installedWindows(t)
	var s api.ShareInfo
	if err := h.call(api.MethodShareAdd, api.ShareAddParams{VM: "win", Share: share.Share{Name: "s", HostPath: `D:\src\proj`}}, &s); err != nil || s.GuestPath != `C:\mnt\d\src\proj` {
		t.Errorf("share add = %+v, %v", s, err)
	}
	if err := h.call(api.MethodSnapshotCreate, api.SnapshotParams{VM: "win", Name: "clean"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.call(api.MethodSnapshotRevert, api.SnapshotParams{VM: "win", Name: "clean"}, nil); err != nil {
		t.Fatal(err)
	}
	if r := h.record(t, "win"); r.Egress != nil || r.Head != "clean" || r.Disk != 1 {
		t.Errorf("reverted to %+v", r)
	}
}

func TestWindowsGuestUpdate(t *testing.T) {
	h := installedWindows(t)
	installed := "old guest"
	h.execOut = fakeGuestFiles(h.fakeRunner, &installed)
	if err := h.call(api.MethodVMStart, api.VMParams{VM: "win"}, nil); err != nil {
		t.Fatal(err)
	}
	var u api.GuestUpdated
	if err := h.call(api.MethodGuestUpdate, api.GuestUpdateParams{VM: "win", Timeout: 5}, &u); err != nil || !u.Updated || installed != newGuest {
		t.Fatalf("guest.update = %+v, %v; installed %q", u, err, installed)
	}
}

func TestWindowsVMsDoNotStopImagePruning(t *testing.T) {
	h := installedWindows(t)
	asked := false
	h.d.PruneImages = func(func(string) bool) ([]api.PrunedImage, bool, error) {
		asked = true
		return nil, false, nil
	}
	for _, name := range []string{"dev", "raw", "other"} { // they name no base image either
		if err := os.RemoveAll(h.st.Dir(name)); err != nil {
			t.Fatal(err)
		}
	}
	h.d.pruneImages()
	if !asked {
		t.Error("a Windows VM stopped the pruning")
	}
}

func TestCreateThatLosesItsNameGivesItsIDBack(t *testing.T) {
	taken := func(t *testing.T, st store.Store) {
		if err := st.Create(store.Record{Name: "new", ID: "9f1c2a9e-0c5d-4b8e-9a3f-1d2e3f4a5b6c", Owner: testOwner}); err != nil {
			t.Error(err)
		}
	}
	check := func(t *testing.T, err error, f *fakeRunner, st store.Store) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "a VM named new exists") {
			t.Errorf("err = %v", err)
		}
		if strings.Join(f.released, ",") != "new" {
			t.Errorf("released %v, want new", f.released)
		}
		if _, err := st.Load(testOwner, "new"); err != nil {
			t.Errorf("the other VM: %v", err)
		}
	}
	t.Run("Windows", func(t *testing.T) {
		h := windowsHost(t)
		media := h.d.Windows.Media
		h.d.Windows.Media = func(ctx context.Context, language, edition string, progress func(string)) (winmedia.Media, error) {
			taken(t, h.st)
			return media(ctx, language, edition, progress)
		}
		err := h.call(api.MethodVMCreate, api.CreateParams{VM: "new", OS: api.Windows}, nil)
		check(t, err, h.fakeRunner, h.st)
	})
	t.Run("Linux", func(t *testing.T) {
		d := (&creator{st: store.Store{Root: t.TempDir()}}).daemon(testOwner)
		prepare := d.Prepare
		d.Prepare = func(ctx context.Context, distro string, progress func(string)) (Image, error) {
			taken(t, d.Store)
			return prepare(ctx, distro, progress)
		}
		_, err := d.newVM(t.Context(), testOwner, api.CreateParams{VM: "new"}, func(string) {})
		check(t, err, d.VMs.(*fakeRunner), d.Store)
	})
}

func TestConfigureKeepsWindowsMinimums(t *testing.T) {
	h := windowsHost(t)
	rec := store.Record{Name: "win", ID: "9f1c2a9e-0c5d-4b8e-9a3f-1d2e3f4a5b6c", Owner: testOwner, OS: api.Windows, CPUs: 4, MemoryMiB: 8192, DiskGiB: 64, Provisioned: true}
	if err := h.st.Create(rec); err != nil {
		t.Fatal(err)
	}
	for want, p := range map[string]api.ConfigureParams{
		"at least 2 cpus":   {VM: "win", CPUs: 1},
		"at least 4096 MiB": {VM: "win", MemoryMiB: 2048},
	} {
		if err := h.call(api.MethodVMConfigure, p, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("configure %+v err = %v, want %q", p, err, want)
		}
	}
	if err := h.call(api.MethodVMConfigure, api.ConfigureParams{VM: "win", CPUs: 2}, nil); err != nil || h.record(t, "win").CPUs != 2 {
		t.Errorf("configure to 2 cpus: %v", err)
	}
}
