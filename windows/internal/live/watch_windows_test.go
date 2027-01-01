package live

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// closeInTime fails the test when Close waits for a watch that never ends:
// a live share's agent would stay, and hold its log open.
func closeInTime(t *testing.T, w *HostWatcher) {
	t.Helper()
	closed := make(chan struct{})
	go func() { w.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
}

func TestClosingAnIdleWatchReturns(t *testing.T) {
	w, err := WatchHost(t.TempDir(), func([]string) {}, func() {})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // the watch is waiting
	closeInTime(t, w)
}

func TestClosingAWatchThatReportedReturns(t *testing.T) {
	dir := t.TempDir()
	got := make(chan []string, 100)
	w, err := WatchHost(dir, func(p []string) { got <- p }, func() {})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-got:
		if !slices.Contains(p, Below("a")) {
			t.Errorf("reported %v", p)
		}
	case <-time.After(5 * time.Second):
		t.Error("the change was not reported")
	}
	closeInTime(t, w)
}
