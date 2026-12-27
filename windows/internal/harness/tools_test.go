package harness

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToolScriptsAreMacOSs(t *testing.T) {
	paths, _ := filepath.Glob("../../../Sources/GlovCore/GuestTools/*.sh")
	if len(paths) != 1+len(OptionalTools) {
		t.Fatalf("scripts = %v", paths)
	}
	for _, path := range paths {
		want, _ := os.ReadFile(path)
		got, err := toolFiles.ReadFile("tools/" + filepath.Base(path))
		// A checkout may turn LF into CRLF in either copy.
		norm := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")) }
		if err != nil || !bytes.Equal(norm(got), norm(want)) {
			t.Errorf("%s differs from macOS's: copy it to windows/internal/harness/tools (%v)", filepath.Base(path), err)
		}
	}
}

func TestSelectTools(t *testing.T) {
	tools, err := SelectTools(nil)
	if err != nil || len(tools) != 1 || tools[0].Name != "base" {
		t.Fatalf("SelectTools(nil) = %+v, %v", tools, err)
	}
	tools, err = SelectTools([]string{"docker", "docker"})
	if err != nil || len(tools) != 2 || tools[1].Name != "docker" {
		t.Fatalf("SelectTools(docker, docker) = %+v, %v", tools, err)
	}
	for _, tool := range tools {
		if tool.Title == "" || len(tool.Hosts) == 0 || strings.Contains(tool.Script, "\r") {
			t.Errorf("%s: title %q, hosts %v", tool.Name, tool.Title, tool.Hosts)
		}
	}
	if _, err := SelectTools([]string{"podman"}); err == nil || !strings.Contains(err.Error(), "--with takes docker") {
		t.Errorf("SelectTools(podman) err = %v", err)
	}
}
