package vmrun

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"
)

// OutputWindow is how much of a job's output glovd keeps; a reader
// that falls further behind skips ahead and is told so (dropped). The
// Guest Service streams output without flow control and glovd keeps
// no log users could read (its data directory is SYSTEM's), so the window
// is large: seq 1 300000 (2 MB at once) lost half its lines to 1 MiB.
const OutputWindow = 16 << 20

// windowSlack is what a full window takes before the output that fell out of
// it is cut off, as cutting copies all of it.
const windowSlack = 4 << 20

// jobRetention is how long a finished job is kept, and keptRead how many of
// those that were read to the end: MCP's exec_read reads a job again.
const (
	jobRetention = time.Hour
	keptRead     = 4
)

// Output for a PID no exec.start has answered with yet is held, briefly
// and in small amounts: the guest is not trusted to name only real jobs,
// and each name must not cost glovd a 16 MiB window.
const (
	pendingPIDs   = 16
	pendingWindow = 64 << 10
	pendingTTL    = 10 * time.Second
	// startingWindow is pendingWindow while an exec.start waits for its
	// answer: the output right behind that answer may be read before the job
	// is registered, and must not lose its beginning.
	startingWindow = 4 << 20
)

// ErrNoJob is returned for an unknown or already collected job.
var ErrNoJob = errors.New("no such job (it finished and later ones took its place, or glovd restarted)")

// Read is one exec.read answer.
type Read struct {
	Data []byte
	// Cursor is the offset in the job's whole output after Data.
	Cursor  int
	Exited  bool
	Code    *int
	Lost    bool
	Dropped bool
	// Overflow: a spooled job wrote more than its spoolFile takes, and the rest
	// was dropped.
	Overflow bool
	// lease is that of the connection the exit was heard on.
	lease string
}

// spoolFile is a file that keeps all of a job's output, for a reader that must
// miss nothing and may be slow; the job's reader closes it with Command.Close.
type spoolFile struct {
	File *os.File
	// Max is the most bytes it takes.
	Max int
	// full, if set, is called once with the job's ID when it would take more.
	full func(job string)
}

// job is a guest process started through exec.start, with its output.
type job struct {
	id      string
	pid     int
	run     string // the guestInfo.run that started it
	buf     []byte // the last OutputWindow bytes of output, and up to windowSlack before them
	base    int    // offset of buf[0] in the whole output
	exited  bool
	code    *int
	lease   string // of the connection that told of the exit
	lost    bool
	read    int // jobs.reads when a reader last came to the end of the finished job
	changed time.Time
	// internal: glovd's own, or a spooled one, which its caller accounts for.
	internal bool
	// spool, if set, takes the output in place of buf: size bytes so far.
	spool    *spoolFile
	size     int
	overflow bool
	// dropped: something of a spooled job's output is missing.
	dropped bool
	// ended: Command.Close was called, so what the job still writes goes nowhere.
	ended bool
}

// write keeps data in the job's spool.
func (jb *job) write(data []byte) {
	if jb.overflow || jb.dropped {
		return
	}
	if jb.size+len(data) > jb.spool.Max {
		jb.overflow = true
		if jb.spool.full != nil {
			go jb.spool.full(jb.id) // it takes j.mu
		}
		return
	}
	if _, err := jb.spool.File.WriteAt(data, int64(jb.size)); err != nil {
		jb.dropped = true
		return
	}
	jb.size += len(data)
}

// jobs tracks one VM's jobs: by ID for glov, and by PID for the Guest
// Service's notifications while they run.
type jobs struct {
	mu      sync.Mutex
	byID    map[string]*job
	byPID   map[int]*job // registered jobs still running
	pending map[int]*job // notifications ahead of exec.start's answer
	// starting counts the exec.start calls that wait for an answer.
	starting int
	// reads counts the reads that found a finished job's end.
	reads int
}

func newJobs() *jobs {
	return &jobs{byID: map[string]*job{}, byPID: map[int]*job{}, pending: map[int]*job{}}
}

// running counts the jobs that have not exited and that nobody else keeps
// count of: those of glov exec, and any that was given up while it ran.
func (j *jobs) running() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	n := 0
	for _, jb := range j.byPID {
		if !jb.internal || jb.ended {
			n++
		}
	}
	return n
}

// forPID returns the job a notification for pid belongs to: a registered
// one, or a pending one that exec.start's answer will claim. It returns
// nil, dropping the notification, when too many PIDs are pending.
func (j *jobs) forPID(pid int) *job {
	if jb, ok := j.byPID[pid]; ok {
		jb.changed = time.Now()
		return jb
	}
	jb, ok := j.pending[pid]
	if !ok {
		for p, old := range j.pending {
			if time.Since(old.changed) > pendingTTL {
				delete(j.pending, p)
			}
		}
		if len(j.pending) >= pendingPIDs {
			return nil
		}
		jb = &job{pid: pid}
		j.pending[pid] = jb
	}
	jb.changed = time.Now()
	return jb
}

// begin counts an exec.start call until its answer, or its failure, is
// passed on; call the result then.
func (j *jobs) begin() (done func()) {
	add := func(n int) {
		j.mu.Lock()
		defer j.mu.Unlock()
		j.starting += n
	}
	add(1)
	return func() { add(-1) }
}

// started registers the job exec.start answered with pid, on run; maintenance
// is ExecParams's, and spool, if not nil, takes its output.
func (j *jobs) started(pid int, run string, maintenance bool, spool *spoolFile) string {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.prune()
	jb, ok := j.pending[pid]
	if ok {
		delete(j.pending, pid)
	} else {
		jb = &job{pid: pid}
	}
	b := make([]byte, 8)
	rand.Read(b)
	jb.id, jb.run, jb.changed = hex.EncodeToString(b), run, time.Now()
	jb.internal = maintenance || spool != nil
	j.byID[jb.id] = jb
	if spool != nil {
		early := jb.buf
		jb.spool, jb.dropped, jb.buf = spool, jb.base > 0, nil
		jb.write(early)
	}
	if !jb.exited {
		j.byPID[pid] = jb
	}
	return jb.id
}

func (j *jobs) output(pid int, data []byte) {
	j.mu.Lock()
	defer j.mu.Unlock()
	jb := j.forPID(pid)
	if jb == nil || jb.ended {
		return
	}
	if jb.spool != nil {
		jb.write(data)
		return
	}
	window, slack := OutputWindow, windowSlack
	if jb.id == "" {
		window, slack = pendingWindow, 0
		if j.starting > 0 {
			window = startingWindow
		}
	}
	jb.buf = append(jb.buf, data...)
	if over := len(jb.buf) - window; over > slack {
		jb.buf = append([]byte(nil), jb.buf[over:]...)
		jb.base += over
	}
}

func (j *jobs) exit(pid, code int, lease string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	jb := j.forPID(pid)
	if jb == nil {
		return
	}
	jb.exited, jb.code, jb.lease = true, &code, lease
	if jb.id != "" {
		delete(j.byPID, pid)
	}
}

// keepOnly marks the jobs of other runs that never exited as lost: the guest or
// the Guest Service that would report their exit is gone.
func (j *jobs) keepOnly(run string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for pid, jb := range j.byPID {
		if jb.run != run {
			jb.lost, jb.changed = true, time.Now()
			delete(j.byPID, pid)
		}
	}
	clear(j.pending)
}

// stopped marks every running job lost, when the VM stops.
func (j *jobs) stopped() { j.keepOnly("\x00") }

// read returns output from cursor on, at most max bytes. Of the jobs that
// ended and were read to there, only the last are kept. end forgets a spooled
// one.
func (j *jobs) read(id string, cursor, max int) (Read, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	jb, ok := j.byID[id]
	if !ok {
		return Read{}, ErrNoJob
	}
	r := Read{Exited: jb.exited, Code: jb.code, Lost: jb.lost, lease: jb.lease}
	if jb.spool != nil {
		cursor = min(cursor, jb.size)
		r.Data = make([]byte, min(max, jb.size-cursor))
		if _, err := jb.spool.File.ReadAt(r.Data, int64(cursor)); err != nil && len(r.Data) > 0 {
			return Read{}, fmt.Errorf("reading the kept output: %w", err)
		}
		r.Cursor, r.Overflow, r.Dropped = cursor+len(r.Data), jb.overflow, jb.dropped
		return r, nil
	}
	end := jb.base + len(jb.buf)
	first := jb.base
	if over := len(jb.buf) - OutputWindow; over > 0 {
		first += over
	}
	if cursor < first {
		cursor, r.Dropped = first, true
	}
	cursor = min(cursor, end)
	r.Data = append([]byte(nil), jb.buf[cursor-jb.base:min(end, cursor+max)-jb.base]...)
	r.Cursor = cursor + len(r.Data)
	if (jb.exited || jb.lost) && len(r.Data) == 0 {
		j.reads++ // not the time, which Windows may tell alike for two
		jb.read = j.reads
		j.dropRead()
	}
	return r, nil
}

// dropRead forgets the jobs read to the end but the last ones; j.mu is held.
func (j *jobs) dropRead() {
	var read []*job
	for _, jb := range j.byID {
		if jb.read > 0 {
			read = append(read, jb)
		}
	}
	slices.SortFunc(read, func(a, b *job) int { return b.read - a.read })
	for _, jb := range read[min(len(read), keptRead):] {
		delete(j.byID, jb.id)
	}
}

// end forgets the job id and closes its spool. While the guest has not
// reported its exit it still counts as running, and what it writes is dropped.
func (j *jobs) end(id string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	jb, ok := j.byID[id]
	if !ok {
		return
	}
	delete(j.byID, id)
	jb.ended, jb.buf = true, nil
	if jb.spool != nil {
		jb.spool.File.Close()
		jb.spool = nil
	}
}

// forget drops the job of a PID the guest does not know: its Guest Service was
// restarted, and never reports the exit.
func (j *jobs) forget(id string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if jb, ok := j.byID[id]; ok && j.byPID[jb.pid] == jb {
		delete(j.byPID, jb.pid)
	}
}

// pid is the running job id's guest PID.
func (j *jobs) pid(id string) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	jb, ok := j.byID[id]
	if !ok {
		return 0, ErrNoJob
	}
	if jb.exited || jb.lost {
		return 0, errors.New("the job has ended")
	}
	return jb.pid, nil
}

// prune drops finished jobs nobody collected; j.mu is held.
func (j *jobs) prune() {
	for id, jb := range j.byID {
		if jb.spool == nil && (jb.exited || jb.lost) && time.Since(jb.changed) > jobRetention {
			delete(j.byID, id)
		}
	}
}
