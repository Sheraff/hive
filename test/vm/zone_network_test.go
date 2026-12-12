//go:build vm

package vm

import (
	"encoding/json"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/testkit"
)

// The two apps of the registry tests start on their own, then join the
// network of their zone. one asks two at its container port, by name and
// alias. Each new image serves a different number, so an answer from the
// old container would fail the test.
func TestZoneNetwork(t *testing.T) {
	chain(t,
		step{"add a network to a running zone", joinNetwork},
		step{"restart, replace and roll back a member", replaceMember},
		step{"reboot with both members", func(t *testing.T, m *machine) {
			m.restart(t)
			m.healthy(t, "apps", "one", "two")
			m.networkAnswers(t, m.must(t, "echo "+buildOf("two")))
			testkit.Wants(t, "hive apply after reboot", m.applyOK(t), "Nothing to change.")
		}},
		step{"leave the network, then remove it", leaveNetwork},
	)
}

const (
	networkFile = "zones/apps/zone.network"
	oneFile     = "zones/apps/one/one.container"
	twoFile     = "zones/apps/two/two.container"
	member      = "Network=zone.network\n"
	onePort     = "PublishPort=127.0.0.1:20400:8080\n"
)

func joinNetwork(t *testing.T, m *machine) {
	first, version := automaticMachine(t, m)
	one := m.started(t, "apps", "one")
	m.put(t, networkFile, "[Network]\n")
	m.edit(t, twoFile, func(s string) string {
		return strings.Replace(s, "[Container]\n", "[Container]\n"+member+"NetworkAlias=backend\n", 1)
	})
	m.put(t, "zones/apps/two/proxy.caddy", `two.hive.test {
	import site
	reverse_proxy 127.0.0.1:20401
}
`)
	m.sendConfig(t)
	testkit.Wants(t, "the plan for the new network", m.must(t, hive+" apply --all --dry-run"), "zone.network")
	m.applyOK(t)
	if one != m.started(t, "apps", "one") {
		t.Error("adding a network restarted one, which did not join it")
	}
	m.outsideNetwork(t, "one")

	two := m.started(t, "apps", "two")
	m.edit(t, oneFile, func(s string) string {
		return strings.Replace(s, onePort, member, 1)
	})
	m.sendConfig(t)
	m.applyOK(t)
	if two != m.started(t, "apps", "two") {
		t.Error("adding one to the network restarted two")
	}
	// The service of one now has no published port at all.
	if got := m.probe(t, "127.0.0.1", portOne); got != "refused" {
		t.Errorf("the old host port of one: %s, want refused", got)
	}
	if got := m.must(t, asOwner+"owner hive shell --app two -- wget -T 5 -q -O - http://one:8080/version </dev/null"); got != first {
		t.Errorf("two reached one and got %q, want %q", got, first)
	}
	m.networkAnswers(t, version)
	m.outsideNetwork(t, "web") // another zone
	type networkApp struct {
		Name    string   `json:"name"`
		Network string   `json:"network"`
		Aliases []string `json:"networkAliases"`
	}
	for _, cmd := range []string{"list --zone apps", "status --app two"} {
		var got struct {
			Zones []struct{ Apps []networkApp }
		}
		raw := m.must(t, asOwner+"owner hive "+cmd+" --json")
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatalf("hive %s: %v\n%s", cmd, err, raw)
		}
		if len(got.Zones) != 1 || !slices.ContainsFunc(got.Zones[0].Apps, func(a networkApp) bool {
			return a.Name == "two" && a.Network == "zone.network" && slices.Equal(a.Aliases, []string{"backend"})
		}) {
			t.Errorf("hive %s did not show the network and alias of two:\n%s", cmd, raw)
		}
	}
}

// A standalone container of the same zone and one of a different zone
// cannot reach the server, even if they know its current address. Run
// wget inside the shell so a failure of hive shell itself fails the test.
func (m *machine) outsideNetwork(t *testing.T, app string) {
	t.Helper()
	ip := m.must(t, `in-zone apps podman inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' two`)
	if address, err := netip.ParseAddr(ip); err != nil || !address.Is4() {
		t.Fatalf("two has no IPv4 address on the zone network: %q", ip)
	}
	m.must(t, asOwner+`owner hive shell --app `+app+` -- sh -ec '
		command -v wget >/dev/null
		for target in backend `+ip+`; do
			if wget -q -T 3 -O - "http://$target:8080/version"; then
				echo "reached $target from outside the zone network"
				exit 1
			fi
		done' </dev/null`)
}

// Test the two independent ways in: from the other member and through
// Caddy on the published port.
func (m *machine) networkAnswers(t *testing.T, version string) {
	t.Helper()
	for _, name := range []string{"two", "backend"} {
		got := m.must(t, asOwner+"owner hive shell --app one -- wget -T 5 -q -O - http://"+name+":8080/version </dev/null")
		if got != version {
			t.Errorf("one reached %s and got %q, want %q", name, got, version)
		}
	}
	if got := m.https(t, "two.hive.test", "/version"); got != version+" [200]" {
		t.Errorf("through Caddy, two answered %q, want version %s and status 200", got, version)
	}
	dry := m.must(t, hive+" apply --all --dry-run")
	testkit.Wants(t, "the dry run", dry, "Nothing to change.", "zone.network: one, two")
	wantsNot(t, "the dry run", dry, "broken into")
}

func replaceMember(t *testing.T, m *machine) {
	m.clearOfTick(t, 90)
	one := m.started(t, "apps", "one")
	version := m.must(t, "echo "+buildOf("two"))
	// A disconnected container still runs and passes its own loopback
	// health check. Hive must identify the missing network membership.
	m.must(t, "in-zone apps podman network disconnect systemd-zone two")
	out, status := m.sh(asOwner + "owner hive check --json")
	var report look.Report
	if status != 1 || json.Unmarshal([]byte(out), &report) != nil || !slices.ContainsFunc(report.Checks, func(c look.Check) bool {
		return !c.OK && strings.Contains(c.What+c.Problem, "zone.network")
	}) {
		t.Errorf("hive check with two disconnected: status %d, want 1 and a problem with zone.network:\n%s", status, out)
	}
	m.must(t, asOwner+"owner hive restart --app two")
	m.networkAnswers(t, version)
	m.must(t, asOwner+"owner hive check")

	a := ask{who: "asker", app: "two"}
	m.push(t, "two", "broken")
	m.told(t, "bad image", a, m.round(a)[0], 1, rolledBackWords)
	m.networkAnswers(t, version)
	next := m.push(t, "two", "good")
	m.told(t, "good image", a, m.round(a)[0], 0, updatedWords)
	m.networkAnswers(t, next)
	if one != m.started(t, "apps", "one") {
		t.Error("replacing two restarted one")
	}
}

func leaveNetwork(t *testing.T, m *machine) {
	two := m.started(t, "apps", "two")
	m.edit(t, oneFile, func(s string) string { return strings.Replace(s, member, onePort, 1) })
	m.sendConfig(t)
	m.applyOK(t)
	m.outsideNetwork(t, "one")
	if two != m.started(t, "apps", "two") {
		t.Error("removing one from the network restarted two")
	}

	m.drop(t, networkFile)
	m.edit(t, twoFile, func(s string) string { return strings.Replace(s, member+"NetworkAlias=backend\n", "", 1) })
	m.sendConfig(t)
	m.applyOK(t)
	m.must(t, `test ! -e /etc/containers/systemd/users/2004/zone.network || exit 1
in-zone apps podman network exists systemd-zone
test "$?" = 1`)
	testkit.Wants(t, "hive apply without the network", m.applyOK(t), "Nothing to change.")
}
