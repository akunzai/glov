//go:build !windows

package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akunzai/glov/windows/internal/egress"
)

// An update-ca-certificates that fails stands for a script cut off before it.
func TestACutOffTrustScriptIsMadeUpForByTheNext(t *testing.T) {
	dir := t.TempDir()
	store, runs, broken := filepath.Join(dir, "store"), filepath.Join(dir, "runs"), filepath.Join(dir, "broken")
	stub := "#!/bin/sh\n[ ! -e " + broken + " ] || exit 1\n(ls " + store + " 2>/dev/null; echo .) | tr '\\n' ' ' >> " + runs + "\n"
	if err := os.WriteFile(filepath.Join(dir, "update-ca-certificates"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(cutOff bool, names ...string) {
		t.Helper()
		os.Remove(broken)
		if cutOff {
			if err := os.WriteFile(broken, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		var list []egress.Trust
		for _, n := range names {
			list = append(list, egress.Trust{Name: n, Certificate: "PEM\n"})
		}
		script := strings.NewReplacer(trustDirectory, store, trustPending, filepath.Join(dir, "etc", "pending")).Replace(trustScript(list))
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = append(os.Environ(), "PATH="+dir+":/usr/bin:/bin")
		if out, err := cmd.CombinedOutput(); (err != nil) != cutOff {
			t.Fatalf("cut off %v: %v, %s", cutOff, err, out)
		}
	}
	run(true, "a")
	run(false, "a")
	run(false, "a")
	run(true)
	run(false)
	run(false)
	if got, err := os.ReadFile(runs); err != nil || string(got) != "a.crt . . " {
		t.Errorf("bundles made = %q, %v, want one with the certificate and one without", got, err)
	}
}
