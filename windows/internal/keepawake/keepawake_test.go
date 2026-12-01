package keepawake

import (
	"errors"
	"testing"
)

type fakePower struct {
	ac              bool
	fail            bool
	holds, released int
}

func (p *fakePower) OnAC() bool { return p.ac }

func (p *fakePower) Hold() (func(), error) {
	if p.fail {
		return nil, errors.New("refused")
	}
	p.holds++
	return func() { p.released++ }, nil
}

func TestHeldOnlyWhileAVMRunsOnAC(t *testing.T) {
	p := &fakePower{ac: true}
	k := New(p)
	k.Update(false)
	if k.Held() {
		t.Fatal("held with no VM running")
	}
	k.Update(true)
	k.Update(true)
	if !k.Held() || p.holds != 1 {
		t.Fatalf("held=%v holds=%d, want one hold while a VM runs on AC", k.Held(), p.holds)
	}
	p.ac = false
	k.Update(true)
	if k.Held() || p.released != 1 {
		t.Fatalf("held=%v released=%d, want it released on battery", k.Held(), p.released)
	}
	p.ac = true
	k.Update(true)
	k.Update(false)
	if k.Held() || p.holds != 2 || p.released != 2 {
		t.Fatalf("held=%v holds=%d released=%d, want it taken on AC again and released once the last VM stops", k.Held(), p.holds, p.released)
	}
}

func TestAFailedHoldIsRetriedNextTime(t *testing.T) {
	p := &fakePower{ac: true, fail: true}
	k := New(p)
	k.Update(true)
	if k.Held() {
		t.Fatal("held after Hold failed")
	}
	p.fail = false
	k.Update(true)
	if !k.Held() {
		t.Fatal("not held once Hold succeeds")
	}
	k.Release()
	if k.Held() || p.released != 1 {
		t.Fatalf("held=%v released=%d after Release", k.Held(), p.released)
	}
}

func TestEnabledUnlessZero(t *testing.T) {
	for v, want := range map[string]bool{"": true, "1": true, "0": false, "yes": true} {
		if got := Enabled(func(string) string { return v }); got != want {
			t.Errorf("Enabled with %s=%q = %v, want %v", EnvKey, v, got, want)
		}
	}
}
