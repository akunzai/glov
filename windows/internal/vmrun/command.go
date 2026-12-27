package vmrun

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
)

const (
	// commandPoll is how often Follow looks for output, as glov exec does.
	commandPoll = 50 * time.Millisecond
	// silentGuest is how long Follow waits for a Guest Service that does not
	// answer.
	silentGuest = time.Minute
)

// Command is a guest command that belongs to one reader and ends with it: when
// that calls Close, when it writes more than it may, or, by its lease, when the
// connection to the Guest Service ends. All of its output is kept in a file,
// so a reader misses nothing however slow it is.
type Command struct {
	s         *Session
	job       string
	lease     string // of the connection that started it
	leased    bool
	maxOutput int
	abandoned chan struct{} // closed when nobody needs it any more
	ended     chan struct{} // closed once it is stopped and its file gone
}

// start starts p; spool, if not nil, takes its output, and is the caller's to
// close on an error.
func (s *Session) start(ctx context.Context, p ExecParams, spool *spoolFile) (job string, leased bool, err error) {
	c, err := s.guest()
	if err != nil {
		return "", false, err
	}
	return s.startOn(ctx, c, p, spool)
}

func (s *Session) startOn(ctx context.Context, c connection, p ExecParams, spool *spoolFile) (job string, leased bool, err error) {
	defer s.jobs.begin()()
	var res struct {
		PID    int  `json:"pid"`
		Leased bool `json:"leased"`
	}
	if err := c.Call(ctx, "exec.start", p, &res); err != nil {
		return "", false, err
	}
	return s.jobs.started(res.PID, c.run, p.Maintenance, spool), res.Leased, nil
}

func (s *Session) kill(ctx context.Context, job string) error {
	pid, err := s.jobs.pid(job)
	if err != nil {
		return err
	}
	c, err := s.guest()
	if err != nil {
		return err
	}
	return c.Call(ctx, "exec.kill", map[string]int{"pid": pid}, nil)
}

// StartCommand starts p with its output, of at most maxOutput bytes, in a file
// of dir. The caller closes what it gets.
func (s *Session) StartCommand(p ExecParams, dir string, maxOutput int) (*Command, error) {
	c, err := s.guest()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	out, err := os.CreateTemp(dir, "")
	if err != nil {
		return nil, err
	}
	p.Lease = c.lease
	cmd := &Command{s: s, lease: c.lease, maxOutput: maxOutput, abandoned: make(chan struct{}), ended: make(chan struct{})}
	started := make(chan error, 1)
	// A goroutine of its own waits for the answer, however late: only then can
	// the command be stopped.
	go func() {
		defer close(cmd.ended)
		defer os.Remove(out.Name())
		defer out.Close()
		var err error
		cmd.job, cmd.leased, err = s.startOn(context.Background(), c, p, &spoolFile{File: out, Max: maxOutput, full: cmd.overflow})
		started <- err
		if err != nil {
			return
		}
		<-cmd.abandoned
		cmd.end()
	}()
	select {
	case err = <-started:
	case <-time.After(s.commandWait):
		close(cmd.abandoned)
		return nil, fmt.Errorf("VM %s did not start the command within %s", s.name, s.commandWait)
	}
	if err != nil {
		return nil, err
	}
	return cmd, nil
}

// overflow stops a command that wrote too much at once, however slowly its
// output is read. Close tries again.
func (c *Command) overflow(job string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c.s.kill(ctx, job)
}

// end stops the command if it still runs, and forgets it. While the Guest
// Service does not answer it waits for it, for as long as commandWait.
func (c *Command) end() {
	ctx, cancel := context.WithTimeout(context.Background(), c.s.commandWait)
	defer cancel()
	defer c.s.jobs.end(c.job)
	for {
		if _, err := c.s.jobs.pid(c.job); err != nil {
			return // it has ended
		}
		if c.s.isOff() {
			c.s.jobs.forget(c.job)
			return
		}
		err := c.s.kill(ctx, c.job)
		if err == nil || errors.Is(err, ErrNoJob) {
			return
		}
		pe, answered := errors.AsType[*proto.Error](err)
		if answered && pe.Code == proto.CodeNotFound {
			c.s.jobs.forget(c.job)
			return
		}
		if !answered {
			select {
			case <-ctx.Done():
			case <-time.After(redialWait):
				continue
			}
		}
		slog.Warn("stopping a guest command", "vm", c.s.name, "err", err)
		return
	}
}

// Leased is false if the command may outlive the connection to the Guest
// Service, which is too old to know leases.
func (c *Command) Leased() bool { return c.leased }

// Close stops the command if it still runs. It returns once nothing is left of
// it, or its Guest Service did not answer for long.
func (c *Command) Close() {
	close(c.abandoned)
	<-c.ended
}

// Follow passes the command's output on as it is written, and returns its exit
// code. It ends early with out's error, with ctx's cause, or because the
// command was stopped or lost.
func (c *Command) Follow(ctx context.Context, out func([]byte) error) (int, error) {
	heard, cursor := time.Now(), 0
	for {
		if ctx.Err() != nil {
			return 0, context.Cause(ctx)
		}
		// Asked before the read: all that came before the connection ended is
		// then in it.
		connected := c.s.connectedLease() == c.lease
		rd, err := c.s.jobs.read(c.job, cursor, api.MaxReadBytes)
		if err != nil {
			return 0, fmt.Errorf("lost the command: %w", err)
		}
		if len(rd.Data) > 0 {
			if err := out(rd.Data); err != nil {
				return 0, err
			}
			cursor = rd.Cursor
			continue
		}
		switch {
		case rd.Overflow:
			return 0, fmt.Errorf("stopped: the command wrote more than %d MiB", c.maxOutput>>20)
		case rd.Dropped:
			return 0, errors.New("stopped: some of the command's output was lost")
		// An exit heard of on a later connection is that of a command its
		// lease ended.
		case rd.Exited && rd.Code != nil && (rd.lease == c.lease || !c.leased):
			return *rd.Code, nil
		case rd.Lost || rd.Exited || !connected:
			// A service that was restarted never reports the exit.
			return 0, errors.New("lost the command: the VM or its Guest Service stopped")
		}
		if c.s.ready() {
			heard = time.Now()
		} else if time.Since(heard) > silentGuest {
			return 0, errors.New("lost the command: the VM no longer answers")
		}
		select {
		case <-ctx.Done():
		case <-time.After(commandPoll):
		}
	}
}
