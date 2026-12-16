package execute_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

// A held recovery makes the zones, and the executor itself refuses what
// would install, start or serve an app, whatever list it is handed.
func TestHeldChange(t *testing.T) {
	d := desired(t)
	z := &d.Zones[0]
	a := &z.Apps[0]
	allowed := []diff.Change{
		{Kind: diff.CreateUser, Scope: z.Name, Zone: z},
		{Kind: diff.EnableLinger, Scope: z.Name, Zone: z},
		{Kind: diff.InstallFile, Scope: z.Name, Zone: z, File: &z.DropIn},
		{Kind: diff.InstallFile, Scope: diff.Firewall, File: &d.Firewall.Table},
		{Kind: diff.InstallFile, Scope: diff.Rights, File: &d.Rights},
		{Kind: diff.StartUnit, Scope: diff.Firewall, Unit: plan.FirewallUnit},
		{Kind: diff.ReloadUnit, Scope: diff.Firewall, Unit: plan.FirewallUnit},
		{Kind: diff.StartUnit, Scope: z.Name, Zone: z, Unit: z.Manager},
		{Kind: diff.RestartUnit, Scope: z.Name, Zone: z, Unit: z.Manager},
		{Kind: diff.EnableUnit, Scope: z.Name, Unit: "var-lib-hive-folders-app-music.mount"},
		{Kind: diff.StoreSecret, Scope: z.Name, Zone: z},
		{Kind: diff.RegistryLogin, Scope: z.Name, Zone: z},
		{Kind: diff.ZoneStop, Scope: z.Name, Zone: z, Unit: a.Unit},
		{Kind: diff.MountFolder, Scope: z.Name, Zone: z},
		{Kind: diff.CreateDir, Scope: z.Name, Zone: z, Dir: &z.QuadletDir},
	}
	for _, c := range allowed {
		if err := execute.HeldChange(c); err != nil {
			t.Errorf("%s %s is refused: %v", c.Kind, c.Unit, err)
		}
	}
	other := &d.Zones[1]
	refused := []diff.Change{
		{Kind: diff.ZoneStart, Scope: z.Name, Zone: z, Unit: a.Unit},
		{Kind: diff.ZoneRestart, Scope: z.Name, Zone: z, Unit: a.Unit},
		{Kind: diff.InstallFile, Scope: z.Name, Zone: z, File: &a.Container},
		{Kind: diff.InstallFile, Scope: z.Name, Zone: z, File: &plan.File{Path: plan.QuadletsDir + "/2000/zone.network"}},
		{Kind: diff.InstallFile, Scope: diff.Proxy, File: &d.Proxy.Caddyfile},
		{Kind: diff.InstallFile, Scope: "proxy", Zone: z, File: &plan.File{Path: plan.CaddyDir + "/sites/x.caddy"}},
		{Kind: diff.InstallFile, Scope: z.Name, Zone: z},
		{Kind: diff.Remove, Scope: diff.Proxy, Path: plan.CaddyDir + "/sites/x.caddy"},
		{Kind: diff.ReloadUnit, Scope: diff.Proxy, Unit: plan.ProxyUnit},
		{Kind: diff.ReloadUnit, Scope: z.Name, Zone: z, Unit: plan.ProxyUnit},
		{Kind: diff.StartUnit, Scope: z.Name, Zone: z, Unit: other.Manager},
		{Kind: diff.StartUnit, Scope: z.Name, Unit: "caddy.service"},
		{Kind: diff.RestartUnit, Scope: diff.Firewall, Unit: plan.FirewallUnit},
		{Kind: diff.EnableUnit, Scope: z.Name, Unit: "anything.service"},
		{Kind: diff.RemoveNetwork, Scope: z.Name, Zone: z},
		{Kind: "a-kind-added-later", Scope: z.Name, Zone: z},
	}
	for _, c := range refused {
		if err := execute.HeldChange(c); !errors.Is(err, execute.ErrHeld) {
			t.Errorf("%s %s %v is not refused: %v", c.Kind, c.Unit, c.File, err)
		}
	}
}

// RunHeld makes the held zones of a fresh machine: every user manager runs
// and no app does, the units that Run waits for after a start included.
// Handed an ordinary apply, it makes what a held recovery may and refuses
// the rest: no Quadlet file is installed and no app starts.
func TestRunHeld(t *testing.T) {
	d := desired(t)
	f := fresh(t, d)
	held, err := diff.CompareHeld(d, f)
	if err != nil || len(held.Refusals) > 0 {
		t.Fatal(err, held.Refusals)
	}
	m := statetest.NewMachine(f, d)
	var failed []string
	outcome := execute.RunHeld(held.Changes, m, f, func(c diff.Change, err error) { failed = append(failed, c.String()+": "+err.Error()) })
	testkit.Lines(t, "failures", failed, nil)
	if outcome.Made != len(held.Changes) || len(outcome.NotMade) > 0 {
		t.Errorf("made %d of %d, not made %d", outcome.Made, len(held.Changes), len(outcome.NotMade))
	}
	if len(m.Waited) != 0 {
		t.Errorf("waited for %v", m.Waited)
	}
	for _, z := range d.Zones {
		if !f.Units[z.Manager].Active {
			t.Errorf("%s does not run", z.Manager)
		}
	}
	if len(f.ZoneUnits) != 0 {
		t.Errorf("apps run while held: %v", f.ZoneUnits)
	}

	// An app that runs anyway is found where Run would wait for it.
	z := &d.Zones[0]
	f.ZoneUnits[state.ZoneUnitKey(z.UID, z.Apps[0].Unit)] = true
	failed = nil
	execute.RunHeld([]diff.Change{{Kind: diff.RestartUnit, Scope: z.Name, Zone: z, Unit: z.Manager, Text: "restart"}}, m, f,
		func(c diff.Change, err error) { failed = append(failed, err.Error()) })
	testkit.Lines(t, "an app that runs", failed, []string{"demo-clock.service runs while recovery is held"})
	delete(f.ZoneUnits, state.ZoneUnitKey(z.UID, z.Apps[0].Unit))

	release := changes(t, d, f)
	failed = nil
	outcome = execute.RunHeld(release, m, f, func(c diff.Change, err error) {
		if !errors.Is(err, execute.ErrHeld) {
			t.Errorf("%s: %v", c, err)
		}
		failed = append(failed, c.String())
	})
	if len(failed) == 0 {
		t.Fatal("an ordinary apply went through RunHeld")
	}
	for _, z := range d.Zones {
		names, _ := f.ReadDir(z.QuadletDir.Path)
		if len(names) != 0 {
			t.Errorf("installed while held: %v", names)
		}
	}
	if len(f.ZoneUnits) != 0 {
		t.Errorf("apps started while held: %v", f.ZoneUnits)
	}
	for _, done := range m.Done {
		if strings.Contains(done, ".container") || strings.Contains(done, "(re)start") || strings.Contains(done, "caddy") {
			t.Errorf("made while held: %s", done)
		}
	}
}
