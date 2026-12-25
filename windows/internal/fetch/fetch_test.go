package fetch

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDownloadEndsWhenTheServerStopsSending(t *testing.T) {
	old := IdleTimeout
	IdleTimeout = 200 * time.Millisecond
	t.Cleanup(func() { IdleTimeout = old })
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			time.Sleep(50 * time.Millisecond)
			w.Write([]byte("a"))
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond) // under the limit: still alive
			w.Write([]byte("b"))
			return
		}
		w.Header().Set("Content-Length", "100")
		w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	path := filepath.Join(t.TempDir(), "img")
	start := time.Now()
	err := Download(context.Background(), srv.Client(), srv.URL+"/stall", path, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "no data for") {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("took %s", time.Since(start))
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("the partial download was kept")
	}
	if b, err := Get(context.Background(), srv.Client(), srv.URL+"/slow", 10); err != nil || string(b) != "ab" {
		t.Fatalf("slow Get = %q, %v", b, err)
	}
}

func TestResumeContinuesAnInterruptedDownload(t *testing.T) {
	const body = "0123456789"
	var ranges []string
	ignoreRange := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ranges = append(ranges, r.Header.Get("Range"))
		if ignoreRange {
			w.Write([]byte(body))
			return
		}
		http.ServeContent(w, r, "f", time.Time{}, strings.NewReader(body))
	}))
	t.Cleanup(srv.Close)
	path := filepath.Join(t.TempDir(), "f.partial")
	for _, tc := range []struct {
		have        string
		ignoreRange bool
	}{{"0123", false}, {"0123", true}, {body, false}} {
		ranges, ignoreRange = nil, tc.ignoreRange
		os.WriteFile(path, []byte(tc.have), 0o600)
		if err := Resume(t.Context(), srv.Client(), srv.URL, path, func(string) {}); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(path); string(b) != body || ranges[0] != fmt.Sprintf("bytes=%d-", len(tc.have)) {
			t.Fatalf("server ignores ranges %v: got %q after asking for %v", ignoreRange, b, ranges)
		}
	}
}

func TestAFailedResumeKeepsWhatItHas(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	path := filepath.Join(t.TempDir(), "f.partial")
	os.WriteFile(path, []byte("0123"), 0o600)
	if err := Resume(t.Context(), srv.Client(), srv.URL, path, func(string) {}); err == nil {
		t.Fatal("Resume of a missing file succeeded")
	}
	if b, _ := os.ReadFile(path); string(b) != "0123" {
		t.Fatalf("the partial download is now %q", b)
	}
	if err := Download(t.Context(), srv.Client(), srv.URL, path, func(string) {}); err == nil {
		t.Fatal("Download of a missing file succeeded")
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("Download left its file")
	}
}
