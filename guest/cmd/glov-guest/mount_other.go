//go:build !linux

package main

import "errors"

const mountCommand = "mount-share"

func runMount([]string) error { return errors.ErrUnsupported }
