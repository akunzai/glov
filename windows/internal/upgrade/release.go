package upgrade

import (
	"archive/zip"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/akunzai/glov/windows/internal/fetch"
)

const (
	// DefaultRepo is where glov's releases are published.
	DefaultRepo = "akunzai/glov"
	// DefaultAPIBase is the GitHub REST API.
	DefaultAPIBase = "https://api.github.com"
)

// Asset is one file attached to a release.
type Asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
	Size int64  `json:"size"`
}

// Release is what the GitHub API says about one release.
type Release struct {
	TagName string  `json:"tag_name"`
	HTMLURL string  `json:"html_url"`
	Assets  []Asset `json:"assets"`
}

// Client reads glov's releases from GitHub.
type Client struct {
	HTTP      *http.Client
	APIBase   string
	Repo      string
	UserAgent string
	// Token, from GITHUB_TOKEN or GH_TOKEN, goes only with API requests,
	// never with asset downloads, which redirect to another host.
	Token string
}

// NewClient is a Client for glov's releases, with the token getenv gives.
func NewClient(userAgent string, getenv func(string) string) *Client {
	token := getenv("GITHUB_TOKEN")
	if token == "" {
		token = getenv("GH_TOKEN")
	}
	return &Client{HTTP: http.DefaultClient, APIBase: DefaultAPIBase, Repo: DefaultRepo, UserAgent: userAgent, Token: token}
}

// FetchRelease reads the latest release, or the one tagged tag (v added
// when missing).
func (c *Client) FetchRelease(ctx context.Context, tag string) (Release, error) {
	path := "/repos/" + c.Repo + "/releases/latest"
	if tag != "" {
		if !strings.HasPrefix(tag, "v") {
			tag = "v" + tag
		}
		path = "/repos/" + c.Repo + "/releases/tags/" + url.PathEscape(tag)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(c.APIBase, "/")+path, nil)
	if err != nil {
		return Release{}, err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	req.Header.Set("Accept", "application/vnd.github+json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Release{}, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return Release{}, fmt.Errorf("release not found: %s", cmp.Or(tag, "latest"))
	case http.StatusForbidden, http.StatusTooManyRequests:
		return Release{}, errors.New("GitHub API rate limit exceeded; set GITHUB_TOKEN or GH_TOKEN and try again")
	default:
		return Release{}, fmt.Errorf("GitHub API returned %s", resp.Status)
	}
	var r Release
	if err := json.UnmarshalRead(io.LimitReader(resp.Body, 4<<20), &r); err != nil {
		return Release{}, fmt.Errorf("read the release: %w", err)
	}
	return r, nil
}

// ArchiveName is the Windows x64 archive of a release version.
func ArchiveName(version string) string {
	return "glov-" + Normalize(version) + "-windows-x64.zip"
}

// Check is what glov host upgrade found out, as --json prints it.
type Check struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version"`
	LatestTag       string `json:"latest_tag"`
	UpdateAvailable bool   `json:"update_available"`
	AssetName       string `json:"asset_name,omitempty"`
	AssetURL        string `json:"asset_url,omitempty"`
	AssetSize       int64  `json:"asset_size,omitzero"`
	ChecksumURL     string `json:"checksum_url,omitempty"`
	HTMLURL         string `json:"html_url"`
	Status          string `json:"status,omitempty"`
	InstallDir      string `json:"install_dir,omitempty"`
	// BrokerUpdate says whether the release needs an elevated glov host
	// install-broker: "optional" (running broker still works), "required"
	// (missing or protocol too old), or omitted when no broker update is needed.
	BrokerUpdate BrokerUpdate `json:"broker_update,omitempty"`
	// BrokerUpdateReason explains why BrokerUpdate is set.
	BrokerUpdateReason string `json:"broker_update_reason,omitempty"`
}

// NewCheck compares current with release. A pinned release (--version)
// counts as an update whenever it differs from current, older or not; a
// development build always differs.
func NewCheck(current string, r Release, pinned bool) Check {
	tag := strings.TrimSpace(r.TagName)
	latest := Normalize(tag)
	c := Check{CurrentVersion: current, LatestVersion: latest, LatestTag: tag, HTMLURL: r.HTMLURL}
	if pinned {
		c.UpdateAvailable = IsDevBuild(current) || latest != Normalize(current)
	} else {
		c.UpdateAvailable = IsNewer(latest, current)
	}
	name := ArchiveName(latest)
	for _, a := range r.Assets {
		switch a.Name {
		case name:
			c.AssetName, c.AssetURL, c.AssetSize = a.Name, a.URL, a.Size
		case name + ".sha256":
			c.ChecksumURL = a.URL
		}
	}
	return c
}

// maxArchive bounds the download: a release archive is tens of MiB.
const maxArchive = 1 << 30

// Download fetches the archive c names into dir and checks it against the
// release's SHA-256 file, without the API token. It returns the archive's
// path.
func (c *Client) Download(ctx context.Context, chk Check, dir string, progress func(string)) (string, error) {
	if chk.AssetURL == "" || chk.ChecksumURL == "" {
		return "", fmt.Errorf("release %s has no %s archive and .sha256 checksum", chk.LatestTag, ArchiveName(chk.LatestVersion))
	}
	if chk.AssetSize > maxArchive {
		return "", fmt.Errorf("%s is %d bytes, more than glov accepts", chk.AssetName, chk.AssetSize)
	}
	sums, err := fetch.Get(ctx, c.HTTP, chk.ChecksumURL, 64<<10)
	if err != nil {
		return "", err
	}
	want, ok := checksums(string(sums))[chk.AssetName]
	if !ok {
		return "", fmt.Errorf("the checksum file lists no SHA-256 for %s", chk.AssetName)
	}
	path := filepath.Join(dir, chk.AssetName)
	if err := fetch.Download(ctx, c.HTTP, chk.AssetURL, path, progress); err != nil {
		return "", err
	}
	if err := verifySHA256(path, want); err != nil {
		os.Remove(path)
		return "", fmt.Errorf("%s: %w", chk.AssetName, err)
	}
	return path, nil
}

// checksums reads shasum -a 256 output: "<hex>  <name>" (or " *<name>") per line.
func checksums(text string) map[string]string {
	m := map[string]string{}
	for line := range strings.Lines(text) {
		f := strings.Fields(line)
		if len(f) == 2 && len(f[0]) == 64 {
			m[strings.TrimPrefix(f[1], "*")] = strings.ToLower(f[0])
		}
	}
	return m
}

func verifySHA256(path, want string) error {
	got, err := FileSHA256(path)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("SHA-256 mismatch: expected %s, got %s", want, got)
	}
	return nil
}

// FileSHA256 is the hex SHA-256 of the file at path.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ReleaseFiles are what every Windows release archive holds, older ones
// included, for glov host install and glov host install-broker; the glov.exe
// in it checks for the rest.
var ReleaseFiles = []string{"glov.exe", "glovd.exe", "glov-broker.exe", "glov-guest-linux-amd64"}

// Extract unpacks archive into dst, refusing entries that would land
// outside it and anything but files and folders, and returns the folder
// holding ReleaseFiles: the archive's top folder.
func Extract(archive, dst string) (string, error) {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return "", err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if err := extractFile(f, dst); err != nil {
			return "", err
		}
	}
	dir := filepath.Join(dst, strings.TrimSuffix(filepath.Base(archive), ".zip"))
	for _, name := range ReleaseFiles {
		if fi, err := os.Stat(filepath.Join(dir, name)); err != nil || !fi.Mode().IsRegular() {
			return "", fmt.Errorf("the release archive has no %s", name)
		}
	}
	return dir, nil
}

func extractFile(f *zip.File, dst string) error {
	name := strings.ReplaceAll(f.Name, `\`, "/")
	rel := filepath.FromSlash(strings.TrimSuffix(name, "/"))
	if !filepath.IsLocal(rel) {
		return fmt.Errorf("the release archive holds %q, outside its folder", f.Name)
	}
	target := filepath.Join(dst, rel)
	mode := f.Mode()
	switch {
	case mode.IsDir():
		return os.MkdirAll(target, 0o755)
	case !mode.IsRegular():
		return fmt.Errorf("the release archive holds %q, which is not a file", f.Name)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	r, err := f.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	w, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, io.LimitReader(r, maxArchive))
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	return err
}
