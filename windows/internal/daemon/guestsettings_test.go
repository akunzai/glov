package daemon

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/harness"
	"github.com/akunzai/glov/windows/internal/store"
	"github.com/akunzai/glov/windows/internal/vmrun"
)

// beforeExec runs before each command glovd starts in a guest.
type beforeExec struct {
	*fakeRunner
	hook func(argv []string)
}

func (r beforeExec) ExecStart(ctx context.Context, id string, p vmrun.ExecParams) (string, error) {
	r.hook(p.Argv)
	return r.fakeRunner.ExecStart(ctx, id, p)
}

// whenSynced runs before each of its guest's requests for tmpfs secrets.
type whenSynced struct {
	*fakeRunner
	hook func()
}

func (r whenSynced) GuestCall(ctx context.Context, id, method string, params, result any) error {
	if method == "secrets.sync" {
		r.hook()
	}
	return r.fakeRunner.GuestCall(ctx, id, method, params, result)
}

func TestAnAddedHarnessHasItsSecretsWithoutKeepingTheVMLocked(t *testing.T) {
	d, _ := subscriptionDaemon(t)
	tmpfsProfile(t)
	r, err := d.Store.Load(testOwner, "box")
	if err != nil {
		t.Fatal(err)
	}
	r.Harnesses = []string{"claude"}
	if err := d.Store.Save(r); err != nil {
		t.Fatal(err)
	}
	synced := false
	d.VMs = whenSynced{d.VMs.(*fakeRunner), func() {
		synced = true
		if r, err := d.Store.Load(testOwner, "box"); err != nil || !slices.Contains(r.Harnesses, "codex") {
			t.Errorf("the record meanwhile has %q, %v", r.Harnesses, err)
		}
		free := make(chan struct{})
		go func() { defer close(free); d.lock("box")() }()
		select {
		case <-free:
		case <-time.After(5 * time.Second):
			t.Error("the VM is locked while its secrets are delivered")
		}
	}}
	if _, err := d.harnessAdd(testOwner, api.HarnessAddParams{VM: "box", Harness: "codex"}); err != nil {
		t.Fatal(err)
	}
	if !synced {
		t.Error("the harness was added without its secrets")
	}
}

// The harness mode and a harness being added both read /etc/environment and
// write it back: a session that read it before must not write it after.
func TestAHarnessAddedDuringASessionStaysInTheEnvironment(t *testing.T) {
	st := store.Store{Root: t.TempDir()}
	if err := st.Create(store.Record{Name: "box", Owner: testOwner, Isolated: true, ID: "id-box", Harnesses: []string{"claude"},
		Egress: &store.Egress{Allow: []string{}, Subscriptions: []string{"claude"}}}); err != nil {
		t.Fatal(err)
	}
	claude, _ := harness.Resolve([]string{"claude"})
	g := &guestFiles{files: map[string]string{"/etc/environment": harness.Environment("PATH=/usr/bin\n", claude, nil, "box")}}
	runner := newFakeRunner()
	runner.running["id-box"] = true
	runner.execOut = func(argv []string) (string, int) {
		if slices.Contains(argv, writeNewScript) {
			return "", 0
		}
		return g.exec(argv)
	}
	d := &Daemon{Owner: testOwner, Store: st}
	added := make(chan error, 1)
	var began atomic.Bool
	d.VMs = beforeExec{runner, func(argv []string) {
		if !slices.Contains(argv, putScript) || !began.CompareAndSwap(false, true) {
			return
		}
		// The session read the file, and is about to write it.
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, err := d.harnessAdd(testOwner, api.HarnessAddParams{VM: "box", Harness: "codex"})
			added <- err
		}()
		select {
		case <-done:
		case <-time.After(100 * time.Millisecond): // it waits, as it should
		}
	}}
	d.guestReady(testOwner, "box")
	if err := <-added; err != nil {
		t.Fatal(err)
	}
	if env := g.get("/etc/environment"); !strings.Contains(env, "CODEX_API_KEY=") {
		t.Errorf("the added harness is gone from\n%s", env)
	}
}

func TestAFailedSettingDoesNotKeepTheNextOnesOut(t *testing.T) {
	d, runner := gitDaemon(t)
	runner.execOut = func(argv []string) (string, int) {
		if strings.Contains(strings.Join(argv, " "), trustDirectory) {
			return "no space left\n", 1
		}
		return "", 0
	}
	err := d.guestsFollow(testOwner, "saved", []string{"box"}, trustedCerts, gitSignIns)
	if err == nil || err.Error() != "saved, but box: cannot update the trust store: exit code 1: no space left; the next Guest Service session retries" {
		t.Errorf("err = %v", err)
	}
	if !slices.ContainsFunc(runner.execs, func(p vmrun.ExecParams) bool { return slices.Contains(p.Argv, userPutScript) }) {
		t.Error("the git sign-ins were not applied after it")
	}
}
