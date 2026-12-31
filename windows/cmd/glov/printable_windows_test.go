package main

import "testing"

func TestPrintableLinesKeepsLinesAndDropsEscapes(t *testing.T) {
	if got := printableLines("a\x1b[2Jb\nc\td\r"); got != "a[2Jb\nc    d" {
		t.Errorf("%q", got)
	}
}
