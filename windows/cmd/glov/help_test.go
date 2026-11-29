package main

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestHelpTopPage(t *testing.T) {
	top := helpPage("")
	if n := strings.Count(top, "\n"); n > 40 {
		t.Errorf("glov help has %d lines; keep it to 40 and move details to a group's page", n)
	}
	for _, g := range helpGroups {
		if !strings.Contains(g.path, " ") && !strings.Contains(top, "\n  "+g.path+" ") {
			t.Errorf("glov help lacks the group %s", g.path)
		}
	}
	for _, c := range topCommands {
		if helpCommandAt(c) == nil || !strings.Contains(top, "\n  "+c+" ") {
			t.Errorf("glov help lacks the command %s", c)
		}
	}
	for _, internal := range []string{"ssh-relay", "share agent"} {
		if strings.Contains(top, internal) {
			t.Errorf("glov help lists the internal %s", internal)
		}
	}
}

func TestHelpRequest(t *testing.T) {
	for line, want := range map[string]string{
		"": "", "help": "", "-h": "", "--help": "",
		"help vm": "vm", "vm": "vm", "host": "host", "vm trust": "vm trust", "help vm guest": "vm guest",
		"help vm create": "vm create", "vm create --help": "vm create", "vm create dev -h": "vm create",
		"vm ls --help": "vm list", "snapshot rm -h": "snapshot delete", "egress add --help": "egress allow",
		"host update -h": "host upgrade", "vm config dev -h": "vm configure",
		"help claude": agentHelpPath, "help codex": agentHelpPath, "help agent claude": agentHelpPath,
		"exec dev -h": "exec", "vm bogus --help": "vm", "help version": "version",
	} {
		got, ok, err := helpRequest(strings.Fields(line))
		if err != nil || !ok || got != want {
			t.Errorf("helpRequest(%q) = %q, %v, %v; want %q", line, got, ok, err, want)
		}
	}
	// --help after -- is the guest's; glov claude's goes to the harness.
	for _, line := range []string{"exec dev -- ls --help", "claude --help", "agent codex -h", "vm list", "secret repos box", "ssh dev -- -h"} {
		if _, ok, err := helpRequest(strings.Fields(line)); ok || err != nil {
			t.Errorf("helpRequest(%q) = help, %v; want the command", line, err)
		}
	}
	for _, line := range []string{"help nope", "help vm nope", "help vm create extra", "help ssh-relay", "help share agent"} {
		if _, _, err := helpRequest(strings.Fields(line)); !errors.As(err, new(usageError)) {
			t.Errorf("helpRequest(%q) err = %v, want a usage error", line, err)
		}
	}
}

// TestHelpCoversParse fails when parse accepts a command glov help does not
// describe, or describes a command no parse case reaches.
func TestHelpCoversParse(t *testing.T) {
	reached := map[string]bool{}
	lines := append(slices.Collect(maps.Keys(parseCases)), "version", "mcp", "claude", "exec dev -- ls", "cp dev:/a C:/b", "ssh dev", "vm start dev", "vm stop dev",
		"vm reboot dev", "vm wait dev", "vm delete dev", "vm configure dev --cpus 2", "vm console dev", "vm fetch dev", "vm land dev",
		"vm trust list dev", "vm trust add dev ca.pem", "vm trust remove dev ca", "vm harness install dev", "vm harness add dev codex",
		"share add dev p C:/p", "share remove dev p", "share list dev", "share sync dev p", "share status dev",
		"egress list dev", "egress allow dev a.com", "egress remove dev a.com", "egress log dev", "secret refresh gh", "host uninstall")
	for _, line := range lines {
		cmd, err := parse(strings.Fields(line))
		if err != nil {
			t.Errorf("parse(%q): %v", line, err)
			continue
		}
		if cmd.name == "help" || slices.Contains(hiddenCommands, cmd.name) {
			continue
		}
		c, _, _ := resolveHelp(strings.Fields(line))
		if c == nil {
			t.Errorf("glov %s (%s) has no help page: add it to helpCommands", line, cmd.name)
			continue
		}
		reached[c.path] = true
	}
	for _, c := range helpCommands {
		if !reached[c.path] {
			t.Errorf("no parse case reaches glov help %s: add one", c.path)
		}
	}
}

func TestUsageHint(t *testing.T) {
	for line, want := range map[string]string{
		"vm bogus":            "see glov help vm\n",
		"nope":                "see glov help\n",
		"snapshot create dev": "usage: glov snapshot create <vm> <name>\nsee glov help snapshot\n",
		"exec dev":            "usage: glov exec <vm> [--cwd DIR] [--as system|user] -- <command> [args...]\nsee glov help exec\n",
	} {
		if got := usageHint(strings.Fields(line), errors.New("bad")); got != want {
			t.Errorf("usageHint(%q) = %q, want %q", line, got, want)
		}
	}
	if got := usageHint([]string{"vm", "create"}, errors.New("usage: glov vm create <vm>")); got != "see glov help vm\n" {
		t.Errorf("hint repeats the error's usage: %q", got)
	}
}
