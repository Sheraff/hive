//go:build vm

package vm

import (
	_ "embed"
	"fmt"
	"os"
	"strconv"
	"testing"
)

//go:embed operator_load.py
var operatorLoad string

// One owner doing routine reads while a second operator session changes
// another zone. Use a five-minute window for each round. The HTTPS sampler
// has its own loop, so even long changes are visible in the results.
func TestOperatorLoad(t *testing.T) {
	value := os.Getenv("HIVE_VM_LOAD_ROUNDS")
	if value == "" {
		t.Skip("set HIVE_VM_LOAD_ROUNDS and allow 5 minutes per round")
	}
	rounds, err := strconv.Atoi(value)
	if err != nil || rounds < 1 || rounds > 24 {
		t.Fatal("HIVE_VM_LOAD_ROUNDS must be between 1 and 24")
	}
	chain(t, step{"ordinary apps", installed}, step{"concurrent operator sessions", func(t *testing.T, m *machine) {
		start := m.started(t, "alpha", "web")
		m.must(t, asOwner+"owner hive status --app web --json >/dev/null")
		duration := 300
		if os.Getenv("HIVE_VM_LOAD_SMOKE") == "1" {
			duration = 30
		}
		for n := 1; n <= rounds; n++ {
			data := m.must(t, fmt.Sprintf("cd / && python3 - %d %d <<'PY'\n%s\nPY\n", n, duration, operatorLoad))
			t.Logf("round %d/%d\n%s", n, rounds, data)
			if start != m.started(t, "alpha", "web") {
				t.Fatal("web unexpectedly restarted")
			}
		}
		m.healthy(t, "alpha", "api", "web")
		m.healthy(t, "beta", "site")
	}})
}
