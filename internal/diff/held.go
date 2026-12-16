package diff

import (
	"strings"

	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
)

// CompareHeld lists what a held recovery changes for the machine behind r
// to hold the zones of d without their apps: the firewall, the zones'
// accounts, settings and user managers, their logins and secrets, and the
// views of shared folders, as Compare has them. It plans no Quadlet file of
// a zone, no start of an app and no change of the web proxy: those wait for
// the release, which is an ordinary apply.
//
// The hold is kept by what is not on the machine, not by stopping anything:
// a user manager that starts, at boot too, finds no unit of an app. So an
// installed Quadlet file of a zone, or an app unit that runs, is refused.
func CompareHeld(d *plan.Desired, r state.Reader) (*Result, error) {
	return compare(d, r, true)
}

// heldApps refuses what would let an app of the zone run during a held
// recovery.
func (c *comparer) heldApps(z *plan.Zone) {
	if names := c.list(z.QuadletDir.Path); len(names) > 0 {
		shown := make([]string, len(names))
		for i, name := range names {
			shown[i] = printable(name)
		}
		c.refuse("%s: %s holds %s. A held recovery installs no unit of an app: it restores to a machine without any.",
			z.Name, z.QuadletDir.Path, strings.Join(shown, ", "))
	}
	if _, exists := c.users[z.User]; !exists || !c.systemUnit(z.Manager).Active {
		return
	}
	for _, a := range z.Apps {
		if c.zoneUnitActive(z.UID, a.Unit) {
			c.refuse("%s: %s runs during a held recovery. Nothing may start an app before the release.", z.Name, a.Unit)
		}
	}
}
