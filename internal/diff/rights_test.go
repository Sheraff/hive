package diff_test

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

// The zone hooks (ID 2000) with the apps receiver and helper, and the zone
// web (ID 2001) with site. A test gives the apps of hooks a right on hive,
// and receiver the folder of hive's socket.
const (
	receiverFile = "/etc/containers/systemd/users/2000/receiver.container"
	hooksDropIn  = "/etc/systemd/system/user@2000.service.d/hive-zone.conf"

	theRight = "[rights]\nmay = update\n"
	plainly  = "[Container]\nImage=x/receiver:main\nPublishPort=127.0.0.1:20000:8080\n"
)

// asking is the plan of that config: with the right for the apps of hooks,
// and with the folder of the socket in receiver's container, or without.
func asking(t *testing.T, right, socket bool) *plan.Desired {
	t.Helper()
	files := fstest.MapFS{
		"Caddyfile": {Data: []byte("import sites/*.caddy\n")},
		"zones/hooks/receiver/receiver.container": {Data: []byte(plainly)},
		"zones/hooks/helper/helper.container":     {Data: []byte("[Container]\nImage=x/helper:main\n")},
		"zones/web/site/site.container":           {Data: []byte("[Container]\nImage=x/site:main\nPublishPort=127.0.0.1:20100:3000\n")},
	}
	if right {
		files["zones/hooks/receiver/hive.conf"] = &fstest.MapFile{Data: []byte(theRight)}
		files["zones/hooks/helper/hive.conf"] = &fstest.MapFile{Data: []byte(theRight)}
	}
	if socket {
		files["zones/hooks/receiver/receiver.container"] = &fstest.MapFile{Data: []byte(plainly + config.SocketLine + "\n")}
	}
	cfg, problems := config.Load(files)
	if len(problems) > 0 {
		t.Fatalf("the config has problems: %v", problems)
	}
	d, problems := plan.Build(cfg, map[string]int{"hooks": 2000, "web": 2001}, nil, "4G", plan.Sharing{})
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	return d
}

// kinds counts the changes of a zone by their kind.
func kinds(changes []diff.Change, zone string) map[diff.Kind]int {
	count := map[diff.Kind]int{}
	for _, c := range changes {
		if c.Scope == zone {
			count[c.Kind]++
		}
	}
	return count
}

// Giving a zone the folder of hive's socket, and taking it out, changes
// the settings of the zone's user manager and the file of the app together,
// and each needs the other: a container with the Volume= line does not
// start in a zone that does not have the folder. So the file is in place
// when the user manager is restarted, the restart is the only start of the
// zone's apps, and every app of the zone starts once, from its new file.
// No other zone is touched. The table of rights is written first: a right
// that is taken away is gone before anything is restarted.
func TestTheSocketIsGivenAndTakenOut(t *testing.T) {
	tests := []struct {
		name          string
		before, after [2]bool // the right, the socket
		file          string
	}{
		{"given", [2]bool{false, false}, [2]bool{true, true}, "its content differs"},
		{"given to an app that had the right", [2]bool{true, false}, [2]bool{true, true}, "its content differs"},
		{"taken out with the right", [2]bool{true, true}, [2]bool{false, false}, "its content differs"},
		{"taken out, and the right is kept", [2]bool{true, true}, [2]bool{true, false}, "its content differs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := converged(t, asking(t, tt.before[0], tt.before[1]))
			d := asking(t, tt.after[0], tt.after[1])
			result := compare(t, d, f)
			testkit.Lines(t, "refusals", result.Refusals, nil)
			want := []string{
				"rights: replace /etc/hive/zone-rights: its content differs",
				"hooks: replace " + hooksDropIn + ": its content differs",
				"hooks: make systemd read its units again",
				"hooks: replace " + receiverFile + ": " + tt.file,
				"hooks: " + restartText,
			}
			if tt.before[0] == tt.after[0] {
				want = want[1:] // the table stays as it is
			}
			testkit.Lines(t, "changes", lines(result.Changes), want)

			// However the list is written: one restart of the user
			// manager, after the file, and no start of an app besides.
			count := kinds(result.Changes, "hooks")
			if count[diff.RestartUnit] != 1 || count[diff.ZoneRestart]+count[diff.ZoneStart]+count[diff.StartUnit] != 0 {
				t.Errorf("the apps of the zone are started more than once, or not by the restart of their user manager: %v", count)
			}
			last := result.Changes[len(result.Changes)-1]
			if last.Kind != diff.RestartUnit || last.Unit != "user@2000.service" {
				t.Errorf("the last change is %q: the user manager is restarted with something still to install", last)
			}
			if len(kinds(result.Changes, "web")) != 0 {
				t.Errorf("the zone web is changed: %q", lines(result.Changes))
			}

			for _, c := range result.Changes {
				statetest.Apply(f, d, c)
			}
			testkit.Lines(t, "changes left after carrying them out", lines(compare(t, d, f).Changes), nil)
			for _, unit := range []string{"receiver.service", "helper.service"} {
				if !f.ZoneUnits[state.ZoneUnitKey(2000, unit)] {
					t.Errorf("%s does not run after the changes", unit)
				}
			}
		})
	}
}

// A right alone, with nothing mounted for it, is one change: the table
// that the service reads. Nothing is restarted for it, in either direction.
func TestARightAloneIsOneChange(t *testing.T) {
	const table = "rights: replace /etc/hive/zone-rights: its content differs"
	for _, given := range []bool{true, false} {
		f := converged(t, asking(t, !given, false))
		d := asking(t, given, false)
		result := compare(t, d, f)
		testkit.Lines(t, "refusals", result.Refusals, nil)
		testkit.Lines(t, "changes", lines(result.Changes), []string{table})
		if c := result.Changes[0]; c.Kind != diff.InstallFile || c.File == nil || strings.Contains(string(c.File.Content), "hooks = update") != given {
			t.Errorf("the right given: %v, and the table to install:\n%s", given, c.File.Content)
		}
		statetest.Apply(f, d, result.Changes[0])
		testkit.Lines(t, "changes left after carrying it out", lines(compare(t, d, f).Changes), nil)
	}
}
