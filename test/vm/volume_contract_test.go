//go:build vm

package vm

import (
	"os/exec"
	"strings"
	"testing"
)

// Optional integration test. Only synthetic metadata enters jq.
func TestVolumeContract(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("requires jq")
	}
	chain(t, step{"normal installation", installed}, step{"backup metadata selection", func(t *testing.T, m *machine) {
		selectRow := func(expected bool) {
			t.Helper()
			inventory := m.must(t, asOwner+"owner hive storage --live --json")
			c := exec.Command("jq", "-se", "--arg", "zone", "alpha", "--arg", "name", "api-data", "--arg", "app", "api", "--arg", "target", "/data", "-f", "../../examples/backup-inventory/select.jq")
			c.Stdin = strings.NewReader(inventory)
			row, err := c.CombinedOutput()
			if expected {
				if err != nil || !strings.Contains(string(row), `"volume": "api-data"`) {
					t.Fatalf("expected a manifest, got %s: %v", row, err)
				}
			} else if err == nil || len(row) > 0 {
				t.Fatalf("expected refusal, got %s", row)
			}
		}
		selectRow(true)
		m.must(t, "sed -i 's|^Volume=api-data:/data$|Volume=api-data:/new:ro|' "+configDir+"/zones/alpha/api/api.container")
		selectRow(false)
	}})
}
