package main_test

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// TestBrokerDependenciesStayNarrow fails if glov-broker starts pulling in
// glovd packages such as internal/service or internal/daemon. Keeping its
// dependency graph minimal avoids spurious broker changes on routine releases.
func TestBrokerDependenciesStayNarrow(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-f", "{{.ImportPath}}", ".")
	cmd.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps: %v\n%s", err, out)
	}

	allowed := []string{
		"github.com/akunzai/glov/guest/proto",
		"github.com/akunzai/glov/windows/cmd/glov-broker",
		"github.com/akunzai/glov/windows/internal/broker",
		"github.com/akunzai/glov/windows/internal/durable",
		"github.com/akunzai/glov/windows/internal/hcn",
		"github.com/akunzai/glov/windows/internal/hcs",
		"github.com/akunzai/glov/windows/internal/rpc",
		"github.com/akunzai/glov/windows/internal/winsec",
	}

	var unexpected []string
	for line := range strings.Lines(string(out)) {
		pkg := strings.TrimSpace(line)
		if !strings.HasPrefix(pkg, "github.com/akunzai/glov/") {
			continue
		}
		if !slices.Contains(allowed, pkg) {
			unexpected = append(unexpected, pkg)
		}
	}
	if len(unexpected) > 0 {
		t.Fatalf("glov-broker imported packages outside its narrow allowlist: %v", unexpected)
	}
}
