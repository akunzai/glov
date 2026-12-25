package main

import (
	"context"
	"io"
	"log/slog"
	"time"

	"github.com/akunzai/glov/guest/internal/guestservice"
	"github.com/akunzai/glov/guest/internal/transport"
)

// serveGuest talks over the virtio-serial port the host exposes, or listens
// on hv_sock where the host is a Windows PC, which connects to the guest.
func serveGuest(ctx context.Context, a *guestservice.Service) {
	if !transport.OnHyperV() {
		a.Run(ctx, func() (io.ReadWriteCloser, error) { return transport.OpenPort(transport.WindowsPort) }, retryEvery)
		return
	}
	var lastErr string
	for {
		l, err := transport.ListenHvsock(transport.VsockPort)
		if err == nil {
			slog.Info("listening", "hvsockPort", transport.VsockPort)
			a.RunListener(ctx, l, retryEvery)
			return
		}
		if msg := err.Error(); msg != lastErr {
			slog.Info("hv_sock not available", "err", msg)
			lastErr = msg
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryEvery):
		}
	}
}
