package main

import (
	"errors"
	"testing"

	"github.com/akunzai/glov/windows/internal/api"
)

func TestViewable(t *testing.T) {
	missing := errors.New("no VM named dev")
	for _, c := range []struct {
		vm         api.VMInfo
		err        error
		name, want string
	}{
		{vm: api.VMInfo{Name: "win", OS: api.Windows, State: "running"}, name: "win"},
		{vm: api.VMInfo{Name: "win", OS: api.Windows, State: "stopped"}, name: "win"}, // the window waits for it
		{vm: api.VMInfo{Name: "dev", State: "running"}, want: "VM dev runs Linux and has no screen: see its console with glov vm console dev"},
		{err: missing, want: missing.Error()},
	} {
		f := &fakeGlovd{params: map[string]string{}, handlers: map[string]func(string) (any, error){
			api.MethodVMStatus: func(string) (any, error) { return c.vm, c.err },
		}}
		vm, err := viewable(t.Context(), f, "ref")
		if err == nil && vm.Name != c.name || c.want == "" && err != nil || c.want != "" && (err == nil || err.Error() != c.want) {
			t.Errorf("%+v: %q, %v", c.vm, vm.Name, err)
		}
	}
}
