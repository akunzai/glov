package guestservice

import (
	"log/slog"
	"os"
	"sync"

	"github.com/akunzai/glov/guest/internal/hostmount"
	"github.com/akunzai/glov/guest/proto"
)

// registerMounts serves mount.sync, beside the request loop since it waits
// for units to start.
func registerMounts(s *proto.Server) {
	exe, err := os.Executable()
	if err != nil {
		slog.Warn("no mounted shares", "err", err)
		return
	}
	units := hostmount.NewUnits(exe)
	var mu sync.Mutex
	s.HandleAsync("mount.sync", func(p hostmount.SyncParams) (hostmount.SyncResult, error) {
		mu.Lock()
		defer mu.Unlock()
		return units.Sync(p)
	})
}
