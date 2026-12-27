package hostmount

import "strings"

// findMount returns the source of the topmost mount at dir in a mountinfo
// file, if it is one of ours, or empty.
func findMount(mountinfo, dir string) string {
	found := ""
	for line := range strings.Lines(mountinfo) {
		before, after, _ := strings.Cut(line, " - ")
		f, g := strings.Fields(before), strings.Fields(after)
		if len(f) < 5 || len(g) < 2 || unescape(f[4]) != dir {
			continue
		}
		found = ""
		if g[0] == "fuse" && strings.HasPrefix(g[1], "glov:") {
			found = g[1]
		}
	}
	return found
}

// unescape undoes mountinfo's octal escapes.
func unescape(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\043`, "#", `\134`, `\`).Replace(s)
}
