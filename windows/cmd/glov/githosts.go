package main

import (
	"fmt"
	"strings"

	"github.com/akunzai/glov/windows/internal/api"
	"github.com/akunzai/glov/windows/internal/egress"
)

// gitHostsToAllow offers, after granted were granted to e's VM, to allow the
// hosts of the git sign-ins among them that its allowlist lacks, since a
// sign-in for a host the VM cannot reach does nothing. Every allowed host is
// a way out of the VM, so the answer defaults to no, and without a console
// it only says how. It returns the hosts to allow.
func gitHostsToAllow(granted []api.Secret, e api.Egress, console bool, ask func(question string) string, say func(line string)) []string {
	if e.Open {
		return nil
	}
	var names, bound []string
	for _, s := range granted {
		if s.Forge != "" {
			names = append(names, s.Name)
			bound = append(bound, s.Hosts...)
		}
	}
	hosts := egress.NewPolicy(e.Allow).Lacking(bound)
	if len(hosts) == 0 {
		return nil
	}
	list := strings.Join(hosts, ", ")
	if console {
		a := strings.ToLower(strings.TrimSpace(ask(fmt.Sprintf("%s does not allow %s, which %s signs in to; allow? [y/N] ", e.VM, list, strings.Join(names, ", ")))))
		if a == "y" || a == "yes" {
			return hosts
		}
	}
	say(fmt.Sprintf("%s does not allow %s; to reach it: glov egress allow %s %s", e.VM, list, e.VM, strings.Join(hosts, " ")))
	return nil
}
