package state

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestParseUsers(t *testing.T) {
	text := "root:x:0:0:root:/root:/bin/bash\n" +
		"hive-shared:x:2000:2000:hive zone shared:/var/lib/hive/zones/shared:/usr/sbin/nologin\n" +
		"broken line\n" +
		"bad:x:notanumber:0::/:/bin/sh\n" +
		"\n"
	want := []User{
		{"root", 0, 0, "/root", "/bin/bash"},
		{"hive-shared", 2000, 2000, "/var/lib/hive/zones/shared", "/usr/sbin/nologin"},
	}
	if got := ParseUsers(text); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestParseGroups(t *testing.T) {
	text := "root:x:0:\nsudo:x:27:sam\nhive-shared:x:2000:\nbroken\nbad:x:y:\n"
	want := []Group{{"root", 0}, {"sudo", 27}, {"hive-shared", 2000}}
	if got := ParseGroups(text); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestSubIDLines(t *testing.T) {
	content := []byte("sam:100000:65536\nhive-shared:131072000:65536\nhive-shared2:1:1\nhive-shared:5:5\n")
	tests := []struct {
		user string
		want []string
	}{
		{"sam", []string{"sam:100000:65536"}},
		// Not the lines of a user whose name only starts the same.
		{"hive-shared", []string{"hive-shared:131072000:65536", "hive-shared:5:5"}},
		{"hive", nil},
		{"nobody", nil},
	}
	for _, tt := range tests {
		if got := SubIDLines(content, tt.user); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("SubIDLines(%s) = %v, want %v", tt.user, got, tt.want)
		}
	}
	if got := SubIDLines(nil, "sam"); got != nil {
		t.Errorf("an absent file has lines: %v", got)
	}
}

func TestHasLine(t *testing.T) {
	content := []byte("hive-shared2\n hive-web\nhive-sso\n")
	for line, want := range map[string]bool{
		"hive-sso":     true,
		"hive-shared2": true,
		"hive-shared":  false, // only the start of a line
		"hive-web":     false, // the line has a space in front
		"shared2":      false,
	} {
		if got := HasLine(content, line); got != want {
			t.Errorf("HasLine(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestFake(t *testing.T) {
	f := NewFake()
	f.PutDir("/etc/hive", 0o755, 0, 0)
	f.PutFile("/etc/hive/b", 0o644, 0, 0, []byte("b"))
	f.PutFile("/etc/hive/a", 0o600, 1, 2, []byte("a"))
	f.PutLink("/etc/hive/l", "/dev/null")
	f.PutFile("/etc/hive/sub/deep", 0o644, 0, 0, nil)
	f.PutDir("/etc/hive-other", 0o755, 0, 0)

	if info, _ := f.Stat("/etc/hive/a"); info.Kind != File || info.Mode != 0o600 || info.UID != 1 || info.GID != 2 {
		t.Errorf("Stat(a) = %+v", info)
	}
	if info, _ := f.Stat("/etc/hive/l"); info.Kind != Link || info.Target != "/dev/null" {
		t.Errorf("Stat(l) = %+v", info)
	}
	if info, err := f.Stat("/nowhere"); err != nil || info.Kind != Absent {
		t.Errorf("Stat(/nowhere) = %+v, %v", info, err)
	}
	// Only what is directly in the folder, sorted.
	if names, _ := f.ReadDir("/etc/hive"); !reflect.DeepEqual(names, []string{"a", "b", "l"}) {
		t.Errorf("ReadDir = %v", names)
	}
	if names, err := f.ReadDir("/nowhere"); err != nil || names != nil {
		t.Errorf("ReadDir(/nowhere) = %v, %v", names, err)
	}
	if _, err := f.ReadFile("/nowhere"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ReadFile(/nowhere): %v", err)
	}
	f.Remove("/etc/hive")
	if len(f.Nodes) != 1 {
		t.Errorf("Remove left %d nodes, want only /etc/hive-other", len(f.Nodes))
	}

	f.Denied = []string{"/etc/secret"}
	if _, err := f.ReadDir("/etc/secret"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("ReadDir of a denied folder: %v", err)
	}
	if _, err := f.Stat("/etc/secret/x"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Stat below a denied folder: %v", err)
	}
}

// Real is tried on a folder of the test's own: it reads, so there is nothing
// to undo.
func TestRealFiles(t *testing.T) {
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(dir, "file"), []byte("content"), 0o640))
	must(os.Mkdir(filepath.Join(dir, "folder"), 0o750))
	must(os.Symlink("/dev/null", filepath.Join(dir, "link")))
	must(os.Symlink("nowhere", filepath.Join(dir, "broken")))
	var r Real

	tests := []struct {
		name string
		want Info
	}{
		{"file", Info{Kind: File, Size: 7, Mode: 0o640}},
		{"folder", Info{Kind: Dir, Mode: 0o750}},
		// A link is described, not followed.
		{"link", Info{Kind: Link, Mode: 0o777, Target: "/dev/null"}},
		{"broken", Info{Kind: Link, Mode: 0o777, Target: "nowhere"}},
		{"absent", Info{Kind: Absent}},
		// A path through a plain file holds nothing either.
		{"file/below", Info{Kind: Absent}},
	}
	for _, tt := range tests {
		got, err := r.Stat(filepath.Join(dir, tt.name))
		if err != nil {
			t.Errorf("Stat(%s): %v", tt.name, err)
			continue
		}
		if got.Kind != tt.want.Kind || got.Size != tt.want.Size || got.Mode != tt.want.Mode || got.Target != tt.want.Target {
			t.Errorf("Stat(%s) = %+v, want %+v", tt.name, got, tt.want)
		}
		if tt.want.Kind != Absent && (got.UID != os.Getuid() || got.ModTime.IsZero()) {
			t.Errorf("Stat(%s) has owner %d and time %v", tt.name, got.UID, got.ModTime)
		}
	}

	names, err := r.ReadDir(dir)
	if err != nil || !reflect.DeepEqual(names, []string{"broken", "file", "folder", "link"}) {
		t.Errorf("ReadDir = %v, %v", names, err)
	}
	if names, err := r.ReadDir(filepath.Join(dir, "absent")); err != nil || names != nil {
		t.Errorf("ReadDir(absent) = %v, %v", names, err)
	}
	if data, err := r.ReadFile(filepath.Join(dir, "file")); err != nil || string(data) != "content" {
		t.Errorf("ReadFile = %q, %v", data, err)
	}
	if _, err := r.ReadFile(filepath.Join(dir, "absent")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ReadFile(absent): %v", err)
	}
}

func TestRealZoneUnitOfNoZone(t *testing.T) {
	// No user has this ID, so there is no control group to find.
	active, err := Real{}.ZoneUnitsActive(2999999, []string{"nothing.service"})
	if err != nil || active["nothing.service"] {
		t.Errorf("got %v, %v", active, err)
	}
}

// What "podman secret inspect" printed for a zone's two secrets (Podman
// 5.4.2, in the test machine; the labels' values are shortened). No field of
// it is the secret.
const podmanSecrets = `[
    {
        "ID": "2fc863d11cfebc5f486f7f3f5",
        "CreatedAt": "2026-12-10T02:22:11.817071782Z",
        "UpdatedAt": "2026-12-10T02:22:11.817071782Z",
        "Spec": {
            "Name": "api:old.key",
            "Driver": {
                "Name": "file",
                "Options": {
                    "path": "/var/lib/hive/zones/alpha/.local/share/containers/storage/secrets/filedriver"
                }
            },
            "Labels": {
                "hive.hash": "2:0a0b:0c0d"
            }
        }
    },
    {
        "ID": "f8455bc4abe05136c2c3d5908",
        "CreatedAt": "2026-12-10T02:22:11.690392258Z",
        "UpdatedAt": "2026-12-10T02:22:11.690392258Z",
        "Spec": {
            "Name": "api:.env",
            "Driver": {
                "Name": "file",
                "Options": {
                    "path": "/var/lib/hive/zones/alpha/.local/share/containers/storage/secrets/filedriver"
                }
            },
            "Labels": {
                "hive.hash": "2:0e0f:1011"
            }
        }
    }
]
`

func TestParseSecrets(t *testing.T) {
	got, err := ParseSecrets(podmanSecrets)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "api:.env" || got[0].Labels["hive.hash"] != "2:0e0f:1011" || got[1].Name != "api:old.key" {
		t.Errorf("ParseSecrets = %+v, want the two secrets by name, each with its label", got)
	}
	// A store without secrets, and one whose secret has no label (made by
	// hand).
	if got, err := ParseSecrets("[]\n"); err != nil || len(got) != 0 {
		t.Errorf("an empty list: %+v, %v", got, err)
	}
	if got, err := ParseSecrets(`[{"ID":"1","Spec":{"Name":"by-hand","Driver":{"Name":"file"}}}]`); err != nil || len(got) != 1 || got[0].Labels != nil {
		t.Errorf("a secret without labels: %+v, %v", got, err)
	}
	if _, err := ParseSecrets("Error: something"); err == nil {
		t.Error("what is not Podman's list was read as one")
	}
}

// The kernel's list of mounts, as it reads on a machine with one shared
// folder whose name has a space, and a second mount over the same place.
const mountinfo = `22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
61 22 8:1 /home/ada/My\040Music /var/lib/hive/folders/tunes/my\040music rw,nosuid,nodev,noexec,relatime,idmapped shared:30 - ext4 /dev/sda1 rw
62 22 8:1 /home/ada/Photos /var/lib/hive/folders/album/photos ro,nosuid,nodev,noexec,relatime,idmapped shared:31 - ext4 /dev/sda1 rw
63 22 8:1 /srv/a /mnt/over rw,nosuid,relatime shared:32 - ext4 /dev/sda1 rw
64 63 8:1 /srv/b /mnt/over ro,relatime shared:33 - ext4 /dev/sda1 rw
`

func TestParseMount(t *testing.T) {
	for path, want := range map[string]Mount{
		"/var/lib/hive/folders/tunes/my music": {Mounted: true, NoSuid: true, NoDev: true, NoExec: true, IDMapped: true},
		"/var/lib/hive/folders/album/photos":   {Mounted: true, ReadOnly: true, NoSuid: true, NoDev: true, NoExec: true, IDMapped: true},
		// The last mount at a place is the one a path leads to.
		"/mnt/over": {Mounted: true, ReadOnly: true},
		"/":         {Mounted: true},
		// A folder inside a mount is not a mount, and neither is the folder
		// that a mount shows.
		"/var/lib/hive/folders/tunes":             {},
		"/home/ada/My Music":                      {},
		`/var/lib/hive/folders/tunes/my\040music`: {},
	} {
		if got := ParseMount(mountinfo, path); got != want {
			t.Errorf("ParseMount(%q) = %+v, want %+v", path, got, want)
		}
	}
	if got := unescapeMount(`a\011b\012c\134d\04`); got != "a\tb\nc\\d\\04" {
		t.Errorf("unescapeMount = %q", got)
	}
}

func TestFakeMount(t *testing.T) {
	f := NewFake()
	f.Mounts["/var/lib/hive/folders/tunes/music"] = Mount{Mounted: true, IDMapped: true}
	if m, err := f.Mount("/var/lib/hive/folders/tunes/music"); err != nil || !m.Mounted || !m.IDMapped {
		t.Errorf("Mount of a view = %+v, %v", m, err)
	}
	if m, err := f.Mount("/var/lib/hive/folders/tunes/other"); err != nil || m != (Mount{}) {
		t.Errorf("Mount of a place where nothing is mounted = %+v, %v", m, err)
	}
	f.Denied = []string{"/var/lib/hive/folders"}
	if _, err := f.Mount("/var/lib/hive/folders/tunes/music"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Mount in a place that may not be read: %v", err)
	}
}

func TestDNSScopes(t *testing.T) {
	list := "run-p882-i1182.scope loaded active running [systemd-run] /usr/lib/podman/aardvark-dns --config /run/user/2000/containers/networks/aardvark-dns -p 53 run\n" +
		"run-p883-i1183.scope loaded active running [systemd-run] /tmp/aardvark-dns\n" +
		"run-p884-i1184.scope loaded active running [systemd-run] /bin/echo /usr/lib/podman/aardvark-dns\n"
	if got := dnsScopes(list); len(got) != 1 || !got["run-p882-i1182.scope"] {
		t.Errorf("identified DNS scopes: %v", got)
	}
}
