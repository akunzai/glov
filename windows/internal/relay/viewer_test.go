package relay_test

import (
	"context"
	"image"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/relay"
	"github.com/akunzai/glov/windows/internal/viewer"
)

// What was typed before the connection was lost, and what was queued behind
// it, never reaches the connection that takes its place.
func TestViewerDropsInputOfALostConnection(t *testing.T) {
	relay.Playing(t, "flaky")
	got := filepath.Join(t.TempDir(), "got")
	t.Setenv("GLOV_TEST_SSH_RAN", got)
	conn := &viewer.Redialer{Dial: func(ctx context.Context) (viewer.Client, error) {
		c, err := relay.Dial(ctx, relay.Options{Host: "other-pc", Batch: true})
		if err != nil {
			return nil, err
		}
		return c, nil
	}}
	defer conn.Close()
	v := viewer.New(conn, viewer.Options{VM: "win", Log: io.Discard})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); v.Run(ctx) }()
	defer func() { cancel(); <-done }()
	until := func(what string, ok func(viewer.View) bool) viewer.Ticket {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if s := v.View(); ok(s) {
				return s.Ticket
			}
			if time.Now().After(deadline) {
				t.Fatalf("not %s: %+v", what, v.View().Banner)
			}
		}
	}
	live := func(s viewer.View) bool { return s.Live && s.Size == image.Pt(1, 1) }
	old := until("live", live)
	for _, text := range []string{"lost", "queued", "queued too"} {
		v.Forward(old, viewer.Op{Method: api.MethodType, Text: text}, false)
	}
	now := until("live again", func(s viewer.View) bool { return live(s) && s.Ticket != old })
	v.Forward(old, viewer.Op{Method: api.MethodType, Text: "of the old picture"}, false)
	v.Forward(now, viewer.Op{Method: api.MethodType, Text: "new"}, false)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		b, _ := os.ReadFile(got)
		if strings.Contains(string(b), "new") || time.Now().After(deadline) {
			if want := `{"vm":"win","text":"lost","connectionID":"7/0"}` + "\n" + `{"vm":"win","text":"new","connectionID":"7/0"}` + "\n"; string(b) != want {
				t.Errorf("arrived:\n%s", b)
			}
			return
		}
	}
}
