//go:build vm

package vm

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
)

func TestLiveStorage(t *testing.T) {
	chain(t, step{"normal installation", installed}, step{"owner volume inventory", checkLiveStorage})
}

func checkLiveStorage(t *testing.T, m *machine) {
	const command = asOwner + "owner hive storage --live --json"
	start := m.started(t, "alpha", "api")
	read := func(complete bool) map[string]look.LiveVolume {
		t.Helper()
		output, code := m.sh(command)
		var s look.LiveStorage
		if (code == 0) != complete || json.Unmarshal([]byte(output), &s) != nil || s.Complete != complete || s.Source != "podman" {
			t.Fatalf("inventory exit %d: %s", code, output)
		}
		wantsNot(t, "metadata only", output, "canary-in-data", "canary-in-label", "/var/lib/hive/", "mountpoint", "/scratch", "/app/.env")
		volumes := map[string]look.LiveVolume{}
		for _, z := range s.Zones {
			for _, v := range z.Volumes {
				volumes[z.Zone+"/"+v.Name] = v
			}
		}
		return volumes
	}
	installed := read(true)
	api := installed["alpha/api-data"]
	claim := look.VolumeUse{Container: "api", Target: "/data", Access: "rw"}
	live := claim
	live.State = "running"
	if len(installed) != 1 || !api.Present || api.Comparison != "matching" ||
		len(api.Claims) != 1 || api.Claims[0] != claim || len(api.References) != 1 || api.References[0] != live {
		t.Fatalf("installed: %+v", installed)
	}
	if out, code := m.sh("setpriv --reuid 2000 --regid 2000 --clear-groups hive storage --live 2>&1"); code == 0 || !strings.Contains(out, "may not ask for") {
		t.Fatalf("zone: %s", out)
	}

	filtered := func() {
		t.Helper()
		var s look.LiveStorage
		out := m.must(t, asOwner+"owner hive storage --app api --live --json")
		if json.Unmarshal([]byte(out), &s) != nil || !s.Complete || s.App != "api" || len(s.Zones) != 1 || s.Zones[0].Zone != "alpha" || len(s.Zones[0].Volumes) != 1 || s.Zones[0].Volumes[0].Comparison != "matching" {
			t.Fatalf("app inventory: %s", out)
		}
	}
	filtered()
	// Metadata only. The disposable container writes synthetic data itself.
	m.must(t, `set -e
in-zone beta podman volume create api-data
in-zone alpha podman volume create --label example=canary-in-label spare
in-zone alpha systemd-run --user --quiet --collect --unit=hive-test-sleeper podman run --name sleeper --network=none --user=1000 -v records:/data -v archive:/archive:ro -v /scratch quay.io/prometheus/busybox:latest sh -c 'echo canary-in-data >/data/test; exec sleep 180'
for i in $(seq 30); do
  [ "$(in-zone alpha podman ps --filter name=sleeper --format '{{.Names}}')" = sleeper ] && exit 0
  sleep 0.2
done
exit 1`)
	got := read(true)
	if len(got) != 5 || got["alpha/spare"].Comparison != "retained" || got["beta/api-data"].Comparison != "retained" || got["alpha/api-data"].Comparison != "matching" {
		t.Fatalf("independent volume identities: %+v", got)
	}
	for name, access := range map[string]string{"records": "rw", "archive": "ro"} {
		v := got["alpha/"+name]
		if v.Comparison != "unclaimed" || len(v.References) != 1 || v.References[0].State != "running" || v.References[0].Access != access {
			t.Fatalf("running: %+v", v)
		}
	}
	m.must(t, "in-zone alpha podman stop -t 1 sleeper")
	got = read(true)
	if refs := got["alpha/records"].References; len(refs) != 1 || refs[0].State != "exited" {
		t.Fatalf("stopped: %+v", got)
	}
	m.must(t, "sed -i 's|^Volume=api-data:/data$|Volume=api-data:/changed:ro\\nVolume=future:/extra|' "+configDir+"/zones/alpha/api/api.container")
	// The draft can move away from a volume that is still in use.
	m.must(t, "sed -i 's|^Volume=api-data:|Volume=replacement:|' "+configDir+"/zones/alpha/api/api.container")
	old := m.must(t, asOwner+"owner hive storage --app api --live --json")
	for _, name := range []string{"api-data", "replacement", "future", "unclaimed", "missing"} {
		if !strings.Contains(old, name) {
			t.Fatalf("missing %s from %s", name, old)
		}
	}
	m.must(t, "sed -i 's|^Volume=replacement:|Volume=api-data:|' "+configDir+"/zones/alpha/api/api.container")
	got = read(true)
	api = got["alpha/api-data"]
	claim.Target, claim.Access = "/changed", "ro"
	if api.Comparison != "different" || got["alpha/future"].Comparison != "missing" ||
		len(api.Claims) != 1 || api.Claims[0] != claim || len(api.References) != 1 || api.References[0] != live {
		t.Fatalf("pending: %+v", got)
	}
	m.must(t, "printf '[Container]\nPublishPort=invalid\n' >"+configDir+"/zones/alpha/web/web.container")
	out, code := m.sh(command + " 2>/dev/null")
	var incomplete look.LiveStorage
	if code != 1 || json.Unmarshal([]byte(out), &incomplete) != nil || incomplete.Complete || incomplete.Problem == "" || !strings.Contains(out, "api-data") || strings.Contains(out, "retained") {
		t.Fatalf("unavailable declarations: %s", out)
	}
	if out, code := m.sh(asOwner + "owner hive storage --app api --live --json 2>&1"); code != 1 || !strings.Contains(out, "Cannot select api") {
		t.Fatalf("filter without config: %s", out)
	}
	m.sendConfig(t)
	if m.started(t, "alpha", "api") != start {
		t.Error("inventory restarted api")
	}
	m.must(t, "systemctl stop user@2001.service")
	got = read(false)
	filtered() // a stopped unrelated zone cannot hide api-data
	if _, ok := got["beta/api-data"]; ok || got["alpha/api-data"].Comparison != "matching" {
		t.Fatalf("stopped zone: %+v", got)
	}
	if s := m.must(t, "systemctl is-active user@2001.service || true"); s != "inactive" {
		t.Fatalf("inventory woke beta: %s", s)
	}
	m.must(t, "systemctl start user@2001.service")
}
