package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestNewSecondAppInUninstalledZone(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                    "import sites/*.caddy\n",
		"zones/jobs/zone.network":      "[Network]\n",
		"zones/jobs/api/api.container": "[Container]\nContainerName=api\nImage=registry.test/api:main\nNetwork=zone.network\n",
	})
	t.Chdir(dir)
	env := listEnv(t, statetest.Debian())
	env.SettingsPath = settingsFor(t, dir)
	out, diag, code := runEnv(t, env, "new", "--app", "worker", "--zone", "jobs", "--zone-network", "--image", "registry.test/worker:main", "--health-command", "ready", "--volume", "/data", "--config", ".")
	if code != 0 || !strings.Contains(out, "hive apply --zone jobs --dry-run") ||
		strings.Contains(out+diag, "--require-new-volume") || strings.Contains(out, "hive apply --app") {
		t.Fatal(code, out, diag)
	}
}

func TestNewZoneNetwork(t *testing.T) {
	for _, existing := range []bool{false, true} {
		dir := testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", "zones/old/.gitkeep": ""})
		z := "jobs"
		if existing {
			z = "old"
		}
		env := Env{SettingsPath: t.TempDir()}
		create := func(app string, options ...string) (string, string, int) {
			args := []string{"new", "--app", app, "--config", dir, "--offline", "--zone", z, "--image", "registry.test/" + app + ":main", "--port", "8080"}
			return runEnv(t, env, append(args, options...)...)
		}
		file := func(rel string) string { return filepath.Join(dir, "zones", z, rel) }
		preview, diag, status := create("feed", "--zone-network", "--dry-run")
		if status != 0 {
			t.Fatal(preview, diag)
		}
		testkit.Wants(t, "bridge warning", diag, "bypassing Caddy")
		if _, err := os.Stat(file("zone.network")); !os.IsNotExist(err) {
			t.Fatal("draft wrote network", err)
		}
		written, diag, status := create("feed", "--zone-network")
		if status != 0 || !strings.Contains(written, "hive apply --zone "+z+" --dry-run") || strings.Contains(written, "apply --all") {
			t.Fatal(written, diag)
		}
		for _, name := range []string{"zone.network", "feed/feed.container"} {
			content, err := os.ReadFile(file(name))
			if err != nil || !strings.Contains(preview, addedLines(content)) {
				t.Fatal(name, err, preview)
			}
		}
		if content, err := os.ReadFile(file("feed/hive.conf")); err != nil || string(content) != "[updates]\npolicy = automatic\n" {
			t.Fatal("unexpected settings", string(content), err)
		}
		marker := "[Network]\n# keep this comment\n"
		if err := os.WriteFile(file("zone.network"), []byte(marker), 0644); err != nil {
			t.Fatal(err)
		}
		if out, diag, status := runEnv(t, env, "new", "--app", "indexer", "--zone", z, "--zone-network", "--after", "feed", "--port", "8080", "--image", "registry.test/indexer:main", "--config", dir, "--offline"); status != 0 || !strings.Contains(diag, "feed, indexer") || !strings.Contains(out, "--app indexer") {
			t.Fatal(out, diag)
		}
		if data, _ := os.ReadFile(file("zone.network")); string(data) != marker {
			t.Fatal("overwrote bridge")
		}
		data, err := os.ReadFile(file("indexer/indexer.container"))
		if err != nil {
			t.Fatal(err)
		}
		testkit.Wants(t, "ordered worker", string(data), "Wants=feed.service\nAfter=feed.service", "Network=zone.network", "podman wait --condition=healthy")
		if out, diag, status := create("local"); status != 0 {
			t.Fatal(out, diag)
		}
		if data, err := os.ReadFile(file("local/local.container")); err != nil || strings.Contains(string(data), "Network=") || strings.Contains(string(data), "Wants=") {
			t.Fatal("zone implied connectivity or dependency", string(data), err)
		}
		if out, diag, status := runEnv(t, env, "validate", "--config", dir, "--offline"); status != 0 {
			t.Fatal(out, diag)
		}
	}
}

func TestNewZoneNetworkInvalid(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                     "import sites/*.caddy\n",
		"zones/z/feed/feed.container":   "[Container]\nContainerName=feed\nImage=registry.test/feed:main\nNetwork=zone.network\nNetworkAlias=journal\n",
		"zones/z/zone.network":          "[Network]\n",
		"zones/z/other/other.container": "[Container]\nImage=registry.test/other:main\n",
	})
	for _, tc := range []struct {
		name, options, why string
	}{
		{"worker", "--zone x --after feed", "same zone"},
		{"worker", "--zone z --group jobs", "--group"},
		{"worker", "--zone z --after absent", "same zone"},
		{"worker", "--zone z --after feed", "health gate"},
		{"worker", "--zone z --after bad/name", "--after needs"},
		{"worker", "--zone z --zone-network=jobs", "takes no value"},
		{"worker", "--zone z --zone-network --zone-network", "given twice"},
		{"journal", "--zone z --zone-network", "already used"},
		{"trailing-", "--zone z --zone-network", "DNS label"},
		{"zone-network", "--zone x --zone-network", "already the unit"},
	} {
		args := append([]string{"new", "--app", tc.name, "--config", dir, "--offline", "--port", "8080", "--image", "registry.test/worker:main"}, strings.Fields(tc.options)...)
		if out, diag, status := runEnv(t, Env{}, args...); status == 0 || !strings.Contains(diag, tc.why) {
			t.Errorf("%v (%d) %s %s", args, status, out, diag)
		}
		if paths, _ := filepath.Glob(filepath.Join(dir, "zones", "*", tc.name)); len(paths) > 0 {
			t.Fatalf("wrote %v", paths)
		}
	}
}

func TestRejectGroupSelectors(t *testing.T) {
	for _, args := range [][]string{
		{"list", "--group", "pair"}, {"status", "--group", "pair"},
		{"wait", "--group", "pair"}, {"release", "update", "--group", "pair"},
		{"apply", "--app", "group:pair"}, {"apply", "--all", "--group", "pair"},
	} {
		if out, diag, code := runEnv(t, Env{}, args...); code != exitUsage || out != "" || !strings.Contains(diag, "group") {
			t.Errorf("%v (%d) %s %s", args, code, out, diag)
		}
	}
}
