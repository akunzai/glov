package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"

	"github.com/akunzai/glov/guest/internal/hostmount"
)

const mountCommand = hostmount.Command

// runMount is mount-share [--ro] <name> <path>, a mounted share's unit.
func runMount(args []string) error {
	ro := len(args) > 0 && args[0] == "--ro"
	if ro {
		args = args[1:]
	}
	if len(args) != 2 {
		return errors.New("usage: glov-guest " + mountCommand + " [--ro] <name> <path>")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return hostmount.Run(ctx, args[0], args[1], ro)
}

// removeMounts ends every mounted share.
func removeMounts() error {
	_, err := hostmount.NewUnits("").Sync(hostmount.SyncParams{})
	return err
}
