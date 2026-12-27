// Package winname tells which file names from a guest a Windows folder holds
// as themselves.
package winname

import (
	"strings"
	"unicode/utf8"
)

// Valid reports whether Windows stores one name (no path) as itself. The
// guest is assumed hostile, and Win32 would read the others as another path (a
// separator, a drive, a stream, a device) or as another name (trailing dots
// and spaces are dropped). os.Root alone lets some of these through.
func Valid(s string) bool {
	if s == "" || !utf8.ValidString(s) || strings.HasSuffix(s, ".") || strings.HasSuffix(s, " ") {
		return false
	}
	for _, r := range s {
		if r < 0x20 || strings.ContainsRune(`/\:*?"<>|`, r) {
			return false
		}
	}
	return !device(s)
}

// device reports whether Windows may take seg for a device: CON, PRN, AUX,
// NUL, COM0-9, LPT0-9 (and COM¹ and the like), CONIN$ or CONOUT$, with any
// extension, as Windows before 11 does.
func device(seg string) bool {
	base, _, _ := strings.Cut(seg, ".")
	base = strings.ToUpper(strings.TrimRight(base, " "))
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if !strings.HasPrefix(base, "COM") && !strings.HasPrefix(base, "LPT") {
		return false
	}
	switch base[3:] {
	case "0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
		return true
	}
	return false
}
