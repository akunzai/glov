// Package keepawake keeps the Windows host from idle-sleeping while a VM runs
// on AC power, as glovd does on macOS. A loaded laptop that idle-sleeps hot
// can wake and sleep again and again under its VMs' load. Display sleep and
// sleep on lid close, the power button or Start > Sleep are unaffected
// (Windows ends the request on those), and on battery nothing is held.
// GLOV_KEEP_AWAKE=0 turns it off.
package keepawake

import (
	"context"
	"log/slog"
	"time"
)

// EnvKey turns keeping awake off when set to "0".
const EnvKey = "GLOV_KEEP_AWAKE"

// Reason is the request's reason, which powercfg /requests lists.
const Reason = "glov: VM running on AC power"

// Interval is how often Run checks, so AC/battery changes and VMs that stop
// by themselves take effect within it.
const Interval = 30 * time.Second

// Enabled reports whether the environment leaves keeping awake on.
func Enabled(getenv func(string) string) bool { return getenv(EnvKey) != "0" }

// Power is the host's power state and its sleep requests; System is the
// real one on Windows.
type Power interface {
	// OnAC reports whether the host runs on AC power; a host whose power
	// source cannot be read counts as on AC.
	OnAC() bool
	// Hold keeps the host from idle-sleeping until release is called.
	Hold() (release func(), err error)
}

// Keeper holds a sleep request while it is wanted.
type Keeper struct {
	power   Power
	release func()
}

// New returns a Keeper that holds nothing yet.
func New(p Power) *Keeper { return &Keeper{power: p} }

// Held reports whether the request is held.
func (k *Keeper) Held() bool { return k.release != nil }

// Update takes the request when a VM runs on AC power and releases it
// otherwise.
func (k *Keeper) Update(anyVMRunning bool) {
	want := anyVMRunning && k.power.OnAC()
	switch {
	case want && k.release == nil:
		release, err := k.power.Hold()
		if err != nil {
			slog.Warn("cannot keep the host awake", "err", err)
			return
		}
		k.release = release
		slog.Info("keeping the host awake: a VM runs on AC power")
	case !want && k.release != nil:
		k.Release()
		slog.Info("no longer keeping the host awake")
	}
}

// Release drops the request, if held.
func (k *Keeper) Release() {
	if k.release != nil {
		k.release()
		k.release = nil
	}
}

// Run updates k every Interval from anyVMRunning until ctx ends, then
// releases the request. Windows also drops it when the process exits.
func Run(ctx context.Context, k *Keeper, anyVMRunning func() bool) {
	t := time.NewTicker(Interval)
	defer t.Stop()
	defer k.Release()
	for {
		k.Update(anyVMRunning())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
