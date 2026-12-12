package zone

import (
	"fmt"
	"strings"
)

// Account is a user or a group of the machine: its name and its number.
type Account struct {
	Name string
	ID   int
}

// Want is a zone that needs a user ID: its name and the ports its apps
// publish.
type Want struct {
	Name  string
	Ports []Published
}

// Published is one published port. Where says in which file and line it is
// written, for messages.
type Published struct {
	Port  int
	Where string
}

// AssignIDs gives every zone its user ID. It is worked out before anything
// else, because everything of a zone follows from its ID.
//
// A zone's ports decide: the block of 100 ports its apps publish in is the
// block of one ID, and that is the zone's. All its ports must be in that one
// block, and a user that already exists must have that ID. So the same
// config makes the same machine again, whatever the order zones were added.
//
// Only a zone that publishes nothing has no block to go by. It keeps the ID
// its user has, or gets the first free one, in the order of the names.
//
// users and groups are those of the machine. An ID is free when no zone, no
// user and no group has it: a zone's group gets the same number as its user.
func AssignIDs(wants []Want, users, groups []Account) (map[string]int, []string) {
	var problems []string
	problem := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}

	userID := map[string]int{}
	holder := map[int]string{} // who has an ID on the machine, in words
	for _, g := range groups {
		holder[g.ID] = "the group " + g.Name
	}
	for _, u := range users {
		userID[u.Name] = u.ID
		holder[u.ID] = "the user " + u.Name
	}
	inConfig := map[string]bool{}
	for _, w := range wants {
		inConfig[User(w.Name)] = true
	}

	ids := map[string]int{}
	zoneOf := map[int]string{} // the zone of the config that has an ID

	// A user that exists keeps its ID, and its zone's ports must agree.
	for _, w := range wants {
		uid, exists := userID[User(w.Name)]
		if !exists {
			continue
		}
		if !IsUID(uid) {
			problem("The user %s exists with ID %d, outside %d-%d. The firewall would not cover it. Keep the existing account and choose another zone name.",
				User(w.Name), uid, UIDFirst, UIDLast)
			continue
		}
		ids[w.Name] = uid
		zoneOf[uid] = w.Name
		first, last, hasPorts := Ports(uid)
		for _, p := range w.Ports {
			if portUID, ok := UIDOfPort(p.Port); ok && portUID == uid {
				continue
			}
			if !hasPorts {
				problem("%s: the zone %s cannot publish: its user %s has ID %d, which has no block of ports. The blocks end at %d (ID %d).",
					p.Where, w.Name, User(w.Name), uid, PortLast, LastUIDWithPorts())
				continue
			}
			problem("%s: port %d is outside the block of the zone %s, %d-%d. Its user %s exists with ID %d, and the ID gives the block. Check hive ports --zone %s --next against the unchanged target config. Update PublishPort and any corresponding reverse_proxy together.",
				p.Where, p.Port, w.Name, first, last, User(w.Name), uid, w.Name)
		}
	}

	// A zone that is not created yet and publishes: its ports give its ID.
	for _, w := range wants {
		if _, exists := userID[User(w.Name)]; exists || len(w.Ports) == 0 {
			continue
		}
		uid, ok := blockOf(w, problem)
		if !ok {
			continue
		}
		first, last, _ := Ports(uid)
		switch other, taken := zoneOf[uid]; {
		case taken:
			problem("zones/%s: its ports are in the block %d-%d, which is the block of the zone %s. Each zone has a block of its own. For a draft, check hive ports --zone %s --next against the unchanged target config. Update PublishPort and any corresponding reverse_proxy together.",
				w.Name, first, last, other, w.Name)
			continue
		case holder[uid] != "":
			advice := "Use the ports of another block. Check hive ports against the unchanged target config."
			if name, isZone := strings.CutPrefix(holder[uid], "the user "+UserPrefix); isZone && !inConfig[UserPrefix+name] {
				advice = fmt.Sprintf("Zone %s has no folder here but may retain data. Keep it and use another block. Run hive ports --zone %s --next against the unchanged target config.", name, w.Name)
			}
			problem("zones/%s: its ports are in the block %d-%d, which gives its user the ID %d, and %s has that ID. %s",
				w.Name, first, last, uid, holder[uid], advice)
			continue
		}
		ids[w.Name] = uid
		zoneOf[uid] = w.Name
	}
	if len(problems) > 0 {
		return nil, problems
	}

	// A zone that is not created yet and publishes nothing: the first free ID.
	for _, w := range wants {
		if _, done := ids[w.Name]; done {
			continue
		}
		id := 0
		for candidate := UIDFirst; candidate <= UIDLast; candidate++ {
			if holder[candidate] == "" && zoneOf[candidate] == "" {
				id = candidate
				break
			}
		}
		if id == 0 {
			return nil, []string{fmt.Sprintf("No ID is free between %d and %d for the zone %s.", UIDFirst, UIDLast, w.Name)}
		}
		ids[w.Name] = id
		zoneOf[id] = w.Name
	}
	return ids, nil
}

// blockOf returns the ID whose block holds every port of a zone. A port that
// is in no block, or in another block than the zone's first port, is a
// problem.
func blockOf(w Want, problem func(format string, args ...any)) (uid int, ok bool) {
	ok = true
	for i, p := range w.Ports {
		portUID, inBlocks := UIDOfPort(p.Port)
		if !inBlocks {
			problem("%s: port %d is not a port of the zones, which are %d-%d. \"hive ports --zone %s --next\" gives a free port.",
				p.Where, p.Port, PortFirst, PortLast, w.Name)
			ok = false
			continue
		}
		if i == 0 || uid == 0 {
			uid = portUID
			continue
		}
		if portUID != uid {
			first, last, _ := Ports(uid)
			problem("%s: port %d is outside the block of the zone %s, %d-%d. A zone has one block of %d ports. This range comes from the first declaration in this config. For a draft, check hive ports --zone %s --next on the unchanged target. Update the new app's PublishPort and any corresponding reverse_proxy together.",
				p.Where, p.Port, w.Name, first, last, PortBlock, w.Name)
			ok = false
		}
	}
	return uid, ok && uid != 0
}
