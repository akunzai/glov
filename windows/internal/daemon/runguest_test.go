package daemon

import (
	"strings"
	"testing"
)

func TestALineWriterStopsAtItsLimit(t *testing.T) {
	var lines []string
	over := 0
	w := &lineWriter{out: func(l string) { lines = append(lines, l) }, left: 8, over: func() { over++ }}
	w.Write([]byte("one\r\ntw"))
	w.Write([]byte("o"))
	if len(lines) != 1 || over != 0 {
		t.Fatalf("lines %q, over %d", lines, over)
	}
	w.Write([]byte(strings.Repeat("x", 100)))
	w.flush()
	if len(lines) != 1 || over != 1 {
		t.Errorf("lines %q, over %d", lines, over)
	}
}
