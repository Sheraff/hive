//go:build vm

package vm

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/testkit"
)

// Exercise the boundary between the owner's and the zone's rootless stores.
// Only the disposable guest uses Podman. Its existing registry fixture
// provides the base image, two peers and a later handoff to registry updates.
func TestLocalImage(t *testing.T) {
	chain(t, step{"existing peers", registryInstall},
		step{"owner build, update and local recovery", ownerBuilds},
		step{"reboot, retire to an ID, switch to a registry", retireLocal})
}

const (
	localTag   = "localhost/notes:dev"
	ownerStore = `systemd-run --quiet --collect --wait --pipe --uid=owner --setenv=XDG_RUNTIME_DIR=/run/user/1000 -- systemd-run --user --quiet --collect --wait --pipe -- /usr/bin/podman --remote=false `
	localNew   = "owner hive new --app notes --zone apps --local-image " + localTag + " --health /version"
)

func ownerBuild(t *testing.T, m *machine, version string) string {
	t.Helper()
	entry := ""
	if version == "broken" {
		entry = "ENTRYPOINT [\"/missing-program\"]"
	}
	m.must(t, `set -e
`+ownerStore+`build --pull=never -q -t `+localTag+` - <<'BUILD'
FROM quay.io/prometheus/busybox:latest
RUN mkdir /www && echo `+version+` >/www/version
EXPOSE 8080/tcp 9090/udp
`+entry+`
CMD ["httpd", "-f", "-p", "8080", "-h", "/www"]
BUILD`)
	id := m.must(t, ownerStore+"image inspect --format '{{.Id}}' "+localTag)
	if !recovery.ValidImageID(id) {
		t.Fatal(id)
	}
	return id
}

func localVersion(t *testing.T, m *machine, version string) {
	t.Helper()
	m.healthy(t, "apps", "notes", "one", "two")
	if got := m.must(t, asOwner+"owner hive shell --app notes -- wget -qO- http://127.0.0.1:8080/version </dev/null"); got != version {
		t.Fatalf("local app returned %q, want %q", got, version)
	}
}

func ownerBuilds(t *testing.T, m *machine) {
	m.clearOfTick(t, 240)
	peer := m.started(t, "apps", "two")
	m.must(t, `set -e
chown owner:owner `+configDir+`/zones/apps
loginctl enable-linger owner
systemctl start user@1000.service
podman save -q quay.io/prometheus/busybox:latest | `+ownerStore+`load -q
in-zone apps podman tag localhost/hive-recovery/two:boot `+localTag)
	const tags = "in-zone apps podman image inspect --format '{{.Id}}' localhost/hive-recovery/two:boot " + localTag
	before := m.must(t, tags)
	guardCmd(t, m, localNew, 1, "No files written")
	first := ownerBuild(t, m, "first")
	route := guardCmd(t, m, localNew+" --host notes.hive.test --dry-run", 0,
		"PublishPort=127.0.0.1:20402:8080", "EXPOSE", "override with --port", "notes.hive.test")
	wantsNot(t, "ignore UDP metadata", route, "9090")
	guardCmd(t, m, localNew+" --dry-run", 0, "8080", "EXPOSE", "policy = manual")
	m.must(t, "test ! -e "+notesDir)
	guardCmd(t, m, localNew, 0, "8080", "EXPOSE")
	m.must(t, asOwner+`set -e
test ! -e `+notesDir+`/proxy.caddy
! grep -q '^PublishPort=' `+notesDir+`/notes.container
owner hive validate`)
	const apply = "owner hive apply --app notes"
	m.must(t, ownerStore+"untag "+first+" "+localTag)
	guardCmd(t, m, apply+" --dry-run", 1, localTag)
	m.must(t, ownerStore+"tag "+first+" "+localTag)
	guardCmd(t, m, apply+" --dry-run", 0, first)
	guardCmd(t, m, apply, 0, "checks, all hold")
	initial := savedRelease(t, m, "notes")
	if initial.Current != first || initial.PinImage != first || initial.Policy != recovery.Manual {
		t.Fatal(initial)
	}
	localVersion(t, m, "first")
	second := ownerBuild(t, m, "second")
	// An owner alias for a sibling's boot tag must never reach the zone.
	m.must(t, ownerStore+"tag "+second+" localhost/hive-recovery/two:boot")
	noted := m.started(t, "apps", "notes")
	guardCmd(t, m, "owner hive release update --zone apps", 0)
	if noted != m.started(t, "apps", "notes") {
		t.Fatal("automatic update restarted the local app")
	}
	const update = "owner hive release update --app notes"
	guardCmd(t, m, update+" --dry-run", 0, second)
	guardCmd(t, m, update, 0, "UPDATED")
	localVersion(t, m, "second")
	if r := savedRelease(t, m, "notes"); r.Current != second || r.Previous != first {
		t.Fatal(r)
	}
	archiveLocal(t, m, second, ownerBuild(t, m, "broken"))
	guardCmd(t, m, update, 1, "Recovery required")
	m.must(t, ownerStore+"rmi --force "+first+" "+second+" "+localTag)
	guardCmd(t, m, "owner hive release restore --app notes", 0, "RESTORED")
	localVersion(t, m, "second")
	guardCmd(t, m, "owner hive release rollback --app notes", 0, "RESTORED", initial.CurrentDigest)
	guardCmd(t, m, "owner hive wait --app notes --release-digest "+initial.CurrentDigest+" --timeout 5s", 0)
	localVersion(t, m, "first")
	if got := m.must(t, tags); got != before || peer != m.started(t, "apps", "two") {
		t.Fatalf("peer or its zone tags changed: %q -> %q", before, got)
	}
}

// archiveLocal backs up notes while the owner tag already names another
// build. The manifest must name the running ID, never the tag's, and that
// exact image must survive a save and a load into an empty store.
func archiveLocal(t *testing.T, m *machine, running, moved string) {
	t.Helper()
	m.must(t, "setpriv --reuid owner --regid owner --init-groups mkdir -m 700 "+backups)
	var r backup.Result
	if err := json.Unmarshal(m.ownerJSON(t, "hive backup prepare --app notes --output "+backups+" --json", 0, "directory"), &r); err != nil {
		t.Fatal(err)
	}
	if v := m.ownerJSON(t, "hive backup verify --input "+r.Directory+" --json", 0, "directory"); !strings.Contains(string(v), r.Directory) {
		t.Fatal(string(v))
	}
	raw := m.must(t, "cat "+r.Directory+"/manifest.json")
	var man backup.Manifest
	if err := json.Unmarshal([]byte(raw), &man); err != nil {
		t.Fatal(err)
	}
	if a := man.Plan.Apps; len(a) != 1 || a[0].Name != "notes" || !a[0].LocalImage || !a[0].ImageArchiveRequired ||
		a[0].ImageID != running || a[0].PinnedDigest != "" || strings.Contains(raw, moved) {
		t.Fatalf("manifest for running %s, tag at %s: %+v", running, moved, a)
	}
	// The owner keeps the exact ID, not the tag, and proves the archive in
	// a store of its own: no registry, no rebuild.
	const archive, root = "/home/owner/notes-image.tar", "/home/owner/restore"
	empty := ownerStore + "--root " + root + " --runroot /run/user/1000/restore --storage-driver vfs "
	m.must(t, ownerStore+"save -q -o "+archive+" "+running)
	if got := m.must(t, empty+"images -q --no-trunc"); got != "" {
		t.Fatal("restore store not empty:", got)
	}
	m.must(t, empty+"load -q -i "+archive)
	got := m.must(t, empty+"image inspect --format '{{.Id}}' "+running)
	content := m.must(t, empty+"run --rm --pull=never --network=none "+running+" cat /www/version")
	m.must(t, ownerStore+"unshare rm -rf "+root+" "+archive)
	if got != running || content != "second" {
		t.Fatalf("loaded %q with %q, want %s with second", got, content, running)
	}
}

func retireLocal(t *testing.T, m *machine) {
	m.restart(t)
	localVersion(t, m, "first")
	current := savedRelease(t, m, "notes")
	if !recovery.ValidImageID(current.PinImage) || current.PinImage != current.Current {
		t.Fatal(current)
	}
	const unit = notesDir + "/notes.container"
	const conf = notesDir + "/hive.conf"
	const apply = "owner hive apply --app notes"
	m.must(t, asOwner+"owner sed -i '/^Description=/s/$/ changed/' "+unit)
	guardCmd(t, m, apply, 0, "checks, all hold")
	localVersion(t, m, "first")
	m.must(t, asOwner+"owner rm "+conf+" && owner sed -i 's|^Image=.*|Image="+current.PinImage+"|' "+unit)
	guardCmd(t, m, apply+" --dry-run", 1, current.PinImage)
	m.must(t, asOwner+"owner sed -i '/^Image=/a Pull=never' "+unit)
	guardCmd(t, m, apply, 0, "checks, all hold")
	localVersion(t, m, "first")
	// ImageName may be another tag for the same ID. Check both the
	// positive native marker and the exact running image.
	pinned := m.must(t, `in-zone apps podman container inspect --format '{{.Image}} {{index .Config.Labels "io.hive.local-pin"}}' notes`)
	if pinned != current.PinImage+" "+current.PinImage {
		t.Fatal("wrong native pin or marker", pinned)
	}
	guardCmd(t, m, "owner hive release retire --app notes", 0, "RETIRED")

	// Refresh the working copy from the registry before opting in. A raw
	// local ID cannot demonstrate that the running app uses that repository.
	version := m.push(t, "notes", "good")
	source := registryAt + "/notes:latest"
	m.must(t, asOwner+"owner sed -i 's|^Image=.*|Image="+source+"|;s/^Pull=never$/Pull=always/' "+unit)
	guardCmd(t, m, apply, 0, "checks, all hold")
	localVersion(t, m, version)
	m.must(t, asOwner+"owner sed -i '/^Pull=always$/d' "+unit+" && owner sh -c 'printf \"[updates]\\npolicy = manual\\n\" >"+conf+"'")
	guardCmd(t, m, apply, 0, "checks, all hold")
	localVersion(t, m, version)
	if r := savedRelease(t, m, "notes"); r.Source != source || !strings.HasPrefix(r.PinImage, registryAt+"/notes@sha256:") || r.Previous != "" {
		t.Fatal(r)
	}
	testkit.Wants(t, "final host check", m.must(t, asOwner+"owner hive check"), "checks, all hold")
}
