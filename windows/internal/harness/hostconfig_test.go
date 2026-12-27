package harness

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestHostConfigIsStagedWithoutCredentialsOrWhatIsMissing(t *testing.T) {
	home, staging := t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, ".claude", "CLAUDE.md"), "be brief")
	write(t, filepath.Join(home, ".claude", "skills", "a", "SKILL.md"), "skill")
	write(t, filepath.Join(home, ".claude", "skills", "a", ".ENV"), "KEY=x")
	write(t, filepath.Join(home, ".claude", "skills", "a", ".git", "config"), "url")
	outside := t.TempDir()
	write(t, filepath.Join(outside, "SKILL.md"), "linked")
	if err := os.Symlink(outside, filepath.Join(home, ".claude", "skills", "b")); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	if err := os.Symlink(filepath.Join(home, "gone"), filepath.Join(home, ".claude", "skills", "c")); err != nil {
		t.Fatal(err)
	}
	copies := []HostCopy{{Host: ".claude/CLAUDE.md", Guest: ".claude/CLAUDE.md"}, {Host: ".claude/skills", Guest: ".claude/skills"}, {Host: ".claude/agents", Guest: ".claude/agents"}}
	rep, err := StageHostConfig(copies, home, staging, 1)
	if err != nil {
		t.Fatal(err)
	}
	want := HostConfigReport{
		Copied:  []Copied{{".claude/CLAUDE.md", 1, 8}, {".claude/skills", 2, 11}},
		Skipped: []string{"~/.claude/skills/a/.ENV (credentials)", "~/.claude/skills/a/.git (never copied)", "~/.claude/skills/c (broken link)"},
	}
	if !reflect.DeepEqual(rep, want) {
		t.Errorf("report = %+v, want %+v", rep, want)
	}
	if b, err := os.ReadFile(filepath.Join(staging, ".claude", "skills", "b", "SKILL.md")); err != nil || string(b) != "linked" {
		t.Errorf("the linked skill = %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(staging, ".claude", "skills", "a", ".ENV")); err == nil {
		t.Error("a credentials file was staged")
	}
}

func TestACopyLeavesOutWhatItExceptsOnTheHostAndInTheGuest(t *testing.T) {
	home, guest := t.TempDir(), t.TempDir()
	for _, p := range []string{".agents/AGENTS.md", ".agents/rules/a.md", ".agents/memories/m.md", ".claude/CLAUDE.md"} {
		write(t, filepath.Join(home, p), "x")
	}
	copies := []HostCopy{{Host: ".claude/CLAUDE.md", Guest: ".claude/CLAUDE.md"}, {Host: ".agents", Guest: ".agents", Except: []string{"memories"}}, {Host: ".none", Guest: ".none", Except: []string{"x"}}}
	want := []HostCopy{copies[0], {Host: ".agents/AGENTS.md", Guest: ".agents/AGENTS.md"}, {Host: ".agents/rules", Guest: ".agents/rules"}}
	if got := expandHostCopies(copies, home); !reflect.DeepEqual(got, want) {
		t.Errorf("expanded to %+v", got)
	}
	if err := os.Symlink(filepath.Join(home, ".agents"), filepath.Join(home, ".agents", "rules", "all")); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	if err := os.Symlink("memories", filepath.Join(home, ".agents", "notes")); err != nil {
		t.Fatal(err)
	}
	staging := t.TempDir()
	rep, err := StageHostConfig(copies, home, staging, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"~/.agents/notes (never copied)", "~/.agents/rules/all/memories (never copied)"} {
		if !slices.Contains(rep.Skipped, s) {
			t.Errorf("skipped %q, want %q among them", rep.Skipped, s)
		}
	}
	filepath.WalkDir(staging, func(p string, _ os.DirEntry, _ error) error {
		if filepath.Base(p) == "m.md" {
			t.Errorf("%s was staged", p)
		}
		return nil
	})
	if runtime.GOOS == "windows" {
		return // the rest runs in the guest
	}
	for _, p := range []string{".agents/memories/kept.md", ".agents/old.md", ".agents/.hidden", ".agents/rules/old.md", ".claude/CLAUDE.md", ".claude/settings.json"} {
		write(t, filepath.Join(guest, p), "x")
	}
	argv := RemoveHostCopies(copies, guest)
	if out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for p, kept := range map[string]bool{".agents/memories/kept.md": true, ".claude/settings.json": true, ".agents/old.md": false, ".agents/.hidden": false, ".agents/rules": false, ".claude/CLAUDE.md": false} {
		if _, err := os.Stat(filepath.Join(guest, p)); (err == nil) != kept {
			t.Errorf("%s: kept %t, want %t", p, err == nil, kept)
		}
	}

	linked := t.TempDir()
	write(t, filepath.Join(linked, ".claude", "CLAUDE.md"), "x")
	if err := os.Symlink(filepath.Join(home, ".agents"), filepath.Join(linked, ".agents")); err != nil {
		t.Fatal(err)
	}
	argv = RemoveHostCopies(copies, linked)
	if out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput(); err == nil || !strings.Contains(string(out), "is a link") {
		t.Errorf("a linked .agents: %v, %s", err, out)
	}
	for _, p := range []string{filepath.Join(home, ".agents", "AGENTS.md"), filepath.Join(linked, ".claude", "CLAUDE.md")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("removed through a link: %v", err)
		}
	}
}

func TestEveryHarnessCopiesTheSharedAgentsFolder(t *testing.T) {
	want := HostCopy{Host: ".agents", Guest: ".agents", Except: []string{"memories", ".git"}}
	for _, p := range All {
		if !slices.ContainsFunc(p.HostConfig, func(c HostCopy) bool { return reflect.DeepEqual(c, want) }) {
			t.Errorf("%s does not copy .agents", p.Name)
		}
	}
}

func TestHostConfigLeavesOutALinkCycleAndStopsPastItsLimit(t *testing.T) {
	home := t.TempDir()
	write(t, filepath.Join(home, "cfg", "a.md"), "a")
	if err := os.Symlink(filepath.Join(home, "cfg"), filepath.Join(home, "cfg", "loop")); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	rep, err := StageHostConfig([]HostCopy{{Host: "cfg", Guest: "cfg"}}, home, t.TempDir(), 1)
	if err != nil || len(rep.Skipped) != 1 || rep.Skipped[0] != "~/cfg/loop (link cycle)" {
		t.Errorf("report = %+v, %v", rep, err)
	}
	big := t.TempDir()
	write(t, filepath.Join(big, "cfg", "huge"), strings.Repeat("x", 1<<20+1))
	if _, err := StageHostConfig([]HostCopy{{Host: "cfg", Guest: "cfg"}}, big, t.TempDir(), 1); err == nil || !strings.Contains(err.Error(), "1 MiB at ~/cfg/huge; copy less, raise the MiB with GLOV_HOST_CONFIG_MAX_MIB") {
		t.Errorf("an oversized copy = %v", err)
	}
}

func TestTheHostConfigLimitComesFromTheEnvironmentAndABadOneIsRefused(t *testing.T) {
	for value, want := range map[string]int{"": 256, "512": 512} {
		if got, err := HostConfigMiB(value); err != nil || got != want {
			t.Errorf("%q = %d, %v; want %d", value, got, err, want)
		}
	}
	for _, bad := range []string{"0", "-1", "+5", "1.5", "64MiB", " 64", "1048577", "99999999999999999999"} {
		if n, err := HostConfigMiB(bad); err == nil {
			t.Errorf("%q = %d, want an error", bad, n)
		}
	}
}

func TestEveryProfileCopiesNoCredentialsAndLinksItsRecords(t *testing.T) {
	for _, p := range All {
		for _, c := range p.HostConfig {
			for _, part := range strings.Split(c.Host+"/"+c.Guest, "/") {
				for _, n := range CredentialNames {
					if part == n || part == ".." || part == "" {
						t.Errorf("%s copies %+v", p.Name, c)
					}
				}
			}
		}
		for _, dir := range p.Sessions {
			if !strings.HasPrefix(SessionsTarget(p.Name, dir), SessionsGuestPath+"/"+p.Name+"/") {
				t.Errorf("%s records %s land at %s", p.Name, dir, SessionsTarget(p.Name, dir))
			}
		}
	}
}
