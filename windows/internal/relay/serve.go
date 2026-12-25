package relay

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/rpc"
)

// Host is the side of a relay that has the glovd.
type Host struct {
	Version string
	// Dial connects to the glovd that runs, starting none. Its error may be a
	// *proto.Error with CodeNotRunning.
	Dial func(context.Context) (*rpc.Client, error)
}

// Serve is glov relay on a Windows PC: it answers the client on in and out
// from the PC's glovd until in or the glovd ends, without waiting for answers
// under way. The caller has to exit then, which ends the reading of in.
func Serve(ctx context.Context, in io.Reader, out io.Writer, h Host) error {
	r := bufio.NewReaderSize(in, 64<<10)
	line, err := readLine(r, maxNoise)
	if errors.Is(err, io.EOF) && len(line) == 0 {
		return nil
	}
	var first request
	var opened open
	if err != nil || json.Unmarshal(line, &first) != nil || first.Method != methodOpen || json.Unmarshal(first.Params, &opened) != nil {
		return errors.New("glov relay is for glov --remote, which begins with " + methodOpen)
	}
	hello := Hello{Protocol: Protocol, Version: h.Version, OS: Windows}
	if opened.Protocol != Protocol { // which the client tells its user
		return writeHello(out, hello)
	}
	var c *rpc.Client
	var info api.Info
	switch {
	case opened.Home != "":
		err = proto.Errorf(proto.CodeInvalidParams, "a Windows PC has one glovd per user: leave out --remote-home")
	default:
		if c, err = h.Dial(ctx); err == nil {
			defer c.Close()
			// A glovd that hangs must not leave relays behind.
			callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err = c.Call(callCtx, api.MethodInfo, nil, &info)
			cancel()
		}
	}
	if err != nil {
		e := canonicalError(err)
		hello.Error = &HelloError{e.Code, e.Message}
		return writeHello(out, hello)
	}
	hello.InstanceID = info.InstanceID
	if err := writeHello(out, hello); err != nil {
		return err
	}

	s := &server{glovd: c, out: out}
	ended := make(chan error, 1)
	go func() { ended <- s.readRequests(ctx, r) }()
	select {
	case err := <-ended:
		return err
	case <-c.Done():
		return errors.New("glovd ended")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func writeHello(out io.Writer, h Hello) error {
	b, err := json.Marshal(h)
	if err == nil {
		_, err = fmt.Fprintf(out, "%s%s\n", marker, b)
	}
	return err
}

type server struct {
	glovd *rpc.Client
	mu    sync.Mutex // held while writing a line
	out   io.Writer
}

func (s *server) readRequests(ctx context.Context, r *bufio.Reader) error {
	for {
		line, err := readLine(r, maxRequest)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		var req request
		if err := json.Unmarshal(line, &req); err != nil || req.JSONRPC != "2.0" || req.Method == "" || len(req.ID) == 0 {
			s.answer(jsontext.Value("null"), nil, proto.Errorf(proto.CodeInvalidRequest, "invalid request"))
			continue
		}
		// So that a large picture holds up no input.
		go func() {
			res, err := s.call(ctx, req)
			if errors.Is(err, rpc.ErrClosed) {
				return // Serve ends the relay, which tells the client more than an error would
			}
			if err != nil {
				s.answer(req.ID, nil, canonicalError(err))
				return
			}
			s.answer(req.ID, res, nil)
		}()
	}
}

func (s *server) call(ctx context.Context, req request) (res any, err error) {
	if !methods[req.Method] {
		return nil, proto.Errorf(proto.CodeNoMethod, "glov relay does not pass on %s", req.Method)
	}
	var params any
	if len(req.Params) > 0 {
		params = req.Params
	}
	switch req.Method {
	case api.MethodVMList:
		var vms []api.VMInfo
		err := s.glovd.Call(ctx, req.Method, nil, &vms)
		l := list{VMs: make([]api.VMInfo, len(vms))}
		for i, vm := range vms {
			l.VMs[i] = canonicalVM(vm)
		}
		return l, err
	case api.MethodVMStatus:
		var vm api.VMInfo
		err := s.glovd.Call(ctx, req.Method, params, &vm)
		return canonicalVM(vm), err
	}
	var raw jsontext.Value
	err = s.glovd.Call(ctx, req.Method, params, &raw)
	return raw, err
}

// list is vm.list's result.
type list struct {
	VMs []api.VMInfo `json:"vms"`
}

// canonicalVM is what both editions tell of a VM.
func canonicalVM(vm api.VMInfo) api.VMInfo {
	return api.VMInfo{Name: vm.Name, State: vm.State, OS: vm.OS, InstallFailure: vm.InstallFailure, Engine: vm.Engine, ScreenFits: vm.ScreenFits, GuestService: vm.GuestService}
}

// canonicalError is err with the code the macOS glovd gives it.
func canonicalError(err error) *proto.Error {
	e := *proto.FromOS(err)
	switch e.Code {
	case proto.CodeOS, proto.CodeNotFound, proto.CodePermission:
		e.Code = codeFailed
	case proto.CodeNoUser:
		e.Code = codeNoUser
	}
	return &e
}

// answer writes a response. If it cannot, the client is gone, and in ends.
func (s *server) answer(id jsontext.Value, result any, failure *proto.Error) {
	body, err := json.Marshal(struct {
		JSONRPC string         `json:"jsonrpc"`
		ID      jsontext.Value `json:"id"`
		Result  any            `json:"result,omitzero"`
		Error   *proto.Error   `json:"error,omitzero"`
	}{"2.0", id, result, failure})
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out.Write(append(body, '\n'))
}
