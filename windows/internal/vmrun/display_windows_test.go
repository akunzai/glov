package vmrun

import (
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"

	"github.com/akunzai/glov/windows/internal/broker"
	"github.com/akunzai/glov/windows/internal/winsec"
)

func TestDialDisplayTakesOnlyWindowsOwnPipe(t *testing.T) {
	path := `\\.\pipe\glov-test-` + rand.Text()
	if _, err := dialDisplay(t.Context(), path, winsec.SYSTEM); !errors.Is(err, ErrNoDisplay) {
		t.Errorf("no pipe: %v", err)
	}
	me, err := winsec.CurrentSID()
	if err != nil {
		t.Fatal(err)
	}
	// Owned by the user, whose own programs could wait here for a VM's name.
	ln, err := winio.ListenPipe(path, &winio.PipeConfig{SecurityDescriptor: "O:" + me + "D:P(A;;GA;;;" + me + ")"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	if _, err := dialDisplay(t.Context(), path, winsec.SYSTEM); err == nil || !strings.Contains(err.Error(), "another program holds") {
		t.Errorf("a squatted pipe: %v", err)
	}
	c, err := dialDisplay(t.Context(), path, me)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

func TestDialDisplayWaitsForThePipeWhileTheVMRuns(t *testing.T) {
	id := "test-" + rand.Text()
	m := &Manager{vms: map[string]*running{id: {}}}
	start := time.Now()
	if _, err := m.DialDisplay(t.Context(), id); err != ErrNoDisplay || time.Since(start) < displayWait {
		t.Errorf("no pipe: %v after %v", err, time.Since(start))
	}
	me, err := winsec.CurrentSID()
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(300*time.Millisecond, func() {
		ln, err := winio.ListenPipe(broker.DisplayPipe(id), &winio.PipeConfig{SecurityDescriptor: "O:" + me + "D:P(A;;GA;;;" + me + ")"})
		if err != nil {
			t.Error(err)
			return
		}
		t.Cleanup(func() { ln.Close() })
		if c, err := ln.Accept(); err == nil {
			c.Close()
		}
	})
	if _, err := m.DialDisplay(t.Context(), id); err == nil || !strings.Contains(err.Error(), "another program holds") {
		t.Errorf("a late pipe: %v", err)
	}
}

func TestDialDisplayOfAVMThatIsStopping(t *testing.T) {
	id := "test-" + rand.Text()
	m := &Manager{vms: map[string]*running{id: {}}}
	time.AfterFunc(300*time.Millisecond, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.vms, id)
	})
	if _, err := m.DialDisplay(t.Context(), id); err != ErrNotRunning {
		t.Error(err)
	}
}
