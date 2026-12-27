package hostmount

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSyncMakesTheUnitsMatch(t *testing.T) {
	var ran, cleaned []string
	var fail string
	u := &Units{dir: t.TempDir(), exe: "/usr/local/bin/glov-guest",
		ctl: func(args ...string) error {
			ran = append(ran, strings.Join(args, " "))
			if fail != "" && strings.Contains(ran[len(ran)-1], fail) {
				return errors.New("no")
			}
			return nil
		},
		check: func(p string) error {
			if strings.Contains(p, "full") {
				return errors.New("holds files")
			}
			return nil
		},
		clean: func(p string) { cleaned = append(cleaned, p) }}
	sync := func(shares ...Share) map[string]string {
		t.Helper()
		ran, cleaned = nil, nil
		res, err := u.Sync(SyncParams{shares})
		if err != nil {
			t.Fatal(err)
		}
		return res.Problems
	}
	notes := Share{Name: "notes", Path: `/mnt/c/a b%$"x`}
	if p := sync(notes); len(p) != 0 || !slices.Equal(ran, []string{"daemon-reload", "enable --now glov-mount-notes.service"}) {
		t.Fatal(p, ran)
	}
	text, _ := os.ReadFile(filepath.Join(u.dir, "glov-mount-notes.service"))
	if !strings.Contains(string(text), `ExecStart=/usr/local/bin/glov-guest mount-share notes "/mnt/c/a b%%$$\"x"`+"\n") {
		t.Errorf("%s", text)
	}
	if sync(notes); !slices.Equal(ran, []string{"enable --now glov-mount-notes.service"}) || cleaned != nil {
		t.Error("unchanged", ran, cleaned)
	}
	notes.ReadOnly = true
	if sync(notes); len(ran) != 3 || !slices.Equal(cleaned, []string{notes.Path}) {
		t.Error("read-only now", ran, cleaned)
	}
	fail = "bad"
	p := sync(Share{Name: "full", Path: "/mnt/c/full"}, Share{Name: "bad", Path: "/mnt/c/bad"}, Share{Name: "good", Path: "/mnt/c/good"})
	if len(p) != 2 || p["full"] == "" || p["bad"] == "" || !slices.Contains(ran, "enable --now glov-mount-good.service") {
		t.Error(p, ran)
	}
	sync()
	if left, _ := os.ReadDir(u.dir); len(left) != 0 {
		t.Error("left", left)
	}
	for _, s := range []Share{{Name: "a b", Path: "/mnt/x"}, {Name: "", Path: "/mnt/x"}, {Name: "--ro", Path: "/mnt/x"}, {Name: "x", Path: "/etc"},
		{Name: "x", Path: "/mnt/../etc"}, {Name: "x", Path: "/mnt/a\nExecStart=/bin/sh"}} {
		if _, err := u.Sync(SyncParams{[]Share{s}}); err == nil {
			t.Errorf("%+v taken", s)
		}
	}
}

func TestAFolderWithFilesIsNotHidden(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "old"), nil, 0o600)
	if err := checkNew(dir); err == nil {
		t.Error("taken")
	}
}
