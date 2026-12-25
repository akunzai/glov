package winmedia

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"github.com/akunzai/glov/windows/internal/fetch"
	"github.com/akunzai/glov/windows/internal/progress"
)

// tool is a download glov pins: for a new version, take both from its
// publisher.
type tool struct{ url, sha256 string }

// wimlib reads ESDs, which no tool of Windows' does without elevation.
// Its publisher lists no checksum, so this is what glov's maintainers got.
// https://wimlib.net
const wimlibVersion = "1.14.5"

var wimlib = tool{
	"https://wimlib.net/downloads/wimlib-" + wimlibVersion + "-windows-x86_64-bin.zip",
	"2f446d6fa3866582175f1a22a7be198eeee0aec7aba5b4e04ad25c99eae2d265",
}

// PowerShell 7 stays on the 7.6 LTS line, as on macOS: 7.7 and later ship no
// MSI, and MSIX does not cover system services, which the Guest Service is.
// Take a new version's SHA-256 from its GitHub release.
// https://github.com/PowerShell/PowerShell/releases
const powerShellVersion = "7.6.11"

var powerShell = tool{
	"https://github.com/PowerShell/PowerShell/releases/download/v" + powerShellVersion + "/PowerShell-" + powerShellVersion + "-win-x64.msi",
	"630c66f5d33cc658b30a3d1df597da9a02324a8704f4a912d20a99a09ab9db87",
}

// Cache prepares install media in Dir, one at a time.
type Cache struct {
	Dir    string
	Client *http.Client

	mu sync.Mutex
}

// Media is what a Windows VM is installed from.
type Media struct {
	// ISO is Windows' own bootable install image.
	ISO string
	// PowerShell is the PowerShell 7 installer.
	PowerShell string
}

// Prepare returns the media for language and edition, downloading, checking
// and converting what the cache lacks. report receives lines to show the
// user.
func (c *Cache) Prepare(ctx context.Context, language, edition string, report func(string)) (Media, error) {
	if !c.mu.TryLock() {
		report("waiting for another VM's Windows media")
		for !c.mu.TryLock() {
			select {
			case <-ctx.Done():
				return Media{}, ctx.Err()
			case <-time.After(time.Second):
			}
		}
	}
	defer c.mu.Unlock()
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return Media{}, err
	}
	f, err := c.find(ctx, language, edition, report)
	if err != nil {
		return Media{}, err
	}
	m := Media{ISO: filepath.Join(c.Dir, f.SHA1, f.Edition+".iso"), PowerShell: filepath.Join(c.Dir, filepath.Base(powerShell.url))}
	if err := c.pinned(ctx, powerShell, m.PowerShell, report); err != nil {
		return Media{}, fmt.Errorf("PowerShell 7: %w", err)
	}
	if _, err := os.Stat(m.ISO); err == nil {
		return m, nil
	}
	imagex, err := c.wimlib(ctx, report)
	if err != nil {
		return Media{}, fmt.Errorf("wimlib: %w", err)
	}
	source := filepath.Join(c.Dir, f.SHA1, "media.esd")
	if _, err := os.Stat(source); err != nil {
		if err := os.MkdirAll(filepath.Dir(source), 0o700); err != nil {
			return Media{}, err
		}
		report(fmt.Sprintf("downloading Windows 11 %s from Microsoft (%.1f GiB)", f.Language, float64(f.Size)/(1<<30)))
		if err := c.download(ctx, f.URL, source, sha1.New(), f.SHA1, report); err != nil {
			return Media{}, err
		}
	}
	if err := convert(ctx, imagex, source, f, m.ISO, report); err != nil {
		return Media{}, err
	}
	return m, nil
}

// find looks the media up in Microsoft's catalog.
func (c *Cache) find(ctx context.Context, language, edition string, report func(string)) (esd, error) {
	report("reading Microsoft's Windows 11 media catalog")
	cab, err := fetch.Get(ctx, httpsOnly(c.Client), catalogURL, 64<<20)
	if err != nil {
		return esd{}, fmt.Errorf("Microsoft's Windows catalog: %w", err)
	}
	dir, err := os.MkdirTemp(c.Dir, "catalog-")
	if err != nil {
		return esd{}, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "products.cab")
	if err := os.WriteFile(path, cab, 0o600); err != nil {
		return esd{}, err
	}
	tar, err := system32("tar.exe")
	if err != nil {
		return esd{}, err
	}
	xml, err := run(command(ctx, tar, "-xOf", path, "products.xml"))
	if err != nil {
		return esd{}, fmt.Errorf("Microsoft's Windows catalog: %w", err)
	}
	files, err := parseCatalog(bytes.NewReader(xml))
	if err != nil {
		return esd{}, err
	}
	return selectESD(files, language, edition)
}

// httpsOnly is c without redirects to anything but https: nothing else than
// TLS vouches for the catalog, which holds the media's checksums.
func httpsOnly(c *http.Client) *http.Client {
	only := *c
	only.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return fmt.Errorf("redirected to %s, which is not https", req.URL)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &only
}

// pinned downloads t to path unless it is there.
func (c *Cache) pinned(ctx context.Context, t tool, path string, report func(string)) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	report("downloading " + filepath.Base(path))
	return c.download(ctx, t.url, path, sha256.New(), t.sha256, report)
}

// download writes url to path once its hash is want. An interrupted download
// is continued the next time; one with another hash is deleted.
func (c *Cache) download(ctx context.Context, url, path string, h hash.Hash, want string, report func(string)) error {
	part := path + ".partial"
	if err := fetch.Resume(ctx, c.Client, url, part, report); err != nil {
		return err
	}
	f, err := os.Open(part)
	if err != nil {
		return err
	}
	_, err = io.Copy(h, f)
	f.Close()
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		os.Remove(part)
		return fmt.Errorf("%s: its hash is %s, not the expected %s; it was deleted", url, got, want)
	}
	return os.Rename(part, path)
}

// wimlib returns wimlib-imagex.exe, unpacked from the checked archive.
func (c *Cache) wimlib(ctx context.Context, report func(string)) (string, error) {
	dir := filepath.Join(c.Dir, "wimlib-"+wimlibVersion)
	exe := filepath.Join(dir, "wimlib-imagex.exe")
	if _, err := os.Stat(exe); err == nil {
		return exe, nil
	}
	archive := dir + ".zip"
	if err := c.pinned(ctx, wimlib, archive, report); err != nil {
		return "", err
	}
	defer os.Remove(archive)
	part, err := os.MkdirTemp(c.Dir, "wimlib-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(part)
	r, err := zip.OpenReader(archive)
	if err != nil {
		return "", err
	}
	defer r.Close()
	if err := os.CopyFS(part, r); err != nil {
		return "", err
	}
	if err := os.RemoveAll(dir); err != nil { // left without its program
		return "", err
	}
	return exe, os.Rename(part, dir)
}

// convert rebuilds source, f's media, into the bootable image iso: the setup
// media (image 1), boot.wim from Windows PE and Setup (2 and 3), and the
// edition's own image.
func convert(ctx context.Context, imagex, source string, f esd, iso string, report func(string)) error {
	info, err := run(command(ctx, imagex, "info", source))
	if err != nil {
		return err
	}
	index, err := imageIndex(string(info), f.Edition)
	if err != nil {
		return err
	}
	stage := strings.TrimSuffix(iso, ".iso") + ".stage"
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	for _, s := range []struct {
		what string
		args []string
	}{
		{"extracting Windows' setup files", []string{"apply", source, "1", stage}},
		{"building the installer's boot image", []string{"export", source, "2", filepath.Join(stage, `sources\boot.wim`), "--compress=LZX"}},
		{"adding Windows Setup to it", []string{"export", source, "3", filepath.Join(stage, `sources\boot.wim`), "--boot"}},
		{"exporting the " + f.Edition + " image", []string{"export", source, index, filepath.Join(stage, `sources\install.esd`), "--solid"}},
	} {
		if err := progress.WhileRunning(s.what, report, progress.Every, func() error {
			_, err := run(command(ctx, imagex, s.args...))
			return err
		}); err != nil {
			return err
		}
	}
	return progress.WhileRunning("building the install image", report, progress.Every, func() error {
		// The other boot image waits for a key press.
		return WriteISO(ctx, stage, iso, "CCCOMA_X64FRE_"+strings.ToUpper(f.Language), filepath.Join(stage, `efi\microsoft\boot\efisys_noprompt.bin`))
	})
}

//go:embed iso.ps1
var isoScript string

// WriteISO writes the folder dir as an ISO image labelled label. boot, if
// set, is the image UEFI boots.
func WriteISO(ctx context.Context, dir, iso, label, boot string) error {
	powershell, err := system32(`WindowsPowerShell\v1.0\powershell.exe`)
	if err != nil {
		return err
	}
	part := iso + ".partial"
	defer os.Remove(part)
	cmd := command(ctx, powershell, "-NoProfile", "-NonInteractive", "-Command", isoScript)
	cmd.Env = append(os.Environ(), "GLOV_ISO_SOURCE="+dir, "GLOV_ISO_OUT="+part, "GLOV_ISO_LABEL="+label, "GLOV_ISO_BOOT="+boot)
	if _, err := run(cmd); err != nil {
		return fmt.Errorf("build %s: %w", filepath.Base(iso), err)
	}
	return os.Rename(part, iso)
}

// system32 is the path of one of Windows' own programs.
func system32(name string) (string, error) {
	dir, err := windows.GetSystemDirectory()
	return filepath.Join(dir, name), err
}

// command is exec.CommandContext without a console window: glovd has none.
func command(ctx context.Context, exe string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd
}

// run returns cmd's output; its error has the end of what cmd wrote to stderr.
func run(cmd *exec.Cmd) ([]byte, error) {
	out, err := cmd.Output()
	if e, ok := errors.AsType[*exec.ExitError](err); ok {
		msg := strings.TrimSpace(string(e.Stderr))
		return nil, fmt.Errorf("%s exited %d: %s", filepath.Base(cmd.Path), e.ExitCode(), msg[max(0, len(msg)-2000):])
	}
	return out, err
}
