// Package assets holds the files that belong to the program and not to the
// machine's config: the firewall table of the zones and its unit, what every
// zone's user manager is given, and the units of hive's own service.
//
// They are part of the binary, so an installed hive always installs the
// files it was tested with.
package assets

import "embed"

//go:embed files
var files embed.FS

// The names below are paths inside files/.
const (
	// FirewallTable has one blank line, "@DNS@", where the rules for the
	// DNS servers of the machine's settings go (plan.FirewallTable).
	FirewallTable = "firewall/zones.nft"
	FirewallUnit  = "firewall/hive-zones-firewall.service"
	UserManager   = "zones/user-manager.conf"
	// What the settings of a zone's user manager end with when an app of
	// the zone is given the way to the socket of hive's service.
	UserManagerSocket = "zones/user-manager-socket.conf"
	ZoneHosts         = "zones/hosts"
	ZoneContainers    = "zones/containers.conf"
	// The units of hive's own service, installed by "hive setup".
	ServiceSocket = "service/hive.socket"
	ServiceUnit   = "service/hive.service"
	// The timer of the machine that has every zone updated, and the unit
	// that it starts. "hive setup" installs both.
	UpdateTimer = "service/hive-update.timer"
	UpdateUnit  = "service/hive-update.service"
)

// ZoneUnitLinks are the symbolic links of the zones' unit folder, by path
// inside that folder. They are written here because a Go binary cannot embed
// a link.
//
// A link to /dev/null switches a unit off: a zone cannot start it. Both need
// the system D-Bus, which a zone does not see.
var ZoneUnitLinks = map[string]string{
	"mpris-proxy.service":                     "/dev/null",
	"podman-user-wait-network-online.service": "/dev/null",
}

// Read returns the content of one embedded file. A missing name is a mistake
// in the program, not in the machine, so it panics; a test reads every name.
func Read(name string) []byte {
	data, err := files.ReadFile("files/" + name)
	if err != nil {
		panic("hive: embedded file missing: " + name)
	}
	return data
}
