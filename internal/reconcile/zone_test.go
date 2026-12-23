package reconcile

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/proxy/proxytest"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestZoneApply(t *testing.T) {
	// The existing app has the same name as the new zone.
	const sibling = "zones/shared/notes/notes.container"
	files := map[string]string{
		"Caddyfile": proxytest.InternalSnippet + "import sites/*.caddy\n",
		sibling:     "[Container]\nImage=registry.example/notes:main\n",
	}
	fake := statetest.Debian()
	machine := statetest.NewMachine(fake, nil)
	run := func(scope string, dry bool, want int) string {
		t.Helper()
		settings := testkit.Config(t, map[string]string{
			"hive.conf": "owner = sam\nconfig = " + testkit.Config(t, files) + "\ndns = 192.0.2.53\nmemory = 4G\n",
		})
		var out, diag bytes.Buffer
		env := Env{SettingsPath: settings + "/hive.conf", State: fake, Machine: machine, Stdout: &out, Stderr: &diag}
		before := len(machine.Done)
		op := Apply
		if dry {
			op = Preview
		}
		code := op(env, Request{Scope: scope, JSON: true})
		if code != want || !json.Valid(out.Bytes()) || statetest.Shown(out.String()+diag.String()) != "" {
			t.Fatalf("exit %d, want %d\n%s%s", code, want, &out, &diag)
		}
		if (dry || want != exitDone) && len(machine.Done) != before {
			t.Fatalf("unexpected writes: %v", machine.Done[before:])
		}
		return out.String()
	}
	run("", false, exitDone)

	const zone = "zone:notes"
	files["zones/notes/zone.network"] = "[Network]\n"
	files["zones/notes/db/db.container"] = "[Container]\nContainerName=db\nImage=registry.example/db:main\nNetwork=zone.network\nPublishPort=127.0.0.1:20100:5984\n"
	files["zones/notes/db/proxy.caddy"] = "db.example.com {\n  import hive_internal\n  reverse_proxy 127.0.0.1:20100\n}\n"
	fake.PutFile(plan.RegistryDir+"/notes.json", 0600, 0, 0, []byte(statetest.Login))
	out := run(zone, true, exitDone)
	testkit.Wants(t, "new zone", out, `"scope": "zone"`, `"target": "notes"`, `"target": "zone:notes"`,
		"create-user", "zone.network", "registry-login", "db.caddy", "shared-reload", "hive apply --zone notes")
	run("notes", true, exitRefused)

	// An unrelated edit after preview must block real apply before any
	// part of the zone is created. The next preview shows both changes.
	original := files[sibling]
	files[sibling] += "ReadOnly=true\n"
	for _, dry := range []bool{false, true} {
		out := run(zone, dry, exitRefused)
		testkit.Wants(t, "sibling drift", out, "outside_target", "outside zone notes", "hive apply --zone notes --dry-run")
		if dry {
			testkit.Wants(t, "complete preview", out, `"effect": "outside"`, "notes.container", `"effect": "target"`, "db.container")
		}
	}
	files[sibling] = original
	testkit.Wants(t, "apply zone", run(zone, false, exitDone), `"outcome": "applied"`, `"scope": "zone"`)

	// A zone-wide memory change belongs to neither one app nor a sibling
	// zone. Even a real apply with the wrong target must leave it untouched.
	const memory = "zones/notes/zone.conf"
	files[memory] = "memory = 8G\n"
	for _, scope := range []string{"db", "zone:shared"} {
		testkit.Wants(t, scope, run(scope, false, exitRefused), "outside_target")
	}
	testkit.Wants(t, "memory preview", run(zone, true, exitDone), "hive-zone.conf", "restart its user manager")
	testkit.Wants(t, "raise limit", run(zone, false, exitDone), `"outcome": "applied"`)
	files[memory] = "# same limit\nmemory = 8G\n"
	testkit.Wants(t, "comment only", run(zone, true, exitDone), `"changes": []`)
	delete(files, memory)
	testkit.Wants(t, "inherit again", run(zone, false, exitDone), `"outcome": "applied"`)

	// Add the worker with a writable view to the established bridge.
	const view = config.FoldersDir + "/mirror/vault"
	const worker = "zones/notes/mirror/mirror.container"
	files[worker] = "[Unit]\nAssertPathIsMountPoint=" + view + "\n[Container]\nContainerName=mirror\nImage=registry.example/mirror:main\nNetwork=zone.network\nUser=1000:1000\nSecret=mirror:settings.json\nVolume=" + view + ":/vault:rw\n"
	files["zones/notes/mirror/hive.conf"] = "[folders]\nvault = /home/sam/Notes\n"
	statetest.PutFolder(fake, "/home/sam/Notes", 1000, 1000)
	fake.PutFile(plan.SecretsDir+"/mirror/settings.json", 0600, 0, 0, []byte(statetest.SecretContent))
	testkit.Wants(t, "worker", run(zone, true, exitDone), "mount-folder", "store-secret", "mirror.container")
	run(zone, false, exitDone)
	if m := fake.Mounts[view]; !m.Mounted || m.ReadOnly {
		t.Fatal(m)
	}
	unit := fake.Units[plan.MountUnit(view)]
	unit.Enabled = false
	fake.Units[plan.MountUnit(view)] = unit
	testkit.Wants(t, "restore boot mount", run(zone, true, exitDone), "enable-unit")
	run(zone, false, exitDone)
	files["zones/notes/zone.network"] += "Driver=bridge\n"
	files[worker] = strings.Replace(files[worker], ":rw", ":ro", 1)
	testkit.Wants(t, "remount", run(zone, true, exitDone), "zone.network", "zone-stop", "unmount-folder", "mount-folder")
	run(zone, false, exitDone)
	testkit.Wants(t, "empty preview", run(zone, true, exitDone), `"changes": []`, `"allowed": true`, "hive help rollout", "--app APP --refresh")
	testkit.Wants(t, "empty apply", run(zone, false, exitDone), `"outcome": "unchanged"`)
}

func TestZoneScopeLimits(t *testing.T) {
	const scope = "zone:proxy"
	d := &plan.Desired{
		Zones: []plan.Zone{
			{Name: "proxy", Apps: []plan.App{{Name: "web", Unit: "web.service"}}},
			{Name: "shared", Apps: []plan.App{{Name: "db", Unit: "db.service"}}},
		},
		Proxy: plan.Proxy{Sites: []plan.Site{{App: "web"}, {App: "db"}}},
	}
	z := &d.Zones[0]
	if !ValidScope(scope) || ValidVolumeScope(scope) {
		t.Fatal(scope)
	}
	if _, err := checkScope(&plan.Desired{Zones: []plan.Zone{*z, *z}}, nil, scope); err == nil {
		t.Fatal("ambiguous zone accepted")
	}
	for _, invalid := range []string{"zone:", "zone:Bad", "zone:../a", "zone:a/b", "zone:zone:proxy"} {
		if ValidScope(invalid) {
			t.Fatal(invalid)
		}
	}
	for _, req := range []Request{{Scope: "zone:absent"}, {Scope: scope, Refresh: true}, {Scope: scope, NewVolumes: []string{"web-data"}}} {
		if _, err := req.guardPlan(d, &diff.Result{}); err == nil {
			t.Fatal(req)
		}
	}
	site := diff.Change{Kind: diff.InstallFile, Scope: diff.Proxy, File: &d.Proxy.Sites[0].File}
	reload := diff.Change{Kind: diff.ReloadUnit, Scope: diff.Proxy, Unit: plan.ProxyUnit}
	if g, err := checkScope(d, []diff.Change{site, reload}, scope); err != nil || !g.Allowed || g.Effects[1] != "shared-reload" {
		t.Fatal(g, err)
	}
	pending := reload
	pending.PendingProxy = &d.Proxy
	if g, err := checkScope(d, []diff.Change{site, pending}, scope); err != nil || g.Allowed || g.Effects[1] != "outside" {
		t.Fatal(g, err)
	}
	impostor := *z
	for _, ch := range []diff.Change{
		reload,
		{Kind: diff.InstallFile, Scope: diff.Proxy, File: &d.Proxy.Caddyfile},
		{Kind: diff.InstallFile, Scope: diff.Proxy, File: &d.Proxy.Sites[1].File},
		{Kind: diff.Remove, Scope: diff.Proxy},
		{Kind: diff.ZoneRestart, Zone: &impostor, Unit: "web.service"},
		{Kind: diff.ZoneRestart, Zone: z, Unit: "db.service"},
		{Kind: diff.ZoneReload, Zone: z},
		{Kind: diff.ReloadSystemd, Zone: z},
		{Kind: diff.CreateDir, Dir: &d.FoldersDir},
		{Kind: diff.SetOwnerMode, Zone: z, Dir: &z.Home},
		{Kind: diff.InstallFile, Zone: z, File: &d.Zones[1].Apps[0].Container},
		{Kind: diff.InstallFile, File: &d.Rights},
		{Kind: diff.InstallFile, File: &d.Firewall.Table},
		{Kind: diff.StoreSecret, Zone: z, Secret: &plan.Secret{}},
		{Kind: diff.ZoneStop, Zone: z, Unit: "web.service"},
		{Kind: diff.UnmountFolder, Zone: z},
		{Kind: diff.RemoveSecret, Zone: z},
		{Kind: diff.RemoveFolder, Zone: z},
		{Kind: diff.RemoveNetwork, Zone: z},
		{Kind: diff.Remove, Zone: z},
		{Kind: "future", Zone: z},
	} {
		g, err := checkScope(d, []diff.Change{site, reload, ch}, scope)
		if err != nil || g.Allowed || g.Effects[2] != "outside" {
			t.Fatalf("%+v: %v, %v", ch, g, err)
		}
	}
}
