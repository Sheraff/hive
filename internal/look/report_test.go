package look

import (
	"io"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/testkit"
)

func TestCheckFailureOrder(t *testing.T) {
	var report Report
	report.Add("first", "passed", "")
	report.Add("second", "runs", "See hive status --app example-app")
	report.Add("third", "passed", "")
	report.Add("fourth", "runs", "Stopped.")
	var out strings.Builder
	term := Terminal{Writer: &out, Width: 24}
	report.Print(term)
	const want = "FAIL second runs See hive status --app example-app FAIL fourth runs Stopped. Passed checks 2 ok first passed ok third passed 2 checks failed. See failures above."
	if got := strings.Join(strings.Fields(out.String()), " "); !strings.HasSuffix(got, want) {
		t.Fatal(got)
	}
	testkit.Wants(t, "copyable command", out.String(), "hive status --app example-app")
	out.Reset()
	report.PrintFailures(term)
	if strings.Contains(out.String(), "passed") || strings.Contains(out.String(), "Passed checks") || strings.Count(out.String(), "  FAIL  ") != 2 {
		t.Fatal(out.String())
	}
}

func TestInspectionReports(t *testing.T) {
	var checks Report
	checks.Add("config", "the config is readable", "")
	checks.Add("apps/web", "the app runs", "It is stopped.\nCheck the unit.")
	checks.Close()
	const path = "/home/owner/Projects and documents/data"
	declared := Storage{Offline: true, Config: "/draft", App: "web", Mounts: []StorageMount{
		{Zone: "apps", App: "web", Kind: "volume", Name: "db", Path: path, Target: "/db", Access: "rw",
			AlsoUsedBy: []string{"apps/jobs"}, Removal: "Pruning this zone deletes it."},
	}}
	live := LiveStorage{Zones: []StorageZone{
		{Zone: "apps", Volumes: []LiveVolume{{
			Name: "db", Present: true, Comparison: "different",
			References: []VolumeUse{{Container: "jobs", State: "exited", Target: path, Access: "rw"}},
			Claims:     []VolumeUse{{Container: "web", Target: "/db", Access: "ro"}},
		}}},
		{Zone: "other", Problem: "Zone stopped."},
	}, ViewProblem: "Mount inventory unavailable."}
	for _, tt := range []struct {
		name  string
		write func(io.Writer)
		plain string
		want  []string
	}{
		{"checks", checks.Print, "ok    config: the config is readable\nFAIL  apps/web: the app runs\n      It is stopped.\n      Check the unit.\n2 checks, 1 FAILED.\n",
			[]string{"FAILED HOST", "ok config", "FAIL apps/web", "It is stopped. Check the unit."}},
		{"empty", Report{}.Print, "Nothing was checked.\n", []string{"UNKNOWN HOST Nothing was checked."}},
		{"declared", declared.Write, "\napps/web  volume  db -> /db  [rw]\n  Expected at " + path + "\n  Also declared by apps/jobs\n  Pruning this zone deletes it.\n",
			[]string{"DRAFT web", "Config /draft", "apps/web", "db -> /db [rw]", path, "Also declared by apps/jobs", "Pruning this zone deletes it."}},
		{"live", live.Write, "Podman named volumes. A reference can belong to a stopped container.\n" +
			"No sizes or file inspection. Unclaimed or retained volumes may still be needed.\n" +
			"apps/\"db\"  different\n  Podman    jobs  exited  \"" + path + "\"  rw\n  Declared  web  \"/db\"  ro\nother  UNKNOWN  Zone stopped.\n" +
			"Shared folder views on the host (app/folder). Other mounts and open files may still give access.\nUNKNOWN  Mount inventory unavailable.\n",
			[]string{"PARTIAL HOST", "Named volumes", "different", "Podman jobs exited", path, "Declared web", "other UNKNOWN", "Shared folder views", "UNKNOWN Mount inventory unavailable."}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var plain strings.Builder
			tt.write(&plain)
			if got := plain.String(); got != tt.plain {
				t.Fatalf("plain report changed: %q", got)
			}
			for _, width := range []int{36, 100} {
				var color, mono strings.Builder
				tt.write(Terminal{Writer: &color, Width: width, Color: true})
				tt.write(Terminal{Writer: &mono, Width: width})
				if got := mono.String(); got == color.String() || got != sgr.ReplaceAllString(color.String(), "") {
					t.Fatalf("width %d: %q vs %q", width, got, color.String())
				}
				testkit.Wants(t, "report", strings.Join(strings.Fields(mono.String()), " "), tt.want...)
				if tt.name == "declared" || tt.name == "live" {
					testkit.Wants(t, "intact path", mono.String(), path)
				}
			}
		})
	}
}
