package peer

import (
	"strings"
	"testing"
	"time"
)

func TestAGuestCannotDriveTheOwnersTerminalThroughTheLog(t *testing.T) {
	code := 0
	r := Record{VM: "box", Peer: "win", Action: Exec, Project: "app", Command: "echo \x1b[2J\n\u202ex " + strings.Repeat("y", 5000), Code: &code}
	r.Finish(time.Now())
	if s := r.Summary(); !strings.Contains(s, `box -> win exec app exit=0 bytes=0 0.0s $ echo \u{1b}[2J\u{a}\u{202e}x y`) {
		t.Errorf("summary = %q", s[:120])
	}
	if !strings.HasSuffix(r.Command, "y [cut: 5015 bytes in all]") {
		t.Errorf("command ends %q", r.Command[len(r.Command)-40:])
	}
}

func TestARecordIsCutByBytes(t *testing.T) {
	// One character of any length, and a cut in the middle of a mark.
	r := Record{Command: "a" + strings.Repeat("\u0301", 100_000), Problem: strings.Repeat("\u20ac", 1000)}
	r.Finish(time.Now())
	if len(r.Command) > maxCommand+100 || len(r.Problem) > maxProblem+100 {
		t.Errorf("kept %d and %d bytes", len(r.Command), len(r.Problem))
	}
	if strings.ToValidUTF8(r.Command, "") != r.Command || strings.ToValidUTF8(r.Problem, "") != r.Problem {
		t.Error("a cut left invalid UTF-8, which cannot be written as JSON")
	}
}
