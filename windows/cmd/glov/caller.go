package main

import (
	"context"
	"errors"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
)

// caller is glovd's control connection (*rpc.Client).
type caller interface {
	Call(ctx context.Context, method string, params, result any) error
}

// call shows a glovd error by its message alone, as macOS glov does.
func call(ctx context.Context, c caller, method string, params, result any) error {
	err := c.Call(ctx, method, params, result)
	if pe, ok := errors.AsType[*proto.Error](err); ok {
		return errors.New(pe.Message)
	}
	return err
}

func secretList(ctx context.Context, c caller) ([]api.Secret, error) {
	var r api.Secrets
	err := call(ctx, c, api.MethodSecretList, struct{}{}, &r)
	return r.Secrets, err
}
