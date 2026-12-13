//go:build vm

package vm

import (
	"github.com/Sheraff/hive/internal/testkit"
	"strings"
	"testing"
)

// Rehearse the offline reading exercise. The zone and domain are local
// guest equivalents. The dummy address tests Caddy policy without a tailnet.
func TestReadingRollout(t *testing.T) {
	chain(t, step{"prepared shared zone", readingZone}, step{"private pair from a draft", readingPair})
}

func readingZone(t *testing.T, m *machine) {
	registryMachine(t, m, noStay)
	m.must(t, `set -eu
ip link add tailscale0 type dummy
ip link set tailscale0 up
ip addr add 100.64.0.2/32 dev tailscale0
ip -6 addr add fd7a:115c:a1e0::2/128 dev tailscale0 nodad
echo 'private = home.example.com' >>/etc/hive/hive.conf`)
	m.edit(t, "Caddyfile", func(s string) string {
		s = strings.Replace(s, "\tacme_ca ", "\torder abort first\n\tacme_ca ", 1)
		return strings.Replace(s, "import sites/*.caddy", privateBlocks+"import sites/*.caddy", 1)
	})
	m.put(t, "zones/apps/zone.network", "[Network]\n")
	for app, line := range map[string]string{"one": "Network=zone.network", "two": "Volume=shelf-books:/archive:ro"} {
		m.edit(t, "zones/apps/"+app+"/"+app+".container", func(s string) string {
			return strings.Replace(s, "[Container]\n", "[Container]\n"+line+"\n", 1)
		})
	}
	m.sendConfig(t)
	m.applyOK(t)
}

func readingPair(t *testing.T, m *machine) {
	m.clearOfTick(t, 240)
	before := m.started(t, "apps", "one")
	publish := func(app, build string) {
		t.Helper()
		lines := "RUN mkdir /www && echo " + build + " >/www/ready\nCMD [\"httpd\", \"-f\", \"-p\", \"6100\", \"-h\", \"/www\"]"
		if app == "shelf" {
			lines = "RUN mkdir /www /books && chown 1000:1000 /books && echo " + build + " >/www/live\nCMD [\"httpd\", \"-f\", \"-p\", \"3100\", \"-h\", \"/www\"]"
		}
		m.must(t, "set -eu\nimage="+registryAt+"/"+app+":main\n"+`podman build --pull=never -q -t "$image" - <<'FILE'
FROM quay.io/prometheus/busybox:latest
`+lines+`
FILE
podman push -q "$image"`)
	}
	publish("catalog", "one")
	publish("shelf", "first")
	const draft = "/tmp/reading"
	const site = "shelf.home.example.com"
	const local = "owner hive --config " + draft + " --offline "
	m.must(t, "cp -a "+configDir+" "+draft+" && chown -R owner:owner "+draft)
	m.must(t, asOwner+local+"new --app catalog --zone apps --zone-network --image "+registryAt+"/catalog:main --port 6100 --health /ready")
	const shelf = local + "new --app shelf --zone apps --zone-network --after catalog --image " + registryAt + "/shelf:main --host " + site + " --private --port 3100 --health /live --volume /books --updates automatic"
	guardCmd(t, m, shelf, 1, "shelf-books")
	m.must(t, asOwner+shelf+" --volume-name shelf-books-v2")
	m.must(t, asOwner+local+"validate && "+local+"release update --app shelf --dry-run")
	next := m.must(t, asOwner+"owner hive ports --zone apps --next")
	const from = draft + "/zones/apps/"
	// Only the two host-side addresses can move. Both health
	// commands still run inside the container on port 3100.
	for _, file := range []string{"shelf.container", "proxy.caddy"} {
		m.must(t, "sed -i -E '/^(PublishPort=|[[:space:]]*reverse_proxy )/s/127[.]0[.]0[.]1:[0-9]+/127.0.0.1:"+next+"/' "+from+"shelf/"+file)
	}
	if got := m.must(t, "grep -c 'http://127.0.0.1:3100/live' "+from+"shelf/shelf.container"); got != "2" {
		t.Fatal("port edit altered the in-container probes")
	}
	// Reproduce a blanket port substitution and verify the check
	// warns before any rollout. Preserve an intentional second listener.
	const unit = from + "shelf/shelf.container"
	m.must(t, "cp "+unit+" /tmp/saved.shelf && sed -i 's|127.0.0.1:3100/|127.0.0.1:"+next+"/|g' "+unit)
	testkit.Wants(t, "misplaced health checks", m.must(t, asOwner+"owner hive validate --config "+draft+" 2>&1"), "probes the host port "+next, "Did you mean 3100")
	m.must(t, "cp /tmp/saved.shelf "+unit)
	m.must(t, "cp -a "+from+"catalog "+appsDir+"/")
	m.must(t, asOwner+"owner hive apply --app catalog --dry-run && owner hive apply --app catalog")
	m.must(t, "cp -a "+from+"shelf "+appsDir+"/")
	testkit.Wants(t, "private shelf", m.must(t, asOwner+"owner hive validate && owner hive list --zone apps"), site+" (private)")
	const rollout = "owner hive apply --app shelf --require-new-volume shelf-books-v2"
	m.must(t, asOwner+rollout+" --dry-run && "+rollout)
	verify := func(build string) {
		t.Helper()
		m.must(t, asOwner+"owner hive diagnose --app shelf --path /live")
		if got := m.must(t, "curl -fsS --max-time 5 --resolve "+site+":443:100.64.0.2 https://"+site+"/live"); got != build {
			t.Fatal(got)
		}
		if got := m.inApp(t, "apps/shelf", "wget -T 3 -qO- http://catalog:6100/ready"); got != "one" {
			t.Fatal("unexpected catalog " + got)
		}
		if got := m.inApp(t, "apps/one", "wget -T 3 -qO- http://shelf:3100/live"); got != build {
			t.Fatal("unexpected shelf " + got)
		}
		if out, code := m.sh("curl -sS --max-time 5 --http1.1 --resolve " + site + ":443:127.0.0.1 https://" + site + "/live"); code != 52 {
			t.Fatalf("outside private address: %d %s", code, out)
		}
		if got := m.inApp(t, "apps/shelf", "cat /books/test"); got != "retained" {
			t.Fatal("missing data")
		}
	}
	m.must(t, asOwner+"owner hive shell --app shelf -- sh -ec 'echo retained >/books/test' </dev/null")
	verify("first")
	catalog := m.started(t, "apps", "catalog")
	publish("catalog", "two")
	publish("shelf", "second")
	m.must(t, asOwner+"owner hive release update --app shelf")
	verify("second")
	m.must(t, "systemctl stop hive-test-registry.service")
	m.must(t, asOwner+"owner hive release rollback --app shelf")
	verify("first")
	if catalog != m.started(t, "apps", "catalog") || before != m.started(t, "apps", "one") {
		t.Fatal("unrelated restart")
	}
}
