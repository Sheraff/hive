//go:build vm

package vm

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/testkit"
)

func TestInterruptedApply(t *testing.T) {
	chain(t, step{"normal installation", installed}, step{"interrupted app changes", interruptedApp})
}

// Build a guest-only service via a Go overlay. Killing the process at
// the exact action boundary leaves all prior changes intact. No fault
// injection hook or environment switch ships in the regular binary.
func cutService(t *testing.T, m *machine) {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(root, "internal/execute/real.go")
	src, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	const hook = "func (r Real) Do(c diff.Change) error {"
	if strings.Count(string(src), hook) != 1 {
		t.Fatal("missing executor hook")
	}
	changed := strings.Replace(string(src), hook, hook+`
 if _,err:=os.Stat("/etc/hive/vm-cut-"+string(c.Kind));err==nil{os.Exit(97)}`, 1)
	dir := t.TempDir()
	edit := filepath.Join(dir, "real.go")
	if err := os.WriteFile(edit, []byte(changed), 0600); err != nil {
		t.Fatal(err)
	}
	files, _ := json.Marshal(map[string]any{"Replace": map[string]string{name: edit}})
	overlay := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(overlay, files, 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "interrupted")
	build := exec.Command("go", "build", "-overlay", overlay, "-o", binary, ".")
	build.Dir = root
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if out, err := m.vm("push", binary, "/usr/local/bin/interrupted").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	m.must(t, `set -e
# Zone probes also execute this build, even with a private build umask.
chmod 0755 /usr/local/bin/interrupted
mkdir -p /etc/systemd/system/hive.service.d
printf '[Service]\nExecStart=\nExecStart=/usr/local/bin/interrupted serve\n' >/etc/systemd/system/hive.service.d/vm.conf
systemctl daemon-reload
systemctl restart hive.service`)
}

func interruptedApp(t *testing.T, m *machine) {
	cutService(t, m)
	cut := func(kind, flags string) {
		t.Helper()
		path := "/etc/hive/vm-cut-" + kind
		m.must(t, "touch "+path)
		if text, code := m.sh(asOwner + "owner hive apply " + flags); code != 1 {
			t.Fatalf("expected service interruption before %s, got exit %d: %s", kind, code, text)
		}
		m.must(t, "mv "+path+" "+path+"-off && systemctl restart hive.service")
		t.Logf("interrupted before %s", kind)
	}
	observe := func(app string) {
		t.Helper()
		cmd := asOwner + "owner hive apply --app " + app
		preview := m.must(t, cmd+" --dry-run --json")
		retry := m.must(t, cmd+" --json")
		status := m.must(t, asOwner+"owner hive status --app "+app+" --json")
		testkit.Wants(t, "ordinary preview", preview, `"changes": []`, "--refresh")
		testkit.Wants(t, "ordinary apply", retry, `"outcome": "unchanged"`, `"checks": "passed"`)
		testkit.Wants(t, "installed quadlet", status, `"quadlet": "matching"`)
		t.Logf("%s ordinary preview empty, apply unchanged and checks passed, Quadlet matching", app)
	}
	refresh := func(app string) {
		t.Helper()
		cmd := asOwner + "owner hive apply --app " + app + " --refresh"
		before := m.started(t, "alpha", app)
		plan := m.must(t, cmd+" --dry-run --json")
		testkit.Wants(t, "refresh preview", plan, `"preflight": "passed"`, `"refresh": true`, `"kind": "zone-reload"`, `"effect": "shared-reload"`, `"kind": "zone-restart"`, `"effect": "target"`)
		if before != m.started(t, "alpha", app) {
			t.Fatal("preview restarted the app")
		}
		result := m.must(t, cmd+" --json")
		testkit.Wants(t, "refreshed", result, `"outcome": "applied"`, `"refresh": true`, `"made": 2`, `"checks": "passed"`)
		if before == m.started(t, "alpha", app) {
			t.Fatal("refresh did not restart the app")
		}
		t.Logf("refreshed %s with two approved changes", app)
	}
	value := func() string { return m.must(t, `in-zone alpha podman exec web sh -c 'echo "${HIVE_PROBE:-before}"'`) }
	api := m.started(t, "alpha", "api")
	const unit = configDir + "/zones/alpha/web/web.container"
	for i, kind := range []string{"zone-reload", "zone-restart"} {
		old, next := []string{"before", "first"}[i], []string{"first", "second"}[i]
		m.must(t, "sed -i '/^Environment=HIVE_PROBE=/d; /^ContainerName=web/a Environment=HIVE_PROBE="+next+"' "+unit)
		cut(kind, "--app web")
		m.must(t, "cmp "+unit+" /etc/containers/systemd/users/2000/web.container")
		flag := m.must(t, "in-zone alpha systemctl --user show web -p NeedDaemonReload --value")
		_, loaded := m.sh("in-zone alpha systemctl --user show web -p ExecStart --value | grep -q HIVE_PROBE=" + next)
		t.Logf("NeedDaemonReload=%s, systemd loaded new setting=%v, running=%s", flag, loaded == 0, value())
		if (loaded == 0) != (i == 1) {
			t.Fatalf("expected only second setting loaded")
		}
		observe("web")
		if i == 0 {
			preview := m.must(t, asOwner+"owner hive apply --zone alpha --dry-run --json")
			testkit.Wants(t, "zone preview after interruption", preview, `"changes": []`, "--app APP --refresh")
		}
		if value() != old {
			t.Fatal("ordinary retry changed the container")
		}
		if i == 0 {
			m.must(t, asOwner+"owner hive restart --app web")
			if value() != old {
				t.Fatal("plain restart unexpectedly reloaded the file")
			}
			const sibling = configDir + "/zones/alpha/api/api.container"
			m.must(t, "cp -p "+sibling+" /tmp/pending-api && echo '# pending' >>"+sibling)
			if out, status := m.sh(asOwner + "owner hive apply --app web --refresh --json"); status != 1 || !strings.Contains(out, `"outcome": "refused"`) {
				t.Fatalf("unrelated change was allowed: %s", out)
			}
			m.must(t, "cp -p /tmp/pending-api "+sibling)
			if value() != old {
				t.Fatal("refusal changed the app")
			}
		}
		refresh("web")
		if value() != next {
			t.Fatal("did not adopt the installed setting")
		}
	}
	// A new app has no previously loaded unit at all. The ordinary
	// plan only sees a start now. Reload before trying it.
	m.must(t, `cd /srv/hive-config/zones/alpha && mkdir probe && sed 's/ContainerName=web/ContainerName=probe/; s/:20000:/:20004:/' web/web.container >probe/probe.container`)
	cut("zone-reload", "--app probe")
	plan := m.must(t, asOwner+"owner hive apply --app probe --dry-run --json")
	testkit.Wants(t, "ordinary start only", plan, `"kind": "zone-start"`)
	if strings.Contains(plan, "zone-reload") {
		t.Fatal(plan)
	}
	m.must(t, asOwner+"owner hive apply --app probe --refresh --dry-run && owner hive apply --app probe --refresh")
	m.healthy(t, "alpha", "api", "probe", "web")
	if m.started(t, "alpha", "api") != api {
		t.Fatal("restarted a sibling")
	}
	m.must(t, "sed -i 's/^GREETING=.*/GREETING=updated/' "+secretsDir+"/.env")
	cut("zone-restart", "--all")
	observe("api")
	if strings.Contains(m.must(t, secretLook), "GREETING='updated'") {
		t.Fatal("changed the app's startup environment")
	}
	refresh("api")
	testkit.Wants(t, "recreated secret consumer", m.must(t, secretLook), "same-content yes", "GREETING='updated'")
}
