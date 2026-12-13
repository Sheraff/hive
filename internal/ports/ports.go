// Package ports draws the port map: the block of every zone and what is
// published in it. The map is the .container files; nothing else is kept.
package ports

import (
	"cmp"
	"fmt"
	"io"
	"slices"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/zone"
)

// Zone is one zone's block of ports.
type Zone struct {
	Name        string
	User        string
	UID         int
	First, Last int
	// HasFolder is false for a zone that was asked about and has no folder
	// in the config yet. Created says that its user exists on the machine.
	HasFolder   bool
	Created     bool
	Provisional bool   // offline draft, no knowledge of host accounts
	App         string // optional display filter
	Used        []Used // every binding in the block, sorted by port
}

// Used is one published port.
type Used struct {
	Port      int    `json:"port"`
	App       string `json:"app"`
	Container int    `json:"container"` // the port inside the container
	// Open says that the port is open to the network: published on every
	// address of the machine, not on its loopback alone.
	Open bool `json:"open"`
}

// Map builds the port map of the zones of cfg. ids gives each zone its user
// ID and created says which zone users exist. extra, when not empty, is a
// zone without a folder to show as well: ids must then have its ID too.
func Map(cfg *config.Config, ids map[string]int, created map[string]bool, extra string) []Zone {
	zones := make([]Zone, 0, len(cfg.Zones)+1)
	for _, zc := range cfg.Zones {
		z := block(zc.Name, ids[zc.Name], created)
		z.HasFolder = true
		for _, a := range zc.Apps {
			for _, p := range a.Ports {
				z.Used = append(z.Used, Used{Port: p.Host, App: a.Name, Container: p.Container, Open: p.Open()})
			}
		}
		slices.SortFunc(z.Used, func(a, b Used) int { return cmp.Compare(a.Port, b.Port) })
		zones = append(zones, z)
	}
	if extra != "" {
		zones = append(zones, block(extra, ids[extra], created))
	}
	slices.SortFunc(zones, func(a, b Zone) int { return cmp.Compare(a.First, b.First) })
	return zones
}

func block(name string, uid int, created map[string]bool) Zone {
	first, last, _ := zone.Ports(uid)
	user := zone.User(name)
	return Zone{Name: name, User: user, UID: uid, First: first, Last: last, Created: created[user]}
}

// Bindings filters only the display. Next still sees every port in use.
func (z Zone) Bindings() []Used {
	if z.App == "" && z.Used != nil {
		return z.Used
	}
	out := []Used{}
	for _, u := range z.Used {
		if u.App == z.App {
			out = append(out, u)
		}
	}
	return out
}

func (z Zone) EmptyMessage() string {
	if z.App != "" {
		return "nothing is published by " + z.App
	}
	return "nothing is published"
}

// Next returns the lowest port of the block that nothing publishes. ok is
// false when the block is full.
func (z Zone) Next() (port int, ok bool) {
	used := map[int]bool{}
	for _, u := range z.Used {
		used[u.Port] = true
	}
	for port = z.First; port <= z.Last; port++ {
		if !used[port] {
			return port, true
		}
	}
	return 0, false
}

// Write prints one zone's block.
func Write(w io.Writer, z Zone) {
	fmt.Fprintf(w, "%s: ports %d-%d (%s)\n", z.Name, z.First, z.Last, z.Account())
	bindings := z.Bindings()
	for _, u := range bindings {
		open := ""
		if u.Open {
			open = ", open to the network (" + config.OpenAddress + ")"
		}
		fmt.Fprintf(w, "  %d  %s, port %d in its container%s\n", u.Port, u.App, u.Container, open)
	}
	if len(bindings) == 0 {
		fmt.Fprintln(w, "  "+z.EmptyMessage())
	}
	if next, ok := z.Next(); ok {
		fmt.Fprintf(w, "  next free: %d\n", next)
	} else {
		fmt.Fprintln(w, "  next free: none, the block is full")
	}
}

// Account describes the zone ID and whether it is provisional or installed.
func (z Zone) Account() string {
	switch {
	case z.Provisional:
		return fmt.Sprintf("provisional ID %d", z.UID)
	case !z.HasFolder && z.Created:
		return fmt.Sprintf("no folder zones/%s; its user %s exists with ID %d", z.Name, z.User, z.UID)
	case !z.HasFolder:
		return fmt.Sprintf("no folder zones/%s yet; its user %s would get ID %d", z.Name, z.User, z.UID)
	case !z.Created:
		return fmt.Sprintf("user %s, ID %d, not created yet", z.User, z.UID)
	}
	return fmt.Sprintf("user %s, ID %d", z.User, z.UID)
}
