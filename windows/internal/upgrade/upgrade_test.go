package upgrade

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIsNewer(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"0.4.0", "0.3.0", true},
		{"v0.4.0", "0.4.0+v0.4.0", false},
		{"0.10.0", "0.9.9", true},
		{"1.0.0", "1.0.0-rc.1", true},
		{"1.0.0-rc.2", "1.0.0-rc.10", false},
		{"1.0.0-rc.1", "1.0.0-1", true},
		{"1.0.0-alpha.1", "1.0.0-alpha", true},
		{"0.4", "0.3.0", false},
		{"0.4.0", "dev", false},
	} {
		if got := IsNewer(tc.a, tc.b); got != tc.want {
			t.Errorf("IsNewer(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestIsDevBuild(t *testing.T) {
	for v, want := range map[string]bool{
		"dev": true, "": true, "0.4.0": false, "0.4.0+v0.4.0": false, "0.4.0+0.4.0": false,
		"0.4.0+v0.3.0-12-gabc": true, "0.4.0+v0.4.0-dirty": true, "0.4.0+abc1234": true, "garbage": true,
	} {
		if got := IsDevBuild(v); got != want {
			t.Errorf("IsDevBuild(%q) = %v, want %v", v, got, want)
		}
	}
	if !IsSourceBuild(`C:\src\glov\.build\windows\glov.exe`, "0.4.0+v0.4.0") {
		t.Error("a .build path is a source build")
	}
	if IsSourceBuild(`C:\Users\me\AppData\Local\glov\bin\glov.exe`, "0.4.0+v0.4.0") {
		t.Error("an installed release is not a source build")
	}
}

func TestNewCheck(t *testing.T) {
	r := Release{TagName: "v0.5.0", HTMLURL: "https://example.invalid/r", Assets: []Asset{
		{Name: "glov-0.5.0-macos-arm64.tar.gz", URL: "https://example.invalid/mac"},
		{Name: "glov-0.5.0-windows-x64.zip", URL: "https://example.invalid/zip", Size: 42},
		{Name: "glov-0.5.0-windows-x64.zip.sha256", URL: "https://example.invalid/sum"},
	}}
	c := NewCheck("0.4.0+v0.4.0", r, false)
	if !c.UpdateAvailable || c.LatestVersion != "0.5.0" || c.AssetURL != "https://example.invalid/zip" || c.AssetSize != 42 || c.ChecksumURL != "https://example.invalid/sum" {
		t.Fatalf("check = %+v", c)
	}
	if NewCheck("0.5.0+v0.5.0", r, false).UpdateAvailable {
		t.Error("same version is no update")
	}
	if NewCheck("0.6.0", r, false).UpdateAvailable {
		t.Error("an older release is no update unless pinned")
	}
	if !NewCheck("0.6.0", r, true).UpdateAvailable {
		t.Error("a pinned older release is an update")
	}
	if NewCheck("0.5.0+v0.5.0", r, true).UpdateAvailable {
		t.Error("a pinned release equal to current is no update")
	}
	if !NewCheck("dev", r, true).UpdateAvailable {
		t.Error("a dev build always differs from a pinned release")
	}
	out, _ := json.Marshal(NewCheck("0.5.0", Release{TagName: "v0.5.0"}, false))
	if strings.Contains(string(out), "asset_size") || strings.Contains(string(out), "broker_update") || !strings.Contains(string(out), `"update_available":false`) {
		t.Errorf("json = %s", out)
	}
}

// release serves a GitHub-like API and assets; it records each request's
// Authorization header by path.
type release struct {
	srv  *httptest.Server
	auth map[string]string
}

func newRelease(t *testing.T, zipData []byte, sum string) *release {
	r := &release{auth: map[string]string{}}
	mux := http.NewServeMux()
	r.srv = httptest.NewServer(mux)
	t.Cleanup(r.srv.Close)
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		r.auth[req.URL.Path] = req.Header.Get("Authorization")
		switch req.URL.Path {
		case "/repos/akunzai/glov/releases/latest", "/repos/akunzai/glov/releases/tags/v0.5.0":
			fmt.Fprintf(w, `{"tag_name":"v0.5.0","html_url":"h","assets":[{"name":"glov-0.5.0-windows-x64.zip","browser_download_url":%q,"size":%d},{"name":"glov-0.5.0-windows-x64.zip.sha256","browser_download_url":%q}]}`,
				r.srv.URL+"/dl/zip", len(zipData), r.srv.URL+"/dl/sum")
		case "/dl/zip":
			w.Write(zipData)
		case "/dl/sum":
			fmt.Fprint(w, sum)
		default:
			http.NotFound(w, req)
		}
	})
	return r
}

func (r *release) client() *Client {
	c := NewClient("glov-test", func(k string) string { return map[string]string{"GH_TOKEN": "tok"}[k] })
	c.HTTP, c.APIBase = r.srv.Client(), r.srv.URL
	return c
}

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "a.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func releaseZip(t *testing.T) []byte {
	files := map[string]string{}
	for _, n := range ReleaseFiles {
		files["glov-0.5.0-windows-x64/"+n] = "content of " + n
	}
	files["glov-0.5.0-windows-x64/LICENSE"] = "license"
	return makeZip(t, files)
}

func sumOf(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func TestDownloadAndExtract(t *testing.T) {
	data := releaseZip(t)
	r := newRelease(t, data, sumOf(data)+"  glov-0.5.0-windows-x64.zip\n")
	c := r.client()
	rel, err := c.FetchRelease(t.Context(), "0.5.0")
	if err != nil {
		t.Fatal(err)
	}
	chk := NewCheck("0.4.0", rel, true)
	dir := t.TempDir()
	archive, err := c.Download(t.Context(), chk, dir, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if r.auth["/repos/akunzai/glov/releases/tags/v0.5.0"] != "Bearer tok" {
		t.Error("the API request lacks the token")
	}
	for _, p := range []string{"/dl/zip", "/dl/sum"} {
		if a, ok := r.auth[p]; !ok || a != "" {
			t.Errorf("%s: Authorization %q, want none", p, a)
		}
	}
	stage, err := Extract(archive, filepath.Join(dir, "release"))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(stage, "glov-broker.exe")); string(b) != "content of glov-broker.exe" {
		t.Errorf("glov-broker.exe = %q", b)
	}
}

func TestDownloadRejectsBadChecksum(t *testing.T) {
	data := releaseZip(t)
	r := newRelease(t, data, strings.Repeat("0", 64)+"  glov-0.5.0-windows-x64.zip\n")
	c := r.client()
	rel, err := c.FetchRelease(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	_, err = c.Download(t.Context(), NewCheck("0.4.0", rel, false), dir, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "glov-0.5.0-windows-x64.zip")); !errors.Is(err, os.ErrNotExist) {
		t.Error("a mismatched archive is left behind")
	}
	r2 := newRelease(t, data, sumOf(data)+"  other.zip\n")
	if _, err := r2.client().Download(t.Context(), NewCheck("0.4.0", rel, false), dir, func(string) {}); err == nil {
		t.Error("a checksum file without the archive's line passes")
	}
}

func TestFetchReleaseErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/latest") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.NotFound(w, req)
	}))
	defer srv.Close()
	c := NewClient("glov-test", func(string) string { return "" })
	c.HTTP, c.APIBase = srv.Client(), srv.URL
	if _, err := c.FetchRelease(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "GITHUB_TOKEN") {
		t.Errorf("rate limit: %v", err)
	}
	if _, err := c.FetchRelease(t.Context(), "v9.9.9"); err == nil || !strings.Contains(err.Error(), "not found: v9.9.9") {
		t.Errorf("missing tag: %v", err)
	}
}

func TestExtractRefusesEscapes(t *testing.T) {
	for _, name := range []string{"../evil.exe", "glov-0.5.0-windows-x64/../../evil.exe", `..\evil.exe`, "/abs/evil.exe"} {
		dir := t.TempDir()
		archive := filepath.Join(dir, "glov-0.5.0-windows-x64.zip")
		os.WriteFile(archive, makeZip(t, map[string]string{name: "x"}), 0o644)
		if _, err := Extract(archive, filepath.Join(dir, "out")); err == nil || !strings.Contains(err.Error(), "outside") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	dir := t.TempDir()
	archive := filepath.Join(dir, "glov-0.5.0-windows-x64.zip")
	os.WriteFile(archive, makeZip(t, map[string]string{"glov-0.5.0-windows-x64/glov.exe": "x"}), 0o644)
	if _, err := Extract(archive, filepath.Join(dir, "out")); err == nil || !strings.Contains(err.Error(), "has no glovd.exe") {
		t.Errorf("incomplete archive: err = %v", err)
	}
}

func TestShouldNotice(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	none := env(nil)
	const rel, exe = "0.4.0+v0.4.0", `C:\Users\me\AppData\Local\glov\bin\glov.exe`
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"vm", "list"}, true},
		{[]string{"host", "install"}, true},
		{[]string{"version"}, true},
		{[]string{"secret", "list", "--json"}, false},
		{[]string{"vm", "--help"}, false},
		{[]string{"host", "upgrade"}, false},
		{[]string{"host", "update", "--check"}, false},
		{[]string{"share", "agent", "vm", "s"}, false},
		{[]string{"exec", "vm", "--", "ls"}, false},
		{[]string{"mcp"}, false},
		{[]string{"agent", "claude"}, true},
		{[]string{"agent", "claude", "--help"}, false},
		{[]string{"cp", "a", "vm:b"}, false},
		{nil, false},
	} {
		if got := ShouldNotice(tc.args, none, true, rel, exe); got != tc.want {
			t.Errorf("%v: %v, want %v", tc.args, got, tc.want)
		}
	}
	vm := []string{"vm", "list"}
	if ShouldNotice(vm, none, false, rel, exe) {
		t.Error("notice without a terminal")
	}
	if ShouldNotice(vm, env(map[string]string{"TERM": "dumb"}), true, rel, exe) {
		t.Error("notice on TERM=dumb")
	}
	if ShouldNotice(vm, env(map[string]string{"GLOV_SKIP_UPDATE_CHECK": "1"}), true, rel, exe) {
		t.Error("notice despite GLOV_SKIP_UPDATE_CHECK")
	}
	if !ShouldNotice(vm, env(map[string]string{"GLOV_SKIP_UPDATE_CHECK": "0"}), true, rel, exe) {
		t.Error("GLOV_SKIP_UPDATE_CHECK=0 mutes the notice")
	}
	if ShouldNotice(vm, none, true, "dev", exe) {
		t.Error("notice for a dev build")
	}
}

type fakeFetcher struct {
	tag   string
	err   error
	calls int
}

func (f *fakeFetcher) FetchRelease(_ context.Context, _ string) (Release, error) {
	f.calls++
	return Release{TagName: f.tag}, f.err
}

func TestCheckNotice(t *testing.T) {
	path := StatePath(t.TempDir())
	now := time.Unix(1_800_000_000, 0)
	f := &fakeFetcher{tag: "v0.5.0"}
	if got := CheckNotice(t.Context(), f, "0.4.0+v0.4.0", path, now); !strings.Contains(got, "glov v0.5.0 (current 0.4.0)") {
		t.Errorf("notice = %q", got)
	}
	if s := LoadState(path); s.LastCheck != now.Unix() || s.LatestSeen != "0.5.0" {
		t.Errorf("state = %+v", s)
	}
	// Within a day: from the state, without asking.
	if got := CheckNotice(t.Context(), f, "0.4.0", path, now.Add(time.Hour)); got == "" || f.calls != 1 {
		t.Errorf("cached notice = %q after %d calls", got, f.calls)
	}
	// An agent's notice comes from the state alone, however old.
	if got := CachedNotice("0.4.0", path); !strings.Contains(got, "glov v0.5.0") || f.calls != 1 {
		t.Errorf("agent notice = %q after %d calls", got, f.calls)
	}
	if got := CachedNotice("0.5.0", path); got != "" {
		t.Errorf("agent notice when current = %q", got)
	}
	if got := CheckNotice(t.Context(), f, "0.5.0", path, now.Add(time.Hour)); got != "" {
		t.Errorf("notice when current = %q", got)
	}
	// A day later a failed request stays silent and keeps the old check time.
	f.err = errors.New("offline")
	if got := CheckNotice(t.Context(), f, "0.4.0", path, now.Add(25*time.Hour)); got != "" || f.calls != 2 {
		t.Errorf("offline notice = %q after %d calls", got, f.calls)
	}
	if s := LoadState(path); s.LastCheck != now.Unix() {
		t.Errorf("a failed check moved last_check: %+v", s)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"last_check":`) || !strings.Contains(string(data), `"latest_seen":"0.5.0"`) {
		t.Errorf("state file = %s", data)
	}
}

func TestCompareBroker(t *testing.T) {
	for _, tc := range []struct {
		name       string
		running    *BrokerInfo
		target     BrokerInfo
		wantUpdate BrokerUpdate
		wantReason string
	}{
		{
			name:       "not running",
			running:    nil,
			target:     BrokerInfo{Protocol: 1, MinProtocol: 1, Revision: 1},
			wantUpdate: BrokerUpdateRequired,
			wantReason: "not running",
		},
		{
			name:       "protocol too old",
			running:    &BrokerInfo{Protocol: 1, Revision: 1},
			target:     BrokerInfo{Protocol: 2, MinProtocol: 2, Revision: 1},
			wantUpdate: BrokerUpdateRequired,
			wantReason: "requires protocol 2",
		},
		{
			name:       "legacy v0.3/v0.4 broker without revision vs baseline revision 1",
			running:    &BrokerInfo{Protocol: 1, Revision: 0, Version: "0.3.0+v0.3.0"},
			target:     BrokerInfo{Protocol: 1, MinProtocol: 1, Revision: 1},
			wantUpdate: BrokerUpdateNone,
		},
		{
			name:       "legacy v0.3/v0.4 broker without revision vs newer revision 2",
			running:    &BrokerInfo{Protocol: 1, Revision: 0, Version: "0.4.0+v0.4.0"},
			target:     BrokerInfo{Protocol: 1, MinProtocol: 1, Revision: 2},
			wantUpdate: BrokerUpdateOptional,
			wantReason: "revision 2 is available",
		},
		{
			name:       "matching protocol and revision",
			running:    &BrokerInfo{Protocol: 1, Revision: 1},
			target:     BrokerInfo{Protocol: 1, MinProtocol: 1, Revision: 1},
			wantUpdate: BrokerUpdateNone,
		},
		{
			name:       "running broker newer than target",
			running:    &BrokerInfo{Protocol: 1, Revision: 2},
			target:     BrokerInfo{Protocol: 1, MinProtocol: 1, Revision: 1},
			wantUpdate: BrokerUpdateNone,
		},
		{
			name:       "non-breaking revision bump",
			running:    &BrokerInfo{Protocol: 1, Revision: 1},
			target:     BrokerInfo{Protocol: 1, MinProtocol: 1, Revision: 2},
			wantUpdate: BrokerUpdateOptional,
			wantReason: "revision 1 -> 2 is available",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := CompareBroker(tc.running, tc.target)
			if got.Update != tc.wantUpdate {
				t.Fatalf("Update = %q, want %q (reason: %q)", got.Update, tc.wantUpdate, got.Reason)
			}
			if tc.wantReason == "" && got.Reason != "" {
				t.Errorf("Reason = %q, want empty", got.Reason)
			}
			if tc.wantReason != "" && !strings.Contains(got.Reason, tc.wantReason) {
				t.Errorf("Reason = %q, want substring %q", got.Reason, tc.wantReason)
			}
		})
	}
}

func TestBrokerUpdateJSONAndNotice(t *testing.T) {
	none := Check{Status: "upgraded"}
	b, _ := json.Marshal(none)
	if strings.Contains(string(b), "broker_update") {
		t.Errorf("none json = %s", b)
	}
	if got := FormatBrokerNotice(none, `C:\bin\glov.exe`, false); got != "" {
		t.Errorf("none notice = %q", got)
	}
	if got := FormatBrokerNotice(none, `C:\bin\glov.exe`, true); got != "" {
		t.Errorf("none noInstall notice = %q", got)
	}

	opt := Check{Status: "upgraded", BrokerUpdate: BrokerUpdateOptional, BrokerUpdateReason: "glov-broker revision 1 -> 2 is available; the running broker (protocol 1) still works"}
	b, _ = json.Marshal(opt)
	if !strings.Contains(string(b), `"broker_update":"optional"`) || !strings.Contains(string(b), `"broker_update_reason":`) {
		t.Errorf("optional json = %s", b)
	}
	if got := FormatBrokerNotice(opt, `C:\bin\glov.exe`, false); !strings.Contains(got, "optional glov-broker update") || !strings.Contains(got, "host install-broker") {
		t.Errorf("optional notice = %q", got)
	}
	if got := FormatBrokerNotice(opt, `C:\stage\glov.exe`, true); !strings.Contains(got, "optional:") || !strings.Contains(got, `C:\stage\glov.exe`) {
		t.Errorf("optional noInstall notice = %q", got)
	}

	req := Check{Status: "upgraded", BrokerUpdate: BrokerUpdateRequired, BrokerUpdateReason: "installed glov-broker speaks protocol 1, but this release requires protocol 2"}
	b, _ = json.Marshal(req)
	if !strings.Contains(string(b), `"broker_update":"required"`) {
		t.Errorf("required json = %s", b)
	}
	if got := FormatBrokerNotice(req, `C:\bin\glov.exe`, false); !strings.Contains(got, "glov-broker update required") || !strings.Contains(got, "requires protocol 2") {
		t.Errorf("required notice = %q", got)
	}
	if got := FormatBrokerNotice(req, `C:\stage\glov.exe`, true); !strings.Contains(got, "because installed glov-broker") || !strings.Contains(got, `C:\stage\glov.exe`) {
		t.Errorf("required noInstall notice = %q", got)
	}
}
