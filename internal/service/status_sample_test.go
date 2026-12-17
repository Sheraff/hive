package service

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
)

// scriptedZone runs the real status scripts, with systemctl, podman and
// sleep replaced by the given shell lines.
func scriptedZone(t *testing.T, units, ps, stats string) (*Server, *bytes.Buffer) {
	t.Helper()
	bin := t.TempDir()
	for name, body := range map[string]string{
		"systemctl": units,
		"podman":    "case $1 in\nstats) " + stats + " ;;\nps) " + ps + " ;;\n*) exit 99 ;;\nesac",
		"sleep":     ":",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var journal bytes.Buffer
	return &Server{Log: log.New(&journal, "", 0), Machine: machineFunc{inZone: func(ctx context.Context, uid int, r Run) (int, error) {
		cmd := exec.CommandContext(ctx, "/bin/sh", r.Command[1:]...)
		cmd.Env = []string{"PATH=" + bin}
		cmd.Stdout, cmd.Stderr = r.Stdout, r.Stderr
		err := cmd.Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode(), nil
		}
		return 0, err
	}}}, &journal
}

func unitText(name, load, active, sub string) string {
	return "printf 'Id=" + name + ".service\\nLoadState=" + load + "\\nActiveState=" + active + "\\nSubState=" + sub + "\\n\\n'\n"
}

func TestStateSample(t *testing.T) {
	var (
		web      = unitText("web", "loaded", "active", "running")
		db       = unitText("db", "loaded", "inactive", "dead")
		noDB     = unitText("db", "not-found", "inactive", "dead")
		ps       = `echo '[{"Names":["web"],"Id":"c1","State":"running","Status":"Up 1 hour (healthy)","ImageID":"i1"}]'`
		none     = "echo '[]'"
		stats    = "echo 'web|c1|1000|2000|3000|4|5000'"
		loud     = "; echo SECRET >&2; exit 1"
		noStats  = "echo SECRET; exit 125"
		declared = []string{"web", "db"}
	)
	for _, tc := range []struct {
		name             string
		apps             []string
		units, ps, stats string
		want             string // the states of the apps, or "" for an unknown zone
	}{
		{"success", declared, web + db, ps, stats, "running stopped"},
		{"missing unit", declared, web + noDB, ps, stats, "running missing"},
		{"missing unit, nonzero status", declared, web + noDB + "exit 4", ps, stats, "running missing"},
		{"missing unit, short block", declared, web + "printf 'Id=db.service\\nLoadState=not-found\\n'; exit 1", ps, stats, "running missing"},
		{"no containers", declared, db + unitText("web", "loaded", "inactive", "dead"), none, ":", "stopped stopped"},
		{"no apps", nil, ":", none, ":", ""},
		{"stats fail", declared, web + db, ps, noStats, "running stopped"},

		{"units fail, no output", declared, ":" + loud, ps, stats, ""},
		{"units fail, part of the output", declared, web + loud[2:], ps, stats, ""},
		{"units fail, all of the output", declared, web + db + loud[2:], ps, stats, ""},
		{"units fail, missing and unreported", declared, noDB + loud[2:], ps, stats, ""},
		{"units fail, no apps", nil, ":" + loud, none, ":", ""},
		{"units empty", declared, ":", ps, stats, ""},
		{"units cut", declared, web + "printf 'Id=db.service\\nLoadState=loaded\\n'", ps, stats, ""},
		{"units malformed", declared, "echo SECRET", ps, stats, ""},
		{"containers fail, no output", declared, web + db, ":" + loud, stats, ""},
		{"containers fail, empty list", declared, web + db, none + loud, stats, ""},
		{"containers fail, whole list", declared, web + db, ps + loud, stats, ""},
		{"containers fail, part of the list", declared, web + db, "printf '[{\"Names\":[\"SECRET'" + loud, stats, ""},
		{"containers empty", declared, web + db, ":", stats, ""},
		{"containers malformed", declared, web + db, "echo SECRET", stats, ""},
		{"containers null", declared, web + db, "echo null", stats, ""},
		{"both fail", declared, ":" + loud, ":" + loud, stats, ""},
		{"all fail", declared, ":" + loud, ":" + loud, noStats, ""},
	} {
		for mode, unmeasured := range map[string]bool{"stats": false, "no stats": true} {
			t.Run(tc.name+", "+mode, func(t *testing.T) {
				s, journal := scriptedZone(t, tc.units, tc.ps, tc.stats)
				z := &plan.Zone{Name: "apps", UID: ssoID}
				of := look.ZoneOf{Name: z.Name, UID: z.UID}
				for _, name := range tc.apps {
					z.Apps = append(z.Apps, plan.App{Name: name, Unit: name + ".service"})
					of.Apps = append(of.Apps, look.AppOf{Name: name, Unit: name + ".service"})
				}
				l := &looker{s: s, unmeasured: unmeasured}
				// The second look of a watch measures once.
				for range 2 {
					a := l.zone(t.Context(), z)
					picture := look.Build(now, "", []look.ZoneOf{of}, map[string]look.ZoneAnswers{z.Name: a}).Zones[0]
					var states []string
					for _, app := range picture.Apps {
						states = append(states, app.State)
					}
					if tc.want == "" && tc.name != "no apps" {
						if a.State != look.ZoneUnknown || a.Note == "" || a.Units != nil || a.Containers != nil || strings.Contains(a.Note, "SECRET") {
							t.Fatalf("not inconclusive: %+v", a)
						}
						for _, state := range states {
							if state != look.Unknown {
								t.Fatal(states)
							}
						}
						if !strings.Contains(journal.String(), "status of zone apps") {
							t.Fatal("the failure was not logged")
						}
						continue
					}
					if a.State != look.ZoneRunning || a.Note != "" || strings.Join(states, " ") != tc.want || journal.Len() != 0 {
						t.Fatalf("%+v %v %s", a, states, journal)
					}
					if tc.want != "" && states[0] == look.Running && (picture.Apps[0].MemoryBytes != nil) != (!unmeasured && tc.stats == stats) {
						t.Fatalf("memory %v", picture.Apps[0].MemoryBytes)
					}
				}
			})
		}
	}
}

// A script that was killed, or that could not be run, says nothing.
func TestStateSampleNeedsTheWholeScript(t *testing.T) {
	zones := &fakeZones{apps: map[string]fakeApp{"web": up}}
	z := &plan.Zone{Name: "apps", UID: ssoID, Apps: []plan.App{{Name: "web", Unit: "web.service"}}}
	for _, status := range []int{0, 4, 127, 137, -1} {
		s := &Server{Log: log.New(&bytes.Buffer{}, "", 0), Machine: machineFunc{inZone: func(ctx context.Context, uid int, r Run) (int, error) {
			_, err := zones.InZone(ctx, uid, r)
			return status, err
		}}}
		a := (&looker{s: s, unmeasured: true}).zone(t.Context(), z)
		if (a.State == look.ZoneRunning) != (status == 0) {
			t.Fatalf("status %d: %+v", status, a)
		}
	}
}
