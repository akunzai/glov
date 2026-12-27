//go:build !linux

package main

import (
	"fmt"
	"os"
)

// runPeer: only an isolated Linux VM can be given a peer.
func runPeer([]string) int {
	fmt.Fprintln(os.Stderr, "glov-peer: runs in isolated Linux VMs only")
	return 1
}
