package daemon

import (
	"slices"
	"strings"
	"testing"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/share"
)

func noJobs() int { return 0 }

func TestNoWorkStartsDuringAGuestServiceUpdate(t *testing.T) {
	var d *Daemon
	f, call := lifecycle(t, func(daemon *Daemon) { d = daemon })
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(call(api.MethodVMStart, api.VMParams{VM: "dev"}, nil))
	must(call(api.MethodShareAdd, api.ShareAddParams{VM: "dev", Share: share.Share{Name: "proj", HostPath: `C:\src\Proj`}}, nil))
	must(call(api.MethodShareAdd, api.ShareAddParams{VM: "dev", Share: share.Share{Name: "live", HostPath: `C:\src\Live`, Mode: share.Live}}, nil))
	f.guestSync = (&fakeGuestSync{}).answer
	exec := func() error { return call(api.MethodExecStart, api.ExecParams{VM: "dev", Argv: []string{"x"}}, nil) }
	sync := func() error {
		return call(api.MethodShareSyncBegin, api.ShareSyncBeginParams{VM: "dev", Name: "proj"}, nil)
	}

	busy, _, done := d.work.update("dev", noJobs)
	if len(busy) != 0 {
		t.Fatalf("busy = %q", busy)
	}
	for what, start := range map[string]func() error{"exec": exec, "sync": sync} {
		if err := start(); err == nil || !strings.Contains(err.Error(), "VM dev is being updated") {
			t.Errorf("%s during the update = %v", what, err)
		}
	}
	// Its agent watches again when the new Guest Service answers.
	must(call(api.MethodShareLiveBegin, api.ShareLiveBeginParams{VM: "dev", Name: "live", Agent: api.LiveAgent}, nil))
	r, err := d.Store.Load(testOwner, "dev")
	must(err)
	// glovd's own commands are what an update is made of.
	if _, err := d.runGuest(t.Context(), r, []string{"true"}, func(string) {}); err != nil {
		t.Errorf("glovd's own command: %v", err)
	}
	done()

	must(exec())
	must(sync())
	busy, live, done := d.work.update("dev", func() int { return 2 })
	done()
	if want := []string{"2 exec jobs", "share sync proj"}; !slices.Equal(busy, want) || !slices.Equal(live, []string{"live"}) {
		t.Errorf("busy = %q, want %q; live = %q", busy, want, live)
	}
	must(call(api.MethodShareSyncEnd, api.ShareSyncEndParams{VM: "dev", Name: "proj"}, nil))
	busy, live, done = d.work.update("dev", noJobs)
	done()
	if len(busy) != 0 || !slices.Equal(live, []string{"live"}) {
		t.Errorf("after the sync busy = %q, live = %q", busy, live)
	}
}

func TestAnUpdateStopsOnlyItsVMsWork(t *testing.T) {
	var w guestWork
	stopped := make(chan string, 2)
	for _, vm := range []string{"a", "b"} {
		var done func()
		done, err := w.start(vm, "a command", func() {
			done() // as a session does before it is over
			stopped <- vm
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	w.cutOff("a")
	if len(stopped) != 1 || <-stopped != "a" {
		t.Error("cutOff returned before a's work ended, or ended b's")
	}
	busy, _, done := w.update("b", noJobs)
	defer done()
	if len(busy) != 1 {
		t.Errorf("b's work = %q", busy)
	}
	if done, err := w.start("a", "x", nil); err != nil {
		t.Errorf("b's update refuses a's work: %v", err)
	} else {
		done()
	}
}

func TestSettingsBeingAppliedAreWorkAnUpdateWouldCutOff(t *testing.T) {
	d, runner := gitDaemon(t)
	r, err := d.Store.Load(testOwner, "box")
	if err != nil {
		t.Fatal(err)
	}
	r.Harnesses = []string{"claude"}
	if err := d.Store.Save(r); err != nil {
		t.Fatal(err)
	}
	for _, setting := range []*guestSetting{harnessSignIn, gitSignIns, trustedCerts} {
		want := setting.name + " being set"
		var during []string
		runner.mu.Lock()
		runner.execOut = func([]string) (string, int) {
			var done func()
			during, _, done = d.work.update("box", noJobs)
			done()
			return "", 0
		}
		runner.mu.Unlock()
		d.applySetting(testOwner, "box", setting) // whether it succeeds against this guest does not matter
		if !slices.Equal(during, []string{want}) {
			t.Errorf("busy meanwhile = %q, want %q", during, want)
		}
		busy, _, done := d.work.update("box", noJobs)
		done()
		if len(busy) != 0 {
			t.Errorf("busy after it = %q", busy)
		}
	}
}
