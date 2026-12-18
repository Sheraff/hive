package assets

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/zone"
)

func TestEveryNameIsEmbedded(t *testing.T) {
	for _, name := range []string{FirewallTable, FirewallUnit, UserManager, UserManagerSocket, ZoneHosts, ZoneContainers, ServiceSocket, ServiceUnit, UpdateTimer, UpdateUnit} {
		if len(Read(name)) == 0 {
			t.Errorf("%s is empty", name)
		}
	}
}

// The firewall table names the zones by their IDs. If the numbers in package
// zone and in the table ever differ, zones run without their rules.
func TestFirewallTableNamesTheZones(t *testing.T) {
	want := "meta skuid { " + zone.FirewallIDs() + " } ct state new jump zones"
	if !strings.Contains(string(Read(FirewallTable)), want) {
		t.Errorf("%s does not hold the rule %q", FirewallTable, want)
	}
}

// The table lets a zone answer from its own block of ports only, and holds
// the block of every zone there can be, for its user ID and for its sub-IDs.
// The numbers are those of package zone: with a block that differs, a zone's
// apps would not answer, or a zone could answer on another's ports.
func TestFirewallTableHoldsEveryBlock(t *testing.T) {
	table := string(Read(FirewallTable))
	var want strings.Builder
	want.WriteString("\tset zone_ports {\n\t\ttypeof meta skuid . th sport\n\t\tflags interval\n\t\telements = {\n")
	for uid := zone.UIDFirst; uid <= zone.LastUIDWithPorts(); uid++ {
		first, last, ok := zone.Ports(uid)
		if !ok {
			t.Fatalf("the zone user %d has no block", uid)
		}
		subFirst, subLast := zone.SubIDs(uid)
		fmt.Fprintf(&want, "\t\t\t%d . %d-%d, %d-%d . %[2]d-%[3]d,\n", uid, first, last, subFirst, subLast)
	}
	want.WriteString("\t\t}\n\t}\n")
	if !strings.Contains(table, want.String()) {
		t.Errorf("%s does not hold the set of every zone's block as package zone has them:\n%s", FirewallTable, want.String())
	}
	if _, _, ok := zone.Ports(zone.LastUIDWithPorts() + 1); ok {
		t.Errorf("the zone user %d has a block too", zone.LastUIDWithPorts()+1)
	}
	for _, rule := range []string{
		"\t\tmeta skuid { " + zone.FirewallIDs() + " } ct direction reply jump answers\n",
		"\tchain answers {\n" +
			"\t\ttcp flags & (syn | ack) == syn | ack meta skuid . tcp sport != @zone_ports counter drop\n" +
			"\t\tudp sport != 32768-60999 meta skuid . udp sport != @zone_ports counter drop\n" +
			"\t\tmeta l4proto { sctp, udplite, dccp } counter drop\n" +
			"\t}\n",
	} {
		if !strings.Contains(table, rule) {
			t.Errorf("%s does not hold:\n%s", FirewallTable, rule)
		}
	}
	// The one exception for UDP is the range Linux takes source ports
	// from, and no block reaches into it.
	if zone.PortLast >= 32768 {
		t.Errorf("the blocks end at port %d, inside the ports that the table lets every zone answer from over UDP", zone.PortLast)
	}
}

// The table must replace itself and nothing else: Docker, Tailscale and
// fail2ban keep their own tables in the same ruleset.
func TestFirewallTableOnlyTouchesItself(t *testing.T) {
	for line := range strings.SplitSeq(string(Read(FirewallTable)), "\n") {
		code, _, _ := strings.Cut(line, "#")
		if strings.Contains(code, "flush ruleset") {
			t.Errorf("the table flushes the whole ruleset: %q", line)
		}
		if strings.HasPrefix(code, "table ") && !strings.HasPrefix(code, "table inet hive_zones") {
			t.Errorf("the file declares another table: %q", line)
		}
	}
}

func TestUserManagerHasItsBlanks(t *testing.T) {
	text := string(Read(UserManager))
	for _, want := range []string{
		"BindPaths=/run/user/@UID@",
		"MemoryMax=@MEMORY@",
		"MemorySwapMax=0",
		"Requires=hive-zones-firewall.service",
		"After=hive-zones-firewall.service",
		"TemporaryFileSystem=/run:ro",
		"InaccessiblePaths=/home /root",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("%s does not hold %q", UserManager, want)
		}
	}
	// It would stop rootless Podman, which needs a setuid helper.
	if strings.Contains(text, "\nNoNewPrivileges=") {
		t.Errorf("%s switches on NoNewPrivileges", UserManager)
	}
	// The scratch space for image exports is one blank on a line of its
	// own: its whole line comes from package zone, nothing of it from here.
	if strings.Count(text, "\n@IMAGE_SCRATCH@\n") != 1 || strings.Count(text, "@IMAGE_SCRATCH@") != 1 {
		t.Errorf("%s does not have the line @IMAGE_SCRATCH@ once", UserManager)
	}
	if strings.Contains(text, "TemporaryFileSystem=/run/user") {
		t.Errorf("%s mounts the scratch space itself", UserManager)
	}
}

func TestZoneUnitLinks(t *testing.T) {
	want := map[string]string{
		"mpris-proxy.service":                     "/dev/null",
		"podman-user-wait-network-online.service": "/dev/null",
	}
	if !reflect.DeepEqual(ZoneUnitLinks, want) {
		t.Errorf("ZoneUnitLinks = %v, want %v", ZoneUnitLinks, want)
	}
}

// The machine's timer, in the words that the rest of hive counts on: every
// half hour, to the second, switched on by its own [Install] section, and a
// unit of one run at a time that asks hive's service for every zone.
func TestTheUpdateTimer(t *testing.T) {
	timer := string(Read(UpdateTimer))
	for _, want := range []string{"\nOnCalendar=*:0/30\n", "\nAccuracySec=1s\n", "\n[Install]\nWantedBy=timers.target\n"} {
		if !strings.Contains(timer, want) {
			t.Errorf("%s does not hold %q", UpdateTimer, want)
		}
	}
	if n := strings.Count(timer, "\nOn"); n != 1 {
		t.Errorf("%s has %d lines that say when it runs, want one", UpdateTimer, n)
	}
	unit := string(Read(UpdateUnit))
	for _, want := range []string{"\nType=oneshot\n", "\nExecStart=/usr/local/bin/hive release update --all\n", "\nWants=hive.socket\n", "\nAfter=hive.socket\n"} {
		if !strings.Contains(unit, want) {
			t.Errorf("%s does not hold %q", UpdateUnit, want)
		}
	}
	if strings.Contains(unit, "[Install]") {
		t.Errorf("%s is started by something else than its timer", UpdateUnit)
	}
}
