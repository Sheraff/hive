package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

const (
	caddyfile = "(site) {\n\tlog\n}\nimport sites/*.caddy\n"
	clock     = "[Container]\nImage=x/clock:main\nPublishPort=127.0.0.1:20001:3000\n"
	graph     = "[Container]\nImage=x/graph:main\nPublishPort=127.0.0.1:20000:6000\n"
)

// valid returns a small config folder that passes every check. Each test
// changes one thing in it.
func valid() fstest.MapFS {
	return fstest.MapFS{
		"Caddyfile": {Data: []byte(caddyfile)},
		"zones/shared/demo-clock/demo-clock.container": {Data: []byte(clock)},
		"zones/shared/demo-clock/proxy.caddy":          {Data: []byte("demo-clock.example.com {\n}\n")},
		"zones/shared/demo-graph/demo-graph.container": {Data: []byte(graph)},
	}
}

func file(content string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte(content)}
}

func TestLoad(t *testing.T) {
	cfg, problems := Load(valid())
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	if string(cfg.Caddyfile) != caddyfile {
		t.Errorf("Caddyfile = %q", cfg.Caddyfile)
	}
	if !reflect.DeepEqual(cfg.ZoneNames(), []string{"shared"}) {
		t.Fatalf("zones = %v", cfg.ZoneNames())
	}
	apps := cfg.Zones[0].Apps
	if len(apps) != 2 || apps[0].Name != "demo-clock" || apps[1].Name != "demo-graph" {
		t.Fatalf("apps = %+v", apps)
	}
	c := apps[0]
	if c.Zone != "shared" || string(c.Container) != clock || string(c.Proxy) != "demo-clock.example.com {\n}\n" {
		t.Errorf("demo-clock = %+v", c)
	}
	if len(c.Ports) != 1 || c.Ports[0].Host != 20001 || c.Ports[0].Container != 3000 {
		t.Errorf("demo-clock ports = %+v", c.Ports)
	}
	if c.Image != "x/clock:main" {
		t.Errorf("demo-clock image = %q", c.Image)
	}
	if c.ContainerPath() != "zones/shared/demo-clock/demo-clock.container" {
		t.Errorf("ContainerPath() = %q", c.ContainerPath())
	}
	if apps[1].Proxy != nil {
		t.Errorf("demo-graph has no proxy.caddy, got %q", apps[1].Proxy)
	}
	if len(cfg.Warnings) > 0 {
		t.Errorf("warnings: %v", cfg.Warnings)
	}
}

func TestLoadAccepts(t *testing.T) {
	tests := []struct {
		name   string
		change func(fstest.MapFS)
		check  func(*testing.T, *Config)
	}{
		{
			name:   "a zone with no app: its user is still wanted",
			change: func(f fstest.MapFS) { f["zones/empty/.gitkeep"] = file("") },
			check: func(t *testing.T, c *Config) {
				if !reflect.DeepEqual(c.ZoneNames(), []string{"empty", "shared"}) {
					t.Errorf("zones = %v", c.ZoneNames())
				}
			},
		},
		{
			name: "files whose name starts with a dot are not read",
			change: func(f fstest.MapFS) {
				f[".git/config"] = file("x")
				f["zones/.DS_Store"] = file("x")
				f["zones/shared/.gitkeep"] = file("x")
				f["zones/shared/demo-clock/.notes"] = file("x")
			},
		},
		{
			name: "what is next to Caddyfile and zones/ is not hive's",
			change: func(f fstest.MapFS) {
				f["README.md"] = file("x")
				f["docs/plan.md"] = file("x")
			},
		},
		{
			name:   "an empty proxy.caddy is still a file to install",
			change: func(f fstest.MapFS) { f["zones/shared/demo-graph/proxy.caddy"] = file("") },
			check: func(t *testing.T, c *Config) {
				if c.Zones[0].Apps[1].Proxy == nil {
					t.Error("the empty proxy.caddy was dropped")
				}
			},
		},
		{
			name:   "zone.conf sets the zone's memory, without a warning",
			change: func(f fstest.MapFS) { f["zones/shared/zone.conf"] = file("memory = 8G\n") },
			check: func(t *testing.T, c *Config) {
				if len(c.Warnings) > 0 || c.Zones[0].Memory != "8G" {
					t.Errorf("memory = %q, warnings = %v", c.Zones[0].Memory, c.Warnings)
				}
			},
		},
		{
			// A warning, not a refusal: the app runs, and the file says how
			// its unit used to count as started.
			name: "Notify=healthy is accepted, and the owner is told what to write instead",
			change: func(f fstest.MapFS) {
				f["zones/shared/demo-clock/demo-clock.container"] = file(clock + "HealthCmd=true\nNotify=healthy\n")
			},
			check: func(t *testing.T, c *Config) {
				if len(c.Warnings) != 1 || !strings.HasPrefix(c.Warnings[0], "zones/shared/demo-clock/demo-clock.container: Notify=healthy: Podman's message that the container is healthy can get lost") {
					t.Errorf("warnings = %v", c.Warnings)
				}
				if start := c.Zones[0].Apps[0].Start; !start.NotifyHealthy || c.Zones[0].Apps[1].Start.NotifyHealthy {
					t.Errorf("demo-clock starts as %+v, and demo-graph has no such line", start)
				}
			},
		},
		{
			name: "the wait for the health check, as apps have it",
			change: func(f fstest.MapFS) {
				f["zones/shared/demo-clock/demo-clock.container"] = file(clock + "ContainerName=demo-clock\nHealthCmd=true\n[Service]\n" + WaitLine + "\n" + StayLine + "\n")
			},
			check: func(t *testing.T, c *Config) {
				if len(c.Warnings) > 0 {
					t.Errorf("warnings = %v", c.Warnings)
				}
			},
		},
		{
			// The file is the declaration, and the note is its other half:
			// one for each port that is open to the network, at every load.
			name: "ports that are open to the network are accepted, and each is said",
			change: func(f fstest.MapFS) {
				f["zones/shared/demo-graph/demo-graph.container"] = file(graph + "PublishPort=0.0.0.0:20002:2222\nPublishPort=0.0.0.0:20003:79/tcp\n")
			},
			check: func(t *testing.T, c *Config) {
				want := []string{
					"zones/shared/demo-graph/demo-graph.container: PublishPort=0.0.0.0:20002:2222: demo-graph opens port 20002 of this machine to the network: the port answers on every address of the machine, IPv4 and IPv6, not on 127.0.0.1 alone, and leads to port 2222 in its container.",
					"zones/shared/demo-graph/demo-graph.container: PublishPort=0.0.0.0:20003:79/tcp: demo-graph opens port 20003 of this machine to the network: the port answers on every address of the machine, IPv4 and IPv6, not on 127.0.0.1 alone, and leads to port 79 in its container.",
				}
				if !reflect.DeepEqual(c.Warnings, want) {
					t.Errorf("warnings:\n%s\nwant:\n%s", strings.Join(c.Warnings, "\n"), strings.Join(want, "\n"))
				}
				ports := c.Zones[0].Apps[1].Ports
				if len(ports) != 3 || ports[0].Open() || !ports[1].Open() || !ports[2].Open() {
					t.Errorf("ports of demo-graph = %+v", ports)
				}
				// Every port counts for the zone's block, open or not.
				var wanted []int
				for _, p := range c.Wants()[0].Ports {
					wanted = append(wanted, p.Port)
				}
				if !reflect.DeepEqual(wanted, []int{20001, 20000, 20002, 20003}) {
					t.Errorf("the ports that give the zone its ID = %v", wanted)
				}
			},
		},
		{
			name:   "the import line may be indented",
			change: func(f fstest.MapFS) { f["Caddyfile"] = file("\timport sites/*.caddy  \n") },
		},
		{
			name: "the same port inside two containers",
			change: func(f fstest.MapFS) {
				f["zones/shared/demo-graph/demo-graph.container"] = file("PublishPort=127.0.0.1:20000:3000\n")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := valid()
			tt.change(fsys)
			cfg, problems := Load(fsys)
			if len(problems) > 0 {
				t.Fatalf("problems: %v", problems)
			}
			if tt.check != nil {
				tt.check(t, cfg)
			}
		})
	}
}

func TestLoadRefuses(t *testing.T) {
	tests := []struct {
		name   string
		change func(fstest.MapFS)
		want   []string // one per problem: where it starts and what it says
	}{
		{
			name:   "no Caddyfile",
			change: func(f fstest.MapFS) { delete(f, "Caddyfile") },
			want:   []string{"Caddyfile: this file is missing."},
		},
		{
			name:   "a Caddyfile that pulls in no app",
			change: func(f fstest.MapFS) { f["Caddyfile"] = file("(site) {\n}\n") },
			want:   []string{`Caddyfile: the line "import sites/*.caddy" is missing.`},
		},
		{
			name:   "the import line commented out",
			change: func(f fstest.MapFS) { f["Caddyfile"] = file("# import sites/*.caddy\n") },
			want:   []string{`Caddyfile: the line "import sites/*.caddy" is missing.`},
		},
		{
			name: "a wait for a health check that the container does not have, under a name that is not its own",
			change: func(f fstest.MapFS) {
				f["zones/shared/demo-clock/demo-clock.container"] = file(clock + "ContainerName=clock\n[Service]\n" + WaitLine + "\n")
			},
			want: []string{
				"zones/shared/demo-clock/demo-clock.container: ExecStartPost=/usr/bin/podman wait --condition=healthy %N: this waits for the container's health check, and the file has no HealthCmd= line.",
				"zones/shared/demo-clock/demo-clock.container: ExecStartPost=/usr/bin/podman wait --condition=healthy %N: %N stands for the file's name, demo-clock, and the file names its container clock (ContainerName=clock).",
			},
		},
		{
			name: "no zones folder: probably not a config folder",
			change: func(f fstest.MapFS) {
				for name := range f {
					if strings.HasPrefix(name, "zones/") {
						delete(f, name)
					}
				}
			},
			want: []string{"zones: this folder is missing."},
		},
		{
			name:   "a file among the zones",
			change: func(f fstest.MapFS) { f["zones/notes.txt"] = file("x") },
			want:   []string{"zones/notes.txt: only folders belong in zones/"},
		},
		{
			name:   "a zone name with a capital",
			change: func(f fstest.MapFS) { f["zones/Shared/app/app.container"] = file("Image=x\n") },
			want:   []string{"zones/Shared: a zone name is made of lowercase letters"},
		},
		{
			name: "a zone name that is too long for a user name",
			change: func(f fstest.MapFS) {
				f["zones/"+strings.Repeat("z", 28)+"/app/app.container"] = file("Image=x\n")
			},
			want: []string{"zones/zzzzzzzzzzzzzzzzzzzzzzzzzzzz: a zone name is made of"},
		},
		{
			name:   "an app name with an underscore",
			change: func(f fstest.MapFS) { f["zones/shared/my_app/my_app.container"] = file("Image=x\n") },
			want:   []string{"zones/shared/my_app: an app name is made of lowercase letters"},
		},
		{
			name:   "a .container file in the zone's folder",
			change: func(f fstest.MapFS) { f["zones/shared/old.container"] = file("Image=x\n") },
			want:   []string{"zones/shared/old.container: an app has a folder of its own. Move this file to zones/shared/old/old.container."},
		},
		{
			name:   "another file in a zone's folder",
			change: func(f fstest.MapFS) { f["zones/shared/notes.txt"] = file("x") },
			want:   []string{"zones/shared/notes.txt: only folders belong in a zone's folder"},
		},
		{
			name: "an app folder without its .container file",
			change: func(f fstest.MapFS) {
				delete(f, "zones/shared/demo-graph/demo-graph.container")
				f["zones/shared/demo-graph/proxy.caddy"] = file("")
			},
			want: []string{"zones/shared/demo-graph: the file demo-graph.container is missing."},
		},
		{
			name: "a .container file not named after its folder",
			change: func(f fstest.MapFS) {
				f["zones/shared/demo-graph/graph.container"] = f["zones/shared/demo-graph/demo-graph.container"]
				delete(f, "zones/shared/demo-graph/demo-graph.container")
			},
			want: []string{
				"zones/shared/demo-graph/graph.container: hive does not read this file",
				"zones/shared/demo-graph: the file demo-graph.container is missing.",
			},
		},
		{
			name:   "a file hive would silently not install",
			change: func(f fstest.MapFS) { f["zones/shared/demo-graph/data.volume"] = file("[Volume]\n") },
			want:   []string{"zones/shared/demo-graph/data.volume: hive does not read this file, so nothing would be installed for it."},
		},
		{
			name:   "a folder inside an app's folder",
			change: func(f fstest.MapFS) { f["zones/shared/demo-graph/demo-graph.container.d/more.conf"] = file("x") },
			want:   []string{"zones/shared/demo-graph/demo-graph.container.d: hive does not read this file"},
		},
		{
			name: "a folder where the .container file should be",
			change: func(f fstest.MapFS) {
				delete(f, "zones/shared/demo-graph/demo-graph.container")
				f["zones/shared/demo-graph/demo-graph.container/x"] = file("")
			},
			want: []string{"zones/shared/demo-graph/demo-graph.container: this must be a plain file"},
		},
		{
			name:   "an app name used in two zones",
			change: func(f fstest.MapFS) { f["zones/web/demo-clock/demo-clock.container"] = file("Image=x\n") },
			want:   []string{"zones/web/demo-clock: the app name demo-clock is already used by zones/shared/demo-clock. App names are unique on the machine."},
		},
		{
			name: "a port published twice in one zone",
			change: func(f fstest.MapFS) {
				f["zones/shared/demo-graph/demo-graph.container"] = file("PublishPort=127.0.0.1:20001:6000\n")
			},
			want: []string{"zones/shared/demo-graph/demo-graph.container: PublishPort=127.0.0.1:20001:6000: port 20001 is already published by zones/shared/demo-clock/demo-clock.container."},
		},
		{
			name:   "a port published twice across zones",
			change: func(f fstest.MapFS) { f["zones/web/site/site.container"] = file("PublishPort=127.0.0.1:20000:80\n") },
			want:   []string{"zones/web/site/site.container: PublishPort=127.0.0.1:20000:80: port 20000 is already published by zones/shared/demo-graph/demo-graph.container."},
		},
		{
			name: "the same port over TCP and UDP is still one port",
			change: func(f fstest.MapFS) {
				f["zones/shared/demo-graph/demo-graph.container"] = file("PublishPort=127.0.0.1:20000:53/tcp\nPublishPort=127.0.0.1:20000:53/udp\n")
			},
			want: []string{"PublishPort=127.0.0.1:20000:53/udp: port 20000 is already published by"},
		},
		{
			name: "a port published on an address of the home network",
			change: func(f fstest.MapFS) {
				f["zones/shared/demo-graph/demo-graph.container"] = file("PublishPort=192.0.2.10:20000:6000\n")
			},
			want: []string{"zones/shared/demo-graph/demo-graph.container: PublishPort=192.0.2.10:20000:6000: publish on 127.0.0.1 or on 0.0.0.0, and on no other address: 192.0.2.10 is neither."},
		},
		{
			name: "a port published on every address over IPv6",
			change: func(f fstest.MapFS) {
				f["zones/shared/demo-graph/demo-graph.container"] = file("PublishPort=[::]:20000:6000\n")
			},
			want: []string{"zones/shared/demo-graph/demo-graph.container: PublishPort=[::]:20000:6000: publish on 127.0.0.1 or on 0.0.0.0, and on no other address: [::] is neither."},
		},
		{
			name: "a port on the machine itself and open to the network at once",
			change: func(f fstest.MapFS) {
				f["zones/shared/demo-graph/demo-graph.container"] = file("PublishPort=127.0.0.1:20000:6000\nPublishPort=0.0.0.0:20000:6000\n")
			},
			want: []string{"PublishPort=0.0.0.0:20000:6000: port 20000 is already published by zones/shared/demo-graph/demo-graph.container."},
		},
		{
			name: "a port without an address",
			change: func(f fstest.MapFS) {
				f["zones/shared/demo-graph/demo-graph.container"] = file("PublishPort=20000:6000\n")
			},
			want: []string{"zones/shared/demo-graph/demo-graph.container: PublishPort=20000:6000: write the address and both ports"},
		},
		{
			name: "a port published through PodmanArgs",
			change: func(f fstest.MapFS) {
				f["zones/shared/demo-graph/demo-graph.container"] = file(graph + "PodmanArgs=--publish 0.0.0.0:8080:80\n")
			},
			want: []string{"zones/shared/demo-graph/demo-graph.container: PodmanArgs=--publish 0.0.0.0:8080:80: publish ports with PublishPort=, not through PodmanArgs="},
		},
		{
			name: "a secret of another app",
			change: func(f fstest.MapFS) {
				f["zones/shared/demo-graph/demo-graph.container"] = file(graph + "Secret=demo-clock:.env,target=/app/.env\n")
			},
			want: []string{"zones/shared/demo-graph/demo-graph.container: Secret=demo-clock:.env,target=/app/.env: name the secret demo-graph:<file>"},
		},
		{
			name: "every problem is named, not only the first",
			change: func(f fstest.MapFS) {
				delete(f, "Caddyfile")
				f["zones/Bad/x/x.container"] = file("")
				f["zones/shared/demo-graph/demo-graph.container"] = file("PublishPort=1\nPublishPort=2\n")
			},
			want: []string{
				"Caddyfile: this file is missing.",
				"zones/Bad: a zone name",
				"zones/shared/demo-graph/demo-graph.container: PublishPort=1:",
				"zones/shared/demo-graph/demo-graph.container: PublishPort=2:",
			},
		},
		{
			name: "one file's problems come in the order of the checks, not of its lines",
			change: func(f fstest.MapFS) {
				f["zones/shared/demo-graph/demo-graph.container"] = file("[Service]\n" + WaitLine + "\n" + graph +
					"ContainerName=demo-graph\nPodmanArgs=--volume /run/hive:/hive\nPodmanArgs=--volume " + FoldersDir + ":/folders\nPublishPort=1\n")
			},
			want: []string{
				"zones/shared/demo-graph/demo-graph.container: PublishPort=1:",
				"zones/shared/demo-graph/demo-graph.container: " + WaitLine + ": this waits for the container's health check",
				"zones/shared/demo-graph/demo-graph.container: PodmanArgs=--volume " + FoldersDir + ":/folders: a shared folder",
				"zones/shared/demo-graph/demo-graph.container: PodmanArgs=--volume /run/hive:/hive: the way to hive's socket",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := valid()
			tt.change(fsys)
			cfg, problems := Load(fsys)
			if cfg != nil {
				t.Error("a config was returned together with problems")
			}
			if len(problems) != len(tt.want) {
				t.Fatalf("got %d problems, want %d:\n%s", len(problems), len(tt.want), strings.Join(problems, "\n"))
			}
			for i, want := range tt.want {
				if !strings.Contains(problems[i], want) {
					t.Errorf("problem %d:\n got: %s\nwant: %s", i, problems[i], want)
				}
			}
		})
	}
}

// Links need a real folder: the in-memory one has none.
func TestLoadRefusesLinks(t *testing.T) {
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	base := func(t *testing.T) string {
		dir := t.TempDir()
		write(t, dir+"/Caddyfile", caddyfile)
		write(t, dir+"/zones/shared/demo-clock/demo-clock.container", clock)
		write(t, dir+"/elsewhere/secret", "not for a zone")
		write(t, dir+"/elsewhere/app/app.container", "Image=x\n")
		return dir
	}
	tests := []struct {
		name       string
		link, to   string
		wantPrefix string
	}{
		{"a .container file that is a link", "zones/shared/demo-clock/demo-clock.container", "elsewhere/secret", "zones/shared/demo-clock/demo-clock.container: this must be a plain file, not a folder or a link."},
		{"a proxy.caddy that is a link", "zones/shared/demo-clock/proxy.caddy", "elsewhere/secret", "zones/shared/demo-clock/proxy.caddy: this must be a plain file"},
		{"a zone.network that is a link", "zones/shared/zone.network", "elsewhere/secret", "zones/shared/zone.network: this must be a plain file"},
		{"a zone.conf that is a link", "zones/shared/zone.conf", "elsewhere/secret", "zones/shared/zone.conf: this must be a plain file"},
		{"a Caddyfile that is a link", "Caddyfile", "elsewhere/secret", "Caddyfile: this must be a plain file"},
		{"an app folder that is a link", "zones/shared/app", "elsewhere/app", "zones/shared/app: only folders belong in a zone's folder"},
		{"a zone folder that is a link", "zones/other", "elsewhere", "zones/other: only folders belong in zones/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := base(t)
			os.Remove(filepath.Join(dir, tt.link))
			if err := os.Symlink(filepath.Join(dir, tt.to), filepath.Join(dir, tt.link)); err != nil {
				t.Fatal(err)
			}
			_, problems := Load(os.DirFS(dir))
			if len(problems) != 1 || !strings.HasPrefix(problems[0], tt.wantPrefix) {
				t.Errorf("got %q, want one problem starting with %q", problems, tt.wantPrefix)
			}
		})
	}
}

// The fixture that the other packages' tests are built on must be a valid
// config.
func TestLoadFixture(t *testing.T) {
	cfg, problems := Load(os.DirFS("../../testdata/basic"))
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	if !reflect.DeepEqual(cfg.ZoneNames(), []string{"shared", "sso"}) {
		t.Errorf("zones = %v", cfg.ZoneNames())
	}
	sso := cfg.Zones[1].Apps[0]
	if !reflect.DeepEqual(sso.Secrets, []string{".env", "signing.key"}) {
		t.Errorf("secrets of sso = %v", sso.Secrets)
	}
}

// The config that the virtual machine is given is valid too, and its apps
// start as the apps of a real machine do: nothing to warn about there.
func TestLoadFixtureOfTheVM(t *testing.T) {
	cfg, problems := Load(os.DirFS("../../testdata/vm"))
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	// One thing to know, and no other: the app site has a second port,
	// which is open to the network.
	want := []string{"zones/beta/site/site.container: PublishPort=0.0.0.0:20101:8081: site opens port 20101 of this machine to the network: the port answers on every address of the machine, IPv4 and IPv6, not on 127.0.0.1 alone, and leads to port 8081 in its container."}
	if !reflect.DeepEqual(cfg.Warnings, want) {
		t.Errorf("warnings: %v", cfg.Warnings)
	}
	for _, z := range cfg.Zones {
		for _, a := range z.Apps {
			if a.Start != (Start{HealthTimeout: 5, WaitsHealthy: true}) || !strings.Contains(string(a.Container), "\n"+WaitLine+"\n"+StayLine+"\n") {
				t.Errorf("%s does not start as apps do: %+v", a.ContainerPath(), a.Start)
			}
		}
	}
}
