package main

import (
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
