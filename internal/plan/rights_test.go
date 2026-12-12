package plan

import (
	"bytes"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Sheraff/hive/internal/assets"
	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/inzone"
	"github.com/Sheraff/hive/internal/rights"
	"github.com/Sheraff/hive/internal/testkit"
	"github.com/Sheraff/hive/internal/wire"
)

// A config with an app that may ask hive for an update, in a zone of its
// own, next to a zone with two ordinary apps.
func askingConfig(t *testing.T, change func(fstest.MapFS)) *config.Config {
	t.Helper()
	files := fstest.MapFS{
		"Caddyfile": {Data: []byte("import sites/*.caddy\n")},
		"zones/hooks/receiver/receiver.container": {Data: []byte("[Container]\nImage=x/receiver:main\nUser=1000:1000\nPublishPort=127.0.0.1:20000:8080\n" + config.SocketLine + "\n")},
		"zones/hooks/receiver/hive.conf":          {Data: []byte("[rights]\nmay = update\n")},
		"zones/web/site/site.container":           {Data: []byte("[Container]\nImage=x/site:main\nPublishPort=127.0.0.1:20100:3000\n")},
		"zones/web/blog/blog.container":           {Data: []byte("[Container]\nImage=x/blog:main\n")},
	}
	if change != nil {
		change(files)
	}
	cfg, problems := config.Load(files)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	return cfg
}

func buildAsking(t *testing.T, change func(fstest.MapFS)) *Desired {
	t.Helper()
	d, problems := Build(askingConfig(t, change), map[string]int{"hooks": 2000, "web": 2001}, dns, "4G", Sharing{})
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	return d
}

// The table that the service reads, and the settings of the zone that is
// given the socket, are compared byte for byte with copies under
// testdata/rights: both are files that hive installs as root.
func TestRights(t *testing.T) {
	d := buildAsking(t, nil)
	hooks, web := d.Zones[0], d.Zones[1]
	if !hooks.Socket || !reflect.DeepEqual(hooks.May, []rights.Action{rights.Update}) {
		t.Errorf("hooks: socket %v, may %v", hooks.Socket, hooks.May)
	}
	if web.Socket || web.May != nil {
		t.Errorf("web: socket %v, may %v", web.Socket, web.May)
	}
	if d.Rights.Path != "/etc/hive/zone-rights" || d.Rights.Mode != 0o644 || d.Rights.UID != 0 || d.Rights.GID != 0 {
		t.Errorf("the table: %s, mode %o, owner %d:%d", d.Rights.Path, d.Rights.Mode, d.Rights.UID, d.Rights.GID)
	}
	table, problems := rights.ParseTable(d.Rights.Content)
	if want := (rights.Table{"hooks": {rights.Update}}); len(problems) > 0 || !reflect.DeepEqual(table, want) {
		t.Errorf("the table, as the service reads it: %v, problems %q", table, problems)
	}

	// The zone without a right has the settings that every zone had before
	// there were rights, byte for byte: nothing restarts it.
	if !bytes.Equal(web.DropIn.Content, dropIn(2001, "4G", false)) {
		t.Errorf("the settings of the zone web:\n%s", web.DropIn.Content)
	}
	// The zone with the socket has the same, and then the folder of the
	// socket. The folder is the one that the service's socket is in.
	plain := string(dropIn(2000, "4G", false))
	added, found := strings.CutPrefix(string(hooks.DropIn.Content), plain)
	if !found || !strings.Contains(added, "\nBindReadOnlyPaths="+filepath.Dir(wire.Socket)+"\n") || !strings.Contains(added, "\nAfter=hive.socket\n") {
		t.Errorf("the settings of the zone hooks do not end with the folder of the socket:\n%s", hooks.DropIn.Content)
	}
	if config.SocketDir != filepath.Dir(wire.Socket) {
		t.Errorf("the folder that a container is given is %s, and the socket is %s", config.SocketDir, wire.Socket)
	}
	// What hive runs in the zone has the folder too: every setting of
	// [Service] is read, whichever of the file's two [Service] has it.
	if settings := inzone.Settings(hooks.DropIn.Content); !reflect.DeepEqual(settings[len(settings)-1:], []string{"BindReadOnlyPaths=/run/hive"}) || len(settings) != len(inzone.Settings([]byte(plain)))+1 {
		t.Errorf("the settings for a command in the zone: %q", settings)
	}

	for name, content := range map[string][]byte{"zone-rights": d.Rights.Content, "hive-zone.conf": hooks.DropIn.Content} {
		path := filepath.Join("testdata", "rights", name)
		testkit.GoldenFile(t, path, string(content))
	}
}

func TestRightsOfAZone(t *testing.T) {
	const noGrant = "# What each zone may ask"
	tests := []struct {
		name   string
		change func(fstest.MapFS)
		// What the table has after its comment, and whether the zone hooks
		// is given the socket.
		table  string
		socket bool
	}{
		{
			name: "the right without the line for the socket",
			change: func(f fstest.MapFS) {
				f["zones/hooks/receiver/receiver.container"] = &fstest.MapFile{Data: []byte("[Container]\nImage=x/receiver:main\n")}
			},
			table: "\n# for receiver\nhooks = update\n",
		},
		{
			name: "two apps of one zone with the right",
			change: func(f fstest.MapFS) {
				f["zones/hooks/second/second.container"] = &fstest.MapFile{Data: []byte("[Container]\nImage=x/second:main\n")}
				f["zones/hooks/second/hive.conf"] = &fstest.MapFile{Data: []byte("[rights]\nmay = update\n")}
			},
			table:  "\n# for receiver, second\nhooks = update\n",
			socket: true,
		},
		{
			name: "a right in each zone",
			change: func(f fstest.MapFS) {
				f["zones/web/blog/hive.conf"] = &fstest.MapFile{Data: []byte("[rights]\nmay = update\n")}
				f["zones/web/site/hive.conf"] = &fstest.MapFile{Data: []byte("[rights]\nmay = update\n")}
			},
			table:  "\n# for receiver\nhooks = update\n\n# for blog, site\nweb = update\n",
			socket: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := buildAsking(t, tt.change)
			text := string(d.Rights.Content)
			if !strings.HasPrefix(text, noGrant) || !strings.HasSuffix(text, "not listed.\n"+tt.table) {
				t.Errorf("the table:\n%s\nwant it to end with:\n%s", text, tt.table)
			}
			if d.Zones[0].Socket != tt.socket {
				t.Errorf("the zone hooks is given the socket: %v, want %v", d.Zones[0].Socket, tt.socket)
			}
			// The zone web mounts the socket in no test: its settings are
			// the plain ones, whatever right it has.
			if !bytes.Equal(d.Zones[1].DropIn.Content, dropIn(2001, "4G", false)) {
				t.Error("the settings of the zone web changed")
			}
		})
	}
}

// The lines that give a zone the socket are a file of the program. They
// change nothing of the settings above them.
func TestTheSocketLines(t *testing.T) {
	lines := string(assets.Read(assets.UserManagerSocket))
	settings := inzone.Settings([]byte(lines))
	if !reflect.DeepEqual(settings, []string{"BindReadOnlyPaths=/run/hive"}) {
		t.Errorf("the settings of the lines: %q", settings)
	}
	for _, line := range strings.Split(lines, "\n") {
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		switch line {
		case "Wants=hive.socket", "After=hive.socket", "BindReadOnlyPaths=/run/hive":
		default:
			t.Errorf("a line that this test does not know: %q", line)
		}
	}
}
