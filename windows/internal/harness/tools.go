package harness

import (
	"embed"
	"fmt"
	"slices"
	"strings"
)

//go:embed tools/*.sh
var toolFiles embed.FS

// Tools are command-line tools glov vm harness install puts in a harness VM
// besides the harnesses: base always, the others on request (--with <name>).
// The scripts are macOS's (Sources/GlovCore/GuestTools) byte for byte; the
// first lines of each say its title and the hosts it downloads from.
type Tools struct {
	Name string
	// Title is what the install says it installs.
	Title string
	// Hosts are allowed only while the script runs.
	Hosts []string
	// Script runs as the guest user by /bin/sh. It can run again on a VM
	// that has the tools.
	Script string
}

// OptionalTools are the names --with takes.
var OptionalTools = []string{"docker"}

func loadTools(name string) Tools {
	data, err := toolFiles.ReadFile("tools/" + name + ".sh")
	if err != nil {
		panic(err)
	}
	// A Windows checkout may have CRLF, which /bin/sh does not take.
	t := Tools{Name: name, Script: strings.ReplaceAll(string(data), "\r\n", "\n")}
	for line := range strings.Lines(t.Script) {
		if v, ok := strings.CutPrefix(line, "# title: "); ok {
			t.Title = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "# hosts: "); ok {
			t.Hosts = strings.Fields(v)
		}
	}
	return t
}

// SelectTools is base, then each of names once.
func SelectTools(names []string) ([]Tools, error) {
	tools := []Tools{loadTools("base")}
	for _, name := range names {
		if !slices.Contains(OptionalTools, name) {
			return nil, fmt.Errorf("unknown tool %s: --with takes %s", name, strings.Join(OptionalTools, ", "))
		}
		if !slices.ContainsFunc(tools, func(t Tools) bool { return t.Name == name }) {
			tools = append(tools, loadTools(name))
		}
	}
	return tools, nil
}
