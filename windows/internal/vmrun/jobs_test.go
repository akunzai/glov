package vmrun

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestJobOutputBeforeStartAndCollection(t *testing.T) {
	j := newJobs()
	j.output(7, []byte("early "))
	id := j.started(7, "b1", false, nil)
	j.output(7, []byte("late"))
	r, err := j.read(id, 0, 1<<20)
	if err != nil || string(r.Data) != "early late" || r.Cursor != 10 || r.Exited {
		t.Fatalf("read = %+v, %v", r, err)
	}
	if r, _ := j.read(id, 3, 4); string(r.Data) != "ly l" || r.Cursor != 7 {
		t.Fatalf("partial read = %+v", r)
	}
	j.exit(7, 3, "")
	// PID 7 may be reused by a new job now.
	j.output(7, []byte("other"))
	r, _ = j.read(id, 10, 100)
	if !r.Exited || *r.Code != 3 || len(r.Data) != 0 {
		t.Fatalf("final read = %+v", r)
	}
	// Again from the start, as MCP's exec_read does; later jobs take its place.
	if r, err := j.read(id, 0, 100); err != nil || string(r.Data) != "early late" {
		t.Fatalf("second read = %+v, %v", r, err)
	}
	for pid := range keptRead {
		next := j.started(100+pid, "b1", false, nil)
		j.exit(100+pid, 0, "")
		j.read(next, 0, 100)
	}
	if _, err := j.read(id, 0, 100); !errors.Is(err, ErrNoJob) {
		t.Fatalf("read after %d later jobs: %v", keptRead, err)
	}
}

func TestJobExitBeforeStartAnswer(t *testing.T) {
	j := newJobs()
	j.output(9, []byte("x"))
	j.exit(9, 0, "")
	id := j.started(9, "b1", false, nil)
	if r, _ := j.read(id, 0, 10); !r.Exited || string(r.Data) != "x" {
		t.Fatalf("read = %+v", r)
	}
	if _, ok := j.byPID[9]; ok {
		t.Fatal("an exited job stays in byPID")
	}
}

func TestJobWindowDropsOldOutput(t *testing.T) {
	j := newJobs()
	id := j.started(1, "b1", false, nil)
	j.output(1, bytes.Repeat([]byte("a"), OutputWindow))
	j.output(1, []byte("tail"))
	r, _ := j.read(id, 0, 8)
	// The first 4 bytes fell out of the window.
	if !r.Dropped || string(r.Data) != "aaaaaaaa" || r.Cursor != 4+8 {
		t.Fatalf("read = dropped %v data %q cursor %d", r.Dropped, r.Data, r.Cursor)
	}
	if r, _ := j.read(id, OutputWindow, 100); r.Dropped || string(r.Data) != "tail" {
		t.Fatalf("read at the end = %+v", r)
	}
}

func TestJobsOfAnotherBootAreLost(t *testing.T) {
	j := newJobs()
	old := j.started(1, "b1", false, nil)
	cur := j.started(2, "b2", false, nil)
	j.keepOnly("b2")
	if r, _ := j.read(old, 0, 10); !r.Lost {
		t.Error("old boot's job not lost")
	}
	if r, _ := j.read(cur, 0, 10); r.Lost {
		t.Error("current boot's job lost")
	}
	if _, err := j.pid(old); err == nil {
		t.Error("pid of a lost job")
	}
	j.stopped()
	if r, _ := j.read(cur, 0, 10); !r.Lost {
		t.Error("job not lost when the VM stopped")
	}
}

// A guest naming PIDs no exec.start answered with must not make glovd
// hold much for them.
func TestNotificationsForUnknownPIDsAreBounded(t *testing.T) {
	j := newJobs()
	big := bytes.Repeat([]byte("x"), 1<<20)
	for pid := 1000; pid < 1100; pid++ {
		j.output(pid, big)
		j.exit(pid, 0, "")
	}
	if len(j.pending) != pendingPIDs || len(j.byPID) != 0 || len(j.byID) != 0 {
		t.Fatalf("pending %d, byPID %d, byID %d", len(j.pending), len(j.byPID), len(j.byID))
	}
	for _, jb := range j.pending {
		if len(jb.buf) > pendingWindow {
			t.Fatalf("pending job holds %d bytes", len(jb.buf))
		}
	}
	// An expired pending PID makes room again.
	for _, jb := range j.pending {
		jb.changed = jb.changed.Add(-2 * pendingTTL)
	}
	j.output(5, []byte("hi"))
	id := j.started(5, "b1", false, nil)
	if r, _ := j.read(id, 0, 10); string(r.Data) != "hi" {
		t.Fatalf("read = %+v", r)
	}
}

func spool(t *testing.T, max int) *spoolFile {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return &spoolFile{File: f, Max: max}
}

func TestASpooledJobLosesNothing(t *testing.T) {
	j := newJobs()
	done := j.begin()
	// Read ahead of exec.start's answer, and more than a stray PID may hold.
	early := bytes.Repeat([]byte("a"), pendingWindow+10)
	j.output(7, early)
	id := j.started(7, "b1", false, spool(t, 100<<20))
	done()
	for range OutputWindow/(1<<20) + 2 {
		j.output(7, bytes.Repeat([]byte("b"), 1<<20))
	}
	j.exit(7, 3, "")
	r, err := j.read(id, 0, len(early)+1)
	if err != nil || r.Dropped || string(r.Data) != string(early)+"b" || !r.Exited {
		t.Fatalf("read %d bytes, dropped %v, %v", len(r.Data), r.Dropped, err)
	}
	want := len(early) + OutputWindow + 2<<20
	if r, err = j.read(id, want, 100); err != nil || r.Cursor != want || len(r.Data) != 0 || *r.Code != 3 {
		t.Fatalf("at the end: %+v, %v", r, err)
	}
	if _, err := j.read(id, want, 100); err != nil {
		t.Errorf("a read collected it: %v", err)
	}
	j.end(id)
	if _, err := j.read(id, 0, 1); !errors.Is(err, ErrNoJob) {
		t.Errorf("read after end err = %v", err)
	}
}

func TestASpoolIsBoundedAndAnEndedJobKeepsNothing(t *testing.T) {
	j := newJobs()
	s := spool(t, 4)
	full := make(chan string, 9)
	s.full = func(job string) { full <- job }
	id := j.started(7, "b1", false, s)
	j.output(7, []byte("abc"))
	j.output(7, []byte("de"))
	j.output(7, []byte("f"))
	if r, err := j.read(id, 0, 100); err != nil || string(r.Data) != "abc" || !r.Overflow || r.Exited {
		t.Fatalf("read = %+v, %v", r, err)
	}
	if got := <-full; got != id || len(full) != 0 {
		t.Errorf("full for %q, and %d times more", got, len(full))
	}
	j.end(id)
	j.output(7, []byte("late"))
	if n := len(j.byPID); n != 1 {
		t.Errorf("%d running before the guest reported the exit", n)
	}
	if _, err := s.File.Write(nil); !errors.Is(err, os.ErrClosed) {
		t.Errorf("the spool is still open: %v", err)
	}
	j.exit(7, 1, "")
	if n := len(j.byPID); n != 0 {
		t.Errorf("%d running after it", n)
	}
}

func TestOnlyTheOwnersJobsCountAsRunning(t *testing.T) {
	j := newJobs()
	j.started(1, "b1", false, nil)
	j.started(2, "b1", true, nil)
	peers := j.started(3, "b1", false, spool(t, 10))
	if n := j.running(); n != 1 {
		t.Errorf("running() = %d, want 1", n)
	}
	// Its command could not be stopped, and who started it is gone.
	j.end(peers)
	if n := j.running(); n != 2 {
		t.Errorf("running() with a job given up = %d, want 2", n)
	}
}
