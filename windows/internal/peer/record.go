// Package peer holds what glovd and glov share about peer VMs (glov peer,
// docs/peer-vms.md): the log of what an isolated VM did on the Windows VMs its
// owner allowed it.
package peer

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// The actions of a Record.
const (
	Sync = "sync"
	Exec = "exec"
	Copy = "copy"
)

// LogFile is the records' file in the isolated VM's directory, which past
// LogCap is renamed to LogFile+".1", replacing that.
const (
	LogFile = "peer.log"
	LogCap  = 8 << 20
)

// The most bytes of a command and of a problem a record keeps.
const (
	maxCommand = 4096
	maxProblem = 1024
)

// Record is one thing an isolated VM did, or was refused, on a peer VM:
// metadata only, never a command's output or a file's content. The command is
// kept as given, so the log may hold a secret written on a command line. Its
// JSON is the macOS daemon's.
type Record struct {
	// Time is when it ended, an RFC 3339 UTC time to the second.
	Time    string `json:"time"`
	VM      string `json:"vm"`
	Peer    string `json:"peer"`
	Action  string `json:"action"`
	Project string `json:"project,omitempty"`
	// Command is Exec's arguments, joined by spaces and cut, which it then
	// says.
	Command string `json:"command,omitempty"`
	// Code is Exec's exit code, when the command ran to its end.
	Code *int `json:"code,omitempty"`
	// Bytes went to the peer (Sync), or came from it (Exec's output, Copy).
	Bytes   int64   `json:"bytes"`
	Seconds float64 `json:"seconds"`
	// Problem is why it was refused or did not finish.
	Problem string `json:"problem,omitempty"`
}

// Finish stamps r with the time and duration, and cuts what the guest wrote
// to a bounded size.
func (r *Record) Finish(started time.Time) {
	r.Time = time.Now().UTC().Format(time.RFC3339)
	r.Seconds = time.Since(started).Round(100 * time.Millisecond).Seconds()
	r.Command, r.Problem = cut(r.Command, maxCommand), cut(r.Problem, maxProblem)
}

// Summary is "<time> <vm> -> <peer> <action>[ <project>][ exit=<code>]
// bytes=<n> <s>s[ (<problem>)][ $ <command>]". A guest wrote the command, so
// control characters are shown escaped: they could otherwise drive the
// owner's terminal.
func (r Record) Summary() string {
	s := r.Time + " " + r.VM + " -> " + r.Peer + " " + r.Action
	if r.Project != "" {
		s += " " + r.Project
	}
	if r.Code != nil {
		s += " exit=" + strconv.Itoa(*r.Code)
	}
	s += fmt.Sprintf(" bytes=%d %.1fs", r.Bytes, r.Seconds)
	if r.Problem != "" {
		s += " (" + r.Problem + ")"
	}
	if r.Command != "" {
		s += " $ " + r.Command
	}
	return Printable(s)
}

// cut keeps at most limit bytes of text, not characters: one character with
// its combining marks may be of any length. The result is valid UTF-8, as
// JSON must be.
func cut(text string, limit int) string {
	if len(text) > limit {
		text = fmt.Sprintf("%s [cut: %d bytes in all]", text[:limit], len(text))
	}
	return strings.ToValidUTF8(text, "\uFFFD")
}

// Printable is text with control and invisible characters escaped.
func Printable(text string) string {
	var b strings.Builder
	for _, c := range text {
		if unicode.In(c, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Co) {
			fmt.Fprintf(&b, `\u{%x}`, c)
		} else {
			b.WriteRune(c)
		}
	}
	return b.String()
}
