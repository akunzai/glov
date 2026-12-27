package daemon

import (
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/share"
)

// mountGuest is the test guest's side of vmrun.MountPort.
func mountGuest(t *testing.T, f *fakeRunner) func(hello string) net.Conn {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go f.started[len(f.started)-1].Mounts(l)
	return func(hello string) net.Conn {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.SetDeadline(time.Now().Add(10 * time.Second))
		io.WriteString(c, hello)
		return c
	}
}

func ended(c net.Conn) bool {
	_, err := io.Copy(io.Discard, c)
	e, ok := errors.AsType[net.Error](err)
	return !ok || !e.Timeout()
}

func TestAMountedShare(t *testing.T) {
	served := make(chan share.Share, 1)
	f, call := lifecycle(t, func(d *Daemon) {
		d.ServeMount = func(c io.ReadWriteCloser, s share.Share, uid uint32) error {
			if uid != 1500 {
				t.Error("uid", uid)
			}
			served <- s
			io.WriteString(c, "served")
			_, err := io.Copy(io.Discard, c)
			return err
		}
	})
	if err := call(api.MethodVMStart, api.VMParams{VM: "dev"}, nil); err != nil {
		t.Fatal(err)
	}
	dial := mountGuest(t, f)
	add := func(s share.Share) (info api.ShareInfo, err error) {
		err = call(api.MethodShareAdd, api.ShareAddParams{VM: "dev", Share: s}, &info)
		return info, err
	}
	if _, err := add(share.Share{Name: "copy", HostPath: `C:\copy`}); err != nil || len(f.mounts) != 0 {
		t.Fatal("a share without --mount", err, f.mounts)
	}
	connected := make(chan net.Conn, 1)
	go func() { // the guest connects a moment after it answered mount.sync
		for asked := false; !asked; time.Sleep(200 * time.Millisecond) {
			f.mu.Lock()
			asked = len(f.mounts) > 0
			f.mu.Unlock()
		}
		connected <- dial("glov-mount 1 1500 notes\n")
	}()
	info, err := add(share.Share{Name: "notes", HostPath: `C:\notes`, Mode: share.RO, Mount: true})
	if err != nil || info.MountState != api.Mounted {
		t.Fatalf("share.add = %+v, %v", info, err)
	}
	if b, _ := json.Marshal(f.mounts); string(b) != `[{"shares":[{"name":"notes","path":"/mnt/c/notes","readOnly":true}]}]` {
		t.Errorf("the guest got %s", b)
	}

	c := <-connected
	if b := make([]byte, 6); true {
		if _, err := io.ReadFull(c, b); err != nil {
			t.Fatal(err)
		}
	}
	if s := <-served; s.HostPath != `C:\notes` || s.Mode != share.RO {
		t.Errorf("served %+v", s)
	}
	state := func() string {
		t.Helper()
		var list []api.ShareInfo
		if err := call(api.MethodShareList, api.VMParams{VM: "dev"}, &list); err != nil {
			t.Fatal(err)
		}
		return list[len(list)-1].MountState
	}
	if s := state(); s != api.Mounted {
		t.Error("state", s)
	}
	for _, hello := range []string{"glov-mount 1 1500 copy\n", "glov-mount 1 1500 nope\n", "glov-mount 1 1500 ../notes\n", "glov-mount 2 1500 notes\n",
		"glov-mount 1 -1 notes\n", "GET / HTTP/1.1\n", strings.Repeat("a", 200)} {
		if !ended(dial(hello)) {
			t.Errorf("%q was not cut off", hello)
		}
	}
	// A new connection takes the place of the last.
	again := dial("glov-mount 1 1500 notes\n")
	if !ended(c) {
		t.Error("the older connection stays")
	}
	<-served
	if err := call(api.MethodShareSyncBegin, api.ShareSyncBeginParams{VM: "dev", Name: "notes"}, nil); err == nil || !strings.Contains(err.Error(), "nothing to sync") {
		t.Error("sync", err)
	}
	if err := call(api.MethodShareRemove, api.ShareParams{VM: "dev", Name: "notes"}, nil); err != nil {
		t.Fatal(err)
	}
	if !ended(again) || !ended(dial("glov-mount 1 1500 notes\n")) {
		t.Error("a removed share is still served")
	}
	if b, _ := json.Marshal(f.mounts[len(f.mounts)-1]); string(b) != `{"shares":[]}` {
		t.Errorf("the guest got %s", b)
	}
}

func TestAShareTheGuestCannotMountSaysWhy(t *testing.T) {
	f, call := lifecycle(t, func(d *Daemon) {
		d.ServeMount = func(c io.ReadWriteCloser, _ share.Share, _ uint32) error {
			_, err := io.Copy(io.Discard, c)
			return err
		}
	})
	if err := call(api.MethodVMStart, api.VMParams{VM: "dev"}, nil); err != nil {
		t.Fatal(err)
	}
	add := func(name string) api.ShareInfo {
		t.Helper()
		var info api.ShareInfo
		if err := call(api.MethodShareAdd, api.ShareAddParams{VM: "dev", Share: share.Share{Name: name, HostPath: `C:\` + name, Mount: true}}, &info); err != nil {
			t.Fatal(err)
		}
		return info
	}
	// A Guest Service that is still starting is no reason to give up.
	f.mountFail = errors.New("the Guest Service is not ready yet")
	dial := mountGuest(t, f)
	go func() {
		for asked := false; !asked; time.Sleep(200 * time.Millisecond) {
			f.mu.Lock()
			asked = len(f.mounts) > 0
			f.mu.Unlock()
		}
		dial("glov-mount 1 1500 early\n")
	}()
	if i := add("early"); i.MountState != api.Mounted {
		t.Errorf("%+v", i)
	}
	f.mountFail = nil
	f.mountProblems = `{"problems":{"a":"no FUSE"}}`
	if i := add("a"); i.MountState != api.MountFailed || i.MountProblem != "no FUSE" {
		t.Errorf("%+v", i)
	}
	f.mountFail = proto.Errorf(proto.CodeNoMethod, "unknown method")
	if i := add("b"); i.MountState != api.MountFailed || !strings.Contains(i.MountProblem, "glov vm guest update dev") {
		t.Errorf("%+v", i)
	}
}
