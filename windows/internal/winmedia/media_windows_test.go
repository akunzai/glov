package winmedia

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAPinnedDownloadIsUsedOnlyWithItsHash(t *testing.T) {
	body := "the real tool"
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Header.Get("Range"))
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(body))
	}))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256([]byte(body))
	c := &Cache{Dir: t.TempDir(), Client: srv.Client()}
	path := filepath.Join(c.Dir, "tool.zip")
	get := func() error {
		return c.pinned(t.Context(), tool{srv.URL + "/tool.zip", hex.EncodeToString(sum[:])}, path, func(string) {})
	}

	body = "something else"
	if err := get(); err == nil || !strings.Contains(err.Error(), "not the expected") {
		t.Fatalf("a changed tool: %v", err)
	}
	if left, _ := os.ReadDir(c.Dir); len(left) != 0 {
		t.Fatalf("a changed tool left %v", left)
	}

	body = "the real tool"
	os.WriteFile(path+".partial", []byte(body[:5]), 0o600) // interrupted before
	if err := get(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != body || asked[len(asked)-1] != "bytes=5-" {
		t.Fatalf("got %q after asking for %q", b, asked)
	}
	n := len(asked)
	if err := get(); err != nil || len(asked) != n {
		t.Fatalf("a cached tool was asked for again: %v", err)
	}
}

func TestTheCatalogIsNotRedirectedOffHTTPS(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the plain server was asked")
	}))
	t.Cleanup(plain.Close)
	var to string
	mux := http.NewServeMux()
	mux.HandleFunc("/link", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, to, http.StatusFound) })
	mux.HandleFunc("/cab", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("cab")) })
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	// find, with the catalog's address served here.
	c := &Cache{Dir: t.TempDir(), Client: &http.Client{Transport: rewrite{srv.URL + "/link", srv.Client().Transport}}}
	to = plain.URL
	if _, err := c.find(t.Context(), "en-US", "Professional", func(string) {}); err == nil || !strings.Contains(err.Error(), "not https") {
		t.Errorf("a plain redirect: %v", err)
	}
	// Followed to the end: what comes back is no cabinet.
	to = srv.URL + "/cab"
	if _, err := c.find(t.Context(), "en-US", "Professional", func(string) {}); err == nil || strings.Contains(err.Error(), "redirect") {
		t.Errorf("an https redirect: %v", err)
	}
}

// rewrite sends a request for the catalog to another address.
type rewrite struct {
	to   string
	next http.RoundTripper
}

func (r rewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() != catalogURL {
		return r.next.RoundTrip(req)
	}
	u, err := url.Parse(r.to)
	if err != nil {
		return nil, err
	}
	req = req.Clone(req.Context())
	req.URL, req.Host = u, ""
	return r.next.RoundTrip(req)
}

func TestWriteISO(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "it's a $folder")
	os.MkdirAll(filepath.Join(dir, "sub"), 0o700)
	content := []byte("glov's answer file, unlike any other bytes")
	os.WriteFile(filepath.Join(dir, "sub", "answer.xml"), content, 0o600)
	boot := filepath.Join(t.TempDir(), "boot.bin")
	os.WriteFile(boot, bytes.Repeat([]byte("boot"), 512), 0o600)
	iso := filepath.Join(t.TempDir(), "test.iso")
	if err := WriteISO(t.Context(), dir, iso, "UNATTEND", boot); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(iso)
	if err != nil {
		t.Fatal(err)
	}
	// A boot catalog's entry for UEFI, platform 0xEF, starts so.
	for what, want := range map[string][]byte{"the file": content, "its label": []byte("UNATTEND"), "the boot record": []byte("EL TORITO"), "the UEFI entry": {1, 0xEF, 0, 0}} {
		if !bytes.Contains(b, want) {
			t.Errorf("the image lacks %s", what)
		}
	}
	if err := WriteISO(t.Context(), filepath.Join(dir, "missing"), iso, "X", ""); err == nil {
		t.Error("an image of a missing folder was built")
	}
}
