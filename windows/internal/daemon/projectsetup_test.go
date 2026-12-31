package daemon

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/share"
	"github.com/akunzai/glov/windows/internal/store"
)

func TestAProjectVMIsCreatedWithItsSharesAndPendingSteps(t *testing.T) {
	st := store.Store{Root: t.TempDir()}
	cr := &creator{st: st}
	addr, me := serve(t, cr.daemon(testOwner))
	c, err := dial(t, addr, me)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	pr := &api.Project{Path: t.TempDir(), Sync: api.SyncLive, Pending: []string{"secrets:claude", "remotes"}}
	app := share.Share{Name: "project", HostPath: `C:\src\app`, Mode: share.Live}
	git := share.Share{Name: "project-git", HostPath: `C:\src\main\.git`, Mode: share.Live, GitDirs: []string{""}}
	for name, p := range map[string]api.CreateParams{
		"overlapping shares":   {Project: pr, Shares: []share.Share{app, {Name: "project-git", HostPath: `C:\src\app\.git`, Mode: share.Live}}},
		"a drive root":         {Project: pr, Shares: []share.Share{{Name: "project", HostPath: `C:\`}}},
		"shares of no project": {Shares: []share.Share{app}},
		"another storage":      {Project: pr, Shares: []share.Share{app}, Storage: `E:\vms`},
		"a Windows VM":         {OS: api.Windows, Shares: []share.Share{app}},
	} {
		p.VM = "app"
		err := c.Call(t.Context(), api.MethodVMCreate, p, nil)
		if e, ok := errors.AsType[*proto.Error](err); !ok || e.Code != proto.CodeInvalidParams {
			t.Errorf("%s: %v, want invalid params", name, err)
		}
	}
	if cr.distro != "" {
		t.Error("a base image was prepared for a VM refused for its shares")
	}

	p := api.CreateParams{VM: "app", Project: pr, Shares: []share.Share{app, git}}
	var info api.VMInfo
	if err := c.Call(t.Context(), api.MethodVMCreate, p, &info); err != nil {
		t.Fatal(err)
	}
	r, err := st.Load(testOwner, "app")
	if err != nil || !reflect.DeepEqual(r.Shares, p.Shares) || !reflect.DeepEqual(r.Project, pr) || !reflect.DeepEqual(info.Project, pr) {
		t.Fatalf("record %+v, info %+v, %v", r, info, err)
	}

	change := func(add, done, want []string) {
		t.Helper()
		if err := c.Call(t.Context(), api.MethodVMProjectSetup, api.ProjectSetupParams{VM: "app", Add: add, Done: done}, nil); err != nil {
			t.Fatal(err)
		}
		if r, _ := st.Load(testOwner, "app"); !slices.Equal(r.Project.Pending, want) {
			t.Errorf("pending %q, want %q", r.Project.Pending, want)
		}
	}
	change(nil, []string{"secrets:claude"}, []string{"remotes"})
	change(nil, []string{"secrets:claude"}, []string{"remotes"})
	change([]string{"secrets:codex", "remotes"}, nil, []string{"remotes", "secrets:codex"})
	change(nil, []string{"remotes", "secrets:codex"}, nil)

	if err := c.Call(t.Context(), api.MethodVMCreate, api.CreateParams{VM: "plain"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(t.Context(), api.MethodVMProjectSetup, api.ProjectSetupParams{VM: "plain", Add: []string{"remotes"}}, nil); err == nil {
		t.Error("a VM of no project took a setup step")
	}
}
