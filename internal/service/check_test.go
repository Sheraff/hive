package service

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/statetest"
)

// At boot systemd reports a unit in ExecStartPost as activating. Comparing
// the setup too soon recommends starting an app that finishes during check.
func TestCheckComparesUnitsAfterStartup(t *testing.T) {
	w := start(t)
	key := state.ZoneUnitKey(ssoID, "sso.service")
	w.state.ZoneUnits[key] = false
	checkDuringStartup(t, w, func() { w.state.ZoneUnits[key] = true })
}

func editableMachine(t *testing.T) *world {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(fixture)); err != nil {
		t.Fatal(err)
	}
	d := desired(t, dir)
	f, err := statetest.Converged(d)
	if err != nil {
		t.Fatal(err)
	}
	return startIn(t, dir, f, d)
}

// Removing a zone while check waits must not pair the original config with
// a shorter list of zones from a second read.
func TestCheckKeepsItsConfigDuringStartup(t *testing.T) {
	w := editableMachine(t)
	moved := filepath.Join(t.TempDir(), "sso")
	checkDuringStartup(t, w, func() {
		if err := os.Rename(filepath.Join(w.folder, "zones", "sso"), moved); err != nil {
			t.Error(err)
		}
	})
}

func checkDuringStartup(t *testing.T, w *world, change func()) {
	t.Helper()
	goodVerdicts(w.zones, w.desired)
	w.server.Now = time.Now
	w.server.startWait, w.server.startStep = time.Second, time.Millisecond
	w.zones.set("sso", fakeApp{active: "activating", sub: "start-post", result: "success", health: "healthy", started: 3})
	looks := 0
	w.zones.looked = func(uid int) {
		if uid == ssoID {
			looks++
			switch looks {
			case 1:
				change()
			case 2:
				w.zones.set("sso", up)
			}
		}
	}
	report, err := w.server.runChecks(context.Background(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if looks != 2 {
		t.Errorf("looked at sso %d times, want 2", looks)
	}
	// Neither the initial check nor a later startup poll needs resource usage.
	for _, cmd := range w.zones.commands() {
		if strings.Contains(cmd, "hive-status ") && !strings.Contains(cmd, "hive-status none ") {
			t.Errorf("unnecessary resource sampling during check: %s", cmd)
		}
	}
	for _, c := range report.Checks {
		if !c.OK {
			t.Errorf("%s: %s", c.Part, c.Problem)
		}
	}
}

// A change to just the image leaves every site and health check passing
// for the old image. An apply must not certify the new, unapplied config.
func TestApplyDetectsConfigEditedDuringPreflight(t *testing.T) {
	w := editableMachine(t)
	goodVerdicts(w.zones, w.desired)
	path := filepath.Join(w.folder, "zones/shared/demo-clock/demo-clock.container")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	edited := bytes.Replace(before, []byte("demo-clock:main"), []byte("demo-clock:next"), 1)
	if bytes.Equal(edited, before) {
		t.Fatal("fixture has no image to edit")
	}

	held := w.holdChanges()
	var output bytes.Buffer
	ended := w.hiveTo(&output, "apply", "--all")
	await(t, "apply preflight", held.reached)
	err = os.WriteFile(path, edited, 0o644)
	close(held.goOn)
	if err != nil {
		t.Fatal(err)
	}
	status := ending(t, "apply", ended)
	if status != 1 || !strings.Contains(output.String(), "config changed during apply") ||
		!strings.Contains(output.String(), "hive apply --all --dry-run") || strings.Contains(output.String(), "all hold") {
		t.Fatalf("status %d after the edit: %s", status, output.String())
	}
	if len(w.changer.Done) != 0 {
		t.Fatalf("unexpected changes: %v", w.changer.Done)
	}
	if out, stderr, code := w.hive("apply", "--all", "--dry-run"); code != 0 || !strings.Contains(out, "demo-clock.container") {
		t.Fatalf("pending edit absent from preview: %d %s %s", code, out, stderr)
	}
}
