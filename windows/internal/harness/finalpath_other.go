//go:build !windows

package harness

import "path/filepath"

// finalPath is path with links followed.
func finalPath(path string) (string, error) { return filepath.EvalSymlinks(path) }
