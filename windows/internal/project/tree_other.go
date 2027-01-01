//go:build !windows

package project

import "os/exec"

func runTree(cmd *exec.Cmd) error { return cmd.Run() }
