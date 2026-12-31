package daemon

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/jobrun"
	"github.com/akunzai/glov/windows/internal/store"
	"github.com/akunzai/glov/windows/internal/vmrun"
)

// runGuest runs argv as root in r's guest and sends its output to out, line
// by line; it returns the exit code. Ending ctx kills the command, and so
// does more output than maxGuestOutput: callers keep it, and the guest
// decides how much it is.
func (d *Daemon) runGuest(ctx context.Context, r store.Record, argv []string, out func(string)) (int, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	job, err := d.VMs.ExecStart(ctx, r.ID, vmrun.ExecParams{Argv: argv, As: "system", Maintenance: true})
	if err != nil {
		return 0, guestErr(r, err)
	}
	lw := &lineWriter{out: out, left: maxGuestOutput, over: func() {
		cancel(fmt.Errorf("VM %s: %s printed more than %d MiB", r.Name, argv[0], maxGuestOutput>>20))
	}}
	res, err := jobrun.Run(ctx, vmJob{d, r, job}, lw, 0)
	if cause := context.Cause(ctx); cause != nil {
		return 0, cause
	}
	if err != nil {
		return 0, err
	}
	lw.flush()
	if res.Dropped {
		slog.Warn("guest command output fell out of the window", "vm", r.Name, "argv0", argv[0])
	}
	if res.State == jobrun.Lost {
		return 0, fmt.Errorf("VM %s stopped or rebooted before the command ended", r.Name)
	}
	return res.Code, nil
}

// maxGuestOutput is how much one command in a guest may print to glovd.
const maxGuestOutput = 16 << 20

// vmJob is a job glovd started in r's guest itself.
type vmJob struct {
	d  *Daemon
	r  store.Record
	id string
}

func (j vmJob) Read(_ context.Context, cursor int) (jobrun.Read, error) {
	rd, err := j.d.VMs.ExecRead(j.r.ID, j.id, cursor, api.MaxReadBytes)
	if err != nil {
		return jobrun.Read{}, guestErr(j.r, err)
	}
	return jobrun.Read{Data: rd.Data, Cursor: rd.Cursor, Exited: rd.Exited, Code: rd.Code, Lost: rd.Lost, Dropped: rd.Dropped}, nil
}

func (j vmJob) Kill(ctx context.Context) error {
	return j.d.VMs.ExecKill(ctx, j.r.ID, j.id)
}

// lineWriter hands out what it is given one line at a time, without the
// line ending; flush hands out a last line that has none. After left bytes
// it calls over and drops the rest.
type lineWriter struct {
	out     func(string)
	left    int
	over    func()
	pending []byte
}

func (w *lineWriter) Write(b []byte) (int, error) {
	if len(b) > w.left {
		w.left, w.pending = 0, nil
		w.over()
		return len(b), nil
	}
	w.left -= len(b)
	w.pending = append(w.pending, b...)
	for {
		i := bytes.IndexByte(w.pending, '\n')
		if i < 0 {
			return len(b), nil
		}
		w.out(string(bytes.TrimRight(w.pending[:i], "\r")))
		w.pending = w.pending[i+1:]
	}
}

func (w *lineWriter) flush() {
	if len(w.pending) > 0 {
		w.out(string(w.pending))
		w.pending = nil
	}
}
