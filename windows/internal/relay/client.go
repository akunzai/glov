package relay

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/rpc"
)

// Failure tells apart why there is no connection to a remote glovd.
type Failure int

// Failures.
const (
	// Unexplained: ssh or what it ran ended, for a reason the text only quotes.
	Unexplained Failure = iota
	NoSSH
	// SSHFailed: ssh did not connect, trust the host or sign in.
	SSHFailed
	NoGlov
	TooOld
	Incompatible
	NotRunning
	// Refused: glov relay could not serve, for a reason of its own.
	Refused
	// Lost: the connection ended after it was made.
	Lost
)

// Error is such a failure.
type Error struct {
	Failure Failure
	text    string
}

func (e *Error) Error() string { return e.text }

func failure(f Failure, format string, args ...any) *Error {
	return &Error{f, fmt.Sprintf(format, args...)}
}

// Options say where to connect to.
type Options struct {
	// Host is a host or alias of the user's SSH configuration.
	Host string
	// Home is another glov root on a remote Mac than its user's.
	Home string
	// Batch keeps ssh from asking the user anything.
	Batch bool
}

// Conn is a connection to the glovd of a remote host. Calls may run concurrently.
type Conn struct {
	// Hello is the relay's.
	Hello Hello
	host  string
	rpc   *rpc.Client
	ssh   *process
}

// sshArgs are ssh's, with the options of the macOS edition. No forwarding of
// the user's configuration is of use to a relay, and none opens a port here.
func sshArgs(o Options) []string {
	args := []string{"-T", "-a", "-x", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=2",
		"-o", "ControlPath=none", "-o", "ClearAllForwardings=yes", "-o", "LogLevel=ERROR"}
	if o.Batch {
		args = append(args, "-o", "BatchMode=yes")
	}
	return append(args, "--", o.Host, "glov relay")
}

// Dial runs glov relay on o.Host with the ssh on PATH and waits for its hello.
func Dial(ctx context.Context, o Options) (*Conn, error) {
	path, err := exec.LookPath("ssh")
	if err != nil {
		return nil, failure(NoSSH, "cannot connect to %s: no ssh on this computer's PATH: %v", o.Host, err)
	}
	p, err := start(path, sshArgs(o))
	if err != nil {
		return nil, failure(NoSSH, "cannot connect to %s: %s does not run: %v", o.Host, path, err)
	}
	c := &Conn{host: o.Host, ssh: p}
	stop := context.AfterFunc(ctx, p.kill)
	defer stop()
	r := bufio.NewReaderSize(p.stdout, 64<<10)
	if c.Hello, err = greet(p.stdin, r, o.Home); err != nil {
		err = c.explain(ctx, path, err)
		p.kill()
		return nil, err
	}
	if !stop() {
		return nil, fmt.Errorf("connecting to %s: %w", o.Host, context.Cause(ctx))
	}
	if err := c.checkHello(); err != nil {
		p.kill()
		return nil, err
	}
	c.rpc = rpc.NewStrict(&lineConn{r: r, w: p.stdin, close: func() error { p.kill(); return nil }, ended: c.ended}, MaxLine)
	return c, nil
}

// greet sends relay.open and looks for the hello.
func greet(w io.Writer, r *bufio.Reader, home string) (h Hello, err error) {
	params, err := json.Marshal(open{Protocol: Protocol, Home: home})
	if err != nil {
		return h, err
	}
	first, err := json.Marshal(request{JSONRPC: "2.0", Method: methodOpen, Params: jsontext.Value(params)})
	if err != nil {
		return h, err
	}
	w.Write(append(first, '\n')) // if that fails, reading does too, and ssh says why
	for left := maxNoise; ; {
		line, err := readLine(r, left)
		if err != nil {
			return h, err
		}
		if h, ok := parseHello(line); ok {
			return h, nil
		}
		left -= len(line) + 1
		if left <= 0 {
			return h, errLineTooLong
		}
	}
}

func (c *Conn) checkHello() error {
	h := c.Hello
	switch {
	case h.Protocol != Protocol:
		return failure(Incompatible, "glov %s on %s speaks relay protocol %d, this glov %d: install the same release on both", Clean(h.Version), c.host, h.Protocol, Protocol)
	case h.Error == nil:
		return nil
	case h.Error.Code == CodeNotRunning:
		return failure(NotRunning, "glovd is not running on %s: %s", c.host, Clean(h.Error.Message))
	}
	return failure(Refused, "%s: %s", c.host, Clean(h.Error.Message))
}

// notFound matches how a shell, in any language, tells that it has no glov:
// PowerShell and cmd quote the name.
var notFound = regexp.MustCompile(`['"‘’“”„«]glov['"‘’“”«»]|glov: (command )?not found|command not found: glov`)

// explain tells why no hello came.
func (c *Conn) explain(ctx context.Context, path string, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("no answer from glov relay on %s: %w", c.host, context.Cause(ctx))
	}
	if errors.Is(err, errLineTooLong) {
		return failure(Unexplained, "%s printed over %d KiB before glov relay answered: quiet its shell's profile", c.host, maxNoise>>10)
	}
	code, exited := c.ssh.wait()
	said := Clean(c.ssh.stderr.String())
	switch {
	case !exited:
		return failure(Unexplained, "%s closed the connection before glov relay answered%s", c.host, quoted(said))
	case code == 255:
		return failure(SSHFailed, "ssh could not connect or sign in to %s%s (ran %s)", c.host, quoted(said), path)
	case strings.Contains(said, `unknown command "relay"`), strings.Contains(said, "Unexpected argument 'relay'"):
		return failure(TooOld, "the glov on %s is too old for this connection: it has no glov relay; upgrade it there", c.host)
	case code == 127, notFound.MatchString(said):
		if lines := cleanLines(c.ssh.stderr.String()); len(lines) > 0 { // the profile's noise tells nothing
			said = lines[max(0, slices.IndexFunc(lines, notFound.MatchString))]
		}
		return failure(NoGlov, "no glov on the PATH that %s gives an SSH command: install it there%s", c.host, quoted(said))
	}
	return failure(Unexplained, "glov relay on %s did not answer: ssh ended with status %d%s", c.host, code, quoted(said))
}

func quoted(said string) string {
	if said == "" {
		return ""
	}
	return ": " + said
}

// ended tells why the connection ended.
func (c *Conn) ended(err error) error {
	if errors.Is(err, errLineTooLong) {
		c.ssh.kill()
		return errors.New("glov relay sent " + err.Error())
	}
	code, exited := c.ssh.wait()
	said := "" // just now, and last: before it may be what the remote shell's profile printed
	if lines := cleanLines(c.ssh.stderr.String()); len(lines) > 0 && c.ssh.stderr.age() < waitExit+2*time.Second {
		said = quoted(lines[len(lines)-1])
	}
	if !exited {
		return errors.New("it closed the connection" + said)
	}
	return fmt.Errorf("ssh ended with status %d%s", code, said)
}

// Err returns why the connection ended, or nil while it is up.
func (c *Conn) Err() error { return c.rpc.Err() }

// Close ends the connection, and with it the relay.
func (c *Conn) Close() error { return c.rpc.Close() }

// Call calls a method of the remote glovd's. A refusal of its is a *proto.Error.
func (c *Conn) Call(ctx context.Context, method string, params, result any) error {
	if err := c.rpc.Err(); err != nil {
		return failure(Lost, "the connection to %s ended: %v; %s was not sent", c.host, err, method)
	}
	err := c.rpc.Call(ctx, method, params, result)
	if e, ok := errors.AsType[*proto.Error](err); ok {
		return &proto.Error{Code: e.Code, Message: Clean(e.Message)}
	}
	if !errors.Is(err, rpc.ErrClosed) {
		return err
	}
	select {
	case <-c.rpc.Done(): // knows more than a failure to write
		err = c.rpc.Err()
	case <-time.After(waitExit):
	}
	unknown := "; it may have taken effect"
	if method == api.MethodVMList || method == api.MethodVMStatus || method == api.MethodScreenshot {
		unknown = ""
	}
	return failure(Lost, "lost the connection to %s during %s: %v%s", c.host, method, err, unknown)
}

// List returns the host's VMs.
func (c *Conn) List(ctx context.Context) ([]api.VMInfo, error) {
	var l list
	err := c.Call(ctx, api.MethodVMList, nil, &l)
	return l.VMs, err
}

// waitExit is how long ssh may take to exit once its output ended.
const waitExit = 3 * time.Second

// process is a running ssh.
type process struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr tail
	reap   func()
	reaped chan struct{}
}

func start(path string, args []string) (*process, error) {
	p := &process{cmd: exec.Command(path, args...), reaped: make(chan struct{})}
	p.cmd.Stderr = &p.stderr
	p.cmd.WaitDelay = time.Second // for a ProxyCommand that holds stderr
	var err error
	if p.stdin, err = p.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if p.stdout, err = p.cmd.StdoutPipe(); err != nil {
		return nil, err
	}
	p.reap = sync.OnceFunc(func() {
		go func() {
			defer close(p.reaped)
			p.cmd.Wait()
		}()
	})
	return p, p.cmd.Start()
}

// kill ends ssh; the relay sees its stdin end.
func (p *process) kill() {
	p.stdin.Close()
	p.cmd.Process.Kill()
	p.reap()
}

// wait gives ssh, whose output ended, time to exit.
func (p *process) wait() (code int, exited bool) {
	p.reap()
	select {
	case <-p.reaped:
		return int(int32(p.cmd.ProcessState.ExitCode())), true // -1 is 4294967295 on Windows
	case <-time.After(waitExit):
		return 0, false
	}
}

// tail keeps the end of what is written to it.
type tail struct {
	mu  sync.Mutex
	buf []byte
	at  time.Time // of the last write
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.at = time.Now()
	const most = 4 << 10
	t.buf = append(t.buf, p...)
	t.buf = t.buf[max(0, len(t.buf)-most):]
	return len(p), nil
}

func (t *tail) age() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return time.Since(t.at)
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
