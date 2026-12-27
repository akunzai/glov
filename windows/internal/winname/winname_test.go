package winname

import "testing"

func TestValid(t *testing.T) {
	for _, n := range []string{"a", ".hidden", "a..b", "CONSOLE", "COM10", "LPT", "nul_", "x.nul", "日本語", "LONGFI~1.TXT"} {
		if !Valid(n) {
			t.Errorf("%q refused", n)
		}
	}
	for _, n := range []string{"", ".", "..", "a/b", `a\b`, "C:", "a:b", "a::$DATA", "a\x00", "a.", "a ", "NUL", "nul.txt", "COM1", "COM¹",
		"lpt9.log", "CONIN$", "conout$", "NUL .txt", "*", "q?", "q<", "q>", "q|", `q"`, "\x1f", "\xff"} {
		if Valid(n) {
			t.Errorf("%q taken", n)
		}
	}
}
