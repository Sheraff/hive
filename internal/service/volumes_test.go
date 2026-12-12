package service

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

// A config with an app that keeps its data on two volumes of its zone and
// reads a folder of the machine, and next to it an app that has nothing
// mounted.
var volumesConfig = map[string]string{
	"Caddyfile": "(site) {\n\tlog\n}\n\nimport sites/*.caddy\n\nhttp://, https:// {\n\trespond 403\n}\n",
	"zones/folio/portfolio/portfolio.container": `[Container]
ContainerName=portfolio
Image=registry.example/portfolio:main
PublishPort=127.0.0.1:20000:3000
Volume=portfolio-state:/state
Volume=portfolio-logs:/app/logs
Volume=/srv/music:/music:ro

[Install]
WantedBy=default.target
`,
	"zones/folio/plain/plain.container": "[Container]\nContainerName=plain\nImage=registry.example/plain:main\nPublishPort=127.0.0.1:20001:8080\n\n[Install]\nWantedBy=default.target\n",
}

const folioID = 2000

// "hive status --app APP" lists what the app's file mounts: each volume with
// where the app sees it and where its files are on the machine, and each
// folder of the machine. The zone is asked nothing more for it, and an app
// that mounts nothing is shown as it always was.
func TestStatusListsVolumes(t *testing.T) {
	dir := t.TempDir()
	for name, content := range volumesConfig {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d := desired(t, dir)
	f, err := statetest.Converged(d)
	if err != nil {
		t.Fatal(err)
	}
	w := startIn(t, dir, f, d)
	w.zones.apps = map[string]fakeApp{"portfolio": up, "plain": up}

	out, errOut, status := w.hive("status", "--app", "portfolio")
	if status != 0 || errOut != "" {
		t.Fatalf("status %d, stderr %q", status, errOut)
	}
	testkit.Golden(t, "status-one-volumes", out)
	const lines = `  volumes    portfolio-state -> /state in the container
               on this machine: /var/lib/hive/zones/folio/.local/share/containers/storage/volumes/portfolio-state/_data
             portfolio-logs -> /app/logs in the container
               on this machine: /var/lib/hive/zones/folio/.local/share/containers/storage/volumes/portfolio-logs/_data
             /srv/music on this machine -> /music in the container (ro)
  config     <config>/zones/folio/portfolio/portfolio.container
`
	testkit.Wants(t, "hive status --app portfolio", out, lines)
	if ran, want := w.zones.commands(), []string{"2000: hive-status 0.4 plain.service portfolio.service", "2000: hive-detail portfolio " + id("portfolio") + " " + id("image of portfolio")}; !reflect.DeepEqual(ran, want) {
		t.Errorf("asked in the zone:\n%s", strings.Join(ran, "\n"))
	}

	// For programs: the same facts, each named.
	out, _, status = w.hive("status", "--app", "portfolio", "--json")
	if status != 0 {
		t.Errorf("status %d", status)
	}
	compact := strings.Join(strings.Fields(out), " ")
	testkit.Wants(t, "the JSON", compact,
		`"volumes": [ { "kind": "volume", "name": "portfolio-state", "path": "/var/lib/hive/zones/folio/.local/share/containers/storage/volumes/portfolio-state/_data", "target": "/state", "line": "Volume=portfolio-state:/state" },`,
		`{ "kind": "bind", "path": "/srv/music", "target": "/music", "options": "ro", "line": "Volume=/srv/music:/music:ro" } ]`)

	// An app with nothing mounted: no line, and no field.
	for _, args := range [][]string{{"status", "--app", "plain"}, {"status", "--app", "plain", "--json"}, {"status"}, {"status", "--json"}} {
		out, _, status = w.hive(args...)
		if status != 0 || strings.Contains(out, "volumes") {
			t.Errorf("hive %s: status %d, and it speaks of volumes:\n%s", strings.Join(args, " "), status, out)
		}
	}

	// The lines come from the app's file: a zone that is stopped cannot be
	// asked, and they are there all the same.
	w.zones.down[folioID] = true
	out, _, status = w.hive("status", "--app", "portfolio")
	if status != 0 {
		t.Errorf("status %d", status)
	}
	testkit.Wants(t, "hive status --app portfolio, with its zone stopped", out, "STOPPED   folio/portfolio", lines)
}
