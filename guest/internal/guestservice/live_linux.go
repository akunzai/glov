package guestservice

import (
	"github.com/akunzai/glov/guest/internal/mirror"
	"github.com/akunzai/glov/guest/proto"
)

// registerLive serves a live share's watch, beside the request loop since it
// lists the tree.
func registerLive(s *proto.Server, mirrors *mirror.Manager, notify func(string, any)) {
	mirrors.SetNotify(notify)
	s.HandleAsync("sync.watch", mirrors.Watch)
	s.Handle("sync.unwatch", mirrors.Unwatch)
}
