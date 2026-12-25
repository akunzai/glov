package main

import (
	"errors"
	"strings"
	"testing"
)

func TestParseRemote(t *testing.T) {
	for line, want := range map[string]command{
		"--remote mac vm list":                               {name: "vm list"},
		"vm ls --remote=mac":                                 {name: "vm list"},
		"vm --remote mac status win":                         {name: "vm status", vm: "win"},
		"view win --read-only --remote mac":                  {name: "view", vm: "win", readOnly: true},
		"--remote mac vm screenshot win -o a.png":            {name: "vm screenshot", vm: "win", output: "a.png"},
		"--remote mac --remote-home /Volumes/a glov vm list": {},
	} {
		want.remote.host = "mac"
		got, err := parse(strings.Fields(line))
		if want.name == "" {
			if err == nil {
				t.Errorf("parse(%q) = %+v", line, got)
			}
			continue
		}
		if err != nil || got.name != want.name || got.vm != want.vm || got.remote != want.remote || got.readOnly != want.readOnly || got.output != want.output {
			t.Errorf("parse(%q) = %+v, %v", line, got, err)
		}
	}
	if got, err := parse([]string{"--remote", "user@mac", "--remote-home", "/Volumes/My VMs", "vm", "list"}); err != nil || got.remote != (remoteOptions{"user@mac", "/Volumes/My VMs"}) {
		t.Errorf("%+v, %v", got, err)
	}
	for line, want := range map[string]string{
		"--remote mac exec dev -- ls":             "glov exec dev is not supported with --remote",
		"--remote mac vm create dev":              "glov vm create is not supported with --remote",
		"vm start dev --remote mac":               "run it on mac",
		"--remote mac mcp":                        "glov mcp is not supported",
		"--remote mac claude":                     "is not supported",
		"--remote mac relay":                      "is not supported",
		"--remote":                                "missing value",
		"--remote --remote-home /x vm list":       "missing value",
		"--remote -oProxyCommand=calc vm list":    "leading '-'",
		"--remote=-oProxyCommand=calc vm list":    "leading '-'",
		"--remote= vm list":                       "leading '-'",
		"--remote a --remote b vm list":           "given twice",
		"--remote-home /x vm list":                "requires --remote",
		"--remote mac --remote-home x vm list":    "absolute path",
		"--remote mac --remote-home /a:b vm list": "absolute path",
	} {
		if _, err := parse(strings.Fields(line)); !errors.As(err, new(usageError)) || !strings.Contains(err.Error(), want) {
			t.Errorf("parse(%q): %v, want %q", line, err, want)
		}
	}
	for _, host := range []string{"a b", "a\tb", "a\nb", "a\x1b[2J", "\u00a0"} {
		if _, err := parse([]string{"--remote", host, "vm", "list"}); err == nil {
			t.Errorf("host %q is accepted", host)
		}
	}
	// What is not glov's stays as it is.
	for _, args := range [][]string{{"exec", "dev", "--", "x", "--remote", "y"}, {"claude", "--remote", "y"}} {
		if cmd, err := parse(args); err != nil || cmd.remote.host != "" || !strings.Contains(strings.Join(append(cmd.exec.Argv, cmd.agent.args...), " "), "--remote y") {
			t.Errorf("%q: %+v, %v", args, cmd, err)
		}
	}
	if cmd, err := parse(strings.Fields("--remote mac view --help")); err != nil || cmd.name != "help" {
		t.Errorf("%+v, %v", cmd, err)
	}
	if cmd, err := parse([]string{"relay"}); err != nil || cmd.name != "relay" {
		t.Errorf("%+v, %v", cmd, err)
	}
}
