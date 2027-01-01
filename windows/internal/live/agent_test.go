package live

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestALockHeldLongIsReportedUntilItGoes(t *testing.T) {
	var told [][]string
	a := &Agent{Log: slog.New(slog.DiscardHandler), StaleLock: time.Minute, Stale: func(l []string) { told = append(told, l) }}
	t0 := time.Unix(0, 0)
	a.watchLocks([]string{"host .git/index.lock"}, t0)
	a.watchLocks([]string{"host .git/index.lock"}, t0.Add(30*time.Second))
	a.watchLocks([]string{"host .git/index.lock"}, t0.Add(time.Minute))
	a.watchLocks([]string{"host .git/index.lock"}, t0.Add(2*time.Minute))
	a.watchLocks(nil, t0.Add(3*time.Minute))
	if len(told) != 2 || len(told[0]) != 1 || told[1] != nil {
		t.Errorf("told %q", told)
	}
}

func TestARefusedNameIsLoggedAndNotTriedAgain(t *testing.T) {
	var log bytes.Buffer
	a := &Agent{Log: slog.New(slog.NewTextHandler(&log, nil)), Tries: 3}
	a.init()
	a.retry([]string{"x.", "secret/k", "a/b"}, nil, map[string]error{
		"x.":       fmt.Errorf("%q: %w", "x.", ErrName),
		"secret/k": fmt.Errorf("%q: %w", "secret/k", ErrExcluded),
		"a/b":      ErrConflict,
	})
	for deadline := time.Now().Add(5 * time.Second); ; {
		a.mu.Lock()
		queued, refused := a.paths["a/b"], a.paths["x."] || a.paths["secret/k"]
		a.mu.Unlock()
		if refused {
			t.Fatal("a refused path was queued again")
		}
		if queued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the conflict was not queued again")
		}
		time.Sleep(time.Millisecond)
	}
	if !strings.Contains(log.String(), "level=WARN") || !strings.Contains(log.String(), `x.`) ||
		!strings.Contains(log.String(), "excluded from the share") || !strings.Contains(log.String(), "secret/k") {
		t.Errorf("log %q", log.String())
	}
}

// A lock or a program that holds a file open can keep files of the first
// round out; the share is not in step before they arrived.
func TestTheFirstRoundIsDoneOnceWhatFailedInItWentThrough(t *testing.T) {
	a := &Agent{Log: slog.New(slog.DiscardHandler), Tries: 1, Retry: time.Hour}
	a.init()
	round := func(full bool, paths []string, failed map[string]error) bool {
		return a.caughtUp(full, paths, a.retry(paths, nil, failed))
	}
	if round(true, nil, map[string]error{"busy": ErrBusy, "held": ErrConflict, "x.": ErrName}) {
		t.Fatal("in step although paths of the first round are tried again")
	}
	if round(false, []string{"other"}, nil) {
		t.Fatal("in step after a round without them")
	}
	if round(false, []string{"busy", "held"}, map[string]error{"busy": ErrBusy, "held": ErrConflict}) {
		t.Fatal("in step although git still holds one")
	}
	// held is given up on, and what fails only later does not count.
	if !round(false, []string{"busy", "new"}, map[string]error{"new": ErrBusy}) {
		t.Fatal("not in step once nothing of the first round is left")
	}
	b := &Agent{Log: slog.New(slog.DiscardHandler)}
	b.init()
	if !b.caughtUp(true, nil, b.retry(nil, nil, map[string]error{"x.": ErrName, "k": ErrExcluded})) {
		t.Fatal("paths refused for good keep a share out of step")
	}
}

// An empty root made in place of one that is gone would have the host's files
// deleted, so the base is cleared and saved before there is one.
func TestAMissingGuestRootGetsTheHostsFilesAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPair(t)
		p.host.files["a"] = "1"
		p.round(true)
		p.inStep()
		p.guest.files, p.guest.noRoot = map[string]string{}, true
		ctx, cancel := context.WithCancel(t.Context())
		var saved Snapshot
		fail := 2
		a := &Agent{Engine: p.e, Log: slog.New(slog.DiscardHandler), Settle: time.Millisecond, FullEvery: time.Hour, Retry: time.Second, Tries: 3}
		a.Save = func() error { saved = maps.Clone(p.e.Base); return nil }
		a.Reroot = func() error {
			if len(saved) != 0 {
				t.Errorf("the root is made while the saved base is %v", saved)
			}
			if fail--; fail > 0 {
				return errors.New("not now")
			}
			p.guest.noRoot = false
			return nil
		}
		ended := make(chan error)
		go func() { ended <- a.Run(ctx) }()
		time.Sleep(time.Minute)
		cancel()
		if err := <-ended; err != nil {
			t.Fatal(err)
		}
		if p.host.files["a"] != "1" || p.guest.files["a"] != "1" || len(saved) != 1 {
			t.Errorf("host %v, guest %v, saved %v", p.host.files, p.guest.files, saved)
		}
	})
}
