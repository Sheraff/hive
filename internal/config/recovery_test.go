package config

import (
	"strings"
	"testing"
	"testing/fstest"
)

const managedUnit = `[Unit]
Description=notes
[Container]
ContainerName=notes
Image=registry.example/team/notes:latest
User=1000:1000
HealthCmd=wget -q -O /dev/null http://127.0.0.1:8080/version
[Service]
Restart=on-failure
TimeoutStartSec=120
ExecStartPost=/usr/bin/podman wait --condition=healthy %N
ExecStartPost=/usr/bin/sleep 5
[Install]
WantedBy=default.target
`

func managedFiles() fstest.MapFS {
	return fstest.MapFS{
		"Caddyfile":                        file(caddyfile),
		"zones/apps/notes/notes.container": file(managedUnit),
		"zones/apps/notes/hive.conf":       file("[updates]\npolicy=automatic\n"),
	}
}

func TestManagedConfiguration(t *testing.T) {
	cfg, bad := Load(managedFiles())
	if len(bad) != 0 {
		t.Fatal(bad)
	}
	a := cfg.Zones[0].Apps[0]
	installed := string(a.InstalledContainer())
	if a.Policy != "automatic" || a.AutoUpdate() != "automatic" || strings.Contains(installed, "AutoUpdate=registry") || string(a.Container) != managedUnit {
		t.Fatal(a, installed)
	}
	for _, want := range []string{"Image=localhost/hive-recovery/notes:boot\nPull=never", "Label=io.containers.autoupdate=", "[Service]\nExecCondition=/usr/local/bin/hive select-release apps notes registry.example/team/notes:latest automatic", WaitLine, StayLine} {
		if strings.Count(installed, want) != 1 {
			t.Errorf("want %q, got %q", want, installed)
		}
	}
}

func TestReadInstalledPolicy(t *testing.T) {
	unit := App{Zone: "apps", Name: "notes", Image: "registry.example/notes:main", Policy: "manual", Container: []byte("[Container]\nImage=registry.example/notes:main\n[Service]\n")}.InstalledContainer()
	if ref, policy := InstalledPolicy(unit, "apps", "notes"); ref != "registry.example/notes:main" || policy != "manual" {
		t.Fatal(ref, policy)
	}
	for _, data := range []string{string(unit) + string(unit), strings.Replace(string(unit), "apps notes", "elsewhere notes", 1), strings.Replace(string(unit), "notes:main", "bad", 1), strings.Replace(string(unit), "manual", "automatic extra", 1)} {
		if ref, policy := InstalledPolicy([]byte(data), "apps", "notes"); ref != "" || policy != "" {
			t.Fatal(data, ref, policy)
		}
	}
}

func TestManagedConfigurationRefusals(t *testing.T) {
	for _, tc := range [][2]string{
		{":latest", "@sha256:" + strings.Repeat("a", 64)},
		{"Image=registry.example/", "Image=localhost/hive-recovery/"},
		{"Image=registry.example/", "Image=x/"},
		{"Image=", "Image=--flag\nImage="},
		{"User=1000:1000", "AutoUpdate=local"},
		{"User=1000:1000", "AutoUpdate=registry"},
		{"User=1000:1000", "Label=io.containers.autoupdate=registry"},
		{"User=1000:1000", "Pull=always"},
		{"User=1000:1000", "PodmanArgs=--label foo=bar"},
		{"[Service]", "[Service]\nExecCondition=/bin/true"},
		{"User=1000:1000", "User=1000:1000\\\ncontinued"},
		{"ContainerName=notes", "ContainerName=other"},
		{"ContainerName=notes", ""},
		{"[Service]", "[Service]\n[Service]"},
		{"[Service]", "[Service]\nExecStartPre=/bin/true"},
		{WaitLine, ""}, {StayLine, ""},
	} {
		files := managedFiles()
		files["zones/apps/notes/notes.container"] = file(strings.Replace(managedUnit, tc[0], tc[1], 1))
		if _, bad := Load(files); len(bad) == 0 {
			t.Errorf("accepted %v", tc)
		}
	}
	for _, bad := range []string{"", "policy=local", "policy=guarded", "mode=guarded", "policy=automatic\npolicy=automatic", "policy=automatic\n[updates]"} {
		if _, errs := parseHiveConf([]byte("[updates]\n" + bad)); len(errs) == 0 {
			t.Fatal(bad)
		}
	}
	files := managedFiles()
	files["zones/apps/peer/peer.container"] = file("[Container]\nImage=registry.example/team/notes:latest\n")
	if _, bad := Load(files); len(bad) == 0 {
		t.Fatal("shared upstream accepted")
	}
}

func TestNativeRefreshStage(t *testing.T) {
	const image = "registry.example/team/notes:latest"
	for _, tc := range []struct {
		setting string
		refresh bool
	}{
		{"Pull=always", true},
		{"AutoUpdate=registry", false},
		{"Pull=always\nAutoUpdate=registry", false},
		{"Pull=always\nPodmanArgs=--pull=never", false},
		{"Pull=always\nPull=never", false},
		{"# Pull=always", false},
		{"[Service]\nPull=always", false},
	} {
		unit := strings.Replace(managedUnit, "User=1000:1000", tc.setting, 1)
		if got, ok := NativeImage([]byte(unit)); got != image || ok != tc.refresh {
			t.Errorf("%s: got %q, %t", tc.setting, got, ok)
		}
	}
	unit := strings.Replace(managedUnit, ":latest", "", 1)
	if got, _ := NativeImage([]byte(unit)); got != image {
		t.Fatal(got)
	}
	files := managedFiles()
	files["zones/apps/peer/peer.container"] = file("[Container]\nImage=registry.example/team/notes\n")
	if _, bad := Load(files); len(bad) == 0 {
		t.Fatal("implicit alias for guarded :latest accepted")
	}
}
func TestIndependentSharedTag(t *testing.T) {
	f := managedFiles()
	f["zones/apps/peer/peer.container"] = file(strings.NewReplacer("ContainerName=notes", "ContainerName=peer", "Image=", "Label=project=common\n Image = ").Replace(managedUnit))
	f["zones/apps/peer/hive.conf"] = file("[updates]\npolicy=manual\n")
	cfg, bad := Load(f)
	if len(bad) != 0 {
		t.Fatal(bad)
	}
	for _, a := range cfg.Zones[0].Apps {
		unit := string(a.InstalledContainer())
		if !strings.Contains(unit, "Image=localhost/hive-recovery/"+a.Name+":boot\n") || !strings.Contains(unit, a.Image+" "+string(a.Policy)+"\n") {
			t.Fatal(unit)
		}
	}
}
