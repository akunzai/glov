package daemon

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image"
	"net"
	"reflect"
	"strings"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/display"
	"github.com/akunzai/glov/windows/internal/store"
	"github.com/akunzai/glov/windows/internal/vmrun"
)

// displayMethods registers the screen and input methods. All are async: they
// wait for the guest's screen, or for another caller's input.
func (d *Daemon) displayMethods(ctx context.Context, caller string, s *proto.Server) {
	handleDisplay(s, api.MethodScreenshot, func(p api.ScreenshotParams) (res api.Screenshot, err error) {
		width := display.DefaultWidth
		if p.MaxWidth != nil {
			width = *p.MaxWidth
		}
		err = d.onDisplay(caller, p.VM, func(v *display.Display) error {
			shot, err := v.Screenshot(ctx, width, (*display.Rect)(p.Region))
			res = api.Screenshot{PNG: shot.PNG, Width: shot.Size.X, Height: shot.Size.Y, FrameWidth: shot.Frame.X, FrameHeight: shot.Frame.Y}
			return err
		})
		return res, err
	})
	handleDisplay(s, api.MethodClick, func(p api.ClickParams) (api.Done, error) {
		count := 1
		if p.Count != nil {
			count = *p.Count
		}
		return api.Done{OK: true}, d.onDisplay(caller, p.VM, func(v *display.Display) error { return v.Click(ctx, p.X, p.Y, p.Button, count) })
	})
	handleDisplay(s, api.MethodMove, func(p api.ClickParams) (api.Done, error) {
		return api.Done{OK: true}, d.onDisplay(caller, p.VM, func(v *display.Display) error { return v.Move(ctx, p.X, p.Y) })
	})
	handleDisplay(s, api.MethodDrag, func(p api.DragParams) (api.Done, error) {
		return api.Done{OK: true}, d.onDisplay(caller, p.VM, func(v *display.Display) error {
			return v.Drag(ctx, image.Pt(p.FromX, p.FromY), image.Pt(p.ToX, p.ToY), p.Button)
		})
	})
	handleDisplay(s, api.MethodType, func(p api.TypeParams) (api.Done, error) {
		return api.Done{OK: true}, d.onDisplay(caller, p.VM, func(v *display.Display) error { return v.Type(ctx, p.Text) })
	})
	handleDisplay(s, api.MethodKey, func(p api.KeyParams) (api.Done, error) {
		return api.Done{OK: true}, d.onDisplay(caller, p.VM, func(v *display.Display) error { return v.Key(ctx, p.Key) })
	})
	handleDisplay(s, api.MethodScroll, func(p api.ScrollParams) (api.Done, error) {
		return api.Done{OK: true}, d.onDisplay(caller, p.VM, func(v *display.Display) error { return v.Scroll(ctx, p.X, p.Y, p.DX, p.DY) })
	})
}

// handleDisplay registers fn as an async method that refuses params without
// one it requires, in the macOS daemon's words: taken as 0, a missing
// coordinate would click in the screen's corner.
func handleDisplay[P, R any](s *proto.Server, method string, fn func(P) (R, error)) {
	s.HandleAsync(method, func(raw jsontext.Value) (res R, err error) {
		if len(raw) == 0 {
			raw = jsontext.Value("{}")
		}
		if err := required(raw, reflect.TypeFor[P]()); err != nil {
			return res, err
		}
		var p P
		if err := json.Unmarshal(raw, &p); err != nil {
			return res, proto.Errorf(proto.CodeInvalidParams, "invalid params: %v", err)
		}
		return fn(p)
	})
}

// required checks that the JSON object raw has each field of the struct t, or
// t points to, that is not marked omitzero, and so on in those it has.
func required(raw jsontext.Value, t reflect.Type) error {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	var have map[string]jsontext.Value
	if err := json.Unmarshal(raw, &have); err != nil {
		return proto.Errorf(proto.CodeInvalidParams, "invalid params: %v", err)
	}
	for f := range t.Fields() {
		name, options, _ := strings.Cut(f.Tag.Get("json"), ",")
		v, ok := have[name]
		if !ok || v.Kind() == 'n' {
			if options == "omitzero" {
				continue
			}
			return proto.Errorf(proto.CodeInvalidParams, "missing parameter '%s'", name)
		}
		if err := required(v, f.Type); err != nil {
			return err
		}
	}
	return nil
}

// onDisplay calls f with the display of caller's VM ref, which has to run and
// to run Windows, and words what goes wrong.
func (d *Daemon) onDisplay(caller, ref string, f func(*display.Display) error) error {
	r, err := d.load(caller, ref)
	if err != nil {
		return err
	}
	if r.OS != api.Windows {
		return proto.Errorf(proto.CodeInvalidParams, "VM %s runs Linux and has no screen: see its console with glov vm console %s, and run commands with glov exec", r.Name, r.Name)
	}
	if !d.VMs.Running(r.ID) {
		return guestErr(r, vmrun.ErrNotRunning)
	}
	return displayErr(r, f(d.displays.Of(r.ID, func(ctx context.Context) (net.Conn, error) { return d.VMs.DialDisplay(ctx, r.ID) })))
}

func displayErr(r store.Record, err error) error {
	if err == nil {
		return nil
	}
	restart := fmt.Sprintf("glov vm stop %s, then glov vm start %s", r.Name, r.Name)
	switch {
	case errors.Is(err, vmrun.ErrNoDisplay):
		return fmt.Errorf("VM %s was started without a display, by an older glov-broker: %s; if this repeats, glov host install-broker from an elevated shell, then the same again", r.Name, restart)
	case errors.Is(err, display.ErrHungUp):
		return fmt.Errorf("VM %s: %w, as it does without a fitting certificate on this host: starting the VM makes one (%s)", r.Name, err, restart)
	}
	return guestErr(r, err)
}
