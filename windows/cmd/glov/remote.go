package main

import (
	"slices"
	"strings"
	"unicode"
)

// remoteOptions name a glovd on another computer.
type remoteOptions struct {
	// host is an SSH host or alias; home another glov root there than its user's.
	host, home string
}

// remoteCommands are the commands --remote takes.
var remoteCommands = []string{"view", "vm list", "vm status", "vm screenshot"}

// cutRemote takes --remote and --remote-home out of args, wherever they are
// before --. glov claude's belong to the harness.
func cutRemote(args []string) (o remoteOptions, rest []string, err error) {
	if len(args) > 0 && (args[0] == "agent" || slices.Contains(agentCommands(), args[0])) {
		return o, args, nil
	}
	end := slices.Index(args, "--")
	if end < 0 {
		end = len(args)
	}
	for i := 0; i < end; i++ {
		name, value, has := strings.Cut(args[i], "=")
		to := map[string]*string{"--remote": &o.host, "--remote-home": &o.home}[name]
		if to == nil {
			rest = append(rest, args[i])
			continue
		}
		if !has {
			if i++; i == end || strings.HasPrefix(args[i], "--") {
				return o, nil, usageError("missing value for " + name)
			}
			value = args[i]
		}
		if *to != "" {
			return o, nil, usageError(name + " given twice")
		}
		unsafe := func(r rune) bool { return unicode.IsControl(r) || name == "--remote" && unicode.IsSpace(r) }
		switch {
		case name == "--remote" && (value == "" || value[0] == '-' || strings.ContainsFunc(value, unsafe)):
			return o, nil, usageError("--remote must be an SSH host or alias, without whitespace or a leading '-'")
		case name == "--remote-home" && (!strings.HasPrefix(value, "/") || strings.Contains(value, ":") || strings.ContainsFunc(value, unsafe)):
			return o, nil, usageError("--remote-home must be an absolute path on the remote Mac, without ':' or control characters")
		}
		*to = value
	}
	if o.home != "" && o.host == "" {
		return o, nil, usageError("--remote-home requires --remote")
	}
	return o, append(rest, args[end:]...), nil
}
