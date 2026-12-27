package harness

import (
	"io/fs"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestAJunctionNeitherCarriesWhatACopyExceptsNorLoops(t *testing.T) {
	home, staging, notes := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, ".agents", "rules", "a.md"), "x")
	write(t, filepath.Join(notes, "sub", "m.md"), "x")
	for link, target := range map[string]string{
		"memories": notes, "notes": notes, "part": filepath.Join(notes, "sub"), `rules\all`: filepath.Join(home, ".agents"),
	} {
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(home, ".agents", link), target).CombinedOutput(); err != nil {
			t.Fatalf("mklink /J: %v %s", err, out)
		}
	}
	rep, err := StageHostConfig([]HostCopy{{Host: ".agents", Guest: ".agents", Except: []string{"memories"}}}, home, staging, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"~/.agents/notes (never copied)", "~/.agents/part (never copied)", "~/.agents/rules/all/memories (never copied)"} {
		if !slices.Contains(rep.Skipped, s) {
			t.Errorf("skipped %q, want %q among them", rep.Skipped, s)
		}
	}
	filepath.WalkDir(staging, func(p string, _ fs.DirEntry, _ error) error {
		if filepath.Base(p) == "m.md" {
			t.Errorf("%s was staged", p)
		}
		return nil
	})
}
