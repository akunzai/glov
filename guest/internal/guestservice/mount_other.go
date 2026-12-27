//go:build !linux

package guestservice

import "github.com/akunzai/glov/guest/proto"

func registerMounts(*proto.Server) {}
