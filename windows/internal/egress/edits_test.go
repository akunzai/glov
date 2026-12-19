package egress

import (
	"cmp"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// editFixtures is the shared egress edit cases (testdata/egress/edits.json),
// which macOS's tests read too.
func editFixtures(t *testing.T) (f struct {
	Edits []struct {
		Name   string
		VM     string `json:"vm"`
		Tmpfs  []string
		Before Settings
		Edit   struct {
			Kind                      string
			Allow, MCP, Private, Open bool
			AllowPlainSecrets         bool
			Names                     []string
		}
		After   *Settings
		Refusal *struct {
			Code  EditRefusalCode
			Retry *string
		}
	}
	Withholding []struct {
		Name              string
		Tmpfs             []string
		Egress            Settings
		Deliver, Withheld []string
	}
}) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "egress", "edits.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &f, json.MatchCaseInsensitiveNames(true)); err != nil {
		t.Fatal(err)
	}
	return f
}

// sameJSON compares settings as vm.json writes them, where a missing list
// and an empty one are the same.
func sameJSON(t *testing.T, got, want Settings) bool {
	t.Helper()
	g, err1 := json.Marshal(got)
	w, err2 := json.Marshal(want)
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	return string(g) == string(w)
}

func TestEditsAreAcceptedOrRefusedAsTheFixtureSays(t *testing.T) {
	f := editFixtures(t)
	if len(f.Edits) == 0 {
		t.Fatal("no cases")
	}
	kinds := map[string]EditKind{"allowlist": EditAllowlist, "mode": EditMode, "grant": EditGrant, "revoke": EditRevoke}
	for _, c := range f.Edits {
		e := c.Edit
		got, err := c.Before.Applying(Edit{Kind: kinds[e.Kind], Allow: e.Allow, MCP: e.MCP, Private: e.Private, Open: e.Open, AllowPlainSecrets: e.AllowPlainSecrets, Names: e.Names}, c.VM, c.Tmpfs)
		if c.Refusal != nil {
			var r *EditRefusal
			switch {
			case !errors.As(err, &r):
				t.Errorf("%s: err = %v, want a refusal", c.Name, err)
			case r.Code != c.Refusal.Code || r.Retry != *cmp.Or(c.Refusal.Retry, new(string)) || r.Error() == "":
				t.Errorf("%s: refused as %q retry %q: %v", c.Name, r.Code, r.Retry, r)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.Name, err)
		} else if !sameJSON(t, got, *c.After) {
			t.Errorf("%s: got %+v, want %+v", c.Name, got, *c.After)
		}
	}
}

func TestEditingDoesNotChangeTheSettingsItStartedFrom(t *testing.T) {
	before := Settings{Secrets: []string{"gh"}, Open: true, PlainSecrets: []string{"a"}}
	if _, err := before.Applying(Edit{Kind: EditGrant, Names: []string{"b"}, AllowPlainSecrets: true}, "box", []string{"b"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(before.Secrets, []string{"gh"}) || !slices.Equal(before.PlainSecrets, []string{"a"}) {
		t.Errorf("before changed: %+v", before)
	}
}

func TestOnlyTheTmpfsSecretsAnOpenVMMayHoldReachTheGuest(t *testing.T) {
	f := editFixtures(t)
	if len(f.Withholding) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range f.Withholding {
		deliver, withheld := c.Egress.TmpfsSecrets(c.Tmpfs)
		if !slices.Equal(deliver, c.Deliver) || !slices.Equal(withheld, c.Withheld) {
			t.Errorf("%s: deliver %v withheld %v, want %v and %v", c.Name, deliver, withheld, c.Deliver, c.Withheld)
		}
	}
}
