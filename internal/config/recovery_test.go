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
		{"User=1000:1000", "Label=team=notes io.hive.local-pin=other"},
		{"User=1000:1000", "LabelFile=/labels"},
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

func TestLocalManagedConfig(t *testing.T) {
	const local = "localhost/notes:dev"
	for _, tc := range []struct {
		source, policy string
		valid          bool
	}{
		{local, "manual", true},
		{local, "automatic", false},
		{"localhost/notes", "manual", false},
		{"localhost/hive-recovery/notes:boot", "manual", false},
		{"localhost:5000/team/notes:dev", "automatic", true},
		{local, "", true},
	} {
		files := managedFiles()
		files["zones/apps/notes/notes.container"] = file(strings.Replace(managedUnit, "registry.example/team/notes:latest", tc.source, 1))
		if tc.policy == "" {
			delete(files, "zones/apps/notes/hive.conf")
		} else {
			files["zones/apps/notes/hive.conf"] = file("[updates]\npolicy = " + tc.policy + "\n")
		}
		cfg, bad := Load(files)
		if (len(bad) == 0) != tc.valid {
			t.Fatalf("%+v => %v", tc, bad)
		}
		if !tc.valid {
			continue
		}
		a := cfg.Zones[0].Apps[0]
		unit := a.InstalledContainer()
		if tc.policy == "" {
			if string(unit) != string(a.Container) || a.RecoveryPin() != "" {
				t.Fatal("native source claimed", string(unit))
			}
			continue
		}
		if source, policy := InstalledPolicy(unit, "apps", "notes"); source != tc.source || string(policy) != tc.policy {
			t.Fatal(source, policy)
		}
		if tc.source == local {
			broken := []byte(strings.Replace(string(unit), " manual", " automatic", 1))
			if ref, policy := InstalledPolicy(broken, "apps", "notes"); ref != "" || policy != "" {
				t.Fatal(ref, policy)
			}
		}
	}
}

func TestLocalRecoveryPin(t *testing.T) {
	id := strings.Repeat("a", 64)
	for _, tc := range []struct {
		image, pull string
		valid       bool
	}{
		{id, "Pull=never", true},
		{id, "Pull=never\nLabel=team=notes", true},
		{id, "Pull=never\nLabel=io.hive.local-pin=" + id, false},
		{id, "Pull=never\nLabel=team=notes io.hive.local-pin=wrong", false},
		{id, "Pull=never\nLabelFile=/labels", false},
		{id, "Pull=never\nPodmanArgs=--label=io.hive.local-pin=wrong", false},
		{id, "", false},
		{id, "Pull=never\nPull=never", false},
		{id, "Pull=always", false},
		{id, "[Service]\nPull=never", false},
		{id, "Pull=never\nAutoUpdate=registry", false},
		{id, "Pull=never\nPodmanArgs=--pull=always", false},
		{strings.ToUpper(id), "Pull=never", false},
		{id[:12], "Pull=never", false},
		{"localhost/notes:dev", "Pull=never", false},
		{"registry.example/notes@sha256:" + id, "Pull=never", false},
		{"registry.example/notes@sha256:" + id, "", true},
	} {
		unit := strings.Replace(managedUnit, "registry.example/team/notes:latest", tc.image+"\n"+tc.pull, 1)
		app := App{Name: "notes", Zone: "apps", Container: []byte(unit)}
		var l loader
		l.container(&app, app.ContainerPath(), settings(app.Container))
		if pin := app.RecoveryPin(); (pin == tc.image) != tc.valid {
			t.Fatalf("%+v => %q", tc, pin)
		}
		want := unit
		if tc.valid && tc.image == id {
			want = strings.Replace(unit, "Image="+id, "Image="+id+"\nLabel=io.hive.local-pin="+id, 1)
		}
		if installed := string(app.InstalledContainer()); installed != want || string(app.Container) != unit {
			t.Errorf("unexpected rendering of %+v: %q", tc, installed)
		}
	}
}
