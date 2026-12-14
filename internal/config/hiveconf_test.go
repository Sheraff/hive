package config

import (
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Sheraff/hive/internal/rights"
)

// An app that may ask hive for an update, in a zone of its own: its two
// files next to its .container file.
const (
	hooksConf     = "zones/hooks/receiver/hive.conf"
	receiverConf  = "[rights]\nmay = update\n"
	receiverLines = "[Container]\nImage=x/receiver:main\nUser=1000:1000\n"
	receiver      = receiverLines + SocketLine + "\n"
)

// asking returns the small config with the app receiver added to it.
func asking() fstest.MapFS {
	f := valid()
	f["zones/hooks/receiver/receiver.container"] = file(receiver)
	f[hooksConf] = file(receiverConf)
	return f
}

func TestHiveConf(t *testing.T) {
	conf, problems := parseHiveConf([]byte(`# What this app asks of hive.

[folders]
music = /home/ada/Music
# a second one
photos=/srv/photos

[rights]
may = update
`))
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	want := hiveConf{
		Folders: []Folder{{Name: "music", Path: "/home/ada/Music", ReadOnly: true}, {Name: "photos", Path: "/srv/photos", ReadOnly: true}},
		May:     []rights.Action{rights.Update},
	}
	if !reflect.DeepEqual(conf, want) {
		t.Errorf("got %+v, want %+v", conf, want)
	}
}

func TestHiveConfAccepted(t *testing.T) {
	for _, tt := range []struct {
		name, content string
		want          hiveConf
	}{
		{"an empty file", "", hiveConf{}},
		{"comments only", "# nothing yet\n\n", hiveConf{}},
		{"sections without lines", "[folders]\n[rights]\n", hiveConf{}},
		{"the sections in the other order", "[rights]\nmay = update\n[folders]\nmusic = /srv/music\n",
			hiveConf{Folders: []Folder{{Name: "music", Path: "/srv/music", ReadOnly: true}}, May: []rights.Action{rights.Update}}},
		{"spaces, and line ends of another system", "  [rights]  \r\n  may=update  \r\n", hiveConf{May: []rights.Action{rights.Update}}},
		// Under [folders] every name is a folder's, "may" too.
		{"a folder named may", "[folders]\nmay = /srv/may\n", hiveConf{Folders: []Folder{{Name: "may", Path: "/srv/may", ReadOnly: true}}}},
	} {
		conf, problems := parseHiveConf([]byte(tt.content))
		if len(problems) > 0 || !reflect.DeepEqual(conf, tt.want) {
			t.Errorf("%s: got %+v with the problems %q, want %+v", tt.name, conf, problems, tt.want)
		}
	}
}

func TestHiveConfRefused(t *testing.T) {
	const sections = "The sections of a hive.conf are [folders], [rights], [updates] and [backup]."
	for _, tt := range []struct {
		name, content string
		want          []string
	}{
		{"a line before any section", "music = /home/ada/Music\n",
			[]string{"line 1: this line is in no section. A hive.conf has its lines under [folders], [rights], [updates] or [backup]."}},
		{"a section that hive does not have", "[folders]\nmusic = /srv/music\n\n[ports]\nopen = 22\n",
			[]string{"line 4: there is no section [ports]. " + sections}},
		{"obsolete app group", "[app]\ngroup = demo\n",
			[]string{"line 1: there is no section [app]. " + sections}},
		{"a section with a capital", "[Rights]\nmay = update\n",
			[]string{"line 1: there is no section [Rights]. " + sections}},
		{"a section that is not closed", "[rights\nmay = update\n",
			[]string{"line 1: there is no section [rights. " + sections}},
		{"a section with something after it", "[rights] # what it may ask\n",
			[]string{"line 1: there is no section [rights] # what it may ask. " + sections}},
		{"a section twice", "[rights]\nmay = update\n[folders]\n[rights]\nmay = update\n",
			[]string{"line 4: the section [rights] is there twice. Write its lines in one place."}},
		{"a setting that [rights] does not have", "[rights]\nmay = update\nzone = other\n",
			[]string{`line 3: there is no setting "zone" under [rights]. Its one setting is "may".`}},
		{"a line of [rights] that is no setting", "[rights]\nupdate\n",
			[]string{`line 2: write what the app may ask of hive as "may = update".`}},
		{"may twice", "[rights]\nmay = update\nmay = update\n",
			[]string{`line 3: "may" is set twice. Write may = update once.`}},
		// A right is taken away by removing its line: a line that gives
		// nothing would leave an app that reaches hive's socket and may ask
		// for nothing.
		{"may with nothing after it", "[rights]\nmay =\n",
			[]string{`line 2: "may" names nothing. Write what the app may ask of hive after it ("may = update"), or remove the line: an app without it has no right on hive.`}},
		{"may with spaces after it", "[rights]\nmay =   \n",
			[]string{`line 2: "may" names nothing.`}},
		{"may with nothing after it, and again", "[rights]\nmay =\nmay = update\n",
			[]string{`line 2: "may" names nothing.`, `line 3: "may" is set twice.`}},
		{"an action twice", "[rights]\nmay = update update\n",
			[]string{"line 2: update is there twice."}},
		{"ambiguous scope", "[rights]\nmay = update update-guarded\n",
			[]string{`line 2: "update-guarded" cannot be given to an app.`}},
		{"an action that no config gives", "[rights]\nmay = update restart\n",
			[]string{`line 2: "restart" cannot be given to an app. What an app may ask of hive is: update.`}},
		{"everything", "[rights]\nmay = hello status logs check restart shell dry-run apply prune *\n",
			[]string{`line 2: "hello" cannot`, `line 2: "status" cannot`, `line 2: "logs" cannot`, `line 2: "check" cannot`, `line 2: "restart" cannot`,
				`line 2: "shell" cannot`, `line 2: "dry-run" cannot`, `line 2: "apply" cannot`, `line 2: "prune" cannot`, `line 2: "*" cannot`}},
		{"actions with commas", "[rights]\nmay = update,restart\n",
			[]string{`line 2: "update,restart" cannot be given to an app.`}},
		{"a capital", "[rights]\nmay = Update\n",
			[]string{`line 2: "Update" cannot be given to an app.`}},
		// A problem in one section does not hide the next one's.
		{"a problem in each section", "[folders]\nmusic\n[rights]\nmay = all\n",
			[]string{`line 2: write a shared folder as "name = /full/path/of/the/folder", one per line.`, `line 4: "all" cannot be given to an app.`}},
	} {
		_, problems := parseHiveConf([]byte(tt.content))
		if len(problems) != len(tt.want) {
			t.Errorf("%s: problems:\n  %s\nwant %d:\n  %s", tt.name, strings.Join(problems, "\n  "), len(tt.want), strings.Join(tt.want, "\n  "))
			continue
		}
		for i, want := range tt.want {
			if !strings.HasPrefix(problems[i], want) {
				t.Errorf("%s: problem %d:\n  %s\nwant it to start with:\n  %s", tt.name, i, problems[i], want)
			}
		}
	}
}

// Whatever the list of actions becomes, a config gives only what package
// rights lets it give.
func TestOnlyWhatCanBeGranted(t *testing.T) {
	for _, a := range rights.Actions {
		conf, problems := parseHiveConf([]byte("[rights]\nmay = " + string(a) + "\n"))
		granted := len(problems) == 0 && len(conf.May) == 1
		if want := a == rights.Update; granted != want {
			t.Errorf("may = %s: granted %v, want %v (%q)", a, granted, want, problems)
		}
	}
}

// An app folder holds three files that hive reads. Any other is refused,
// with the whole config: nothing would be installed for it.
func TestAFileThatHiveDoesNotRead(t *testing.T) {
	f := sharing()
	f["zones/media/tunes/rights"] = file("may = update\n")
	_, problems := Load(f)
	want := "zones/media/tunes/rights: hive does not read this file, so nothing would be installed for it. An app's folder holds tunes.container, for a site proxy.caddy, for what the app asks of hive (shared folders, rights, backup policy) hive.conf, and for its backup export backup.sh and verify.sh. Move or delete it."
	if len(problems) != 1 || problems[0] != want {
		t.Errorf("problems = %q, want %q", problems, want)
	}
}

func TestRights(t *testing.T) {
	cfg, problems := Load(asking())
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	app := cfg.Zones[0].Apps[0]
	if app.Name != "receiver" || app.HiveConfPath() != hooksConf {
		t.Fatalf("the app is %s, its file %s", app.Name, app.HiveConfPath())
	}
	if !app.Socket || !reflect.DeepEqual(app.May, []rights.Action{rights.Update}) {
		t.Errorf("the app: socket %v, may %v", app.Socket, app.May)
	}
	// A right on hive is said at every apply.
	want := []string{"zones/hooks/receiver/hive.conf: receiver reaches hive's socket, and its zone, hooks, may ask hive to check any automatic app on this machine, one app per request."}
	if !reflect.DeepEqual(cfg.Warnings, want) {
		t.Errorf("notes = %q", cfg.Warnings)
	}
	// No other app of the config is one that asks hive.
	for _, a := range cfg.Zones[1].Apps {
		if a.Socket || a.May != nil {
			t.Errorf("%s: socket %v, may %v", a.Name, a.Socket, a.May)
		}
	}
}

func TestRightsAccepted(t *testing.T) {
	const other = "[Container]\nImage=x/other:main\n"
	tests := []struct {
		name   string
		change func(fstest.MapFS)
		socket bool
		may    []rights.Action
		notes  []string
	}{
		{
			name: "the line without :ro",
			change: func(f fstest.MapFS) {
				f["zones/hooks/receiver/receiver.container"] = file(receiverLines + "Volume=/run/hive:/run/hive\n")
			},
			socket: true, may: []rights.Action{rights.Update},
			notes: []string{"zones/hooks/receiver/hive.conf: receiver reaches hive's socket, and its zone, hooks, may ask hive to check any automatic app on this machine, one app per request."},
		},
		{
			name: "the folder at another place in the container",
			change: func(f fstest.MapFS) {
				f["zones/hooks/receiver/receiver.container"] = file(receiverLines + "Volume=/run/hive:/hive:ro\n")
			},
			socket: true, may: []rights.Action{rights.Update},
			notes: []string{"zones/hooks/receiver/hive.conf: receiver reaches hive's socket"},
		},
		{
			name:   "the right without the line: a note",
			change: func(f fstest.MapFS) { f["zones/hooks/receiver/receiver.container"] = file(receiverLines) },
			may:    []rights.Action{rights.Update},
			notes:  []string{"zones/hooks/receiver/hive.conf: receiver is given a right on hive, and its .container file has no line for hive's socket, so its container cannot ask. To use the right: Volume=/run/hive:/run/hive:ro"},
		},
		{
			// Each app is said for what it has: one the way to the socket,
			// the other the right alone.
			name: "the right in two apps and the socket in one",
			change: func(f fstest.MapFS) {
				f["zones/hooks/receiver/receiver.container"] = file(receiverLines)
				f["zones/hooks/other/other.container"] = file(other + SocketLine + "\n")
				f["zones/hooks/other/hive.conf"] = file(receiverConf)
			},
			may: []rights.Action{rights.Update},
			notes: []string{
				"zones/hooks/other/hive.conf: other reaches hive's socket, and its zone, hooks, may ask hive to check any automatic app on this machine, one app per request.",
				"zones/hooks/receiver/hive.conf: receiver is given a right on hive, and its .container file has no line for hive's socket",
			},
		},
		{
			name: "the right and the socket in two apps of one zone",
			change: func(f fstest.MapFS) {
				f["zones/hooks/other/other.container"] = file(other + SocketLine + "\n")
				f["zones/hooks/other/hive.conf"] = file(receiverConf)
			},
			socket: true, may: []rights.Action{rights.Update},
			notes: []string{
				"zones/hooks/other/hive.conf: other reaches hive's socket, and its zone, hooks, may ask hive to check any automatic app on this machine, one app per request.",
				"zones/hooks/receiver/hive.conf: receiver reaches hive's socket, and its zone, hooks, may ask hive to check any automatic app on this machine, one app per request.",
			},
		},
		{
			// Next to the line of the socket, an app writes its file as
			// in every zone: every app of its zone has the right, so no
			// line of theirs gives the socket to one that must not have it.
			name: "what else an app with the socket mounts and is given",
			change: func(f fstest.MapFS) {
				f["zones/hooks/receiver/receiver.container"] = file(receiver +
					"Volume=receiver-data:/data\nVolume=/srv/music:/music:ro\nVolume=/run/user:/x\nVolume=/run:/host-run:ro\nVolume=%t/data:/y\n" +
					"Mount=type=bind,source=/srv/music,destination=/more\nMount=type=tmpfs,destination=/tmp\n" +
					"PodmanArgs=--pid=host --volume data:/z\nGlobalArgs=--module /srv/more.conf\n")
			},
			socket: true, may: []rights.Action{rights.Update},
			notes: []string{"zones/hooks/receiver/hive.conf: receiver reaches hive's socket"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := asking()
			tt.change(f)
			cfg, problems := Load(f)
			if len(problems) > 0 {
				t.Fatalf("problems: %v", problems)
			}
			var app App
			for _, a := range cfg.Zones[0].Apps {
				if a.Name == "receiver" {
					app = a
				}
			}
			if app.Socket != tt.socket || !reflect.DeepEqual(app.May, tt.may) {
				t.Errorf("receiver: socket %v, may %v; want %v, %v", app.Socket, app.May, tt.socket, tt.may)
			}
			if len(cfg.Warnings) != len(tt.notes) {
				t.Fatalf("notes = %q, want %q", cfg.Warnings, tt.notes)
			}
			for i, want := range tt.notes {
				if !strings.HasPrefix(cfg.Warnings[i], want) {
					t.Errorf("note %d:\n  %s\nwant it to start with:\n  %s", i, cfg.Warnings[i], want)
				}
			}
		})
	}
}

func TestSocketRefused(t *testing.T) {
	// container returns the app's file with its line for the socket
	// replaced, or with lines added at its end when replace is false.
	container := func(replace bool, lines string) func(fstest.MapFS) {
		return func(f fstest.MapFS) {
			content := receiver + lines
			if replace {
				content = receiverLines + lines
			}
			f["zones/hooks/receiver/receiver.container"] = file(content)
		}
	}
	inOther := func(line string) func(fstest.MapFS) {
		return func(f fstest.MapFS) {
			f["zones/hooks/other/other.container"] = file("[Container]\nImage=x/other:main\n" + line + "\n")
		}
	}
	const (
		where      = "zones/hooks/receiver/receiver.container: "
		otherWhere = "zones/hooks/other/other.container: "
		noRight    = `: this is the folder of the socket of hive's service, and the app is given no right on hive: its hive.conf has no line "may" under [rights]. Only an app with that line is given the way to the socket. Add it ("may = update"), or remove this line.`
	)
	tests := []struct {
		name   string
		change func(fstest.MapFS)
		want   []string
	}{
		// The line in an app that is given no right.
		{"the line, and no hive.conf", func(f fstest.MapFS) { delete(f, hooksConf) },
			[]string{where + SocketLine + noRight}},
		{"the line, and a hive.conf without [rights]", func(f fstest.MapFS) { f[hooksConf] = folders("") },
			[]string{where + SocketLine + noRight}},
		{"the line, and [rights] without its line", func(f fstest.MapFS) { f[hooksConf] = file("[rights]\n") },
			[]string{where + SocketLine + noRight}},
		{"the line in an app of another zone, without the right", func(f fstest.MapFS) {
			f["zones/shared/demo-graph/demo-graph.container"] = file(graph + SocketLine + "\n")
		}, []string{"zones/shared/demo-graph/demo-graph.container: " + SocketLine + noRight}},
		{"the line in a second app of the zone, without the right", func(f fstest.MapFS) {
			f["zones/hooks/other/other.container"] = file("[Container]\nImage=x/other:main\n" + SocketLine + "\n")
		}, []string{"zones/hooks/other/other.container: " + SocketLine + noRight}},

		// What is mounted, with the right.
		{"the socket itself", container(true, "Volume=/run/hive/hive.sock:/run/hive.sock\n"),
			[]string{where + "Volume=/run/hive/hive.sock:/run/hive.sock: a container is given the folder of hive's socket, never the socket itself: the file is made again when its unit is restarted, and the container would keep the old one, where nobody answers. Write: Volume=/run/hive:/run/hive:ro"}},
		{"the folder written with a detour", container(true, "Volume=/run/user/../hive:/run/hive:ro\n"),
			[]string{where + "Volume=/run/user/../hive:/run/hive:ro: write the folder of hive's socket as it is: Volume=/run/hive:/run/hive:ro"}},
		{"the folder with a slash at its end", container(true, "Volume=/run/hive/:/run/hive:ro\n"),
			[]string{where + "Volume=/run/hive/:/run/hive:ro: write the folder of hive's socket as it is"}},
		{"an option that changes the owner of the files", container(true, "Volume=/run/hive:/run/hive:U\n"),
			[]string{where + `Volume=/run/hive:/run/hive:U: after the path in the container, the line of hive's socket has ":ro" or nothing. "U" is refused: the options of Podman that relabel files or change their owner (z, Z, U) would act on hive's own folder.`}},
		{"ro with another option", container(true, "Volume=/run/hive:/run/hive:ro,z\n"),
			[]string{where + `Volume=/run/hive:/run/hive:ro,z: after the path in the container, the line of hive's socket has ":ro" or nothing. "ro,z" is refused`}},
		{"the folder through a Mount= line", container(true, "Mount=type=bind,source=/run/hive,destination=/run/hive\n"),
			[]string{where + "Mount=type=bind,source=/run/hive,destination=/run/hive: the way to hive's socket is a line that hive can read: Volume=/run/hive:/run/hive:ro"}},
		{"the folder through PodmanArgs=", container(true, "PodmanArgs=--volume /run/hive:/run/hive\n"),
			[]string{where + "PodmanArgs=--volume /run/hive:/run/hive: the way to hive's socket is a Volume= line, not through PodmanArgs=: hive would not see it. Write: Volume=/run/hive:/run/hive:ro"}},
		// The folder under another spelling, in an app that has no right.
		{"the folder with a dot in its path, in a second app of the zone", inOther("Volume=/run/./hive:/x"),
			[]string{otherWhere + "Volume=/run/./hive:/x: write the folder of hive's socket as it is"}},
		{"the folder with two slashes, in a second app of the zone", inOther("Volume=/run//hive:/x"),
			[]string{otherWhere + "Volume=/run//hive:/x: write the folder of hive's socket as it is"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := asking()
			tt.change(f)
			cfg, problems := Load(f)
			if cfg != nil {
				t.Fatal("a config was returned")
			}
			if len(problems) != len(tt.want) {
				t.Fatalf("problems:\n  %s\nwant %d:\n  %s", strings.Join(problems, "\n  "), len(tt.want), strings.Join(tt.want, "\n  "))
			}
			for i, want := range tt.want {
				if !strings.HasPrefix(problems[i], want) {
					t.Errorf("problem %d:\n  %s\nwant it to start with:\n  %s", i, problems[i], want)
				}
			}
		})
	}
}

// A right is its zone's: hive's service knows a caller by its zone's user
// ID. A zone in which one app has a right and another does not is refused,
// with the app that lacks it and what to do.
func TestTheAppsOfAZoneHaveTheSameRights(t *testing.T) {
	const other = "[Container]\nImage=x/other:main\n"
	lacks := func(app string) string {
		return "zones/hooks/" + app + "/hive.conf: " + app + ` is in the zone hooks, where receiver has the right "update" on hive, and does not have it. A right is its zone's, because hive knows a caller by its zone's user ID alone: give ` + app + ` the right too ("may = update" under [rights]), or move it to another zone.`
	}
	tests := []struct {
		name   string
		change func(fstest.MapFS)
		want   []string
	}{
		{"a second app without a hive.conf", func(f fstest.MapFS) {
			f["zones/hooks/other/other.container"] = file(other)
		}, []string{lacks("other")}},
		{"a second app whose hive.conf has no [rights]", func(f fstest.MapFS) {
			f["zones/hooks/other/other.container"] = file(other)
			f["zones/hooks/other/hive.conf"] = file("[folders]\n")
		}, []string{lacks("other")}},
		{"two apps without it, one before and one after the app that has it", func(f fstest.MapFS) {
			f["zones/hooks/other/other.container"] = file(other)
			f["zones/hooks/third/third.container"] = file(other)
		}, []string{lacks("other"), lacks("third")}},
		{"the right without the socket, and a second app without the right", func(f fstest.MapFS) {
			f["zones/hooks/receiver/receiver.container"] = file(receiverLines)
			f["zones/hooks/other/other.container"] = file(other)
		}, []string{lacks("other")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := asking()
			tt.change(f)
			cfg, problems := Load(f)
			if cfg != nil {
				t.Fatal("a config was returned")
			}
			if !reflect.DeepEqual(problems, tt.want) {
				t.Errorf("problems:\n  %s\nwant:\n  %s", strings.Join(problems, "\n  "), strings.Join(tt.want, "\n  "))
			}
		})
	}
	// The apps of the other zones are not asked for anything.
	if _, problems := Load(asking()); len(problems) > 0 {
		t.Errorf("a zone without a right, next to one that has it: %v", problems)
	}
}

// An app that asks nothing of hive mounts what it likes: only the socket's
// folder and what is in it are looked at. A folder around it shows nothing
// of the socket in a zone that is not given it, with another zone that has
// the socket, too.
func TestOtherFoldersAreLeftAlone(t *testing.T) {
	f := asking()
	f["zones/shared/demo-graph/demo-graph.container"] = file(graph + "Volume=/run/hive-data:/a\nVolume=/srv/run/hive:/b\nVolume=graph-run:/run/hive\nVolume=/run/user/2000/podman:/c\n" +
		"Volume=/run:/host-run:ro\nVolume=/var/run:/host-var-run\n")
	delete(f, "zones/hooks/receiver/receiver.container")
	delete(f, hooksConf)
	cfg, problems := Load(f)
	if len(problems) > 0 {
		t.Fatalf("no zone has the socket; problems: %v", problems)
	}
	f = asking()
	f["zones/shared/demo-graph/demo-graph.container"] = file(graph + "Volume=/run:/host-run:ro\nVolume=/var/run:/host-var-run\n")
	if _, problems := Load(f); len(problems) > 0 {
		t.Fatalf("another zone has the socket; problems: %v", problems)
	}
	cfg, problems = Load(func() fstest.MapFS {
		f := valid()
		f["zones/shared/demo-graph/demo-graph.container"] = file(graph + "Volume=/run/hive-data:/a\nVolume=/srv/run/hive:/b\nVolume=graph-run:/run/hive\nVolume=/run/user/2000/podman:/c\n")
		return f
	}())
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	if app := cfg.Zones[0].Apps[1]; app.Socket || len(cfg.Warnings) != 0 {
		t.Errorf("socket %v, notes %q", app.Socket, cfg.Warnings)
	}
}
