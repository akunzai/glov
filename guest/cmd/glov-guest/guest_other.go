//go:build !linux && !windows

package main

import (
	"context"
	"io"

	"github.com/akunzai/glov/guest/internal/guestservice"
	"github.com/akunzai/glov/guest/internal/transport"
)

// serveGuest talks over the virtio-serial port.
func serveGuest(ctx context.Context, a *guestservice.Service) {
	a.Run(ctx, func() (io.ReadWriteCloser, error) { return transport.OpenPort(transport.WindowsPort) }, retryEvery)
}
