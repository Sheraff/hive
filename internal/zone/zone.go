// Package zone holds the names and numbers that follow from a zone's name and
// user ID: its Linux user, its sub-IDs and its block of ports.
//
// The same numbers are written in the firewall table that hive installs
// (internal/assets/files/firewall/zones.nft). A test checks that they agree.
package zone

import (
	"fmt"
	"regexp"
)

const (
	// Zone users have an ID in this range. The firewall table names it.
	UIDFirst = 2000
	UIDLast  = 2999

	// A zone's sub-IDs are block number <user ID>: 65536 IDs from
	// <user ID> * 65536. The block follows from the user ID and never
	// changes, so files in volumes keep their owner.
	SubIDCount = 65536

	// A zone's ports are block number <user ID> - 2000: 100 ports from
	// 20000 on. The blocks end where Linux takes source ports from.
	PortFirst = 20000
	PortBlock = 100
	PortLast  = 32699

	// The Linux user of a zone is its name with this in front.
	UserPrefix = "hive-"
)

// NameRule says in words what ValidName accepts, for error messages.
const NameRule = "lowercase letters, digits and dashes, starting with a letter, 27 characters at most"

// 27 characters: with "hive-" in front, a user name has 32 at most.
var nameForm = regexp.MustCompile(`^[a-z][a-z0-9-]{0,26}$`)

// ValidName reports whether name can be the name of a zone or of an app.
func ValidName(name string) bool {
	return nameForm.MatchString(name)
}

// NotAName says why a word that was given as the name of a zone or of an
// app cannot be one, and nothing when it can. what is "a zone" or "an app".
func NotAName(what, name string) string {
	if ValidName(name) {
		return ""
	}
	return fmt.Sprintf("%q cannot be %s: %[2]s name is made of %s.", name, what, NameRule)
}

// User is the name of the Linux user of a zone.
func User(name string) string {
	return UserPrefix + name
}

// Manager is the unit of the systemd user manager of the zone user uid.
func Manager(uid int) string {
	return fmt.Sprintf("user@%d.service", uid)
}

// DropIn is where the settings of that user manager are installed. systemd
// applies them to everything the zone runs; a command that hive runs in the
// zone is given the same ones.
func DropIn(uid int) string {
	return fmt.Sprintf("/etc/systemd/system/%s.d/hive-zone.conf", Manager(uid))
}

// IsUID reports whether id is in the range of zone users.
func IsUID(id int) bool {
	return id >= UIDFirst && id <= UIDLast
}

// SubIDs gives the first and last sub-ID of the zone user uid.
func SubIDs(uid int) (first, last int) {
	first = uid * SubIDCount
	return first, first + SubIDCount - 1
}

// Ports gives the block of ports of the zone user uid. ok is false when the
// ID is past the last block: there are fewer blocks than IDs.
func Ports(uid int) (first, last int, ok bool) {
	first = PortFirst + (uid-UIDFirst)*PortBlock
	last = first + PortBlock - 1
	return first, last, uid >= UIDFirst && last <= PortLast
}

// UIDOfPort gives the zone user ID whose block holds port. ok is false when
// the port is in no block.
func UIDOfPort(port int) (uid int, ok bool) {
	if port < PortFirst || port > PortLast {
		return 0, false
	}
	return UIDFirst + (port-PortFirst)/PortBlock, true
}

// LastUIDWithPorts is the highest user ID that still has a block of ports.
func LastUIDWithPorts() int {
	return UIDFirst + (PortLast+1-PortFirst)/PortBlock - 1
}

// FirewallIDs is how the firewall table must name the zones: the range of
// user IDs, then the range of all their sub-IDs.
func FirewallIDs() string {
	first, _ := SubIDs(UIDFirst)
	_, last := SubIDs(UIDLast)
	return fmt.Sprintf("%d-%d, %d-%d", UIDFirst, UIDLast, first, last)
}
