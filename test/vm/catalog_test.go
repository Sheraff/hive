//go:build vm

package vm

import (
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/testkit"
)

// Exercise the actual CLI and the worker in examples/catalog.
// The registry, unrelated apps and second zone are the ordinary VM fixtures.
func TestCatalog(t *testing.T) {
	chain(t,
		step{"create a feed and its indexer alongside two running apps", installCatalog},
		step{"restart the zone with its managed pair and bridge", restartCatalog},
		step{"preview both services and refuse a concurrent sibling edit", guardCatalog},
		step{"fail one member, recover, and replace the feed", recoverCatalog},
		step{"reboot and remove both apps without removing their data", removeCatalog},
	)
}

const (
	appsDir      = configDir + "/zones/apps"
	indexerScope = "owner hive apply --app indexer"
)

func installCatalog(t *testing.T, m *machine) {
	registryMachine(t, m, noStay)
	before := m.started(t, "apps", "one")
	first := m.push(t, "feed", "good")
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	m.must(t, "mkdir /root/indexer && chown owner:owner "+appsDir)
	for _, file := range []string{"Containerfile", "indexer"} {
		name := filepath.Join(here, "../../examples/catalog", file)
		if out, err := m.vm("push", name, "/root/indexer/"+file).CombinedOutput(); err != nil {
			t.Fatalf("sending %s: %v %s", file, err, out)
		}
	}
	m.must(t, "podman build --pull=never -q -t "+registryAt+"/indexer:built /root/indexer && registry push indexer")
	create := "owner hive new --app feed --zone apps --zone-network --image " + registryAt + "/feed:latest --port 8080 --health /version"
	testkit.Wants(t, "new files", m.must(t, asOwner+create+" --dry-run && test ! -e "+appsDir+"/zone.network"), "[Network]", "Network=zone.network")
	m.must(t, asOwner+create)
	manifest := m.must(t, asOwner+"owner hive new --app indexer --zone apps --zone-network --after feed --image "+registryAt+"/indexer:latest --health-command 'sh /indexer check' --volume /state")
	testkit.Wants(t, "worker instructions", manifest, "hive apply --app indexer", "feed, indexer")
	m.must(t, asOwner+"owner hive validate")
	if out, code := m.sh(asOwner + indexerScope + " --dry-run"); code != 1 || !strings.Contains(out, "[outside]") || !strings.Contains(out, "zone.network") {
		t.Fatalf("new shared network escaped the guard (%d) %s", code, out)
	}
	// Install the bridge with the feed. Keep the volume guard on both
	// the preview and the actual first start of the indexer.
	m.must(t, "mv "+appsDir+"/indexer /tmp/")
	m.must(t, asOwner+"owner hive apply --all --dry-run")
	m.applyOK(t)
	m.must(t, "mv /tmp/indexer "+appsDir+"/")
	prior := m.started(t, "apps", "feed")
	const worker = appsDir + "/indexer/indexer.container"
	m.must(t, "sed -i 's/^Volume=indexer-state:/Volume=leftover:/' "+worker)
	const probe = indexerScope + " --require-new-volume leftover"
	plan := m.must(t, asOwner+probe+" --dry-run --json")
	var preview struct {
		Guard struct {
			Allowed    bool
			VolumeApp  string
			NewVolumes []string
		}
	}
	if json.Unmarshal([]byte(plan), &preview) != nil || !preview.Guard.Allowed || preview.Guard.VolumeApp != "indexer" ||
		!slices.Equal(preview.Guard.NewVolumes, []string{"leftover"}) {
		t.Fatal("wrong fresh volume guard", plan)
	}
	m.must(t, "in-zone apps podman volume create leftover")
	if out, code := m.sh(asOwner + probe + " --json 2>&1"); code != 1 || !strings.Contains(out, "already exists") {
		t.Fatalf("worker allowed reuse (%d) %s", code, out)
	}
	if prior != m.started(t, "apps", "feed") {
		t.Fatal("volume refusal restarted the feed")
	}
	m.must(t, "test -z \"$(find /etc/containers/systemd/users -name indexer.container)\" && sed -i 's/^Volume=leftover:/Volume=indexer-state:/' "+worker)
	const rollout = indexerScope + " --require-new-volume indexer-state"
	m.must(t, asOwner+rollout+" --dry-run && "+rollout)
	m.must(t, "in-zone apps podman volume exists leftover")
	if prior != m.started(t, "apps", "feed") {
		t.Fatal("indexer apply restarted the feed")
	}
	readyCatalog(t, m)
	verifyIndex(t, m, first)
	if m.started(t, "apps", "one") != before {
		t.Fatal("creating both apps restarted a sibling")
	}
	// A restricted receiver cannot inspect status or see sibling verdicts.
	const caller = "in-zone hooks podman exec asker /hive "
	if out, code := m.sh(caller + "status --json"); code == 0 || strings.Contains(out, "indexer") || strings.Contains(out, "feed") {
		t.Fatalf("status from a zone (%d) %s", code, out)
	}
	var brief map[string]any
	reply := m.must(t, caller+"release update --signal --app feed --json")
	if json.Unmarshal([]byte(reply), &brief) != nil || len(brief) != 3 || brief["ok"] != true || brief["app"] != "feed" || brief["outcome"] != "up_to_date" {
		t.Fatalf("restricted update: %s", reply)
	}
	// Members use the bridge directly. No host port or web proxy is involved.
	ip := m.must(t, `in-zone apps podman inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' feed`)
	if addr, err := netip.ParseAddr(ip); err != nil || !addr.Is4() {
		t.Fatalf("feed has no IP: %q", ip)
	}
	for _, other := range []string{"one", "web"} {
		m.must(t, asOwner+`owner hive shell --app `+other+` -- sh -ec '
            command -v wget >/dev/null
            for host in feed `+ip+`; do
                if wget -q -T 3 -O - "http://$host:8080/version"; then exit 1; fi
            done' </dev/null`)
	}
	m.must(t, `test -z "$(in-zone apps podman port feed)" && test -z "$(in-zone apps podman port indexer)"`)
}

func readyCatalog(t *testing.T, m *machine) {
	t.Helper()
	m.must(t, until(20, `[ "$(in-zone apps podman ps --filter health=healthy --format '{{.Names}}' | wc -l)" = 4 ]`, "all four apps healthy"))
	m.healthy(t, "apps", "feed", "indexer", "one", "two")
	for _, app := range []string{"feed", "indexer"} {
		raw := m.must(t, asOwner+"owner hive status --app "+app+" --json")
		testkit.Wants(t, app, raw, `"health": "healthy"`, `"quadlet": "matching"`)
	}
}

func verifyIndex(t *testing.T, m *machine, version string) {
	t.Helper()
	m.must(t, until(10, `[ "$(in-zone apps podman exec indexer cat /state/version)" = "`+version+`" ]`, "worker indexed the replacement"))
}

func restartCatalog(t *testing.T, m *machine) {
	before := map[string]string{}
	for _, name := range []string{"feed", "indexer", "one", "two"} {
		before[name] = m.started(t, "apps", name)
	}
	const network = "in-zone apps podman network inspect systemd-zone --format '{{.ID}}'"
	bridge := m.must(t, network)
	out := m.must(t, asOwner+"owner hive restart --zone apps --json")
	for name, was := range before {
		if m.started(t, "apps", name) == was || !strings.Contains(out, `"app": "`+name+`"`) {
			t.Fatalf("missed %s: %s", name, out)
		}
	}
	if bridge == "" || m.must(t, network) != bridge {
		t.Fatal("restart replaced the zone network")
	}
	readyCatalog(t, m)
}

func guardCatalog(t *testing.T, m *machine) {
	one := m.started(t, "apps", "one")
	feed := m.started(t, "apps", "feed")
	m.must(t, `for app in feed indexer; do echo '# new revision' >>`+appsDir+`/$app/$app.container; done`)
	if out, code := m.sh(asOwner + "owner hive restart --zone apps --json"); code != 1 || !strings.Contains(out, `"outcome": "refused"`) {
		t.Fatalf("restart with an edited managed unit (%d) %s", code, out)
	}
	if out, code := m.sh(asOwner + indexerScope + " --dry-run --json"); code != 1 || !strings.Contains(out, `"allowed": false`) {
		t.Fatalf("indexer scope allowed a concurrent feed edit (%d) %s", code, out)
	}
	// Stage just the feed and check that a sibling edit between preview
	// and apply is refused even when the preview was clean.
	m.must(t, "sed -i '$d' "+appsDir+"/indexer/indexer.container")
	const feedScope = "owner hive apply --app feed"
	preview := m.must(t, asOwner+feedScope+" --dry-run --json")
	testkit.Wants(t, "allowed feed", preview, `"allowed": true`, "feed.container")
	sibling := appsDir + "/one/one.container"
	m.must(t, "cp "+sibling+" /tmp/original && echo '# concurrent edit' >>"+sibling)
	if out, code := m.sh(asOwner + feedScope + " --json"); code != 1 || !strings.Contains(out, `"allowed": false`) || !strings.Contains(out, `"made": 0`) {
		t.Fatalf("the guard did not block a sibling edit (%d) %s", code, out)
	}
	if m.started(t, "apps", "feed") != feed {
		t.Fatal("refusal restarted feed")
	}
	m.must(t, "cp /tmp/original "+sibling)
	m.must(t, asOwner+feedScope)
	readyCatalog(t, m)
	if m.started(t, "apps", "one") != one || m.started(t, "apps", "feed") == feed {
		t.Fatal("wrong containers restarted")
	}
}

func recoverCatalog(t *testing.T, m *machine) {
	worker := m.started(t, "apps", "indexer")
	feed := m.started(t, "apps", "feed")
	m.must(t, asOwner+"owner hive shell --app indexer -- touch /state/paused </dev/null")
	m.must(t, `for i in 1 2 3 4; do in-zone apps podman healthcheck run indexer || true; done`)
	testkit.Wants(t, "unhealthy worker", m.must(t, asOwner+"owner hive status --app indexer --json"), `"health": "unhealthy"`)
	m.must(t, asOwner+"owner hive shell --app indexer -- rm /state/paused </dev/null && in-zone apps podman healthcheck run indexer")
	readyCatalog(t, m)
	if m.started(t, "apps", "feed") != feed {
		t.Fatal("recovery restarted feed")
	}
	preview := m.must(t, asOwner+"owner hive release update --app indexer --dry-run")
	testkit.Wants(t, "update scope", preview, "apps/indexer", "Owner trial for this app only")
	wantsNot(t, "named update", preview, "feed", "apps/one", "apps/two")
	replacement := m.push(t, "feed", "good")
	testkit.Wants(t, "update feed", m.must(t, asOwner+"owner hive release update --app feed --json"), `"outcome": "updated"`)
	verifyIndex(t, m, replacement)
	readyCatalog(t, m)
	if m.started(t, "apps", "indexer") != worker {
		t.Fatal("replacing feed restarted indexer")
	}
}

func removeCatalog(t *testing.T, m *machine) {
	m.restart(t)
	readyCatalog(t, m)
	before := m.started(t, "apps", "one")
	m.must(t, "mv "+appsDir+"/indexer /tmp/")
	if out, code := m.sh(asOwner + "owner hive apply --app feed --dry-run"); code != 1 || !strings.Contains(out, "[outside]") {
		t.Fatalf("app guard accepted removal (%d) %s", code, out)
	}
	m.must(t, "mv "+appsDir+"/feed "+appsDir+"/zone.network /tmp/")
	m.applyOK(t)
	m.healthy(t, "apps", "one", "two")
	if before != m.started(t, "apps", "one") {
		t.Fatal("removal restarted a sibling")
	}
	m.must(t, "in-zone apps podman volume exists indexer-state && ! in-zone apps podman network exists systemd-zone")
}
