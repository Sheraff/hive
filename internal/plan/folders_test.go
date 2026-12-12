package plan

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/testkit"
	"github.com/Sheraff/hive/internal/zone"
)

// ada is the owner of the machine that these tests plan for.
var ada = Sharing{Owner: Owner{Name: "ada", Found: true, UID: 1000, GID: 1000, Home: "/home/ada"}, Config: "/srv/hive"}

// A config with two apps of two zones that share one folder of the owner's:
// tunes works in it under a user of its own, and player, which runs as root
// in its container, only reads it.
func sharingConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, problems := config.Load(fstest.MapFS{
		"Caddyfile": {Data: []byte("import sites/*.caddy\n")},
		"zones/media/tunes/tunes.container": {Data: []byte(`[Unit]
AssertPathIsMountPoint=/var/lib/hive/folders/tunes/music

[Container]
Image=x/tunes:main
User=1000:1000
PublishPort=127.0.0.1:20000:3000
Volume=/var/lib/hive/folders/tunes/music:/music
`)},
		"zones/media/tunes/hive.conf": {Data: []byte("[folders]\nmusic = /home/ada/My Music 100%\n")},
		"zones/web/my-player/my-player.container": {Data: []byte(`[Unit]
AssertPathIsMountPoint=/var/lib/hive/folders/my-player/the-library

[Container]
Image=x/player:main
PublishPort=127.0.0.1:20100:3000
Volume=/var/lib/hive/folders/my-player/the-library:/library:ro
`)},
		"zones/web/my-player/hive.conf": {Data: []byte("[folders]\nthe-library = /home/ada/My Music 100%\n")},
	})
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	return cfg
}

// The unit that mounts a view is compared, byte for byte, with a copy under
// testdata/folders: it is a file that hive installs as root, and it holds
// the translation of owners.
func TestFolderUnits(t *testing.T) {
	d, problems := Build(sharingConfig(t), map[string]int{"media": 2000, "web": 2001}, dns, "4G", ada)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	folders := d.Folders()
	if len(folders) != 2 {
		t.Fatalf("folders = %+v", folders)
	}
	tunes, player := folders[0], folders[1]

	// tunes runs as 1000:1000 in its container, which is the zone's sub-ID
	// number 999 on the machine; player runs as root there, which is the
	// zone's own user.
	if tunes.AsUID != 131072999 || tunes.AsGID != 131072999 || tunes.ReadOnly || !tunes.Used {
		t.Errorf("tunes: %+v", tunes)
	}
	if player.AsUID != 2001 || player.AsGID != 2001 || !player.ReadOnly {
		t.Errorf("my-player: %+v", player)
	}
	if got, want := tunes.Options(), "bind,rw,nosuid,nodev,noexec,X-mount.idmap=u:1000:131072999:1 g:0:0:1000 g:1000:131072999:1 g:1001:1001:999 g:2001:2001:63535"; got != want {
		t.Errorf("tunes is mounted with %s, want %s", got, want)
	}
	if got, want := player.Options(), "bind,ro,nosuid,nodev,noexec,X-mount.idmap=u:1000:2001:1 g:0:0:1000 g:1000:2001:1 g:1001:1001:1000 g:2002:2002:63534"; got != want {
		t.Errorf("my-player is mounted with %s, want %s", got, want)
	}
	// Only the app's zone can enter the folder of its views.
	if tunes.Dir != (Dir{Path: "/var/lib/hive/folders/tunes", Mode: 0o750, UID: 0, GID: 2000}) {
		t.Errorf("the folder of the views of tunes: %+v", tunes.Dir)
	}
	if player.View != "/var/lib/hive/folders/my-player/the-library" || player.Unit.Path != `/etc/systemd/system/var-lib-hive-folders-my\x2dplayer-the\x2dlibrary.mount` {
		t.Errorf("the view of my-player is %s, its unit %s", player.View, player.Unit.Path)
	}
	if d.Zones[1].Apps[0].Folder(player.View) != player || d.Zones[1].Apps[0].Folder(tunes.View) != nil {
		t.Error("an app finds its own views, and no other")
	}

	for _, f := range folders {
		// A % in a path would be read by systemd as the start of a specifier.
		unit := string(f.Unit.Content)
		for _, line := range []string{"What=/home/ada/My Music 100%%\n", "AssertPathIsDirectory=/home/ada/My Music 100%%\n", "Where=" + f.View + "\n", "Options=" + f.Options() + "\n"} {
			if !strings.Contains(unit, line) {
				t.Errorf("the unit of %s has no line %q", f.App, line)
			}
		}
		if f.Unit.Mode != 0o644 || f.Unit.UID != 0 || f.Unit.GID != 0 {
			t.Errorf("the unit of %s: mode %o, owner %d:%d", f.App, f.Unit.Mode, f.Unit.UID, f.Unit.GID)
		}
		path := filepath.Join("testdata", "folders", f.App+".mount")
		testkit.GoldenFile(t, path, string(f.Unit.Content))
	}
}

// The translation of groups of a view: the owner's own group is the app's,
// every other group from 0 to 65535 is itself, and the group of the app's
// zone is left out. The forms marked "mount took it" were given to mount by
// hand, in a machine (kernel 6.12, util-linux 2.41).
func TestGroupRanges(t *testing.T) {
	const (
		zone   = 2000      // the user of the zone, and its group
		asRoot = zone      // an app that is root in its container
		as1000 = 131072999 // an app that is 1000:1000 there
	)
	tests := []struct {
		name               string
		owner, as, zoneGID int
		want               string
	}{
		{"an app with a user of its own (mount took it)", 1000, as1000, zone,
			"g:0:0:1000 g:1000:131072999:1 g:1001:1001:999 g:2001:2001:63535"},
		{"an app that is root in its container (mount took it)", 1000, asRoot, zone,
			"g:0:0:1000 g:1000:2000:1 g:1001:1001:999 g:2001:2001:63535"},
		{"the owner's group is 0: no range before it", 0, as1000, zone,
			"g:0:131072999:1 g:1:1:1999 g:2001:2001:63535"},
		{"the owner's group is 1: a range of one number before it", 1, as1000, zone,
			"g:0:0:1 g:1:131072999:1 g:2:2:1998 g:2001:2001:63535"},
		{"the owner's group is the one before the zone's (mount took it)", 1999, asRoot, zone,
			"g:0:0:1999 g:1999:2000:1 g:2001:2001:63535"},
		{"the owner's group is the one after the zone's (mount took it)", 2001, asRoot, zone,
			"g:0:0:2000 g:2001:2000:1 g:2002:2002:63534"},
		{"two numbers between the owner's group and the zone's", 1998, as1000, zone,
			"g:0:0:1998 g:1998:131072999:1 g:1999:1999:1 g:2001:2001:63535"},
		{"the owner's group is the last that stays itself", 65535, as1000, zone,
			"g:0:0:2000 g:2001:2001:63534 g:65535:131072999:1"},
		{"the owner's group is the one before the last", 65534, as1000, zone,
			"g:0:0:2000 g:2001:2001:63533 g:65534:131072999:1 g:65535:65535:1"},
		{"the owner's group is past the last: every number stays itself but the zone's", 70000, as1000, zone,
			"g:0:0:2000 g:2001:2001:63535 g:70000:131072999:1"},
		{"the first number past the last", 65536, as1000, zone,
			"g:0:0:2000 g:2001:2001:63535 g:65536:131072999:1"},
		{"the last zone", 1000, 2999, 2999,
			"g:0:0:1000 g:1000:2999:1 g:1001:1001:1998 g:3000:3000:62536"},
		// Not a machine that hive sets up: the owner would be a zone's
		// user. The owner's group is translated, and written once.
		{"the owner's group is the zone's", zone, as1000, zone,
			"g:0:0:2000 g:2000:131072999:1 g:2001:2001:63535"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ranges := groupRanges(tt.owner, tt.as, tt.zoneGID)
			var fields []string
			for _, r := range ranges {
				fields = append(fields, fmt.Sprintf("g:%d:%d:%d", r.Disk, r.View, r.Count))
			}
			if got := strings.Join(fields, " "); got != tt.want {
				t.Errorf("groupRanges(%d, %d, %d) =\n%s\nwant:\n%s", tt.owner, tt.as, tt.zoneGID, got, tt.want)
			}

			// What every form must hold, whatever the numbers. No range is
			// empty, and no number is written twice on either side: mount
			// refuses both.
			disk, view := map[int]bool{}, map[int]bool{}
			for _, r := range ranges {
				if r.Count < 1 {
					t.Errorf("a range of %d numbers: %+v", r.Count, r)
				}
				for i := range r.Count {
					if disk[r.Disk+i] || view[r.View+i] {
						t.Fatalf("%d on the disk or %d in the view is written twice", r.Disk+i, r.View+i)
					}
					disk[r.Disk+i], view[r.View+i] = true, true
				}
			}
			f := Folder{Owner: Owner{GID: tt.owner}, AsGID: tt.as, ZoneUID: tt.zoneGID}
			for group := 0; group <= LastSameGroup+10; group++ {
				want := group
				switch {
				case group == tt.owner:
					want = tt.as
				case group == tt.zoneGID, group > LastSameGroup:
					want = NoID
				}
				if got := f.GroupInView(group); got != want {
					t.Fatalf("the group %d of the disk is %d in the view, want %d", group, got, want)
				}
			}
			// The zone's own group is no group of the view: nothing that
			// has it can make a file there.
			if view[tt.zoneGID] && tt.as != tt.zoneGID {
				t.Errorf("the zone's group %d is a group of the view", tt.zoneGID)
			}
			if got := f.GroupInView(tt.owner); got != tt.as {
				t.Errorf("the owner's group is %d in the view, want %d", got, tt.as)
			}
		})
	}
}

// groupRanges counts on this: no group that an app can have on the machine
// is a number that stays itself in a view, other than the group of its own
// zone, which is left out. A zone's sub-IDs are all past the last of those
// numbers, and so is every group of a container but 0.
func TestGroupsOfAZoneAreNoSameGroups(t *testing.T) {
	first, _ := zone.SubIDs(zone.UIDFirst)
	if first <= LastSameGroup {
		t.Fatalf("the sub-IDs of the first zone start at %d, and a view leaves the groups up to %d as they are", first, LastSameGroup)
	}
	for _, zoneUID := range []int{zone.UIDFirst, zone.UIDLast} {
		for _, inside := range []int{0, 1, 1000, 65535, 65536} {
			_, gid := config.Identity{UID: inside, GID: inside}.OnMachine(zoneUID)
			if gid != zoneUID && gid <= LastSameGroup {
				t.Errorf("the group %d of a container of the zone %d is %d on the machine", inside, zoneUID, gid)
			}
		}
	}
}

// The options of a view are read back from its unit: that is how a view
// that was mounted with other options is found.
func TestOptionsOf(t *testing.T) {
	d, problems := Build(sharingConfig(t), map[string]int{"media": 2000, "web": 2001}, dns, "4G", ada)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	for _, f := range d.Folders() {
		if got, ok := OptionsOf(f.Unit.Content); !ok || got != f.Options() {
			t.Errorf("the options of the unit of %s are read as %q, %v; want %q", f.App, got, ok, f.Options())
		}
	}
	if got, ok := OptionsOf([]byte("[Mount]\nWhat=/srv\n")); ok || got != "" {
		t.Errorf("a unit without the line: %q, %v", got, ok)
	}
}

// A plan is made without an owner too: "hive ports" and "hive list" read a
// config folder on a machine where hive is not set up. Whether a folder may
// be shared is refused when the plan is compared with the machine.
func TestFoldersWithoutAnOwner(t *testing.T) {
	d, problems := Build(sharingConfig(t), map[string]int{"media": 2000, "web": 2001}, dns, "4G", Sharing{})
	if len(problems) > 0 || len(d.Folders()) != 2 {
		t.Fatalf("problems %v, folders %+v", problems, d.Folders())
	}
	if d.Sharing.Owner.Found || d.Sharing.Owner.Name != "" {
		t.Errorf("the owner: %+v", d.Sharing.Owner)
	}
}

// The name of a mount unit is worked out from its path as systemd does
// ("systemd-escape --path --suffix=mount"), and back.
func TestMountUnit(t *testing.T) {
	for path, unit := range map[string]string{
		"/var/lib/hive/folders/api/music":             "var-lib-hive-folders-api-music.mount",
		"/var/lib/hive/folders/song-stack/my-music":   `var-lib-hive-folders-song\x2dstack-my\x2dmusic.mount`,
		"/var/lib/hive/folders/a1/b-2-c":              `var-lib-hive-folders-a1-b\x2d2\x2dc.mount`,
		"/srv/My Music/.hidden_one:two":               `srv-My\x20Music-.hidden_one:two.mount`,
		"/.config/x":                                  `\x2econfig-x.mount`,
		"/var/lib/hive/folders/api/music/":            "var-lib-hive-folders-api-music.mount",
		"/var/lib/hive/folders/été/music":             `var-lib-hive-folders-\xc3\xa9t\xc3\xa9-music.mount`,
		"/var/lib/hive/folders/api/music_with.dot":    "var-lib-hive-folders-api-music_with.dot.mount",
		"/var/lib/hive/folders/api/UPPER":             "var-lib-hive-folders-api-UPPER.mount",
		"/var/lib/hive/folders/api/0":                 "var-lib-hive-folders-api-0.mount",
		"/var/lib/hive/folders/a-very-long-app-name1": `var-lib-hive-folders-a\x2dvery\x2dlong\x2dapp\x2dname1.mount`,
	} {
		if got := MountUnit(path); got != unit {
			t.Errorf("MountUnit(%s) = %s, want %s", path, got, unit)
		}
	}
	for unit, view := range map[string]string{
		"var-lib-hive-folders-api-music.mount":                      "/var/lib/hive/folders/api/music",
		`var-lib-hive-folders-song\x2dstack-my\x2dmusic.mount`:      "/var/lib/hive/folders/song-stack/my-music",
		`var-lib-hive-folders-a1-b\x2d2\x2dc.mount`:                 "/var/lib/hive/folders/a1/b-2-c",
		"var-lib-hive-folders-api.mount":                            "", // a folder of views, not a view
		"var-lib-hive-folders-api-music-more.mount":                 "", // a folder inside a view
		"var-lib-hive-folders.mount":                                "",
		"var-lib-hive-zones-api-music.mount":                        "",
		"var-lib-hive-folders-api-music.service":                    "",
		"home-ada-Music.mount":                                      "",
		`var-lib-hive-folders-api-mu\x2fsic.mount`:                  "",                                 // a "/" that is written as a byte
		`var-lib-hive-folders-api-music\x2d.mount`:                  "/var/lib/hive/folders/api/music-", // a name may end with a dash
		`var-lib-hive-folders-api-\x6dusic.mount`:                   "",                                 // not how systemd writes "music"
		`var-lib-hive-folders-api-music\x.mount`:                    "",
		`var-lib-hive-folders-..-..-etc.mount`:                      "",
		"var-lib-hive-folders-API-music.mount":                      "",
		"hive-zones-firewall.service":                               "",
		"var-lib-hive-folders-api-music.mount.d":                    "",
		`var-lib-hive-folders-api-music\x2dtwo.mount`:               "/var/lib/hive/folders/api/music-two",
		"var-lib-hive-folders-a-b.mount":                            "/var/lib/hive/folders/a/b",
		"var-lib-hive-folders--b.mount":                             "",
		"var-lib-hive-folders-a-.mount":                             "",
		`var-lib-hive-folders-a-b\x2d\x2dc.mount`:                   "/var/lib/hive/folders/a/b--c",
		`var-lib-hive-folders-a-b\x2d\x2d.mount`:                    "/var/lib/hive/folders/a/b--",
		`var-lib-hive-folders-a-b\x2D.mount`:                        "", // systemd writes small letters
		`var-lib-hive-folders-a-b\x2.mount`:                         "",
		`var-lib-hive-folders-a-b\x`:                                "",
		`var-lib-hive-folders-aaaaaaaaaaaaaaaaaaaaaaaaaaaa-b.mount`: "", // longer than a name
	} {
		got, ok := ViewOfUnit(unit)
		if got != view || ok != (view != "") {
			t.Errorf("ViewOfUnit(%s) = %q, %v, want %q", unit, got, ok, view)
		}
	}
}
