package diff

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/zone"
)

// secrets checks both directions before anything changes: a Secret= line
// whose file is missing is refused, and a file that no line uses is noted.
// Only names are looked at here. The zones' stores are compared later, zone
// by zone (zoneSecrets).
func (c *comparer) secrets(d *plan.Desired) {
	zones := map[string]bool{}
	used := map[string]map[string]bool{} // app -> file -> used by a line
	for _, z := range d.Zones {
		zones[z.Name] = true
		for _, a := range z.Apps {
			used[a.Name] = map[string]bool{}
			for _, s := range a.Secrets {
				used[a.Name][s.File] = true
				if c.stat(s.Path).Kind != state.File {
					c.refuse("%s: Secret=%s needs the file %s, which is missing. Place it there as root, or remove the line.", a.Source, s.Name, s.Path)
				}
			}
		}
	}

	for _, name := range c.list(plan.SecretsDir) {
		path := plan.SecretsDir + "/" + name
		if c.stat(path).Kind != state.Dir {
			c.note("%s: hive does not know this file. Nothing uses it.", path)
			continue
		}
		files, isApp := used[name]
		if !isApp {
			c.note("%s: no app is named %s. Nothing uses this folder.", path, name)
			continue
		}
		for _, file := range c.list(path) {
			if !files[file] {
				c.note("%s/%s: no Secret= line of %s uses this file. It reaches no container.", path, file, name)
			}
		}
	}

	// The zones' logins to their registries: <zone>.json, nothing else.
	for _, name := range c.list(plan.RegistryDir) {
		if zoneName, isLogin := strings.CutSuffix(name, ".json"); !isLogin || !zones[zoneName] {
			c.note("%s/%s: no zone has this login file. Nothing uses it. (A zone's file is %s/<zone>.json.)", plan.RegistryDir, name, plan.RegistryDir)
		}
	}
}

// leftovers notes the users in the zones' range that no zone folder stands
// for. They are left running: only "hive prune" deletes a zone.
func (c *comparer) leftovers(d *plan.Desired, users []state.User) {
	zones := map[string]bool{}
	for _, z := range d.Zones {
		zones[z.Name] = true
	}
	sorted := append([]state.User{}, users...)
	// Stable: two user names can have one ID.
	slices.SortStableFunc(sorted, func(a, b state.User) int { return cmp.Compare(a.UID, b.UID) })
	for _, u := range sorted {
		if !zone.IsUID(u.UID) {
			continue
		}
		name, isZone := strings.CutPrefix(u.Name, zone.UserPrefix)
		switch {
		case !isZone:
			c.note("%s (ID %d) is in the range of zone users but was not made by hive. It is left alone.", u.Name, u.UID)
		case !zones[name]:
			c.note("%s (ID %d) has no folder zones/%s any more. Its containers and ports can remain active. Review hive storage --live and backups. Pruning deletes the entire zone home.", u.Name, u.UID, name)
		}
	}
}

// String is the change as the dry run prints it.
func (ch Change) String() string {
	return fmt.Sprintf("%s: %s", ch.Scope, ch.Text)
}
