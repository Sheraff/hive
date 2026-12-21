// Package rights decides who may ask what of hive's service.
//
// The service learns one thing about a caller, from the kernel: the user ID
// at the other end of the connection, when the connection is made. Who turns
// that number into a kind of caller, and May says what that caller may do.
// Both only compute.
//
// Root and the owner may do everything but what is the owner's alone
// (OwnerOnly). A zone may do what the config gives it, which is written
// per app (the line "may" of an app's hive.conf) and installed by "hive
// apply" as one table for the service to read (Table). Nobody else may do
// anything.
//
// A right is a zone's, never one app's: the kernel names a caller by its
// user ID, and every container of a zone is the same caller.
package rights

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/zone"
)

// Action is one thing that can be asked of the service.
type Action string

const (
	Hello    Action = "hello"    // who am I, and which hive is this
	Storage  Action = "storage"  // live Podman volume metadata
	History  Action = "history"  // recent image changes
	Status   Action = "status"   // look at the apps
	Logs     Action = "logs"     // read an app's output
	Check    Action = "check"    // run every check
	Recovery Action = "recovery" // inspect or change the release policy
	Restart  Action = "restart"  // restart one app or all apps in a zone
	Update   Action = "update"   // signal an automatic check for one app
	Shell    Action = "shell"    // run a command inside an app's container
	DryRun   Action = "dry-run"  // what "hive apply" would change
	Apply    Action = "apply"    // make the machine match the config
	Prune    Action = "prune"    // delete zones whose folder is gone
	Backup   Action = "backup"   // capture or restore a backup, release a recovery
)

// Actions lists every action, for tests and for messages.
var Actions = []Action{Hello, Status, Storage, History, Logs, Check, Recovery, Restart, Update, Shell, DryRun, Apply, Prune, Backup}

// Grantable lists the actions that the config can give to an app, and so to
// its zone (the line "may" of an app's hive.conf). Everything else is for
// root and the owner alone, whatever a config says.
var Grantable = []Action{Update}

// OwnerOnly lists the actions of the owner alone: not root's, whose files
// would not be the owner's, and never a zone's. A backup is written and
// read by the owner's own command, as the owner.
var OwnerOnly = []Action{Backup}

// Kind is what a caller is to hive.
type Kind int

const (
	Other Kind = iota // any other user of the machine
	Root
	Owner
	Zone // a zone's user, or a process under one of the zone's sub-IDs
)

// Caller is who is at the other end of a connection.
type Caller struct {
	Kind Kind
	UID  int
	// Name is the user name, when the ID has one.
	Name string
	// Zone is the name of the zone, for a Zone. It is empty when the ID is
	// in the zones' ranges and no zone has it.
	Zone string
	// SubID says that the ID is one of the zone's sub-IDs: a user inside
	// one of its containers, other than the container's root.
	SubID bool
}

// User is one user of the machine.
type User struct {
	Name string
	UID  int
}

// Who works out what the user ID uid is to hive. owner is the name of the
// owner in hive's settings (empty when the settings cannot be read: then
// nobody is the owner). users are the users of the machine.
//
// A zone is recognised by the number alone, never by a name: the ID of a
// zone user, or an ID in a zone user's block of sub-IDs, is a zone's, whether
// or not the owner's name was given to it.
func Who(uid int, owner string, users []User) Caller {
	c := Caller{UID: uid}
	byID := map[int]string{}
	for _, u := range users {
		byID[u.UID] = u.Name
	}
	c.Name = byID[uid]

	zoneUID, subID, isZone := ZoneOf(uid)
	switch {
	case uid == 0:
		c.Kind = Root
	case isZone:
		c.Kind = Zone
		c.SubID = subID
		if name, ok := byID[zoneUID]; ok && len(name) > len(zone.UserPrefix) && name[:len(zone.UserPrefix)] == zone.UserPrefix {
			c.Zone = name[len(zone.UserPrefix):]
		}
	case owner != "" && c.Name == owner:
		c.Kind = Owner
	}
	return c
}

// ZoneOf reports whether a user ID is a zone's, by the number alone: the ID
// of a zone's user, or one of a zone's block of sub-IDs (a user inside one
// of its containers; subID then). zoneUID is the ID of the zone's user: all
// those IDs are one caller to hive.
func ZoneOf(uid int) (zoneUID int, subID, ok bool) {
	switch {
	case zone.IsUID(uid):
		return uid, false, true
	case uid/zone.SubIDCount >= zone.UIDFirst && uid/zone.SubIDCount <= zone.UIDLast:
		return uid / zone.SubIDCount, true, true
	}
	return 0, false, false
}

// Table lists what each zone may ask, by the zone's name. A zone that is
// not in it may ask nothing.
type Table map[string][]Action

// May reports whether a caller may ask for an action. zones is what the
// installed config gives each zone. With false, why says who was refused
// and for what reason, in one sentence.
func May(c Caller, a Action, zones Table) (ok bool, why string) {
	switch c.Kind {
	case Owner:
		return true, ""
	case Root:
		if slices.Contains(OwnerOnly, a) {
			return false, fmt.Sprintf("hive refuses root: only the owner of this machine's hive may ask for %q. Run the command as the owner, without sudo.", a)
		}
		return true, ""
	case Zone:
		var may []Action
		if c.Zone != "" {
			may = zones[c.Zone]
		}
		// The table is written by "hive apply", and is read here as if it
		// were not: an action that no config can give is given by no table.
		if slices.Contains(may, a) && slices.Contains(Grantable, a) && !slices.Contains(OwnerOnly, a) {
			return true, ""
		}
		has := "No right on hive is given to it."
		if words := words(may); c.Zone != "" && words != "" {
			has = "It may ask for: " + words + "."
		}
		return false, fmt.Sprintf("hive refuses %s: %s may not ask for %q. %s", c, zoneWord(c), a, has)
	}
	return false, fmt.Sprintf("hive refuses %s: only root and the owner of this machine's hive may use it.", c)
}

// words writes the actions of a list that a config can give, separated by
// spaces, as a hive.conf and the table have them.
func words(actions []Action) string {
	var out []string
	for _, a := range actions {
		if slices.Contains(Grantable, a) {
			out = append(out, string(a))
		}
	}
	return strings.Join(out, " ")
}

// Grant is one line of the table: what a zone may ask, and the apps whose
// hive.conf says so.
type Grant struct {
	Zone string
	May  []Action
	Apps []string
}

// FormatTable is the table as "hive apply" installs it, for these grants,
// in their order. A zone without an action has no line.
func FormatTable(grants []Grant) []byte {
	var b strings.Builder
	b.WriteString(`# What each zone may ask of hive's service. Written by "hive apply" from the
# apps' hive.conf files in the config folder (the line "may" under [rights]):
# edit those, not this file. The service reads it again for every request.
#
# A right is written for one app and holds for its zone: the service knows a
# caller by its user ID alone, and every container of a zone is the same
# caller. Root and the owner may ask everything and are not listed.
`)
	for _, g := range grants {
		fmt.Fprintf(&b, "\n# for %s\n%s = %s\n", strings.Join(g.Apps, ", "), g.Zone, words(g.May))
	}
	return []byte(b.String())
}

// ParseTable reads the installed table: one "zone = actions" per line. It
// returns what is wrong with it, one sentence per problem; with problems
// there is no table, and no zone may ask anything.
func ParseTable(content []byte) (Table, []string) {
	table := Table{}
	var problems []string
	problem := func(n int, format string, args ...any) {
		problems = append(problems, fmt.Sprintf("line %d: ", n)+fmt.Sprintf(format, args...))
	}
	for i, raw := range strings.Split(string(content), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, found := strings.Cut(line, "=")
		name = strings.TrimSpace(name)
		switch {
		case !found || !zone.ValidName(name):
			problem(i+1, "a line is \"zone = actions\".")
			continue
		case table[name] != nil:
			problem(i+1, "the zone %s is there twice.", name)
			continue
		}
		table[name] = []Action{}
		for _, word := range strings.Fields(value) {
			if !slices.Contains(Grantable, Action(word)) {
				problem(i+1, "%q is not an action that a zone can be given.", word)
				continue
			}
			table[name] = append(table[name], Action(word))
		}

	}
	if len(problems) > 0 {
		return nil, problems
	}
	return table, nil
}

func zoneWord(c Caller) string {
	if c.Zone == "" {
		return "it"
	}
	return "the zone " + c.Zone
}

// String names a caller for messages and for the log.
func (c Caller) String() string {
	switch c.Kind {
	case Root:
		return "root"
	case Owner:
		return fmt.Sprintf("the owner, %s (ID %d)", c.Name, c.UID)
	case Zone:
		who := "the zone " + c.Zone
		if c.Zone == "" {
			who = "an ID of the zones' range that no zone has"
		}
		if c.SubID {
			return fmt.Sprintf("%s (ID %d, a user inside one of its containers)", who, c.UID)
		}
		return fmt.Sprintf("%s (ID %d)", who, c.UID)
	}
	if c.Name == "" {
		return fmt.Sprintf("the user with ID %d", c.UID)
	}
	return fmt.Sprintf("the user %s (ID %d)", c.Name, c.UID)
}
