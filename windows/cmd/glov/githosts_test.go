package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/akunzai/glov/windows/internal/api"
)

func TestGitHostsToAllow(t *testing.T) {
	gh := api.Secret{Name: "gh", Forge: "github", Hosts: []string{"github.com", "api.github.com"}}
	npm := api.Secret{Name: "npm", Hosts: []string{"registry.npmjs.org"}}
	for name, c := range map[string]struct {
		granted     []api.Secret
		egress      api.Egress
		console     bool
		answer      string
		want        []string
		asked, said bool
	}{
		"yes":             {[]api.Secret{gh, npm}, api.Egress{VM: "box"}, true, " Y \n", gh.Hosts, true, false},
		"only what lacks": {[]api.Secret{gh}, api.Egress{VM: "box", Allow: []string{"github.com"}}, true, "yes", []string{"api.github.com"}, true, false},
		"default is no":   {[]api.Secret{gh}, api.Egress{VM: "box"}, true, "\n", nil, true, true},
		"no console":      {[]api.Secret{gh}, api.Egress{VM: "box"}, false, "y", nil, false, true},
		"all allowed":     {[]api.Secret{gh}, api.Egress{VM: "box", Allow: []string{"github.com", "*.github.com"}}, true, "y", nil, false, false},
		"open":            {[]api.Secret{gh}, api.Egress{VM: "box", Open: true}, true, "y", nil, false, false},
		"no git sign-in":  {[]api.Secret{npm}, api.Egress{VM: "box"}, true, "y", nil, false, false},
	} {
		var asked, said string
		got := gitHostsToAllow(c.granted, c.egress, c.console, func(q string) string { asked = q; return c.answer }, func(l string) { said = l })
		if !slices.Equal(got, c.want) || (asked != "") != c.asked || (said != "") != c.said {
			t.Errorf("%s: allow %v, asked %q, said %q", name, got, asked, said)
		}
		if c.said && !strings.Contains(said, "glov egress allow box github.com api.github.com") {
			t.Errorf("%s: said %q", name, said)
		}
	}
}
