package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/akunzai/glov/windows/internal/store"
)

// TestRestoredEgressTable runs testdata/restored-egress.json, which the Mac
// edition's tests read too, so both keep one rule for a revert's egress.
func TestRestoredEgressTable(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "restored-egress.json"))
	if err != nil {
		t.Fatal(err)
	}
	var table struct {
		Cases []struct {
			Name     string        `json:"name"`
			VM       string        `json:"vm"`
			MCP      bool          `json:"mcp"`
			Saved    store.Egress  `json:"saved"`
			Current  *store.Egress `json:"current"`
			Restored store.Egress  `json:"restored"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &table); err != nil {
		t.Fatal(err)
	}
	if len(table.Cases) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range table.Cases {
		t.Run(c.Name, func(t *testing.T) {
			e := restoredEgress(c.VM, c.Saved, c.Current)
			if c.MCP {
				narrowForMCP(&e, c.Current)
			}
			if !reflect.DeepEqual(normalized(e), normalized(c.Restored)) {
				t.Errorf("restored %+v, want %+v", e, c.Restored)
			}
		})
	}
}

// normalized reads an empty allowlist as none: vm.json writes either.
func normalized(e store.Egress) store.Egress {
	if len(e.Allow) == 0 {
		e.Allow = nil
	}
	return e
}
