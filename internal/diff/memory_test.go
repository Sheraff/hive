package diff_test

import (
	"os"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/statetest"
)

// Apply the edits in order, starting with both zones at the default 4G.
func TestZoneMemoryChanges(t *testing.T) {
	cfg, problems := config.Load(os.DirFS("../../testdata/basic"))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	f := converged(t, desired(t))
	for _, step := range []struct{ host, sso, restart string }{
		{"4G", "8G", "sso"},
		{"4G", "2G", "sso"},
		{"6G", "2G", "shared"},
		{"6G", "", "sso"},
		{"6G", "6G", ""}, // explicit but equal to the default
		{"4G", "6G", "shared"},
	} {
		cfg.Zones[1].Memory = step.sso
		d, problems := plan.Build(cfg, map[string]int{"shared": 2000, "sso": 2001}, nil, step.host, plan.Sharing{})
		if len(problems) > 0 {
			t.Fatal(problems)
		}
		r := compare(t, d, f)
		var want []diff.Kind
		if step.restart != "" {
			want = []diff.Kind{diff.InstallFile, diff.ReloadSystemd, diff.RestartUnit}
		}
		if len(r.Refusals) > 0 || len(r.Changes) != len(want) {
			t.Fatalf("%+v: changes %v, refusals %v", step, lines(r.Changes), r.Refusals)
		}
		for i, ch := range r.Changes {
			if ch.Kind != want[i] || ch.Zone == nil || ch.Zone.Name != step.restart {
				t.Fatalf("%+v: unexpected change %s", step, ch)
			}
			statetest.Apply(f, d, ch)
		}
		if left := compare(t, d, f); len(left.Changes) != 0 || len(left.Refusals) != 0 {
			t.Fatalf("%+v: second apply would do %v", step, left)
		}
	}
}
