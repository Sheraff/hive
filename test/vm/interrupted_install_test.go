//go:build vm

package vm

import "testing"

func TestInterruptedFirstRelease(t *testing.T) {
	chain(t, step{"managed siblings", registryInstall}, step{"interrupt before the first zone reload", func(t *testing.T, m *machine) {
		m.clearOfTick(t, 90)
		one, two := m.started(t, "apps", "one"), m.started(t, "apps", "two")
		build := m.push(t, "notes", "good")
		m.put(t, "zones/apps/notes/notes.container", managedRegistryApp("notes", 20402, 18))
		m.put(t, "zones/apps/notes/hive.conf", guardedConf)
		m.sendConfig(t)
		cutService(t, m)
		const apply = "owner hive apply --app notes"
		const cut = "/etc/hive/vm-cut-zone-reload"
		const record = "/var/lib/hive/recovery/apps.notes.json"
		m.must(t, "touch "+cut)
		if out, code := m.sh(asOwner + apply); code != 1 {
			t.Fatalf("expected service interruption before reload, got exit %d: %s", code, out)
		}
		m.must(t, "mv "+cut+" "+cut+"-off && systemctl restart hive.service")
		m.must(t, "grep -q 'select-release apps notes ' /etc/containers/systemd/users/2004/notes.container && test ! -e "+record)

		// The installed Quadlet can match the draft before systemd has
		// generated the unit. Do not reject a build that never started.
		guardCmd(t, m, apply, 1, "systemd has not confirmed the installed unit", "hive apply --app notes --refresh --dry-run")
		guardCmd(t, m, apply+" --refresh --dry-run", 0)
		m.must(t, "test ! -e "+record)
		if out, code := m.sh("in-zone apps podman image exists " + registryAt + "/notes:latest"); code != 1 {
			t.Fatalf("expected no pull before refresh, got %d: %s", code, out)
		}
		guardCmd(t, m, apply+" --refresh", 0)
		r := savedRelease(t, m, "notes")
		if r.Current == "" || r.Previous != "" || r.Pending != "" || r.Held || len(r.Rejected) != 0 {
			t.Fatal("expected a clean first release", r)
		}
		m.active(t, "after retry", 0, "apps/notes")
		guardCmd(t, m, "owner hive wait --app notes --release-digest "+r.CurrentDigest+" --timeout 5s", 0)
		if got := m.must(t, "curl -fsS --max-time 5 http://127.0.0.1:20402/version"); got != build {
			t.Fatalf("served build %q, want %q", got, build)
		}
		if one != m.started(t, "apps", "one") || two != m.started(t, "apps", "two") {
			t.Fatal("restarted a sibling")
		}
	}})
}
