package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/progress"
	"github.com/akunzai/glov/windows/internal/store"
	"github.com/akunzai/glov/windows/internal/unattend"
	"github.com/akunzai/glov/windows/internal/vmname"
	"github.com/akunzai/glov/windows/internal/vmrun"
	"github.com/akunzai/glov/windows/internal/winmedia"
)

// WindowsSetup is what creating a Windows VM takes of the host.
type WindowsSetup struct {
	// Media prepares Windows' install image and the PowerShell 7 installer,
	// which can take many minutes the first time.
	Media func(ctx context.Context, language, edition string, progress func(string)) (winmedia.Media, error)
	// NewDisk creates an empty disk of size bytes.
	NewDisk func(disk string, size uint64) error
	// WriteISO writes the folder dir as an ISO image labelled label.
	WriteISO func(ctx context.Context, dir, iso, label string) error
	// TimeZone is the ID of one of the host's time zones as Windows spells
	// it; an empty id asks for the host's own.
	TimeZone func(id string) (string, error)
	// Limit bounds an install, which is looked at every Poll; zero means
	// macOS's.
	Limit, Poll time.Duration
}

// A Windows VM's install files in its directory. The answer file, on the
// unattend image, and adminPassword hold the guest account's password.
const (
	secretsDir    = "secrets"
	adminPassword = "admin-password"
	unattendISO   = "unattend.iso"
)

// newWindowsVM installs Windows on a new VM and leaves it stopped. What it
// needs of the user and the broker is checked before any download; once
// Windows boots, a VM whose install does not finish is kept, for its reason.
func (d *Daemon) newWindowsVM(ctx context.Context, caller string, p api.CreateParams, report func(string)) (store.Record, error) {
	if err := windowsDefaults(&p); err != nil {
		return store.Record{}, err
	}
	zone, err := d.Windows.TimeZone(p.TimeZone)
	if err != nil {
		return store.Record{}, proto.Errorf(proto.CodeInvalidParams, "%v", err)
	}
	if err := d.nameFree(p.VM); err != nil {
		return store.Record{}, err
	}
	if err := d.VMs.CheckWindows(ctx); err != nil {
		return store.Record{}, err
	}
	st, err := d.newStorage(ctx, p, report)
	if err != nil {
		return store.Record{}, err
	}
	media, err := d.Windows.Media(ctx, p.Language, p.Edition, report)
	if err != nil {
		return store.Record{}, err
	}
	id, err := d.VMs.NewID(ctx)
	if err != nil {
		return store.Record{}, err
	}
	rec := store.Record{Name: p.VM, ID: id, Owner: caller, OS: api.Windows, CPUs: p.CPUs, MemoryMiB: p.MemoryMiB, DiskGiB: p.DiskGiB, Storage: st, Install: &store.Install{Media: media.ISO}}
	if err := d.bootInstaller(ctx, rec, media, unattend.Answers{Language: p.Language, Edition: p.Edition, TimeZone: zone}, report); err != nil {
		return store.Record{}, err
	}
	slog.Info("Windows install started", "vm", rec.Name, "language", p.Language, "edition", p.Edition, "timeZone", zone)
	if rec, err = d.endInstall(rec, d.waitInstalled(ctx, rec, report)); err != nil {
		return store.Record{}, err
	}
	return rec, nil
}

// windowsDefaults fills a Windows VM's zero fields and checks it.
func windowsDefaults(p *api.CreateParams) error {
	bad := func(format string, args ...any) error { return proto.Errorf(proto.CodeInvalidParams, format, args...) }
	if p.OS != api.Windows {
		return bad("unknown os %q: want %s, or none for Linux", p.OS, api.Windows)
	}
	if err := vmname.Valid(p.VM); err != nil {
		return bad("%v", err)
	}
	if p.Distro != "" || p.Isolated || p.Open || len(p.Harnesses) > 0 || p.Project != nil {
		return bad("a distro, --isolated, egress settings and coding agents are for Linux VMs: a Windows VM reaches the internet directly")
	}
	if p.CPUs == 0 {
		p.CPUs = min(api.DefaultWindowsCPUs, runtime.NumCPU())
	}
	if p.MemoryMiB == 0 {
		p.MemoryMiB = api.DefaultWindowsMemoryMiB
	}
	if p.DiskGiB == 0 {
		p.DiskGiB = api.DefaultWindowsDiskGiB
	}
	if p.Language == "" {
		p.Language = unattend.DefaultLanguage
	}
	p.Language = unattend.LanguageTag(p.Language)
	if p.Edition == "" {
		p.Edition = unattend.DefaultEdition
	}
	var err error
	if p.Edition, err = unattend.Edition(p.Edition); err != nil {
		return bad("%v", err)
	}
	switch {
	case p.CPUs < api.MinWindowsCPUs || p.CPUs > runtime.NumCPU():
		return bad("a Windows VM's cpus must be %d to %d (this host's logical processors)", api.MinWindowsCPUs, runtime.NumCPU())
	case p.MemoryMiB < api.MinWindowsMemoryMiB:
		return bad("a Windows VM needs at least %d MiB of memory", api.MinWindowsMemoryMiB)
	case p.DiskGiB < api.MinWindowsDiskGiB || p.DiskGiB > api.MaxDiskGiB:
		return bad("a Windows VM's disk size must be %d to %d GiB", api.MinWindowsDiskGiB, api.MaxDiskGiB)
	}
	return nil
}

// bootInstaller makes rec's VM and boots Windows Setup on it, or leaves no
// VM. It holds the VM's lock: until it returns, the VM cannot be deleted.
func (d *Daemon) bootInstaller(ctx context.Context, rec store.Record, media winmedia.Media, answers unattend.Answers, report func(string)) (err error) {
	defer d.lock(rec.Name)()
	if err := d.Store.Create(rec); err != nil {
		return d.notCreated(rec, err)
	}
	undoStorage := func() error { return nil }
	defer func() {
		if err == nil {
			return
		}
		if left := undoStorage(); left != nil {
			err = fmt.Errorf("%w; %w", err, left)
		}
		if rerr := d.VMs.Release(vmrun.Spec{ID: rec.ID, Name: rec.Name}); rerr != nil {
			slog.Warn("releasing a VM that was not created", "vm", rec.Name, "err", rerr)
		}
		if rerr := removeDir(d.Store, rec.Name); rerr != nil {
			slog.Warn("removing a VM that was not created", "vm", rec.Name, "err", rerr)
		}
	}()
	release, undoStorage, err := d.createStorage(rec)
	if err != nil {
		return err
	}
	defer release()
	report("creating the VM's disk and answer file")
	spec := d.spec(rec)
	if err := d.Windows.NewDisk(spec.Disk, uint64(rec.DiskGiB)<<30); err != nil {
		return err
	}
	iso, err := d.unattendImage(ctx, rec, media, answers)
	if err != nil {
		return fmt.Errorf("the unattended install's image: %w", err)
	}
	spec.Media = append(spec.Media, iso)
	return d.startVM(rec, spec)
}

// unattendImage writes the image Windows Setup finds its answer file on, and
// the new account's password to the VM's secrets folder.
func (d *Daemon) unattendImage(ctx context.Context, rec store.Record, media winmedia.Media, answers unattend.Answers) (string, error) {
	guest, err := d.GuestBinary(api.Windows)
	if err != nil {
		return "", err
	}
	// The suffix meets any password policy: lower case and a symbol beside
	// the upper case letters and digits.
	answers.Password = rand.Text() + "-a1"
	answerFile, err := answers.AnswerFile()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(d.Store.Dir(rec.Name), secretsDir)
	stage := filepath.Join(dir, "unattend")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	for path, data := range map[string][]byte{
		filepath.Join(dir, adminPassword):         []byte(answers.Password),
		filepath.Join(stage, unattend.AnswerFile): answerFile,
		filepath.Join(stage, unattend.ScriptFile): unattend.Script,
		filepath.Join(stage, unattend.GuestFile):  guest,
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return "", err
		}
	}
	if err := copyFile(filepath.Join(stage, unattend.PowerShellInstaller), media.PowerShell); err != nil {
		return "", err
	}
	iso := filepath.Join(dir, unattendISO)
	return iso, d.Windows.WriteISO(ctx, stage, iso, unattend.Label)
}

func copyFile(dst, src string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

// waitInstalled watches the install until setup.ps1 is done, or says why it
// is not.
func (d *Daemon) waitInstalled(ctx context.Context, rec store.Record, report func(string)) error {
	limit, poll := d.Windows.Limit, d.Windows.Poll
	if limit == 0 {
		limit = time.Hour
	}
	if poll == 0 {
		poll = 2 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	phase := func() string {
		if _, gs := d.VMs.Info(rec.ID); gs != nil && gs.State == "ready" {
			return "installing Windows: first sign-in and setup script"
		}
		return "installing Windows: Windows Setup"
	}
	defer progress.Poll(phase, report, poll, time.Minute)()
	for {
		if !d.VMs.Running(rec.ID) {
			return errors.New("the VM stopped during the install")
		}
		// Until the Guest Service answers, neither marker is there.
		if step, ok := d.guestTail(ctx, rec, unattend.FailedMarker); ok {
			msg := "setup.ps1 failed at " + strings.TrimSpace(step)
			if log, ok := d.guestTail(ctx, rec, unattend.LogFile); ok {
				lines := strings.Split(strings.TrimSpace(log), "\n")
				msg += "\n  " + unattend.LogFile + " (tail):\n    " + strings.Join(lines[max(0, len(lines)-20):], "\n    ")
			}
			return errors.New(msg)
		}
		if _, ok := d.guestTail(ctx, rec, unattend.DoneMarker); ok {
			return nil
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("the Guest Service and setup.ps1 were not done within %s", progress.Duration(limit))
			}
			return errors.New("it was interrupted")
		case <-time.After(poll):
		}
	}
}

// guestTail is the end of the guest's text file at path, and whether the
// file is there.
func (d *Daemon) guestTail(ctx context.Context, rec store.Record, path string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var st struct {
		Exists bool  `json:"exists"`
		Size   int64 `json:"size"`
	}
	if err := d.VMs.GuestCall(ctx, rec.ID, "file.stat", map[string]any{"path": path}, &st); err != nil || !st.Exists {
		return "", false
	}
	var r struct {
		Data []byte `json:"data"`
	}
	const most = 8 << 10
	if err := d.VMs.GuestCall(ctx, rec.ID, "file.read", map[string]any{"path": path, "offset": max(0, st.Size-most) &^ 1, "length": most}, &r); err != nil {
		slog.Warn("reading a file of the install", "vm", rec.Name, "path", path, "err", err)
	}
	return guestText(r.Data), true
}

// guestText decodes text Windows wrote, in UTF-8 or UTF-16, whose byte order
// mark may be cut off.
func guestText(b []byte) string {
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	if bytes.IndexByte(b, 0) < 0 {
		return strings.ToValidUTF8(string(b), "\uFFFD")
	}
	b = bytes.TrimPrefix(b, []byte("\xff\xfe"))
	units := make([]uint16, len(b)/2)
	for i := range units {
		units[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
	}
	return string(utf16.Decode(units))
}

// endInstall stops the VM, deletes the media that hold its password, and
// records how the install ended: failure is why it did not finish.
func (d *Daemon) endInstall(rec store.Record, failure error) (store.Record, error) {
	defer d.lock(rec.Name)()
	now, err := d.Store.Load(rec.Owner, rec.Name)
	if errors.Is(err, fs.ErrNotExist) || err == nil && now.ID != rec.ID {
		return store.Record{}, fmt.Errorf("VM %s was deleted during its Windows install", rec.Name)
	}
	if err != nil {
		return store.Record{}, err
	}
	// glov may be gone: its Ctrl+C is one of the failures.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := d.VMs.Stop(ctx, now.ID, failure != nil); err != nil && !errors.Is(err, vmrun.ErrNotRunning) {
		slog.Warn("stopping a VM after its install", "vm", now.Name, "err", err)
	}
	secrets := filepath.Join(d.Store.Dir(now.Name), secretsDir)
	for _, name := range []string{unattendISO, unattendISO + ".partial", "unattend"} {
		if err := removeAll(filepath.Join(secrets, name)); err != nil {
			slog.Warn("deleting the install media", "vm", now.Name, "err", err)
		}
	}
	if failure == nil {
		now.Install, now.Provisioned = nil, true
	} else {
		now.Install = &store.Install{Failure: failure.Error(), Media: rec.Install.Media}
	}
	if err := d.Store.Save(now); err != nil {
		return store.Record{}, err
	}
	if failure != nil {
		slog.Warn("Windows install failed", "vm", now.Name, "err", failure)
		return store.Record{}, installed(now)
	}
	slog.Info("VM created", "vm", now.Name, "os", now.OS, "cpus", now.CPUs, "memoryMiB", now.MemoryMiB, "diskGiB", now.DiskGiB)
	return now, nil
}

// installed refuses a Windows VM whose install is not done.
func installed(r store.Record) error {
	switch {
	case r.Install == nil:
		return nil
	case r.Install.Failure == "":
		return fmt.Errorf("VM %s is still being installed: glov vm status %s", r.Name, r.Name)
	}
	return fmt.Errorf("the Windows install of VM %s failed: %s\nan install is not resumed: delete the VM (glov vm delete %s) and create it again", r.Name, r.Install.Failure, r.Name)
}

// waitInstall waits for the install of r's VM to end, and for glov vm create
// to start the VM again after it.
func (d *Daemon) waitInstall(ctx context.Context, r store.Record, timeout time.Duration) error {
	for r.Install != nil {
		if r.Install.Failure != "" {
			return installed(r)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("VM %s was still being installed after %s", r.Name, timeout)
		case <-time.After(250 * time.Millisecond):
		}
		var err error
		if r, err = d.load(r.Owner, r.Name); err != nil {
			return err
		}
	}
	return d.waitRunning(ctx, r, timeout)
}
