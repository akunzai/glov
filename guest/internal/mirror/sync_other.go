//go:build !linux

package mirror

import "os"

// syncRoot does nothing: only Linux guests have live shares.
func syncRoot(*os.Root) error { return nil }
