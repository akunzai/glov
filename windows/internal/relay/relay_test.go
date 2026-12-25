package relay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/rpc"
)

// examples is testdata/messages.json.
type examples struct {
	Open []struct {
		Home string
		Line jsontext.Value
	}
	Hello []struct {
		Line, Version, OS, InstanceID string
		Protocol, Error               int
	}
	NotHello []string
	Requests []struct {
		Method string
		Params jsontext.Value
	}
	Refused []string
	Results map[string]jsontext.Value
	Errors  map[string]int
	Clean   []struct{ Text, Want string }
}

func readExamples(t *testing.T) (e examples) {
	t.Helper()
	b, err := os.ReadFile("testdata/messages.json")
	if err == nil {
		err = json.Unmarshal(b, &e, json.MatchCaseInsensitiveNames(true))
	}
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func sameJSON(t *testing.T, what string, got, want []byte) {
	t.Helper()
	var g, w any
	if err := errors.Join(json.Unmarshal(got, &g), json.Unmarshal(want, &w)); err != nil || !reflect.DeepEqual(g, w) {
		t.Errorf("%s: got %s, want %s (%v)", what, got, want, err)
	}
}

func TestExamplesOfTheClient(t *testing.T) {
	e := readExamples(t)
	for _, o := range e.Open {
		var sent bytes.Buffer
		if _, err := greet(&sent, bufio.NewReader(strings.NewReader("")), o.Home); !errors.Is(err, io.EOF) {
			t.Error(err)
		}
		sameJSON(t, "open", sent.Bytes(), o.Line)
	}
	for _, h := range e.Hello {
		got, ok := parseHello([]byte(h.Line))
		code := 0
		if got.Error != nil {
			code = got.Error.Code
		}
		if !ok || got.Protocol != h.Protocol || got.Version != h.Version || got.OS != h.OS || got.InstanceID != h.InstanceID || code != h.Error {
			t.Errorf("%s: %+v, %v", h.Line, got, ok)
		}
	}
	for _, line := range e.NotHello {
		if h, ok := parseHello([]byte(line)); ok {
			t.Errorf("%q is taken for a hello: %+v", line, h)
		}
	}
	for _, c := range e.Clean {
		if got := Clean(c.Text); got != c.Want {
			t.Errorf("Clean(%q) = %q, want %q", c.Text, got, c.Want)
		}
	}
	types := map[string]any{
		api.MethodVMStatus: &api.VMParams{}, api.MethodScreenshot: &api.ScreenshotParams{}, api.MethodScreenFit: &api.ScreenFitParams{},
		api.MethodClick: &api.ClickParams{}, api.MethodMove: &api.ClickParams{}, api.MethodDrag: &api.DragParams{},
		api.MethodScroll: &api.ScrollParams{}, api.MethodType: &api.TypeParams{}, api.MethodKey: &api.KeyParams{},
	}
	for _, r := range e.Requests {
		if !methods[r.Method] {
			t.Errorf("%s is not passed on", r.Method)
		}
		if p := types[r.Method]; p != nil {
			if err := json.Unmarshal(r.Params, p, json.RejectUnknownMembers(true)); err != nil {
				t.Errorf("%s: %v", r.Method, err)
			}
			got, _ := json.Marshal(p)
			sameJSON(t, r.Method, got, r.Params)
		}
	}
	if len(e.Requests) != len(methods) {
		t.Errorf("%d example requests for %d methods", len(e.Requests), len(methods))
	}
	for name, code := range map[string]int{"failed": codeFailed, "noUser": codeNoUser, "staleInput": api.CodeStaleInput, "notRunning": CodeNotRunning, "methodNotFound": proto.CodeNoMethod, "invalidParams": proto.CodeInvalidParams} {
		if e.Errors[name] != code {
			t.Errorf("error %s is %d in the examples, %d here", name, e.Errors[name], code)
		}
	}
}

// glovd is a Windows glovd as a relay sees it, with the VMs of the examples.
type glovd struct {
	results map[string]jsontext.Value
	info    api.Info
	mu      sync.Mutex
	got     []string
	// hold, if not nil, holds up screenshots until it is closed.
	hold  chan struct{}
	conns []net.Conn
}

func (g *glovd) dial(context.Context) (*rpc.Client, error) {
	near, far := net.Pipe()
	s := proto.NewServer()
	s.Handle(api.MethodInfo, func(struct{}) (api.Info, error) { return g.info, nil })
	s.Handle(api.MethodVMList, func(struct{}) (vms []api.VMInfo, err error) {
		var l list
		err = json.Unmarshal(g.results[api.MethodVMList], &l)
		l.VMs[0].Project = &api.Project{Path: `C:\src`} // of no use to a client
		return l.VMs, err
	})
	s.Handle(api.MethodVMStatus, func(p api.VMParams) (vm api.VMInfo, err error) {
		if p.VM != "win" {
			return vm, proto.Errorf(proto.CodeNotFound, "no VM named %s", p.VM)
		}
		return vm, json.Unmarshal(g.results[api.MethodVMStatus], &vm)
	})
	s.HandleAsync(api.MethodScreenshot, func(api.ScreenshotParams) (jsontext.Value, error) {
		if g.hold != nil {
			<-g.hold
		}
		return g.results[api.MethodScreenshot], nil
	})
	s.HandleAsync(api.MethodScreenFit, func(api.ScreenFitParams) (jsontext.Value, error) { return g.results[api.MethodScreenFit], nil })
	for m := range methods {
		if strings.HasPrefix(m, "input.") {
			s.HandleAsync(m, func(p jsontext.Value) (api.Done, error) {
				if strings.Contains(string(p), "stale") {
					return api.Done{}, proto.Errorf(api.CodeStaleInput, "restarted")
				}
				g.mu.Lock()
				defer g.mu.Unlock()
				g.got = append(g.got, m+" "+string(p))
				return api.Done{OK: true}, nil
			})
		}
	}
	g.conns = append(g.conns, far)
	go s.Serve(context.Background(), proto.NewConnMax(far, api.MaxFrame))
	return rpc.NewMax(near, nil, api.MaxFrame), nil
}

// serve runs Serve and returns its ends and, once it is over, its error.
func serve(t *testing.T, h Host) (in io.WriteCloser, out *bufio.Reader, ended chan error) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ended = make(chan error, 1)
	go func() {
		err := Serve(context.Background(), inR, outW, h)
		outW.Close()
		ended <- err
	}()
	t.Cleanup(func() { inW.Close(); outR.Close() })
	return inW, bufio.NewReader(outR), ended
}

type answer struct {
	JSONRPC string
	ID      int
	Result  jsontext.Value
	Error   *proto.Error
}

func TestExamplesOfTheRelay(t *testing.T) {
	e := readExamples(t)
	g := &glovd{results: e.Results, info: api.Info{ProtocolVersion: api.ProtocolVersion, InstanceID: "i1"}}
	in, out, ended := serve(t, Host{Version: "0.8.0", Dial: g.dial})
	fmt.Fprintf(in, "%s\n", e.Open[0].Line)
	line, err := out.ReadBytes('\n')
	if h, ok := parseHello(line); err != nil || !ok || h != (Hello{Protocol: 1, Version: "0.8.0", OS: Windows, InstanceID: "i1"}) || !bytes.HasPrefix(line, []byte(marker)) {
		t.Fatalf("%s, %v", line, err)
	}
	ask := func(method string, params jsontext.Value) (a answer) {
		t.Helper()
		b, _ := json.Marshal(request{JSONRPC: "2.0", ID: jsontext.Value("5"), Method: method, Params: params})
		fmt.Fprintf(in, "%s\n", b)
		line, err := out.ReadBytes('\n')
		if err == nil {
			err = json.Unmarshal(line, &a, json.MatchCaseInsensitiveNames(true))
		}
		if err != nil || a.JSONRPC != "2.0" || a.ID != 5 {
			t.Fatalf("%s: %s, %v", method, line, err)
		}
		return a
	}
	for _, r := range e.Requests {
		a := ask(r.Method, r.Params)
		if a.Error != nil {
			t.Errorf("%s: %v", r.Method, a.Error)
		} else if want := e.Results[r.Method]; want != nil {
			sameJSON(t, r.Method, a.Result, want)
		} else {
			method, params, _ := strings.Cut(g.got[len(g.got)-1], " ")
			if method != r.Method {
				t.Errorf("%s arrived as %s", r.Method, method)
			}
			sameJSON(t, r.Method, []byte(params), r.Params)
		}
	}
	for _, method := range e.Refused {
		if a := ask(method, nil); a.Error == nil || a.Error.Code != proto.CodeNoMethod {
			t.Errorf("%s: %+v", method, a)
		}
	}
	if a := ask(api.MethodVMStatus, jsontext.Value(`{"vm":"nope"}`)); a.Error == nil || a.Error.Code != codeFailed || a.Error.Message != "no VM named nope" {
		t.Errorf("%+v", a.Error)
	}
	if a := ask(api.MethodKey, jsontext.Value(`{"vm":"win","key":"stale"}`)); a.Error == nil || a.Error.Code != api.CodeStaleInput {
		t.Errorf("%+v", a.Error)
	}
	in.Close()
	if err := <-ended; err != nil {
		t.Error(err)
	}
}

func TestServeAnswersInputWhileAPictureIsUnderWay(t *testing.T) {
	g := &glovd{results: readExamples(t).Results, hold: make(chan struct{})}
	in, out, _ := serve(t, Host{Dial: g.dial})
	fmt.Fprint(in, `{"jsonrpc":"2.0","method":"relay.open","params":{"protocol":1}}`+"\n"+
		`{"jsonrpc":"2.0","id":1,"method":"screen.screenshot","params":{"vm":"win"}}`+"\n"+
		`{"jsonrpc":"2.0","id":2,"method":"input.key","params":{"vm":"win","key":"a"}}`+"\n")
	out.ReadBytes('\n')
	if line, _ := out.ReadString('\n'); !strings.Contains(line, `"id":2`) {
		t.Errorf("first came %s", line)
	}
	close(g.hold)
	if line, _ := out.ReadString('\n'); !strings.Contains(line, `"id":1`) {
		t.Errorf("then came %s", line)
	}
}

func TestServeRefuses(t *testing.T) {
	g := &glovd{}
	down := func(context.Context) (*rpc.Client, error) { return nil, proto.Errorf(CodeNotRunning, "off") }
	for _, c := range []struct {
		first string
		dial  func(context.Context) (*rpc.Client, error)
		code  int // of the hello's error
		none  bool
		dials int
	}{
		{first: `{"method":"relay.open","params":{"protocol":1}}`, dial: down, code: CodeNotRunning},
		{first: `{"method":"relay.open","params":{"protocol":1,"home":"/x"}}`, dial: g.dial, code: proto.CodeInvalidParams},
		{first: `{"method":"relay.open","params":{"protocol":9}}`, dial: g.dial},
		{first: `{"method":"vm.list"}`, dial: g.dial, none: true},
		{first: strings.Repeat("x", maxNoise+2), dial: g.dial, none: true},
	} {
		in, out, ended := serve(t, Host{Dial: c.dial})
		go fmt.Fprintln(in, c.first)
		line, _ := out.ReadBytes('\n')
		h, ok := parseHello(line)
		code := 0
		if h.Error != nil {
			code = h.Error.Code
		}
		if ok == c.none || code != c.code {
			t.Errorf("%.80s: %s", c.first, line)
		}
		if err := <-ended; (err != nil) != c.none {
			t.Errorf("%.80s: %v", c.first, err)
		}
	}
	if len(g.conns) != 0 {
		t.Errorf("glovd was dialled %d times", len(g.conns))
	}
}

func TestServeEndsWithGlovd(t *testing.T) {
	g := &glovd{hold: make(chan struct{})}
	defer close(g.hold)
	in, out, ended := serve(t, Host{Dial: g.dial})
	fmt.Fprint(in, `{"method":"relay.open","params":{"protocol":1}}`+"\n"+
		`{"jsonrpc":"2.0","id":1,"method":"screen.screenshot","params":{"vm":"win"}}`+"\n"+
		`{"jsonrpc":"2.0","id":2,"method":"input.key","params":{"vm":"win","key":"a"}}`+"\n")
	out.ReadBytes('\n')
	out.ReadBytes('\n')
	g.conns[0].Close()
	if line, err := out.ReadString('\n'); err == nil {
		t.Errorf("the relay answered for glovd: %s", line)
	}
	if err := <-ended; err == nil {
		t.Error("Serve ended without an error")
	}
}

// The test program is its own ssh: with GLOV_TEST_SSH set it plays the part of
// ssh and of what the remote host runs.
func TestMain(m *testing.M) {
	if part := os.Getenv("GLOV_TEST_SSH"); part != "" {
		os.Exit(playSSH(part))
	}
	os.Exit(m.Run())
}

func playSSH(part string) int {
	say := func(status int, text string) int { fmt.Fprint(os.Stderr, text); return status }
	hello := func() { fmt.Println(`glov-relay: {"protocol":1,"version":"0.8.0","os":"macos","instanceID":"A"}`) }
	in := bufio.NewReader(os.Stdin)
	if log := os.Getenv("GLOV_TEST_SSH_LOG"); log != "" {
		os.WriteFile(log, []byte(strings.Join(os.Args[1:], "\n")), 0o600)
	}
	switch part {
	case "signin":
		return say(255, "user@pc: Permission denied (publickey).\r\n")
	case "hostkey":
		return say(255, "@@@@@@\r\n@ WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED! @\r\n@@@@@@\r\nHost key verification failed.\r\n")
	case "zsh":
		return say(127, "zsh:1: command not found: glov\n")
	case "pwsh":
		return say(1, "profile noise\n\x1b[31;1mglov: \x1b[31;1m無法將 'glov' 字詞辨識為 Cmdlet\x1b[0m\n")
	case "cmd":
		return say(1, "'glov' is not recognized as an internal or external command,\r\n")
	case "oldmac":
		return say(64, "Error: Unexpected argument 'relay'\nUsage: glov <subcommand>\n  See 'glov --help' for more information.\n")
	case "oldpc":
		return say(1, "profile noise\nglov: unknown command \"relay\"\nsee glov help\n")
	case "odd":
		return say(3, "something else\x1b[0m\n")
	case "silent":
		io.Copy(io.Discard, in)
		return 0
	case "endless":
		for {
			if _, err := fmt.Println(strings.Repeat("noise ", 100)); err != nil {
				return 0
			}
		}
	case "newer":
		fmt.Println(`glov-relay: {"protocol":2,"version":"9.0.0"}`)
		return 0
	case "down":
		fmt.Println(`glov-relay: {"protocol":1,"version":"0.8.0","os":"windows","error":{"code":-32010,"message":"sign in\u001b[2J there"}}`)
		return 0
	case "lost": // takes one request and drops the connection
		say(0, "profile noise\n")
		hello()
		in.ReadString('\n')
		in.ReadString('\n')
		return say(255, "client_loop: send disconnect: Connection reset\r\n")
	case "junk", "unknown": // answers nobody asked for, and for unknown then the real one
		hello()
		in.ReadString('\n')
		in.ReadString('\n')
		if part == "junk" {
			fmt.Println(`{"jsonrpc":"2.0","id":"` + strings.Repeat("junk", 1024) + `"}`)
		} else {
			for range 1000 {
				fmt.Println(`{"jsonrpc":"2.0","id":99,"result":"junk"}`)
			}
			fmt.Println(`{"jsonrpc":"2.0","id":1,"result":{"vms":[]}}`)
		}
		io.Copy(io.Discard, in)
		return 0
	case "long":
		hello()
		in.ReadString('\n')
		in.ReadString('\n')
		w := bufio.NewWriter(os.Stdout)
		for range MaxLine/1024 + 128 {
			w.WriteString(strings.Repeat("x", 1024))
		}
		w.Flush()
		io.Copy(io.Discard, in)
		return 0
	case "big": // a picture larger than a frame of glovd's
		hello()
		in.ReadString('\n')
		in.ReadString('\n')
		fmt.Printf(`{"jsonrpc":"2.0","id":1,"result":{"png":"%s","width":1,"height":1,"frameWidth":1,"frameHeight":1,"later":true}}`+"\n", base64.StdEncoding.EncodeToString(make([]byte, 20<<20)))
		io.Copy(io.Discard, in)
		return 0
	case "flaky": // the first connection ends at its first input
		hello()
		ran := os.Getenv("GLOV_TEST_SSH_RAN")
		_, err := os.Stat(ran)
		if err != nil {
			os.WriteFile(ran, nil, 0o600)
		}
		for first := err != nil; ; {
			line, err := in.ReadString('\n')
			var req request
			if err != nil {
				return 0
			}
			if json.Unmarshal([]byte(line), &req); len(req.ID) == 0 {
				continue
			}
			if strings.HasPrefix(req.Method, "input.") {
				f, _ := os.OpenFile(ran, os.O_APPEND|os.O_WRONLY, 0)
				fmt.Fprintf(f, "%s\n", req.Params)
				f.Close()
				if first {
					return say(255, "Connection reset\n")
				}
			}
			result := `{"png":"` + base64.StdEncoding.EncodeToString(onePixel()) + `","width":1,"height":1,"frameWidth":1,"frameHeight":1,"connectionID":"7/0"}`
			fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", req.ID, result)
		}
	case "relay":
		fmt.Print("Welcome\n\nno newline")
		say(0, "profile noise\n")
		b, _ := os.ReadFile(filepath.Join("testdata", "messages.json"))
		var e examples
		json.Unmarshal(b, &e, json.MatchCaseInsensitiveNames(true))
		if err := Serve(context.Background(), in, os.Stdout, Host{Version: "0.8.0", Dial: (&glovd{results: e.Results}).dial}); err != nil {
			return say(1, err.Error())
		}
		return 0
	}
	return say(99, "no part "+part)
}

// Playing is for the tests outside the package.
var Playing = playing

var standIn = sync.OnceValues(func() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(self)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(filepath.Dir(self), "ssh-stand-in")
	name := "ssh"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return dir, errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, name), b, 0o700))
})

// playing puts the stand-in on PATH, alone.
func playing(t *testing.T, part string) {
	t.Helper()
	dir, err := standIn()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("GLOV_TEST_SSH", part)
}

func dial(t *testing.T) (*Conn, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	c, err := Dial(ctx, Options{Host: "other-pc", Batch: true})
	if err == nil {
		t.Cleanup(func() { c.Close() })
	}
	return c, err
}

func TestDialTellsFailuresApart(t *testing.T) {
	dir, _ := standIn()
	for part, want := range map[string]struct {
		failure Failure
		text    []string
	}{
		"signin":  {SSHFailed, []string{"Permission denied (publickey).", dir}},
		"hostkey": {SSHFailed, []string{"Host key verification failed.", dir}},
		"zsh":     {NoGlov, []string{"no glov on the PATH"}},
		"pwsh":    {NoGlov, []string{"install it there: glov: 無法將"}},
		"cmd":     {NoGlov, []string{"no glov on the PATH"}},
		"oldmac":  {TooOld, []string{"too old"}},
		"oldpc":   {TooOld, []string{"too old"}},
		"odd":     {Unexplained, []string{"status 3: something else"}},
		"endless": {Unexplained, []string{"64 KiB"}},
		"newer":   {Incompatible, []string{"9.0.0", "protocol 2, this glov 1"}},
		"down":    {NotRunning, []string{"glovd is not running", "sign in there"}},
	} {
		t.Run(part, func(t *testing.T) {
			playing(t, part)
			_, err := dial(t)
			e, ok := errors.AsType[*Error](err)
			if !ok || e.Failure != want.failure || !strings.Contains(e.Error(), "other-pc") || strings.ContainsAny(e.Error(), "\x1b\n") {
				t.Fatalf("%#v", err)
			}
			for _, s := range want.text {
				if !strings.Contains(e.Error(), s) {
					t.Errorf("%q lacks %q", e, s)
				}
			}
		})
	}
	t.Run("no ssh", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if _, err := dial(t); err == nil || err.(*Error).Failure != NoSSH || !strings.Contains(err.Error(), "other-pc") {
			t.Error(err)
		}
	})
	t.Run("no answer", func(t *testing.T) {
		playing(t, "silent")
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		if _, err := Dial(ctx, Options{Host: "other-pc"}); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "other-pc") {
			t.Error(err)
		}
	})
}

func TestDialRunsOnlyGlovRelay(t *testing.T) {
	playing(t, "newer")
	log := filepath.Join(t.TempDir(), "args")
	t.Setenv("GLOV_TEST_SSH_LOG", log)
	dial(t)
	b, err := os.ReadFile(log)
	args := strings.Split(string(b), "\n")
	if err != nil || !slices.Equal(args[len(args)-3:], []string{"--", "other-pc", "glov relay"}) || !slices.Contains(args, "BatchMode=yes") || strings.Contains(string(b), "HostKey") {
		t.Errorf("%q, %v", args, err)
	}
}

func TestConn(t *testing.T) {
	playing(t, "relay")
	c, err := dial(t)
	if err != nil {
		t.Fatal(err)
	}
	if c.Hello.OS != Windows || c.Hello.Version != "0.8.0" {
		t.Errorf("%+v", c.Hello)
	}
	vms, err := c.List(t.Context())
	if err != nil || len(vms) != 2 || vms[0].Name != "win" || vms[1].Engine != "vz" || vms[0].Project != nil {
		t.Errorf("%+v, %v", vms, err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			var shot api.Screenshot
			if err := c.Call(t.Context(), api.MethodScreenshot, api.ScreenshotParams{VM: "win"}, &shot); err != nil || shot.ConnectionID != "7/0" {
				t.Errorf("%+v, %v", shot, err)
			}
		})
		wg.Go(func() {
			err := c.Call(t.Context(), api.MethodKey, api.KeyParams{VM: "win", Key: "stale"}, nil)
			if e, ok := errors.AsType[*proto.Error](err); !ok || e.Code != api.CodeStaleInput {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	c.Close()
	<-c.ssh.reaped // the stand-in ended
	<-c.rpc.Done()
	if err := c.Call(t.Context(), api.MethodKey, api.KeyParams{}, nil); err == nil || !strings.Contains(err.Error(), "was not sent") {
		t.Error(err)
	}
}

func TestLostConnection(t *testing.T) {
	playing(t, "lost")
	for method, unknown := range map[string]bool{api.MethodVMList: false, api.MethodType: true} {
		c, err := dial(t)
		if err != nil {
			t.Fatal(err)
		}
		err = c.Call(t.Context(), method, nil, nil)
		e, ok := errors.AsType[*Error](err)
		if !ok || e.Failure != Lost || !strings.Contains(e.Error(), "other-pc") || !strings.Contains(e.Error(), "Connection reset") || strings.Contains(e.Error(), "noise") ||
			strings.Contains(e.Error(), "may have taken effect") != unknown {
			t.Errorf("%s: %v", method, err)
		}
	}
}

func TestARemoteHostCannotFloodTheTerminal(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)
	playing(t, "junk")
	c, err := dial(t)
	if err != nil {
		t.Fatal(err)
	}
	err = c.Call(t.Context(), api.MethodVMList, nil, nil)
	if e, ok := errors.AsType[*Error](err); !ok || e.Failure != Lost || strings.Contains(e.Error(), "junk") || c.Err() == nil {
		t.Error(err)
	}
	playing(t, "unknown")
	if c, err = dial(t); err != nil {
		t.Fatal(err)
	}
	if _, err := c.List(t.Context()); err != nil {
		t.Error(err)
	}
	c.Close()
	<-c.rpc.Done()
	if log.Len() != 0 {
		t.Errorf("%d bytes were logged: %.200s", log.Len(), &log)
	}
}

func TestLinesAreBounded(t *testing.T) {
	playing(t, "long")
	c, err := dial(t)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Call(t.Context(), api.MethodVMList, nil, nil); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Error(err)
	}
	playing(t, "big")
	if c, err = dial(t); err != nil {
		t.Fatal(err)
	}
	var shot api.Screenshot
	if err := c.Call(t.Context(), api.MethodScreenshot, nil, &shot); err != nil || len(shot.PNG) != 20<<20 {
		t.Errorf("%d bytes, %v", len(shot.PNG), err)
	}
}

func onePixel() []byte {
	var b bytes.Buffer
	png.Encode(&b, image.NewGray(image.Rect(0, 0, 1, 1)))
	return b.Bytes()
}

func TestCheckPicture(t *testing.T) {
	picture := func(w, h int) []byte {
		var b bytes.Buffer
		if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h))); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	if err := CheckPicture(picture(MaxSide, 1)); err != nil {
		t.Error(err)
	}
	for _, b := range [][]byte{picture(1, MaxSide+1), []byte("MZ"), nil} {
		if CheckPicture(b) == nil {
			t.Errorf("%.10q is taken for a screenshot", b)
		}
	}
}
