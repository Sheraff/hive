package zonevol

import (
	"slices"
	"strings"
	"testing"
)

const self = "/usr/local/bin/hive"

func TestCommandIsFixedAndParsedBack(t *testing.T) {
	for _, r := range []Request{
		{Op: Size, UID: 2001, Name: "api-data", Cold: true},
		{Op: Export, UID: 2001, Name: "api-data"},
		{Op: Export, UID: 2999, Name: "a.b_c-9", Cold: true},
		{Op: Create, UID: 2000, Name: "cache"},
		{Op: Import, UID: 2000, Name: "db"},
		{Op: Check, UID: 2001, Name: "sock"},
		{Op: Check, UID: 2001, Name: "db", Imported: true},
		{Op: Check, UID: 2001, Name: "db", Imported: true, NonEmpty: true},
	} {
		command, err := Command(self, r)
		if err != nil {
			t.Fatalf("%+v: %v", r, err)
		}
		if !slices.Equal(command[:4], []string{"/usr/bin/podman", "unshare", self, Verb}) {
			t.Errorf("%+v runs %q", r, command)
		}
		back, err := Parse(command[4:])
		if err != nil || back != r {
			t.Errorf("%q reads back as %+v, %v", command, back, err)
		}
	}
}

func TestCommandsRefuseWhatIsNotAVolumeOfAZone(t *testing.T) {
	for _, r := range []Request{
		{Op: "rm", UID: 2001, Name: "a"},
		{Op: Export, UID: 0, Name: "a"},
		{Op: Export, UID: 1000, Name: "a"},
		{Op: Export, UID: 3000, Name: "a"},
		{Op: Import, UID: 2001, Name: "a", Cold: true},
		{Op: Create, UID: 2001, Name: "a", Cold: true},
		{Op: Check, UID: 2001, Name: "a", Cold: true},
		{Op: Check, UID: 2001, Name: "a", NonEmpty: true},
		{Op: Export, UID: 2001, Name: "a", Imported: true},
		{Op: Size, UID: 2001, Name: "a", NonEmpty: true},
		{Op: Import, UID: 2001, Name: "a", Imported: true},
		{Op: Create, UID: 2001, Name: "a", NonEmpty: true},
	} {
		if c, err := Command(self, r); err == nil {
			t.Errorf("%+v gave %q", r, c)
		}
	}
	for _, name := range []string{"", "-rf", "--", "../x", "a/b", "/abs", ".hidden", "_a", "a b", "a\nb", "é", strings.Repeat("a", 256)} {
		if ValidName(name) {
			t.Errorf("%q is accepted as a volume name", name)
		}
		if c, err := Command(self, Request{Op: Export, UID: 2001, Name: name}); err == nil {
			t.Errorf("%q gave %q", name, c)
		}
	}
	if _, err := Command("hive", Request{Op: Export, UID: 2001, Name: "a"}); err == nil {
		t.Error("a relative program is accepted")
	}
	for _, args := range [][]string{
		nil,
		{"export"},
		{"export", "2001"},
		{"export", "2001", "a", "--cold", "x"},
		{"export", "2001", "a", "--hot"},
		{"export", "02001", "a"},
		{"export", "+2001", "a"},
		{"export", " 2001", "a"},
		{"export", "2001", "/etc"},
		{"import", "2001", "a", "--cold"},
		{"export", "2001", "--", "a"},
		{"check", "2001", "a", "--nonempty"},
		{"check", "2001", "a", "--nonempty", "--imported"},
		{"check", "2001", "a", "--imported", "--imported"},
		{"check", "2001", "a", "--imported", "--nonempty", "--nonempty"},
		{"check", "2001", "a", "--cold"},
		{"check", "2001", "a", "--imported=1"},
		{"export", "2001", "a", "--imported"},
		{"export", "2001", "a", "--cold", "--cold"},
	} {
		if r, err := Parse(args); err == nil {
			t.Errorf("%q parsed as %+v", args, r)
		}
	}
}

// What "podman unshare cat /proc/self/uid_map" prints for the zone 2001
// (its sub-IDs start at 2001 * 65536).
const zone2001Map = "         0       2001          1\n         1  131137536      65536\n"

func TestOnlyTheZonesOwnNamespaceIsConfined(t *testing.T) {
	if err := Confined(zone2001Map, zone2001Map, 2001); err != nil {
		t.Fatalf("the zone's own namespace: %v", err)
	}
	// Fewer sub-IDs are still the zone's own.
	if err := Confined("0 2001 1\n1 131137536 1000\n", "0 2001 1\n", 2001); err != nil {
		t.Errorf("a smaller map: %v", err)
	}
	for what, m := range map[string][2]string{
		"the machine's namespace":    {"         0          0 4294967295\n", zone2001Map},
		"the machine's root mapped":  {zone2001Map + "65537 0 1\n", zone2001Map},
		"root of the namespace is 0": {"0 0 1\n1 131137536 65536\n", zone2001Map},
		"another zone":               {"0 2002 1\n1 131203072 65536\n", zone2001Map},
		"another zone's sub-IDs":     {"0 2001 1\n1 131203072 65536\n", zone2001Map},
		"past the sub-IDs":           {"0 2001 1\n1 131137536 65537\n", zone2001Map},
		"before the sub-IDs":         {"0 2001 1\n1 131137535 2\n", zone2001Map},
		"a wider root":               {"0 2001 2\n", zone2001Map},
		"no root":                    {"1 131137536 65536\n", zone2001Map},
		"the owner of the machine":   {"0 2001 1\n1 1000 1\n", zone2001Map},
		"nothing":                    {"", zone2001Map},
		"garbage":                    {"0 2001\n", zone2001Map},
		"negative":                   {"0 2001 1\n1 -5 10\n", zone2001Map},
		"empty range":                {"0 2001 1\n1 131137536 0\n", zone2001Map},
		"groups of the machine":      {zone2001Map, "0 0 4294967295\n"},
		"group of another zone":      {zone2001Map, "0 2002 1\n"},
	} {
		if err := Confined(m[0], m[1], 2001); err == nil {
			t.Errorf("%s is taken for the zone's namespace", what)
		}
	}
}

// What "podman volume inspect --format json -- api-data" prints in a zone
// (Podman 5.4.2) for a volume that the container's start created.
const inspected = `[
     {
          "Name": "api-data",
          "Driver": "local",
          "Mountpoint": "/var/lib/hive/zones/alpha/.local/share/containers/storage/volumes/api-data/_data",
          "CreatedAt": "2026-12-15T19:14:40.539719858Z",
          "Labels": {},
          "Scope": "local",
          "Options": {},
          "MountCount": 0,
          "NeedsChown": true,
          "LockNumber": 5
     }
]
`

// The same, for a volume that the helper restored: "podman volume create
// --opt nocopy --opt o=uid=1000,gid=1001 -- api-data".
const restoredVolume = `[
     {
          "Name": "api-data",
          "Driver": "local",
          "Mountpoint": "/var/lib/hive/zones/beta/.local/share/containers/storage/volumes/api-data/_data",
          "CreatedAt": "2026-12-15T22:39:29.958011208Z",
          "Labels": {},
          "Scope": "local",
          "Options": {
               "GID": "1001",
               "UID": "1000",
               "nocopy": "",
               "o": "uid=1000,gid=1001"
          },
          "UID": 1000,
          "GID": 1001,
          "MountCount": 0,
          "NeedsCopyUp": true,
          "LockNumber": 2
     }
]
`

func TestRestoreOptionsAreTheArchivesOwner(t *testing.T) {
	got, err := RestoreOptions(1000, 1001)
	if err != nil || !slices.Equal(got, []string{"--opt", "nocopy", "--opt", "o=uid=1000,gid=1001"}) {
		t.Errorf("%q, %v", got, err)
	}
	for _, ids := range [][2]int{{-1, 0}, {0, -1}, {65537, 0}, {0, 65537}} {
		if got, err := RestoreOptions(ids[0], ids[1]); err == nil {
			t.Errorf("%v gave %q", ids, got)
		}
	}
	if _, err := RestoreOptions(0, MostID); err != nil {
		t.Error(err)
	}
}

func TestOnlyPlainLocalVolumesAreCopied(t *testing.T) {
	v, code, err := ParseVolume([]byte(inspected), "api-data")
	if err != nil || code != OK {
		t.Fatalf("%v (%d)", err, code)
	}
	if _, _, restored := v.Restored(); v.Mountpoint != "/var/lib/hive/zones/alpha/.local/share/containers/storage/volumes/api-data/_data" || v.NeedsCopyUp || !v.NeedsChown || restored {
		t.Errorf("read as %+v", v)
	}
	// After a container mounted it with ":U", Podman gives its owner.
	chowned := strings.Replace(inspected, `"NeedsChown": true`, `"NeedsChown": true, "UID": 1000, "GID": 1000`, 1)
	if v, _, err := ParseVolume([]byte(chowned), "api-data"); err != nil || v.UID != 1000 {
		t.Errorf("a volume mounted with :U: %+v, %v", v, err)
	}
	v, _, err = ParseVolume([]byte(restoredVolume), "api-data")
	if uid, gid, ok := v.Restored(); err != nil || !ok || uid != 1000 || gid != 1001 || v.NeedsChown || !v.NeedsCopyUp {
		t.Errorf("a restored volume: %+v, %v", v, err)
	}
	for what, c := range map[string][2]string{
		"no nocopy":           {`"nocopy": "",`, `"copy": "",`},
		"nocopy with a value": {`"nocopy": ""`, `"nocopy": "1"`},
		"another uid":         {`"UID": "1000"`, `"UID": "1002"`},
		"a padded uid":        {`"UID": "1000"`, `"UID": "01000"`},
		"more in o":           {`"o": "uid=1000,gid=1001"`, `"o": "uid=1000,gid=1001,size=1g"`},
		"a size":              {`"GID": "1001"`, `"GID": "1001", "SIZE": "1g"`},
		"another owner":       {`"UID": 1000,`, `"UID": 0,`},
	} {
		out := strings.Replace(restoredVolume, c[0], c[1], 1)
		if out == restoredVolume {
			t.Fatalf("%s: the case changes nothing", what)
		}
		if v, _, err := ParseVolume([]byte(out), "api-data"); err == nil {
			t.Errorf("%s is accepted: %+v", what, v)
		}
	}
	for what, c := range map[string]struct {
		old, new string
		code     int
	}{
		"another name":      {`"Name": "api-data"`, `"Name": "api-dat"`, Podman},
		"a plugin":          {`"Driver": "local"`, `"Driver": "rclone"`, Unsupported},
		"an image volume":   {`"Driver": "local"`, `"Driver": "image"`, Unsupported},
		"nfs":               {`"Options": {}`, `"Options": {"type": "nfs", "o": "addr=10.0.0.2", "device": ":/srv"}`, Unsupported},
		"a bind":            {`"Options": {}`, `"Options": {"type": "none", "o": "bind", "device": "/srv/music"}`, Unsupported},
		"tmpfs":             {`"Options": {}`, `"Options": {"type": "tmpfs", "device": "tmpfs"}`, Unsupported},
		"a fixed owner":     {`"Options": {}`, `"Options": {"o": "uid=1000,gid=1000", "UID": "1000", "GID": "1000"}, "UID": 1000, "GID": 1000`, Unsupported},
		"a size":            {`"Options": {}`, `"Options": {"o": "size=1g", "SIZE": "1g"}`, Unsupported},
		"nocopy alone":      {`"Options": {}`, `"Options": {"nocopy": ""}`, Unsupported},
		"nocopy and more":   {`"Options": {}`, `"Options": {"nocopy": "", "copy": ""}`, Unsupported},
		"anonymous":         {`"MountCount": 0`, `"MountCount": 0, "Anonymous": true`, Unsupported},
		"image storage":     {`"MountCount": 0`, `"MountCount": 0, "StorageID": "abc"`, Unsupported},
		"another folder":    {"/volumes/api-data/_data", "/volumes/other/_data", Unsupported},
		"not _data":         {"/volumes/api-data/_data", "/volumes/api-data/data", Unsupported},
		"a relative folder": {`"/var/lib/hive/zones/alpha/`, `"var/lib/hive/zones/alpha/`, Unsupported},
		"an unclean folder": {"/alpha/.local", "/alpha/../alpha/.local", Unsupported},
		"no folder":         {"/var/lib/hive/zones/alpha/.local/share/containers/storage/volumes/api-data/_data", "", Unsupported},
		"at the top":        {"/var/lib/hive/zones/alpha/.local/share/containers/storage/volumes/api-data/_data", "/api-data/_data", Unsupported},
		"not JSON":          {"[", "{", Podman},
		"two volumes":       {"]", ", {}]", Podman},
	} {
		out := strings.Replace(inspected, c.old, c.new, 1)
		if out == inspected {
			t.Fatalf("%s: the case changes nothing", what)
		}
		if _, code, err := ParseVolume([]byte(out), "api-data"); err == nil || code != c.code {
			t.Errorf("%s: %v, code %d, want %d", what, err, code, c.code)
		}
	}
	if _, _, err := ParseVolume([]byte("[]"), "api-data"); err == nil {
		t.Error("no volume is accepted")
	}
}

// Lines of "podman container inspect --format UsersFormat" for a zone with
// two apps, one of them with two volumes.
const mounts = `{"name":"api-data","container":"api","state":"exited","options":["nosuid","nodev","rbind"]}
{"name":"api-cache","container":"api","state":"exited","options":["nosuid","nodev","rbind"]}
{"name":"api-data","container":"api-backup","state":"created","options":["nosuid","nodev","rbind","U"]}

{"name":"web-data","container":"web","state":"running","options":["nosuid","nodev","rbind"]}
`

func TestUsersOfAColdVolumeAreStopped(t *testing.T) {
	users, err := ParseUsers(mounts, "api-data")
	if err != nil || len(users) != 2 || users[0].Container != "api" || users[1].Container != "api-backup" {
		t.Fatalf("%+v, %v", users, err)
	}
	for _, cold := range []bool{true, false} {
		if code, err := CheckUsers(users, cold); err != nil || code != OK {
			t.Errorf("stopped users, cold %v: %v", cold, err)
		}
	}
	for _, state := range []string{"running", "paused", "stopping", "initialized", "removing", "unknown", ""} {
		running := strings.Replace(mounts, `"container":"api","state":"exited"`, `"container":"api","state":"`+state+`"`, 1)
		users, err := ParseUsers(running, "api-data")
		if state == "" {
			if err == nil {
				t.Error("a mount with no state is accepted")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if code, err := CheckUsers(users, true); err == nil || code != InUse {
			t.Errorf("a %s user of a cold volume: %v (%d)", state, err, code)
		}
		if _, err := CheckUsers(users, false); err != nil {
			t.Errorf("a %s user of a volume of files: %v", state, err)
		}
	}
	for _, o := range []string{"O", "upperdir=/x", "workdir=/y"} {
		overlay := strings.Replace(mounts, `"rbind","U"`, `"rbind","`+o+`"`, 1)
		users, _ := ParseUsers(overlay, "api-data")
		for _, cold := range []bool{true, false} {
			if code, err := CheckUsers(users, cold); err == nil || code != MountOption {
				t.Errorf("%s, cold %v: %v (%d)", o, cold, err, code)
			}
		}
	}
	if users, err := ParseUsers(mounts, "nothing"); err != nil || len(users) != 0 {
		t.Errorf("an unused volume: %+v, %v", users, err)
	}
	for _, bad := range []string{"not json\n", `{"name":"api-data","container":"api","state":"exited","options":[],"extra":1}` + "\n", `{"name":"api-data","state":"exited"}` + "\n"} {
		if _, err := ParseUsers(bad, "api-data"); err == nil {
			t.Errorf("%q is accepted", bad)
		}
	}
}

func TestAMountInTheVolumeIsSeen(t *testing.T) {
	const dir = "/var/lib/hive/zones/alpha/.local/share/containers/storage/volumes/my data/_data"
	table := `22 1 259:2 / / rw,relatime shared:1 - ext4 /dev/nvme0n1p2 rw
98 22 0:52 / /run/user/2001 rw,nosuid,nodev,relatime shared:50 - tmpfs tmpfs rw,size=1638400k,mode=700,uid=2001,gid=2001
412 22 0:79 / /var/lib/hive/zones/alpha/.local/share/containers/storage/overlay rw,relatime - overlay overlay rw
`
	if MountedWithin(table, dir) {
		t.Error("a mount elsewhere is seen in the volume")
	}
	for _, at := range []string{`/my\040data/_data`, `/my\040data/_data/sub`} {
		line := "500 22 0:80 / /var/lib/hive/zones/alpha/.local/share/containers/storage/volumes" + at + " rw - tmpfs tmpfs rw\n"
		if !MountedWithin(table+line, dir) {
			t.Errorf("a mount at %s is not seen", at)
		}
	}
	prefix := "500 22 0:80 / /var/lib/hive/zones/alpha/.local/share/containers/storage/volumes/my\\040data/_data2 rw - tmpfs tmpfs rw\n"
	if MountedWithin(table+prefix, dir) {
		t.Error("a mount next to the volume is seen in it")
	}
	if unescape(`a\134b\011c\012`) != "a\\b\tc\n" || unescape(`a\9`) != `a\9` || unescape(`end\04`) != `end\04` {
		t.Error("escapes are not undone")
	}
}

func TestTheEstimateCoversTheArchive(t *testing.T) {
	var e Estimate
	e.Add(".", 0)
	e.Add("a", 1)
	e.Add("b", 513)
	if got, want := e.Bytes(), int64(3*1024+1+1+1+512+1024+4096); got != want {
		t.Errorf("estimate %d, want %d", got, want)
	}
}

func TestEveryCodeHasItsMessage(t *testing.T) {
	seen := map[string]bool{}
	for code := Usage; code <= Shape; code++ {
		m := Message(code, 2001, "api-data")
		if !strings.Contains(m, "api-data") || strings.Contains(m, "ended with status") {
			t.Errorf("code %d: %q", code, m)
		}
		if seen[m] {
			t.Errorf("code %d repeats %q", code, m)
		}
		seen[m] = true
	}
	if m := Message(125, 2001, "api-data"); !strings.Contains(m, "125") {
		t.Errorf("Podman's own error: %q", m)
	}
}

func TestTheShapeIsTheOneHiveCreated(t *testing.T) {
	restored, _, err := ParseVolume([]byte(restoredVolume), "api-data")
	if err != nil {
		t.Fatal(err)
	}
	plain, _, err := ParseVolume([]byte(inspected), "api-data")
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.Shape(true); err != nil {
		t.Errorf("a restored volume: %v", err)
	}
	if err := plain.Shape(false); err != nil {
		t.Errorf("a disposable volume: %v", err)
	}
	// A disposable volume that an app mounted since: copied up and chowned.
	mounted := plain
	mounted.NeedsChown, mounted.NeedsCopyUp, mounted.UID, mounted.GID = false, false, 1000, 1000
	if err := mounted.Shape(false); err != nil {
		t.Errorf("a disposable volume used since: %v", err)
	}
	if err := plain.Shape(true); err == nil {
		t.Error("a volume without options is taken for a restored one")
	}
	if err := restored.Shape(false); err == nil {
		t.Error("a restored volume is taken for a disposable one")
	}
	chown := restored
	chown.NeedsChown = true
	if err := chown.Shape(true); err == nil {
		t.Error("a restored volume that Podman would chown is accepted")
	}
	other := restored
	other.UID = 0
	if err := other.Shape(true); err == nil {
		t.Error("a restored volume of another owner is accepted")
	}
}
