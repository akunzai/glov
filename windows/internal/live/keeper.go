package live

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/rpc"
	"github.com/akunzai/glov/windows/internal/share"
)

// A Keeper's pacing: changes are gathered for settle before a round, a full
// round runs every fullEvery, and a path that failed is tried again after
// retryAfter, maxTries times in a row.
const (
	settle     = 200 * time.Millisecond
	fullEvery  = 5 * time.Minute
	retryAfter = 2 * time.Second
	maxTries   = 5
	// staleLock is how long a git lock file holds the share's git data
	// before share status names it: one git left behind.
	staleLock = time.Minute
	// VMPoll is how often the agent asks whether the VM still runs and
	// still has the share: one that stopped or was deleted, or a share
	// removed, with nothing changing would hold the folder, and its log,
	// open for good.
	VMPoll = 2 * time.Second
	// reconnect is how long an agent whose glovd went away (restarted by
	// glov host install, say) keeps trying to take its share again.
	reconnect = 2 * time.Minute
	// releaseTimeout is how long glovd may still hold the share for this
	// agent's last connection: it first tells the guest to stop, in two
	// calls of up to 5 s each.
	releaseTimeout = 30 * time.Second
	// watchGrace is how long after the first watch failed the agent asks
	// whether the Guest Service went away: glovd fails the call a moment
	// before it notices.
	watchGrace = time.Second
	// guestReadyTimeout is how long, in seconds, a new VM's Guest Service
	// may take to answer.
	guestReadyTimeout = 900
)

// HostFolder is the open host folder of a live share.
type HostFolder struct {
	Side Side
	// Keys is Side's hash cache, saved with the base.
	Keys map[string]HostKey
	// Watch reports the folder's changes until stop is called: paths
	// relative to it, or an overflow when some were lost.
	Watch func(changed func(paths []string), overflow func()) (stop func(), err error)
	Close func()
}

// Keeper keeps one live share in step over glovd: it takes the share, runs
// an Agent on it, and takes it again after glovd went away or the VM was
// reset (glov share agent).
type Keeper struct {
	VM, Share string
	Log       *slog.Logger
	// Dial connects to glovd, which sends its notifications to notify.
	Dial func(ctx context.Context, notify rpc.NotifyFunc) (*rpc.Client, error)
	// StateFile is where the share's state is kept; vm is the VM's full name.
	StateFile func(vm string) (string, error)
	// OpenHost opens the host folder of sh, with excludes ex and the hash
	// cache keys.
	OpenHost func(sh api.ShareInfo, ex share.Excludes, keys map[string]HostKey) (*HostFolder, error)
}

// reason is why a session ended. It decides what Run does next.
type reason int

const (
	// failed: Run ends with the error, which nothing below explains.
	failed reason = iota
	// interrupted: Run's ctx ended.
	interrupted
	// gone: the VM stopped or was deleted, or the share was removed.
	gone
	// lost: the connection to glovd failed (glovd went away).
	lost
	// reset: glov vm reset gave the VM another disk, so the share is taken
	// again, against an empty base (Load).
	reset
	// refused: glovd did not give the share, of a VM that runs. Right after
	// this agent held it, glovd may only not have let go yet.
	refused
)

// end is how a session ended.
type end struct {
	reason reason
	err    error
}

func (e *end) Error() string { return e.err.Error() }

// call is c.Call with glovd's bare message as the error.
func call(ctx context.Context, c *rpc.Client, method string, params, result any) error {
	err := c.Call(ctx, method, params, result)
	if pe, ok := errors.AsType[*proto.Error](err); ok {
		return errors.New(pe.Message)
	}
	return err
}

// notFound reports that glovd knows no such VM or share.
func notFound(err error) bool {
	pe, ok := errors.AsType[*proto.Error](err)
	return ok && pe.Code == proto.CodeNotFound
}

// lookVM asks glovd how vm is. ended is set once it stopped or was deleted;
// err is glovd not answering, which says neither.
func lookVM(ctx context.Context, c *rpc.Client, vm string) (info api.VMInfo, ended *end, err error) {
	// c.Call, not call, which would drop the error's code. A VM stopped and
	// deleted between two polls is only ever seen as not found.
	if err := c.Call(ctx, api.MethodVMStatus, api.VMParams{VM: vm}, &info); notFound(err) {
		return info, &end{gone, fmt.Errorf("VM %s deleted", vm)}, nil
	} else if err != nil {
		return info, nil, err
	}
	if info.State == "stopped" || info.State == api.StateStorageUnavailable {
		return info, &end{gone, fmt.Errorf("VM %s stopped", vm)}, nil
	}
	return info, nil, nil
}

// look is lookVM for the share begun: ended is set too once the VM was reset
// or the share was removed (or added again with another folder or mode).
func look(ctx context.Context, c *rpc.Client, begun api.ShareSyncBegun) (info api.VMInfo, ended *end, err error) {
	vm, sh := begun.VM, begun.Share
	info, ended, err = lookVM(ctx, c, vm)
	if ended != nil || err != nil {
		return info, ended, err
	}
	var shares []api.ShareInfo
	if err := c.Call(ctx, api.MethodShareList, api.VMParams{VM: vm}, &shares); notFound(err) {
		return info, &end{gone, fmt.Errorf("VM %s deleted", vm)}, nil
	} else if err != nil {
		return info, nil, err
	}
	if !slices.ContainsFunc(shares, func(s api.ShareInfo) bool {
		return s.Name == sh.Name && s.HostPath == sh.HostPath && s.Mode == sh.Mode
	}) {
		return info, &end{gone, fmt.Errorf("share %s of VM %s removed", sh.Name, vm)}, nil
	}
	if info.Disk != begun.Disk {
		return info, &end{reset, errors.New("VM reset")}, nil
	}
	return info, nil, nil
}

// connection is the ID of the VM's connection to its Guest Service, empty
// while there is none.
func connection(info api.VMInfo) string {
	if g := info.GuestService; g != nil && g.State == "ready" && g.ConnectionID != nil {
		return *g.ConnectionID
	}
	return ""
}

// Run keeps the share in step until the VM stops or is deleted, the share is
// removed, another agent holds it, or glovd stays away past reconnect. It
// returns why, nil when ctx ended.
func (k *Keeper) Run(ctx context.Context) error {
	held := false                   // the share, in an earlier session
	var lostAt, refusedAt time.Time // since when, zeroed once it is taken
	for {
		began, e := k.session(ctx)
		if began {
			held, lostAt, refusedAt = true, time.Time{}, time.Time{}
		}
		switch e.reason {
		case failed, gone:
			return e.err
		case interrupted:
			return nil
		case reset:
			k.Log.Info("VM reset: taking the share again")
		case refused:
			if !held {
				return e.err // another agent keeps it, say
			}
			lostAt = time.Time{} // it answers, so refusedAt bounds the wait
			if refusedAt.IsZero() {
				refusedAt = time.Now()
				k.Log.Info("glovd did not give the share again yet", "err", e.err)
			}
			if time.Since(refusedAt) > releaseTimeout {
				return e.err
			}
		case lost:
			if lostAt.IsZero() {
				lostAt = time.Now()
				k.Log.Info("glovd went away; taking the share again once it is back", "err", e.err)
			}
			if time.Since(lostAt) > reconnect {
				return fmt.Errorf("glovd has been away for %s: %w", reconnect, e.err)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(retryAfter):
		}
	}
}

// session keeps the share in step over one connection to glovd. began says
// it took the share.
func (k *Keeper) session(ctx context.Context) (began bool, _ *end) {
	name, log := k.Share, k.Log
	// Cancelled with an *end by whoever sees the session is over.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	agent := &Agent{Log: log, Settle: settle, FullEvery: fullEvery, Retry: retryAfter, Tries: maxTries, StaleLock: staleLock}
	// rewatch holds the news that the Guest Service lost its watch, which may
	// come before there is one.
	rewatch := make(chan struct{}, 1)
	again := func() {
		select {
		case rewatch <- struct{}{}:
		default:
		}
	}
	notify := func(method string, params jsontext.Value) {
		var p api.ShareChanged
		if json.Unmarshal(params, &p) != nil || p.Name != name {
			return
		}
		switch method {
		case api.NotifyShareChanged:
			if p.Error != "" {
				log.Warn("guest watch", "err", p.Error)
			}
			if p.Ended {
				again()
			} else if p.Overflow {
				agent.Full()
			} else {
				// The guest names a directory only when it was made, moved or
				// deleted, and then not what was below it before.
				paths := make([]string, len(p.Paths))
				for i, c := range p.Paths {
					paths[i] = Below(c)
				}
				agent.Changed(paths)
			}
		case api.NotifyShareRewatch:
			again()
		case api.NotifyShareReconcile:
			agent.Full()
		}
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, 30*time.Second)
	c, err := k.Dial(dialCtx, notify)
	dialCancel()
	if err != nil {
		if ctx.Err() != nil {
			return false, &end{reason: interrupted}
		}
		return false, &end{lost, err}
	}
	defer c.Close()
	go func() {
		<-c.Done()
		cancel(&end{lost, c.Err()})
	}()
	var begun api.ShareSyncBegun
	if err := c.Call(ctx, api.MethodShareLiveBegin, api.ShareLiveBeginParams{VM: k.VM, Name: name, Agent: api.LiveAgent}, &begun); err != nil {
		if pe, ok := errors.AsType[*proto.Error](err); ok {
			// glovd has no code for a share that is held, so what is not
			// known to be over counts as refused.
			why := refused
			if _, e, _ := lookVM(ctx, c, k.VM); e != nil || notFound(err) {
				why = gone
			}
			err = &end{why, errors.New(pe.Message)}
		}
		return false, ended(ctx, err)
	}
	go func() {
		t := time.NewTicker(VMPoll)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if _, e, _ := look(ctx, c, begun); e != nil {
				cancel(e)
				return
			}
		}
	}()
	err = k.keep(ctx, c, begun, agent, rewatch)
	if ctx.Err() == nil {
		// A call often fails before the poll above sees why.
		if _, e, lookErr := look(ctx, c, begun); e != nil {
			err = e
		} else if errors.Is(lookErr, rpc.ErrClosed) {
			err = lookErr
		}
	}
	e := ended(ctx, err)
	log.Info("live share stopped", "err", e.err)
	return true, e
}

// ended is how a session whose last step returned err ended.
func ended(ctx context.Context, err error) *end {
	if e, ok := errors.AsType[*end](err); ok {
		return e
	}
	// Asked once: ctx may end at any moment.
	if cause := context.Cause(ctx); cause != nil {
		if e, ok := errors.AsType[*end](cause); ok {
			return e
		}
		return &end{reason: interrupted}
	}
	if errors.Is(err, rpc.ErrClosed) {
		return &end{lost, err}
	}
	return &end{failed, err}
}

// keep syncs the share begun until ctx ends or a step fails.
func (k *Keeper) keep(ctx context.Context, c *rpc.Client, begun api.ShareSyncBegun, agent *Agent, rewatch <-chan struct{}) error {
	name, log := k.Share, k.Log
	vm, sh := begun.VM, begun.Share
	ex, err := share.CompileExcludes(sh.Exclude)
	if err != nil {
		return err
	}
	stateFile, err := k.StateFile(vm)
	if err != nil {
		return err
	}
	base, keys, err := Load(stateFile, sh.HostPath, sh.GuestPath, begun.Disk)
	if err != nil {
		return err
	}
	host, err := k.OpenHost(sh, ex, keys)
	if err != nil {
		return err
	}
	defer host.Close()
	guestCall := func(method string, params, result any) error {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		return call(ctx, c, api.MethodShareSyncCall, api.ShareSyncCallParams{VM: vm, Name: name, Method: method, Params: b}, result)
	}
	guest := NewGuest(guestCall, ex.Rules)
	// ready waits for the Guest Service and returns its connection's ID.
	ready := func() (string, error) {
		var info api.VMInfo
		err := call(ctx, c, api.MethodVMWait, api.WaitParams{VM: vm, State: api.WaitGuestReady, Timeout: guestReadyTimeout}, &info)
		return connection(info), err
	}
	// watchGuest watches the guest's root, or is ErrRootMissing unless it may
	// create it. An older Guest Service always creates it.
	watchGuest := func(create bool) error {
		var res struct {
			RootMissing bool `json:"rootMissing"`
		}
		err := guestCall("sync.watch", map[string]any{"exclude": guest.rules, "mustExist": !create}, &res)
		if err == nil && res.RootMissing {
			return ErrRootMissing
		}
		return err
	}
	// watch is watchGuest once the Guest Service is there. A missing root is
	// left to the next full round, which finds it so too.
	watch := func() error {
		if _, err := ready(); err != nil {
			return err
		}
		if err := watchGuest(false); !errors.Is(err, ErrRootMissing) {
			return err
		}
		return nil
	}
	for {
		conn, err := ready()
		if err != nil {
			return err
		}
		err = watchGuest(len(base) == 0)
		if err == nil || errors.Is(err, ErrRootMissing) {
			break // the first round is full
		}
		// Only a Guest Service that went away is worth another try: one that
		// cannot watch the tree says so again.
		select {
		case <-ctx.Done():
			return err
		case <-rewatch:
			continue
		case <-time.After(watchGrace):
		}
		info, e, lookErr := look(ctx, c, begun)
		if e != nil {
			return e
		}
		if now := connection(info); lookErr != nil || now != "" && now == conn {
			return err
		}
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-rewatch:
			}
			if err := watch(); err != nil {
				log.Warn("guest watch not restarted", "err", err)
				continue
			}
			agent.Full()
		}
	}()
	unwatch, err := host.Watch(agent.Changed, agent.Full)
	if err != nil {
		return err
	}
	defer unwatch()
	agent.Engine = &Engine{Host: host.Side, Guest: guest, Base: base, GitDirs: sh.GitDirs}
	agent.Save = func() error {
		return Save(stateFile, sh.HostPath, sh.GuestPath, begun.Disk, agent.Engine.Base, host.Keys)
	}
	agent.Reroot = func() error { return watchGuest(true) }
	agent.Conflict = func(cf Conflict) {
		log.Warn("conflict", "path", cf.Path, "kept", cf.Winner, "why", cf.Why, "branch", cf.Kept)
		call(ctx, c, api.MethodShareLiveConflict, api.ShareLiveConflictParams{VM: vm, Name: name, Path: cf.Path, Winner: cf.Winner, Why: cf.Why, Kept: cf.Kept}, nil)
	}
	agent.InStep = func() {
		call(ctx, c, api.MethodShareSyncProgress, api.ShareSyncProgressParams{VM: vm, Name: name, Stage: api.StageLive, InStep: true}, nil)
	}
	agent.Stale = func(locks []string) {
		call(ctx, c, api.MethodShareLiveLocks, api.ShareLiveLocksParams{VM: vm, Name: name, Locks: locks}, nil)
	}
	agent.Recover = func(error) (bool, error) {
		info, e, err := look(ctx, c, begun)
		if e != nil {
			return false, e
		}
		if err != nil {
			return false, nil
		}
		if info.GuestService != nil && info.GuestService.State == "ready" {
			return false, nil
		}
		log.Info("waiting for the Guest Service")
		if err := watch(); err != nil {
			return false, nil
		}
		return true, nil
	}
	log.Info("live share started", "hostPath", sh.HostPath, "guestPath", sh.GuestPath)
	return agent.Run(ctx)
}
