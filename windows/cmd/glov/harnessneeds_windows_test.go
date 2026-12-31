package main

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/akunzai/glov/windows/internal/api"
)

func TestDescribeHarnessesKnowsTheVMsGrants(t *testing.T) {
	granted := []string{}
	f := &fakeGlovd{params: map[string]string{}, handlers: map[string]func(string) (any, error){
		api.MethodSecretList: func(string) (any, error) {
			return api.Secrets{Secrets: []api.Secret{{Name: "openai"}}}, nil
		},
		api.MethodSecretGrants: func(string) (any, error) { return api.SecretGrants{VM: "box", Names: granted}, nil },
	}}
	if got := describeHarnesses(t.Context(), f, "box", []string{"codex"}); !strings.Contains(got, "is defined, not granted: glov secret grant box openai\n") {
		t.Errorf("without a grant: %q", got)
	}
	granted = []string{"openai"}
	if got := describeHarnesses(t.Context(), f, "box", []string{"codex"}); !strings.HasSuffix(got, " is granted\n") {
		t.Errorf("with a grant: %q", got)
	}
}

// A call that Ctrl+C interrupts may still reach glovd, so the hosts it
// allows are taken away then too.
func TestInstallHostsAreTakenAwayWhenInterrupted(t *testing.T) {
	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	var calls []string
	f := &fakeGlovd{params: map[string]string{}, handlers: map[string]func(string) (any, error){
		api.MethodEgressAllow: func(string) (any, error) {
			interrupt()
			calls = append(calls, "allow")
			return api.Egress{}, nil
		},
		api.MethodEgressRemove: func(string) (any, error) {
			calls = append(calls, "remove")
			return api.Egress{}, nil
		},
	}}
	// As rpc.Client does, a cancelled call returns without glovd's answer.
	err := withInstallHosts(ctx, cancelled{f}, "box", []string{"a.example"}, func() error {
		calls = append(calls, "install")
		return nil
	})
	if err != exitCode(130) || !slices.Equal(calls, []string{"allow", "remove"}) {
		t.Errorf("err = %v, calls = %q", err, calls)
	}
}

type cancelled struct{ caller }

func (c cancelled) Call(ctx context.Context, method string, params, result any) error {
	err := c.caller.Call(ctx, method, params, result)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
