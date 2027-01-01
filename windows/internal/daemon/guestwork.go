package daemon

import (
	"fmt"
	"slices"
	"sync"
)

// guestWork is what glovd runs in the VMs' guests for someone: exec jobs while
// they start, share syncs, and what isolated VMs do there (peerRelay). It
// decides whether work may start, says what a Guest Service update would cut
// off, and stops what must not outlive it. The zero value is ready to use.
//
// Two things are not in it. An exec job that runs is known to the Runner alone,
// which hears of its exit (ExecRunning). glovd's own commands (runGuest) are
// neither refused nor counted, since an update is made of them: what runs some
// without the VM's lock, which an update holds, holds a place here itself.
type guestWork struct {
	mu       sync.Mutex
	running  map[*guestTask]struct{}
	updating map[string]bool
}

type guestTask struct {
	vm, what string
	stop     func()
	live     bool // what is the name of a live share
}

// start counts what as work in vm's guest until done is called, or refuses it
// while the VM's Guest Service is being updated. stop, if not nil, ends work
// that an old Guest Service would leave running, and returns once it ended.
func (w *guestWork) start(vm, what string, stop func()) (done func(), err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.updating[vm] {
		return nil, fmt.Errorf("the Guest Service of VM %s is being updated: try again in a minute", vm)
	}
	return w.add(&guestTask{vm: vm, what: what, stop: stop}), nil
}

// hold is start for work that is never refused: the settings glovd applies when
// a Guest Service answers, the updated one included.
func (w *guestWork) hold(vm, what string) (done func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.add(&guestTask{vm: vm, what: what})
}

// holdLive is hold for a live share, which does not end by itself and whose
// agent watches again once the Guest Service is back.
func (w *guestWork) holdLive(vm, share string) (done func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.add(&guestTask{vm: vm, what: share, live: true})
}

// add registers t; w.mu is held.
func (w *guestWork) add(t *guestTask) (done func()) {
	if w.running == nil {
		w.running = map[*guestTask]struct{}{}
	}
	w.running[t] = struct{}{}
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(w.running, t)
	}
}

// update refuses new work in vm's guest until done is called, and returns the
// work that is under way, and apart from it the names of the live shares, which
// waiting does not end. jobs counts the VM's running exec jobs.
func (w *guestWork) update(vm string, jobs func() int) (busy, live []string, done func()) {
	w.mu.Lock()
	if w.updating == nil {
		w.updating = map[string]bool{}
	}
	w.updating[vm] = true
	for t := range w.running {
		switch {
		case t.vm != vm:
		case t.live:
			live = append(live, t.what)
		default:
			busy = append(busy, t.what)
		}
	}
	w.mu.Unlock()
	slices.Sort(busy)
	slices.Sort(live)
	// Counted last: a start that ended before the loop has its job by now.
	if n := jobs(); n > 0 {
		busy = append([]string{count(n, "exec job")}, busy...)
	}
	return busy, live, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(w.updating, vm)
	}
}

// cutOff stops the work in vm's guest that would outlive its Guest Service, and
// returns once it ended.
func (w *guestWork) cutOff(vm string) {
	var ending sync.WaitGroup
	w.mu.Lock()
	for t := range w.running {
		if t.vm == vm && t.stop != nil {
			ending.Go(t.stop)
		}
	}
	w.mu.Unlock()
	ending.Wait()
}

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}
