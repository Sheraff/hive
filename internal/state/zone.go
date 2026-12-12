package state

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/zone"
)

// ZoneName recognizes the account layout created by Hive. It does not
// prove who created a matching account. A fresh user can legitimately
// lack a home and units until the later steps of its first apply.
func (u User) ZoneName() (string, bool) {
	name, ok := strings.CutPrefix(u.Name, zone.UserPrefix)
	return name, ok && zone.ValidName(name) && zone.IsUID(u.UID) && u.GID == u.UID &&
		u.Home == plan.HomesDir+"/"+name && u.Shell == plan.Shell
}

// CheckPrune requires a unique, unchanged record. Deletion operates by
// name (userdel), UID (processes and units) and home (retained data).
func (u User) CheckPrune(users []User) error {
	if _, ok := u.ZoneName(); !ok {
		return fmt.Errorf("cannot verify %q as a Hive zone account. Check its name, UID, primary GID, home and shell", u.Name)
	}
	first, last := zone.SubIDs(u.UID)
	found := false
	for _, other := range users {
		if other == u && !found {
			found = true
			continue
		}
		// The executor also stops processes owned by the zone's sub-IDs.
		if other.UID >= first && other.UID <= last {
			return fmt.Errorf("a login UID falls in the sub-ID range of %q. Check the accounts before pruning", u.Name)
		}
		home := filepath.Clean(other.Home)
		if other.Name == u.Name || other.UID == u.UID || home == u.Home || strings.HasPrefix(home, u.Home+"/") {
			return fmt.Errorf("account %q changed or shares its name, UID or home. Check the accounts before pruning", u.Name)
		}
	}
	if !found {
		return fmt.Errorf("account %q disappeared. Check the accounts before pruning", u.Name)
	}
	return nil
}
