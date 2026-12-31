package live

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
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

// errVMReset ends a session whose VM glov vm reset gave another disk: the
// next session takes the share again.
var errVMReset = errors.New("VM reset")

// call is c.Call with glovd's bare message as the error.
func call(ctx context.Context, c *rpc.Client, method string, params, result any) error {
	err := c.Call(ctx, method, params, result)
	if pe, ok := errors.AsType[*proto.Error](err); ok {
		return errors.New(pe.Message)
	}
	return err
}

// liveState asks glovd for vm's state. gone says why the agent of vm's
// share sh has nothing left to keep in step: the VM stopped or was deleted,
// or the share was removed (or added again with another folder or mode).
// err is glovd not answering, which says neither.
func liveState(ctx context.Context, c *rpc.Client, vm string, sh api.ShareInfo) (info api.VMInfo, gone, err error) {
	// c.Call, not call: a VM no longer there is a *proto.Error, which call
	// turns into its bare message. A VM stopped and deleted between two
	// polls is only ever seen as not found.
	notFound := func(err error) bool {
		pe, ok := errors.AsType[*proto.Error](err)
		return ok && pe.Code == proto.CodeNotFound
	}
	if err := c.Call(ctx, api.MethodVMStatus, api.VMParams{VM: vm}, &info); notFound(err) {
		return info, fmt.Errorf("VM %s deleted", vm), nil
	} else if err != nil {
		return info, nil, err
	}
	if info.State == "stopped" || info.State == api.StateStorageUnavailable {
		return info, fmt.Errorf("VM %s stopped", vm), nil
	}
	var shares []api.ShareInfo
	if err := c.Call(ctx, api.MethodShareList, api.VMParams{VM: vm}, &shares); notFound(err) {
		return info, fmt.Errorf("VM %s deleted", vm), nil
	} else if err != nil {
		return info, nil, err
	}
	if !slices.ContainsFunc(shares, func(s api.ShareInfo) bool {
		return s.Name == sh.Name && s.HostPath == sh.HostPath && s.Mode == sh.Mode
	}) {
		return info, fmt.Errorf("share %s of VM %s removed", sh.Name, vm), nil
	}
	return info, nil, nil
}

// Run keeps the share in step until the VM stops or is deleted, the share is
// removed, another agent holds it, or glovd stays away past reconnect. It
// returns why, nil when ctx ended.
func (k *Keeper) Run(ctx context.Context) error {
	var lostAt time.Time
	for {
		began, lost, err := k.session(ctx)
		if began {
			lostAt = time.Time{}
		}
		if !lost || ctx.Err() != nil {
			return err
		}
		if lostAt.IsZero() {
			lostAt = time.Now()
			// After a reset (logged by session), wait too: glovd
			// lets the share go only once it sees this connection close.
			if !errors.Is(err, errVMReset) {
				k.Log.Info("glovd went away; taking the share again once it is back", "err", err)
			}
		}
		if time.Since(lostAt) > reconnect {
			return fmt.Errorf("glovd has been away for %s: %w", reconnect, err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(retryAfter):
		}
	}
}

// session keeps the share in step over one connection to glovd. began
// says it took the share; lost that the connection failed (glovd went
// away), so another session may follow.
func (k *Keeper) session(ctx context.Context) (began, lost bool, err error) {
	vm, name, log := k.VM, k.Share, k.Log
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	agent := &Agent{Log: log, Settle: settle, FullEvery: fullEvery, Retry: retryAfter, Tries: maxTries, StaleLock: staleLock}
	// rewatch holds the news that the Guest Service lost its watch, which may
	// come before there is one.
	rewatch := make(chan struct{}, 1)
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
			if p.Overflow {
				agent.Full()
			} else {
				agent.Changed(p.Paths)
			}
		case api.NotifyShareRewatch:
			select {
			case rewatch <- struct{}{}:
			default:
			}
		case api.NotifyShareReconcile:
			agent.Full()
		}
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, 30*time.Second)
	c, err := k.Dial(dialCtx, notify)
	dialCancel()
	if err != nil {
		return false, true, err
	}
	defer c.Close()
	go func() {
		<-c.Done()
		cancel()
	}()
	defer func() {
		select {
		case <-c.Done():
			lost = true
		default:
		}
	}()
	var begun api.ShareSyncBegun
	if err := call(ctx, c, api.MethodShareLiveBegin, api.ShareParams{VM: vm, Name: name}, &begun); err != nil {
		return false, false, err
	}
	began = true
	vmGone := make(chan error, 1)
	// reset: glov vm reset gave the VM another disk, so the share is taken
	// again, against an empty base (Load).
	var reset atomic.Bool
	go func() {
		t := time.NewTicker(VMPoll)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			info, gone, err := liveState(ctx, c, begun.VM, begun.Share)
			if gone != nil {
				vmGone <- gone
			} else if err == nil && info.Disk != begun.Disk {
				reset.Store(true)
			} else {
				continue
			}
			cancel()
			return
		}
	}()
	vm = begun.VM
	sh := begun.Share
	ex, err := share.CompileExcludes(sh.Exclude)
	if err != nil {
		return began, false, err
	}
	stateFile, err := k.StateFile(vm)
	if err != nil {
		return began, false, err
	}
	base, keys, err := Load(stateFile, sh.HostPath, sh.GuestPath, begun.Disk)
	if err != nil {
		return began, false, err
	}
	host, err := k.OpenHost(sh, ex, keys)
	if err != nil {
		return began, false, err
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
	watch := func() error {
		var info api.VMInfo
		if err := call(ctx, c, api.MethodVMWait, api.WaitParams{VM: vm, State: api.WaitGuestReady, Timeout: guestReadyTimeout}, &info); err != nil {
			return err
		}
		return guestCall("sync.watch", map[string]any{"exclude": guest.rules}, nil)
	}
	for {
		err := watch()
		if err == nil {
			break
		}
		select {
		case <-rewatch: // the Guest Service it failed on is another by now
		default:
			return began, false, err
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
		return began, false, err
	}
	defer unwatch()
	agent.Engine = &Engine{Host: host.Side, Guest: guest, Base: base, GitDirs: sh.GitDirs}
	agent.Save = func() error {
		return Save(stateFile, sh.HostPath, sh.GuestPath, begun.Disk, agent.Engine.Base, host.Keys)
	}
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
		info, gone, err := liveState(ctx, c, vm, sh)
		if gone != nil {
			return false, gone
		}
		if err != nil {
			return false, nil
		}
		if info.Disk != begun.Disk {
			reset.Store(true)
			cancel()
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
	err = agent.Run(ctx)
	select {
	case err = <-vmGone:
	default:
	}
	if reset.Load() {
		log.Info("VM reset: taking the share again")
		return began, true, errVMReset
	}
	log.Info("live share stopped", "err", err)
	return began, false, err
}
