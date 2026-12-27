package main

import (
	"fmt"
	"slices"
	"strings"
)

// glov help is layered: the top page lists the groups and the common
// commands, a group's page one line per command, and a command's page its
// full usage. A command glov parses needs an entry in helpCommands
// (help_text.go); TestHelpCoversParse fails otherwise.

type helpForm struct{ synopsis, text string }

type helpCommand struct {
	path    string // the words that name it, such as "vm create"
	summary string // its line on its group's page
	forms   []helpForm
}

type helpGroup struct{ path, summary string }

// helpGroups are the command groups, in the order the top page lists them;
// a group whose path has two words is nested in the first.
var helpGroups = []helpGroup{
	{"vm", "Create, start, stop, configure and delete VMs"},
	{"snapshot", "Take, revert and delete disk-only snapshots of a stopped VM"},
	{"share", "Share host folders with a VM and sync them into it"},
	{"egress", "Show and change the hosts an isolated VM may reach"},
	{"peer", "Let an isolated VM build and test in a Windows VM"},
	{"secret", "Store secrets on this PC and grant them to isolated VMs"},
	{"host", "Install, upgrade or remove glovd and glov-broker"},
	{"vm guest", "Check and update a VM's Guest Service"},
	{"vm harness", "Install coding-agent harnesses in a VM"},
	{"vm trust", "Manage the CA certificates an isolated VM trusts"},
}

// topCommands are the first-level commands the top page lists after the groups.
var topCommands = []string{"claude|codex|agy", "exec", "cp", "ssh", "view", "mcp", "guide", "version"}

// hiddenCommands are parse's command names that glov runs for itself, with
// no help page: ssh's ProxyCommand, the background live-share agent and what
// --remote runs on the other computer.
var hiddenCommands = []string{"ssh-relay", "share agent", "relay"}

const agentHelpPath = "claude|codex|agy"

func helpCommandAt(path string) *helpCommand {
	if i := slices.IndexFunc(helpCommands, func(c helpCommand) bool { return c.path == path }); i >= 0 {
		return &helpCommands[i]
	}
	return nil
}

func helpGroupAt(path string) *helpGroup {
	if i := slices.IndexFunc(helpGroups, func(g helpGroup) bool { return g.path == path }); i >= 0 {
		return &helpGroups[i]
	}
	return nil
}

// spellings are the words a typed word may stand for: itself, then what its
// alias names in some group.
func spellings(w string) []string {
	switch w {
	case "ls":
		return []string{w, "list"}
	case "rm":
		return []string{w, "delete", "remove"}
	case "config":
		return []string{w, "configure"}
	case "update":
		return []string{w, "upgrade"}
	case "add":
		return []string{w, "allow"}
	}
	return []string{w}
}

// resolveHelp reads the leading words of args as far as they name a group
// or a command: it returns the command (nil for a group), the path of the
// innermost group it passed (empty at the top), and how many words it used.
func resolveHelp(args []string) (*helpCommand, string, int) {
	if len(args) > 0 && (args[0] == "agent" || slices.Contains(agentCommands(), args[0])) {
		n := 1
		if args[0] == "agent" && len(args) > 1 {
			n = 2
		}
		return helpCommandAt(agentHelpPath), "", n
	}
	group := ""
	for i, w := range args {
		matched := false
		for _, s := range spellings(w) {
			path := strings.TrimSpace(group + " " + s)
			if c := helpCommandAt(path); c != nil {
				return c, group, i + 1
			}
			if helpGroupAt(path) != nil {
				group, matched = path, true
				break
			}
		}
		if !matched {
			return nil, group, i
		}
	}
	return nil, group, len(args)
}

// helpRequest reports whether args ask for help rather than run a command,
// and the path of the page: empty for the top one. Before --, -h or --help
// anywhere asks for the page of the words before it, except for glov claude
// (codex, agy), whose --help goes to the harness. A group alone shows its page.
func helpRequest(args []string) (string, bool, error) {
	if len(args) == 0 {
		return "", true, nil
	}
	if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		words := args[1:]
		if len(words) == 0 {
			return "", true, nil
		}
		c, group, n := resolveHelp(words)
		if n < len(words) || (c == nil && group == "") {
			return "", false, usageError(fmt.Sprintf("glov has no command %q", strings.Join(words, " ")))
		}
		if c != nil {
			return c.path, true, nil
		}
		return group, true, nil
	}
	if args[0] == "agent" || slices.Contains(agentCommands(), args[0]) {
		return "", false, nil
	}
	c, group, n := resolveHelp(args)
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-h" || a == "--help" {
			if c != nil {
				return c.path, true, nil
			}
			return group, true, nil
		}
	}
	if c == nil && group != "" && n == len(args) {
		return group, true, nil
	}
	return "", false, nil
}

// helpPage is the text of glov help path.
func helpPage(path string) string {
	var b strings.Builder
	switch c, g := helpCommandAt(path), helpGroupAt(path); {
	case c != nil:
		for i, f := range c.forms {
			if i > 0 {
				b.WriteString("\n")
			}
			fmt.Fprintf(&b, "usage: glov %s\n\n", f.synopsis)
			for line := range strings.Lines(f.text) {
				b.WriteString("  " + line)
			}
			b.WriteString("\n")
		}
		if group := helpGroupOf(c); group != "" {
			fmt.Fprintf(&b, "\nOther %s commands: glov help %s\n", group, group)
		}
	case g != nil:
		fmt.Fprintf(&b, "usage: glov %s <command> [options]\n\n%s.\n\nCommands:\n", g.path, g.summary)
		for _, c := range helpCommands {
			if helpGroupOf(&c) == g.path {
				if len(c.forms) == 1 {
					writeLine(&b, c.forms[0].synopsis, c.summary)
					continue
				}
				for _, f := range c.forms {
					writeLine(&b, f.synopsis, "")
				}
				writeLine(&b, "", c.summary)
			}
		}
		for _, sub := range helpGroups {
			if parent, _, ok := strings.Cut(sub.path, " "); ok && parent == g.path {
				writeLine(&b, sub.path+" <command>", sub.summary)
			}
		}
		fmt.Fprintf(&b, "\nRun glov help %s <command> for a command's options.\n", g.path)
	default:
		b.WriteString("usage: glov <command> [options]\n\nCommand groups:\n")
		for _, g := range helpGroups {
			if !strings.Contains(g.path, " ") {
				writeLine(&b, g.path, g.summary)
			}
		}
		b.WriteString("\nCommands:\n")
		for _, p := range topCommands {
			writeLine(&b, p, helpCommandAt(p).summary)
		}
		b.WriteString("\nview, vm list, vm status and vm screenshot take --remote <host> for the VMs of\nanother computer, reached with ssh.\n")
		b.WriteString("\nRun glov help <command> for its options, such as glov help vm or glov help vm create.\n")
	}
	return b.String()
}

// writeLine writes a synopsis and a summary in the two columns of a page;
// a synopsis too long for its column takes a line of its own, and an empty
// synopsis puts the summary under the previous one.
func writeLine(b *strings.Builder, synopsis, summary string) {
	const col = 20
	switch {
	case summary == "":
		fmt.Fprintf(b, "  %s\n", synopsis)
	case synopsis == "":
		fmt.Fprintf(b, "%s%s\n", strings.Repeat(" ", col+2), summary)
	case len(synopsis) < col:
		fmt.Fprintf(b, "  %-*s%s\n", col, synopsis, summary)
	default:
		fmt.Fprintf(b, "  %s\n%s%s\n", synopsis, strings.Repeat(" ", col+2), summary)
	}
}

// helpGroupOf is the group whose page lists c, empty for a first-level command.
func helpGroupOf(c *helpCommand) string {
	i := strings.LastIndex(c.path, " ")
	if i < 0 {
		return ""
	}
	return c.path[:i]
}

// usageHint follows a usage error: the synopsis of the command args name
// (unless the error already shows it) and the page to read.
func usageHint(args []string, err error) string {
	var b strings.Builder
	c, group, _ := resolveHelp(args)
	page := group
	if c != nil {
		if !strings.Contains(err.Error(), "usage: glov") {
			for _, f := range c.forms {
				fmt.Fprintf(&b, "usage: glov %s\n", f.synopsis)
			}
		}
		page = helpGroupOf(c)
		if page == "" {
			page = c.path
		}
	}
	fmt.Fprintf(&b, "see %s\n", strings.TrimSpace("glov help "+page))
	return b.String()
}
