// Package relay is both ends of glov --remote where the socket of the remote
// glovd cannot simply be forwarded: glov relay, which the remote host runs over
// SSH, and its client. docs/remote.md describes what they say to each other;
// testdata/messages.json has examples the macOS edition's tests read too.
package relay

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image/png"
	"io"
	"regexp"
	"strings"
	"unicode"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/rpc"
)

const (
	// Protocol changes when an older glov would misread the other end. Hello's
	// marker and its protocol and version fields stay as they are.
	Protocol = 1
	// marker begins the hello line. A login shell's profile may print before it.
	marker = "glov-relay: "
	// methodOpen is the client's first message, a notification.
	methodOpen = "relay.open"

	// MaxLine bounds a line of the relay's: a Mac's picture of 48 MiB in Base64.
	MaxLine = 64 << 20
	// maxRequest bounds a line of the client's.
	maxRequest = 1 << 20
	// maxNoise bounds what comes before the hello, and that itself.
	maxNoise = 64 << 10
	// MaxSide bounds the sides of a screen, and of its picture.
	MaxSide = 8192
)

// Error codes of the relay's, which are the macOS glovd's. api.CodeStaleInput
// is the Windows one's alone.
const (
	codeFailed = -32000
	codeNoUser = -32001
	// CodeNotRunning is Hello.Error's when no glovd runs on the host.
	CodeNotRunning = -32010
)

// methods are those a relay passes on.
var methods = map[string]bool{
	api.MethodVMList: true, api.MethodVMStatus: true, api.MethodScreenshot: true, api.MethodScreenFit: true,
	api.MethodClick: true, api.MethodMove: true, api.MethodDrag: true, api.MethodType: true, api.MethodKey: true, api.MethodScroll: true,
}

// open is relay.open's parameters.
type open struct {
	Protocol int `json:"protocol"`
	// Home is another glov root on the host than its user's, for a Mac.
	Home string `json:"home,omitempty"`
}

// Hello is what a relay says of itself and its host first.
type Hello struct {
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
	// OS is macOS or Windows.
	OS string `json:"os"`
	// InstanceID names the running glovd. The relay ends with that.
	InstanceID string `json:"instanceID,omitempty"`
	// Error is why the relay cannot serve; it ends after saying so.
	Error *HelloError `json:"error,omitempty"`
}

// Hello.OS.
const (
	MacOS   = "macos"
	Windows = "windows"
)

// HelloError is a failure as a JSON-RPC error object.
type HelloError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type request struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id,omitzero"`
	Method  string         `json:"method"`
	Params  jsontext.Value `json:"params,omitzero"`
}

// parseHello finds the hello in a line, which noise without a newline may precede.
func parseHello(line []byte) (h Hello, ok bool) {
	_, after, found := bytes.Cut(line, []byte(marker))
	for ; found; _, after, found = bytes.Cut(after, []byte(marker)) {
		if json.Unmarshal(after, &h) == nil && h.Protocol > 0 {
			return h, true
		}
	}
	return Hello{}, false
}

var errLineTooLong = errors.New("a line over the size limit")

// readLine reads a line of up to limit bytes, without its end.
func readLine(r *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		part, err := r.ReadSlice('\n')
		if len(line)+len(part) > limit+1 {
			return nil, fmt.Errorf("%w of %d bytes", errLineTooLong, limit)
		}
		line = append(line, part...)
		switch {
		case err == nil:
			return line[:len(line)-1], nil
		case !errors.Is(err, bufio.ErrBufferFull):
			return line, err
		}
	}
}

// lineConn lets an rpc.Client, whose frames begin with their length, talk in
// lines. Only its read loop calls Read.
type lineConn struct {
	r     *bufio.Reader
	w     io.Writer
	close func() error
	// ended turns the error that ended reading into the reason to give.
	ended func(error) error
	frame []byte
}

func (c *lineConn) Read(p []byte) (int, error) {
	for len(c.frame) == 0 {
		line, err := readLine(c.r, MaxLine)
		if err != nil {
			return 0, c.ended(err)
		}
		if line = bytes.TrimSpace(line); len(line) > 0 {
			c.frame = append(binary.BigEndian.AppendUint32(nil, uint32(len(line))), line...)
		}
	}
	n := copy(p, c.frame)
	c.frame = c.frame[n:]
	return n, nil
}

// Write takes one frame, as proto.WriteFrame writes it.
func (c *lineConn) Write(p []byte) (int, error) {
	if _, err := c.w.Write(append(bytes.Clone(p[4:]), '\n')); err != nil {
		return 0, fmt.Errorf("%w: %w", rpc.ErrClosed, err)
	}
	return len(p), nil
}

func (c *lineConn) Close() error { return c.close() }

// CheckPicture refuses what is not a PNG of a size a screen can have.
func CheckPicture(b []byte) error {
	c, err := png.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return fmt.Errorf("the screenshot is not a PNG: %w", err)
	}
	if c.Width > MaxSide || c.Height > MaxSide {
		return fmt.Errorf("the screenshot of %dx%d is too large", c.Width, c.Height)
	}
	return nil
}

var escapes = regexp.MustCompile(`\x1b(\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\)?)`)

// Clean makes text of a remote host safe to print on a terminal: one line,
// without control characters, escape sequences or changes of direction.
func Clean(s string) string { return strings.Join(cleanLines(s), "; ") }

func cleanLines(s string) (lines []string) {
	for line := range strings.Lines(escapes.ReplaceAllString(s, "")) {
		line = strings.Map(func(r rune) rune {
			switch {
			case r == '\t':
				return ' '
			case unicode.IsControl(r), unicode.Is(unicode.Bidi_Control, r):
				return -1
			}
			return r
		}, strings.ToValidUTF8(line, "\uFFFD"))
		if line = strings.TrimSpace(line); strings.Trim(line, "@") != "" { // ssh frames a warning in them
			lines = append(lines, line)
		}
	}
	return lines
}
