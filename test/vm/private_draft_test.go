//go:build vm

package vm

import (
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/testkit"
)

func TestPrivateDraft(t *testing.T) {
	chain(t, step{"host with a local registry", registryInstall},
		step{"private site from an incomplete offline checkout", privateDraft})
}

func privateDraft(t *testing.T, m *machine) {
	first := m.push(t, "journal", "good")
	before := m.started(t, "apps", "one")
	// Create a real zone with a retained volume and leave it off the draft.
	m.must(t, asOwner+"set -e\nchown owner:owner "+configDir+"/zones\nowner hive new --app keep --zone saved --port 8080 --health /version --image "+registryAt+"/journal:latest --volume /data")
	m.applyOK(t)
	m.must(t, asOwner+"owner hive shell --app keep -- sh -ec 'echo retained >/data/marker' </dev/null")
	m.sendConfig(t)
	if id := m.must(t, "id -u hive-saved"); id != "2002" {
		t.Fatalf("saved ID: %s", id)
	}
	const draft = "/tmp/site-draft"
	const folder = draft + "/zones/board/journal"
	const site = "journal.home.example.com"
	const validate = "owner hive validate --config " + draft
	reject := func(cmd, reason string) {
		t.Helper()
		text, code := m.sh(asOwner + cmd + " 2>&1")
		if code != 1 || !strings.Contains(text, reason) {
			t.Fatalf("expected refusal with %q, got %d: %s", reason, code, text)
		}
	}
	m.must(t, "cp -a "+configDir+" "+draft+" && chown -R owner:owner "+draft)
	text := m.must(t, asOwner+"owner hive new --app journal --zone board --host "+site+" --private --port 8080 --health /version --image "+registryAt+"/journal:latest --config "+draft+" --offline 2>&1")
	testkit.Wants(t, "first zone", text, "provisional port 20200", "hive ports --zone board --next", "hive list --zone board", "order abort first", "hive apply --zone board --dry-run")
	wantsNot(t, "first zone", text, "hive apply --app journal", "hive apply --all")
	testkit.Wants(t, "missing policy hint", m.must(t, asOwner+validate+" --offline --json"), `"valid": true`, "(private) snippet", "order abort first")
	// The draft misses the retained user. Reconcile against the old config.
	reject(validate, "Zone saved has no folder here but may retain data")
	if port := m.must(t, asOwner+"owner hive ports --zone board --next"); port != "20500" {
		t.Fatalf("target next: %s", port)
	}
	m.must(t, asOwner+"owner sed -i 's/127.0.0.1:20200/127.0.0.1:20500/' "+folder+"/journal.container "+folder+"/proxy.caddy")
	reject(validate, "private")
	// Supply the machine policy separately. This dummy interface models
	// destination addresses, never the reachability of a real tailnet.
	m.must(t, `set -e
ip link add tailscale0 type dummy
ip link set tailscale0 up
ip addr add 100.64.0.2/32 dev tailscale0
ip -6 addr add fd7a:115c:a1e0::2/128 dev tailscale0 nodad
echo 'private = home.example.com' >>/etc/hive/hive.conf`)
	m.edit(t, "Caddyfile", func(s string) string {
		s = strings.Replace(s, "\tacme_ca ", "\torder abort first\n\tacme_ca ", 1)
		return strings.Replace(s, "import sites/*.caddy", privateBlocks+"import sites/*.caddy", 1)
	})
	m.sendConfig(t)
	m.must(t, "cp "+configDir+"/Caddyfile "+draft+"/Caddyfile")
	m.must(t, asOwner+validate)
	testkit.Wants(t, "target classification", m.must(t, asOwner+"owner hive list --zone board --config "+draft), site+" (private)")
	m.must(t, "cp -a "+draft+"/zones/board "+configDir+"/zones/")
	reject("owner hive apply --app journal --dry-run", "outside")
	// This plan also installs the host's private Caddy policy. Even the
	// zone target must refuse that shared change.
	reject("owner hive apply --zone board --dry-run", "outside")
	testkit.Wants(t, "first rollout", m.must(t, asOwner+"owner hive apply --all --dry-run"), "create the user hive-board, ID 2005", "journal.caddy")
	m.applyOK(t)
	m.healthy(t, "board", "journal")
	if got := m.must(t, "curl -fsS --max-time 5 --resolve "+site+":443:100.64.0.2 https://"+site+"/version"); got != first {
		t.Fatalf("tailnet: %s", got)
	}
	if out, code := m.sh("curl -sS --max-time 5 --http1.1 --resolve " + site + ":443:127.0.0.1 https://" + site + "/version"); code != 52 {
		t.Fatalf("loopback got %d: %s", code, out)
	}
	m.must(t, "sed -i '/import private/d' "+configDir+"/zones/board/journal/proxy.caddy")
	reject("owner hive validate", "private")
	reject("owner hive apply --all --dry-run", "private")
	m.must(t, "cp "+folder+"/proxy.caddy "+configDir+"/zones/board/journal/proxy.caddy")
	if marker := m.must(t, "in-zone saved podman exec keep cat /data/marker"); marker != "retained" {
		t.Fatal("retained volume lost")
	}
	if m.started(t, "apps", "one") != before {
		t.Fatal("unrelated app restarted")
	}
}
