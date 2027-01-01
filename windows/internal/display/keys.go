package display

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/akunzai/glov/guest/proto"
	"github.com/akunzai/glov/windows/internal/rdp"
)

// Keys are named by what they carry on a US keyboard and sent by position, as
// the macOS edition does: a guest with another layout reads its own
// character off the same key.

const shift rdp.Key = 0x2a

// rows are the keys from a scan code on, without and with Shift.
var rows = []struct {
	first          rdp.Key
	plain, shifted string
}{
	{0x02, "1234567890-=", "!@#$%^&*()_+"},
	{0x0f, "\tqwertyuiop[]\n", "\x00QWERTYUIOP{}\x00"},
	{0x1e, "asdfghjkl;'`", "ASDFGHJKL:\"~"},
	{0x2b, "\\zxcvbnm,./", "|ZXCVBNM<>?"},
	{0x39, " ", "\x00"},
}

// typed holds the keys pressed together for each character that can be typed.
var typed = func() map[rune][]rdp.Key {
	m := map[rune][]rdp.Key{}
	for _, row := range rows {
		for i := range row.plain {
			k := row.first + rdp.Key(i)
			m[rune(row.plain[i])] = []rdp.Key{k}
			if s := row.shifted[i]; s != 0 {
				m[rune(s)] = []rdp.Key{shift, k}
			}
		}
	}
	return m
}()

var named = func() map[string]rdp.Key {
	const x = rdp.Extended
	m := map[string]rdp.Key{
		"ctrl": 0x1d, "control": 0x1d, "alt": 0x38, "shift": shift, "win": x | 0x5b, "meta": x | 0x5b, "super": x | 0x5b,
		"enter": 0x1c, "return": 0x1c, "esc": 0x01, "escape": 0x01, "tab": 0x0f, "space": 0x39, "backspace": 0x0e,
		"delete": x | 0x53, "del": x | 0x53, "insert": x | 0x52, "home": x | 0x47, "end": x | 0x4f,
		"pageup": x | 0x49, "pagedown": x | 0x51, "up": x | 0x48, "down": x | 0x50, "left": x | 0x4b, "right": x | 0x4d,
		"capslock": 0x3a, "menu": x | 0x5d, "f11": 0x57, "f12": 0x58,
	}
	for i := range 10 {
		m["f"+strconv.Itoa(i+1)] = rdp.Key(0x3b + i)
	}
	return m
}()

// allKeys is every key that typed and named can press, to release on a new
// connection, but for the menu key: Windows opens a context menu when that is
// released, pressed before or not. One left down does nothing, as the guest
// repeats no keys of the display's.
var allKeys = func() []rdp.Key {
	keys := slices.Collect(maps.Values(named))
	for _, chord := range typed {
		keys = append(keys, chord...)
	}
	slices.Sort(keys)
	return slices.DeleteFunc(slices.Compact(keys), func(k rdp.Key) bool { return k == named["menu"] })
}()

// textKeys is what to press for each character of text.
func textKeys(text string) ([][]rdp.Key, error) {
	var keys [][]rdp.Key
	for _, r := range text {
		k, ok := typed[r]
		if !ok {
			return nil, proto.Errorf(proto.CodeInvalidParams, "cannot type character %q: only printable US-ASCII, newline and tab", r)
		}
		keys = append(keys, k)
	}
	return keys, nil
}

// chordKeys is what to press together for a key or chord such as "enter" or
// "ctrl+alt+delete".
func chordKeys(chord string) ([]rdp.Key, error) {
	var keys []rdp.Key
	parts := strings.Split(chord, "+")
	if n := len(parts); n > 1 && parts[n-1] == "" && parts[n-2] == "" { // the key +, as in "ctrl++"
		parts = append(parts[:n-2], "+")
	}
	for _, part := range parts {
		if k, ok := named[strings.ToLower(part)]; ok {
			keys = append(keys, k)
			continue
		}
		r := []rune(part)
		if len(r) != 1 {
			return nil, proto.Errorf(proto.CodeInvalidParams, "unknown key %q", part)
		}
		k, err := textKeys(part)
		if err != nil {
			return nil, err
		}
		keys = append(keys, k[0]...)
	}
	return keys, nil
}
