//go:build vm

package vm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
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
		step{"reboot, retire to an ID, switch to a registry", retireLocal},
		step{"fresh install from the OCI archive", restoreArchive})
}

const (
	localTag   = "localhost/notes:dev"
	ownerStore = `systemd-run --quiet --collect --wait --pipe --uid=owner --setenv=XDG_RUNTIME_DIR=/run/user/1000 -- systemd-run --user --quiet --collect --wait --pipe -- /usr/bin/podman --remote=false `
	localNew   = "owner hive new --app notes --zone apps --local-image " + localTag + " --health /version"
	// The OCI archive of the backed up build, kept until a fresh install
	// proves it (restoreArchive). Only the owner can read it.
	localArchive = "/home/owner/notes-image.tar"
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
	archiveLocal(t, m, second, first, ownerBuild(t, m, "broken"))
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
// build. The generation must hold the running ID and the previous one that
// a rollback still promises, each archived by its ID, never the tag's.
// Notes has no data, so nothing stops. Then the running image must survive
// the owner's own save and a load into an empty store.
func archiveLocal(t *testing.T, m *machine, running, previous, moved string) {
	t.Helper()
	m.must(t, "setpriv --reuid owner --regid owner --init-groups mkdir -m 700 "+backups)
	peers := m.started(t, "apps", "one") + m.started(t, "apps", "two") + m.started(t, "apps", "notes")
	var r backup.Result
	if err := json.Unmarshal(m.ownerJSON(t, "hive backup prepare --app notes --output "+backups+" --json", 0, "directory"), &r); err != nil {
		t.Fatal(err)
	}
	if now := m.started(t, "apps", "one") + m.started(t, "apps", "two") + m.started(t, "apps", "notes"); now != peers {
		t.Fatal("a backup without cold data restarted an app")
	}
	if v := m.ownerJSON(t, "hive backup verify --input "+r.Directory+" --json", 0, "directory"); !strings.Contains(string(v), r.Directory) {
		t.Fatal(string(v))
	}
	raw := m.must(t, "cat "+r.Directory+"/manifest.json")
	var man backup.Manifest
	if err := json.Unmarshal([]byte(raw), &man); err != nil {
		t.Fatal(err)
	}
	if man.Schema != 2 || len(man.Plan.Stops) != 0 || len(man.Plan.Stores) != 0 {
		t.Fatalf("schema %d, stops %+v, stores %+v", man.Schema, man.Plan.Stops, man.Plan.Stores)
	}
	if a := man.Plan.Apps; len(a) != 1 || a[0].Name != "notes" || !a[0].LocalImage ||
		a[0].ImageID != running || a[0].PreviousImageID != previous || a[0].PinnedDigest != "" || strings.Contains(raw, moved) {
		t.Fatalf("manifest for running %s, tag at %s: %+v", running, moved, a)
	}
	if a := man.Plan.Apps[0]; a.Image != localTag {
		t.Fatalf("declared image %q, want %s", a.Image, localTag)
	}
	if i := slices.IndexFunc(man.Releases, func(r recovery.Record) bool { return r.App == "notes" }); i < 0 ||
		man.Releases[i].Current != running || man.Releases[i].Previous != previous {
		t.Fatalf("release records %+v, want notes at %s after %s", man.Releases, running, previous)
	}
	want := []string{backup.ImageKey(running), backup.ImageKey(previous)}
	slices.Sort(want)
	if got := artifactIDs(man); !slices.Equal(got, want) {
		t.Fatalf("artifacts %q, want %q", got, want)
	}
	for _, a := range man.Artifacts {
		id := strings.TrimPrefix(a.ID, "image/")
		sum := sha256.Sum256([]byte(a.ID))
		if a.Path != "data/"+hex.EncodeToString(sum[:])+".tar" || a.Tree != nil {
			t.Fatalf("artifact %+v", a)
		}
		// Its config is the image ID itself, whatever the tag names now.
		m.must(t, "tar -tf "+r.Directory+"/"+a.Path+" | grep -q "+id+" && ! tar -tf "+r.Directory+"/"+a.Path+" | grep -q "+moved)
	}
	// The owner keeps the exact ID, not the tag, and proves the archive in
	// a store of its own: no registry, no rebuild. Only an OCI archive
	// keeps the ID through Hive's own OCI copy into a zone: a default
	// docker-archive can reload as the same ID in the owner store and
	// still become another image there (restoreArchive).
	const root = "/home/owner/restore"
	empty := ownerStore + "--root " + root + " --runroot /run/user/1000/restore --storage-driver vfs "
	m.must(t, ownerStore+"save -q --format oci-archive -o "+localArchive+" "+running)
	m.must(t, "tar -tf "+localArchive+" | grep -Eqx '(\\./)?oci-layout'")
	if got := m.must(t, empty+"images -q --no-trunc"); got != "" {
		t.Fatal("restore store not empty:", got)
	}
	m.must(t, empty+"load -q -i "+localArchive)
	got := m.must(t, empty+"image inspect --format '{{.Id}}' "+running)
	content := m.must(t, empty+"run --rm --pull=never --network=none "+running+" cat /www/version")
	m.must(t, ownerStore+"unshare rm -rf "+root)
	if got != running || content != "second" {
		t.Fatalf("loaded %q with %q, want %s with second", got, content, running)
	}
	archived = running
}

// archived is the running ID that archiveLocal saved.
var archived string

// restoreArchive installs a fresh app in a new zone from the archive once
// every owner copy of the build is gone. The new zone never held the
// build, so Hive must copy it from the owner store by its exact ID.
func restoreArchive(t *testing.T, m *machine) {
	if !recovery.ValidImageID(archived) {
		t.Fatal("no archived build:", archived)
	}
	peer, notes := m.started(t, "apps", "two"), m.started(t, "apps", "notes")
	const (
		zone   = "restored"
		app    = "archived"
		dir    = configDir + "/zones/" + zone + "/" + app
		create = "owner hive new --app " + app + " --zone " + zone + " --local-image " + localTag + " --health /version"
	)
	m.must(t, "install -d -o owner -g owner "+configDir+"/zones/"+zone)
	if _, code := m.sh(ownerStore + "image exists " + archived); code == 0 {
		t.Fatal("the owner store still holds the archived build")
	}
	if _, code := m.sh(ownerStore + "image exists " + localTag); code == 0 {
		t.Fatal("the owner store still holds " + localTag)
	}
	// Without the image Hive refuses. It never builds a substitute.
	guardCmd(t, m, create, 1, "No files written")
	m.must(t, "test ! -e "+dir)

	m.must(t, ownerStore+"load -q -i "+localArchive)
	if got := m.must(t, ownerStore+"image inspect --format '{{.Id}}' "+archived); got != archived {
		t.Fatalf("archive loads as %q, want %s", got, archived)
	}
	// Saved by ID, the archive restores no name. Put back the recorded tag.
	m.must(t, ownerStore+"tag "+archived+" "+localTag)
	if got := m.must(t, ownerStore+"image inspect --format '{{.Id}}' "+localTag); got != archived {
		t.Fatalf("%s names %q, want %s", localTag, got, archived)
	}
	guardCmd(t, m, create, 0, "8080")
	guardCmd(t, m, "owner hive apply --all --dry-run", 0, archived)
	guardCmd(t, m, "owner hive apply --all", 0, "checks, all hold")
	if r := savedRelease(t, m, app); r.Current != archived || r.PinImage != archived {
		t.Fatal(r)
	}
	if got := m.must(t, "in-zone "+zone+" podman container inspect --format '{{.Image}}' "+app); got != archived {
		t.Fatalf("%s runs %q, want %s", app, got, archived)
	}
	m.healthy(t, zone, app)
	if got := m.must(t, asOwner+"owner hive shell --app "+app+" -- wget -qO- http://127.0.0.1:8080/version </dev/null"); got != "second" {
		t.Fatalf("restored app returned %q, want second", got)
	}
	if peer != m.started(t, "apps", "two") || notes != m.started(t, "apps", "notes") {
		t.Fatal("the fresh install restarted an app of zone apps")
	}
	m.must(t, "rm "+localArchive)
	testkit.Wants(t, "final host check", m.must(t, asOwner+"owner hive check"), "checks, all hold")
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
	// Applying the pin does not retire the release. Both saved images
	// must still be recoverable while the owner decides whether to do so.
	var point backup.Result
	if err := json.Unmarshal(m.ownerJSON(t, "hive backup prepare --app notes --output "+backups+" --json", 0, "directory"), &point); err != nil {
		t.Fatal(err)
	}
	var manifest backup.Manifest
	if err := json.Unmarshal([]byte(m.must(t, "cat "+point.Directory+"/manifest.json")), &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Releases) != 1 || !manifest.Releases[0].Equal(current.Record) ||
		len(manifest.Plan.Apps) != 1 || manifest.Plan.Apps[0].Image != current.PinImage ||
		manifest.Plan.Apps[0].PreviousImageID != current.Previous {
		t.Fatalf("the pinned app lost its saved release before retirement: %+v", manifest)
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
