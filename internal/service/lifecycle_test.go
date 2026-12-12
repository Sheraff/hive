package service

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

type savedPolicy struct{ recovery.Store }

func (savedPolicy) Read(k recovery.Key) (recovery.Record, error) {
	image := id("image of " + k.App)
	return recovery.Record{Key: k, Version: 1, Current: image, CurrentDigest: "sha256:" + image, Held: true}, nil
}

// The baseline and guarded unit are installed, but activation was
// interrupted. The healthy native container has the same image ID.
func TestGuardedAdoptionDrift(t *testing.T) {
	unit := config.DraftContainer{Name: "notes", Image: "registry.example/notes:latest", Check: "wget -q -O /dev/null http://127.0.0.1:8080/version"}.Render()
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                        volumesConfig["Caddyfile"],
		"zones/apps/notes/notes.container": unit,
		"zones/apps/notes/hive.conf":       "[updates]\npolicy=automatic\n",
	})
	d := desired(t, dir)
	f, err := statetest.Converged(d)
	if err != nil {
		t.Fatal(err)
	}
	w := startIn(t, dir, f, d)
	w.zones.apps = map[string]fakeApp{"notes": up}
	w.server.Releases = savedPolicy{}
	w.server.Machine = machineFunc{Machine: w.zones, inZone: func(ctx context.Context, uid int, r Run) (int, error) {
		if len(r.Command) > 3 && r.Command[3] == "hive-detail" {
			fmt.Fprintf(r.Stdout, "[{\"State\":{\"Status\":\"running\",\"Health\":{\"Status\":\"healthy\"}}}]\n%s\n[]\n%s\n", separator, separator)
			return 0, nil
		}
		return w.zones.InZone(ctx, uid, r)
	}}
	a := w.statusJSON("--app", "notes").Zones[0].Apps[0]
	if !a.Up() || a.Release == nil || !a.Release.Held || a.Image != "registry.example/notes:latest" || a.Release.VerifiedDigest != "sha256:"+a.ImageID {
		t.Fatalf("invalid fixture: %+v", a)
	}
	out, diag, code := w.hive("diagnose", "--app", "notes")
	t.Log(code, out, diag)
	if code != 1 || !strings.Contains(a.Release.Problem, "--refresh") || !strings.Contains(out, "--refresh") {
		t.Fatal("native unit presented as a settled guarded release")
	}
}

func TestLocalReleaseDescription(t *testing.T) {
	for _, source := range []string{"localhost/notes:dev", "localhost:5000/notes:dev"} {
		r := recovery.Result{OK: true, Outcome: recovery.Status, Policy: recovery.Manual, Record: recovery.Record{
			Key: recovery.Key{Source: source}, Version: 1, Held: true,
		}}
		info := describeRelease(r, look.App{})
		local := source == "localhost/notes:dev"
		if !info.Held || info.Local != local || strings.Contains(info.Description(), "automatic updates") == local {
			t.Fatalf("%s: %+v %q", source, info, info.Description())
		}
	}
}
