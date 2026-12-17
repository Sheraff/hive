//go:build vm

package vm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/testkit"
)

// TestBackup runs schema 2 backups as the owner runs them, on synthetic,
// disposable apps only. No app has a script or a backup line of its own
// for a plain named volume: Hive copies it cold, with every active app of
// its zone stopped together, and archives every running image by its ID.
// Two later steps restore the older point on fresh machines: one import is
// interrupted, the other completes and is released.
//
//	alpha  api (api-data, the testdata app, cold by default) and web
//	beta   site, without storage: never interrupted
//	vault  ledger (cold volume with :U, disposable cache, a cold owner
//	       folder and an external one), tally (root, mixed owners),
//	       reckon (ordered after tally, reads tally-db), all three with
//	       managed releases, and clerk, pinned to an image ID. The tag of
//	       their image then moves: nothing of the zone starts by that tag.
//	media  shelf (files: archived live) and caller (asks hive over its
//	       socket, with the client as an external bind mount); both have
//	       the right "update", a right of their zone
//
// Every app of a zone that a cold capture stops ends on TERM with status
// 0: busybox httpd itself dies of the signal (143), which Hive refuses as
// a shutdown it cannot tell from a crash.
func TestBackup(t *testing.T) {
	s := &backupRun{host: t.TempDir()}
	chain(t,
		step{"a machine with its apps", installed},
		step{"zones of cold, files and disposable stores", s.fixture},
		step{"plans, consent and who may back up", s.plans},
		step{"cold captures of every zone, verified offline", s.captures},
		step{"an interrupted import on a fresh target", s.interruptedImport},
		step{"the older point on a fresh target, released", s.restoreOlder},
	)
}

const (
	backups   = "/home/owner/backups"
	docs      = "/home/owner/Docs"
	inbox     = "/home/owner/Inbox"
	docsView  = views + "/ledger/docs"
	inboxView = views + "/ledger/inbox"
	busybox   = "quay.io/prometheus/busybox:latest"
	// refused stands for any exit status but 0.
	refused = -1
	// zoneVolumes is where a zone's named volumes are, under its home.
	zoneVolumes = "/.local/share/containers/storage/volumes"
)

// Deterministic synthetic data: each app writes its files once, on the
// first start against an empty volume, and never again. vault publishes
// in the block 20300-20399 (user ID 2003), media in 20400-20499 (2004).
var (
	ledger = appFile{name: "ledger", port: 20310, who: "User=1000:1000\n", bare: true,
		mounts: []string{"ledger-db:/db:U", "ledger-cache:/cache", docsView + ":/docs", inboxView + ":/inbox:ro"},
		command: serveClean("test -e /db/blob || { yes ledger-synthetic | head -c 33554432 >/db/blob; echo point-a >/db/records; "+
			"mkdir -m 0751 /db/sub; echo deep >/db/sub/.hidden; ln -s records /db/link; chmod 0700 /db; }", "/etc")}
	tally = appFile{name: "tally", port: 20311, mounts: []string{"tally-db:/db"}, bare: true, capable: true,
		command: serveClean("test -e /db/records || { echo tally-synthetic >/db/records; echo other >/db/other; chown 1234:1234 /db/other; chmod 0640 /db/other; }", "/etc")}
	reckon = appFile{name: "reckon", port: 20312, mounts: []string{"tally-db:/tally:ro"}, bare: true, command: serveClean("", "/etc")}
	clerk  = appFile{name: "clerk", port: 20313, command: serveClean("", "/etc")}
	shelf  = appFile{name: "shelf", port: 20400, mounts: []string{"shelf-data:/data"}, bare: true,
		command: "sh -c 'test -e /data/records || echo shelf-synthetic >/data/records; exec httpd -f -p 8080 -h /etc'"}
	caller = appFile{name: "caller", port: 20401, who: "User=1000:1000\n", mounts: []string{socketMount, clientMount}, bare: true}
)

// sha256Form is a SHA-256 as Hive prints it.
var sha256Form = regexp.MustCompile(`^[0-9a-f]{64}$`)

// backupPorts matches every port of the fixture's apps, for ss -Hltn.
const backupPorts = `:(2000[01]|2010[01]|2031[0-3]|2040[01]) `

// stopsClean serves a folder with httpd and, on TERM, stops it and exits
// 0. It has no $ and no %: systemd would expand them in ExecStart.
const stopsClean = `trap "killall httpd; wait; exit 0" TERM; httpd -f -p 8080 -h `

// serveClean is a container's command: prep once, then serve dir until a
// clean stop.
func serveClean(prep, dir string) string {
	if prep != "" {
		prep += "; "
	}
	return "sh -c '" + prep + stopsClean + dir + " & wait'"
}

// managedFile is an app's file with the readiness gate that a managed
// release, or a kept pin, requires; pinned, with an image ID and no pull.
func managedFile(a appFile, pinned string) string {
	text := strings.Replace(a.text(), config.WaitLine+"\n", config.WaitLine+"\n"+config.StayLine+"\n", 1)
	if pinned != "" {
		text = strings.Replace(text, "\nImage="+busybox+"\n", "\nImage="+pinned+"\nPull=never\n", 1)
	}
	return text
}

// manual is the hive.conf section of a managed release that only the
// owner updates.
const manual = "[updates]\npolicy = manual\n"

// backupApps are every app of the fixture, zone/name.
var backupApps = []string{"alpha/api", "alpha/web", "beta/site", "media/caller", "media/shelf",
	"vault/clerk", "vault/ledger", "vault/reckon", "vault/tally"}

// The stores of the fixture as a full plan lists them, sorted by ID.
var wantStores = []backup.Store{
	{ID: "alpha/volume/api-data", Zone: "alpha", Kind: backup.StoreVolume, Name: "api-data", Policy: backup.PolicyCold},
	{ID: "media/bind/caller/hive", Zone: "media", Kind: backup.StoreBind, Name: "caller/hive", Path: "/usr/local/bin/hive", Policy: backup.PolicyFiles, External: true},
	{ID: "media/volume/shelf-data", Zone: "media", Kind: backup.StoreVolume, Name: "shelf-data", Policy: backup.PolicyFiles},
	{ID: "vault/shared/docs", Zone: "vault", Kind: backup.StoreShared, Name: "docs", Path: docs, Policy: backup.PolicyCold},
	{ID: "vault/shared/inbox", Zone: "vault", Kind: backup.StoreShared, Name: "inbox", Path: inbox, Policy: backup.PolicyFiles, External: true},
	{ID: "vault/volume/ledger-cache", Zone: "vault", Kind: backup.StoreVolume, Name: "ledger-cache", Policy: backup.PolicyDisposable},
	{ID: "vault/volume/ledger-db", Zone: "vault", Kind: backup.StoreVolume, Name: "ledger-db", Policy: backup.PolicyCold},
	{ID: "vault/volume/tally-db", Zone: "vault", Kind: backup.StoreVolume, Name: "tally-db", Policy: backup.PolicyCold},
}

// The volumes whose contents a restore must bring back byte for byte.
var restoredVolumes = [][2]string{{"alpha", "api-data"}, {"media", "shelf-data"}, {"vault", "ledger-db"}, {"vault", "tally-db"}}

// backupRun carries what a later step of TestBackup needs from an earlier
// one, the source machine being gone by then.
type backupRun struct {
	host string // a private folder of the test on this computer
	// a, b: two full points, a older.
	a, b backup.Result
	// images: zone/app -> image ID at point a. moved: the ID that the tag
	// of vault's image named at point a, which no app ran.
	images map[string]string
	moved  string
	// trees: zone/volume -> its inventory at point a; docsTree, the
	// owner's cold folder at point a.
	trees    map[string]string
	docsTree string
}

func (s *backupRun) fixture(t *testing.T, m *machine) {
	// alpha is stopped by a cold capture: its apps stop clean.
	m.edit(t, "zones/alpha/api/api.container", func(s string) string {
		return strings.Replace(s, "exec httpd -f -p 8080 -h /tmp/www'", "{ "+stopsClean+"/tmp/www & wait; }'", 1)
	})
	m.edit(t, "zones/alpha/web/web.container", func(s string) string {
		return strings.Replace(s, "\nExec=httpd -f -p 8080 -h /etc\n", "\nExec="+serveClean("", "/etc")+"\n", 1)
	})
	m.must(t, `setpriv --reuid owner --regid owner --init-groups sh -ec 'umask 022
mkdir -p `+docs+`/private `+inbox+`
echo owners-doc >`+docs+`/readme.txt
echo kept >`+docs+`/.hidden
chmod 0700 `+docs+`/private && echo private >`+docs+`/private/note && chmod 0600 `+docs+`/private/note
ln -s readme.txt `+docs+`/link
echo letter >`+inbox+`/letter.txt'`)
	views := func(text string) string {
		return strings.Replace(text, "\n\n[Container]", "\nAssertPathIsMountPoint="+docsView+"\nAssertPathIsMountPoint="+inboxView+"\n\n[Container]", 1)
	}
	m.put(t, "zones/vault/ledger/ledger.container", views(managedFile(ledger, "")))
	m.put(t, "zones/vault/ledger/hive.conf", shares("docs = "+docs+"\ninbox = "+inbox+"\n")+
		"\n"+manual+"\n[backup]\nledger-cache = disposable\nfolder:docs = cold\nfolder:inbox = files\n")
	m.put(t, "zones/vault/tally/tally.container", managedFile(tally, ""))
	m.put(t, "zones/vault/tally/hive.conf", manual)
	// reckon starts after tally and needs it: systemd orders the batch.
	m.put(t, "zones/vault/reckon/reckon.container", strings.Replace(managedFile(reckon, ""), "\n\n[Container]", "\nAfter=tally.service\nRequires=tally.service\n\n[Container]", 1))
	m.put(t, "zones/vault/reckon/hive.conf", manual)
	m.put(t, "zones/media/shelf/shelf.container", shelf.text())
	// A right is its zone's: shelf has the one caller has.
	m.put(t, "zones/media/shelf/hive.conf", mayUpdate+"\n[backup]\nshelf-data = files\n")
	m.put(t, "zones/media/caller/caller.container", caller.text())
	m.put(t, "zones/media/caller/hive.conf", mayUpdate+"\n[backup]\nbind:/hive = files\n")
	m.sendConfig(t)
	m.applyVault(t)
	m.healthy(t, "vault", "ledger", "reckon", "tally")
	m.healthy(t, "media", "caller", "shelf")

	// clerk is pinned to the ID of the image that the managed releases
	// verified, which is in the zone by now: Pull=never pulls nothing.
	pin := strings.TrimPrefix(m.must(t, "in-zone vault podman image inspect --format '{{.Id}}' "+busybox), "sha256:")
	if !recovery.ValidImageID(pin) || pin != m.runningImage(t, "vault", "ledger") {
		t.Fatalf("vault's image is %q, ledger runs %s", pin, m.runningImage(t, "vault", "ledger"))
	}
	m.put(t, "zones/vault/clerk/clerk.container", managedFile(clerk, pin))
	m.sendConfig(t)
	m.applyVault(t)
	m.healthy(t, "vault", "clerk", "ledger", "reckon", "tally")
	m.pinnedRuns(t, "after the install", pin)
	m.must(t, `setpriv --reuid owner --regid owner --init-groups mkdir -m 700 `+backups)

	// The tag of vault's image moves to an image that no app runs. A
	// capture must archive what runs, by its ID, and restart each app of
	// the zone on its pin, never on the tag.
	s.moved = m.must(t, "in-zone vault podman commit --pause=false -q clerk "+busybox)
	s.moved = strings.TrimPrefix(s.moved, "sha256:")
	if !recovery.ValidImageID(s.moved) || s.moved == pin {
		t.Fatalf("the moved tag names %q", s.moved)
	}
	if got := strings.TrimPrefix(m.must(t, "in-zone vault podman image inspect --format '{{.Id}}' "+busybox), "sha256:"); got != s.moved {
		t.Fatalf("the tag names %s, not the moved image %s", got, s.moved)
	}
}

// applyVault is applyOK, with what systemd and the release records say of
// vault's apps when it fails.
func (m *machine) applyVault(t *testing.T) {
	t.Helper()
	if out, status := m.apply(); status != 0 {
		journal, _ := m.sh(`journalctl --no-pager -o short-monotonic _UID=2003 -n 200
for app in clerk ledger reckon tally; do echo "--- $app"; ` + asOwner + `owner hive release status --app $app 2>&1 | head -40; done`)
		t.Fatalf("hive apply failed with status %d:\n%s\nthe zones' units and containers:\n%s\nvault:\n%s", status, out, m.zonesNow(), journal)
	} else {
		testkit.Wants(t, "hive apply", out, " checks, all hold.")
	}
}

// pinnedRuns checks that every app of vault runs pin, and by what: the
// managed ones from their verified release, clerk by its ID. An ID pin
// that never was a managed release has no release record.
func (m *machine) pinnedRuns(t *testing.T, when, pin string) {
	t.Helper()
	for _, name := range []string{"ledger", "reckon", "tally"} {
		got := m.must(t, "in-zone vault podman container inspect --format '{{.Image}} {{.ImageName}}' "+name)
		if want := "sha256:" + pin + " " + recovery.Local + name + ":"; !strings.HasPrefix(got, want) && !strings.HasPrefix("sha256:"+got, want) {
			t.Errorf("%s: %s runs %q, want %s and its release's name, %s...", when, name, got, pin, recovery.Local+name)
		}
		if r := savedRelease(t, m, name); r.Current != pin {
			t.Errorf("%s: the release of %s is %+v, want %s", when, name, r, pin)
		}
	}
	got := m.must(t, `in-zone vault podman container inspect --format '{{.Image}} {{index .Config.Labels "`+recovery.PinLabel+`"}}' clerk`)
	if strings.TrimPrefix(got, "sha256:") != pin+" "+pin {
		t.Errorf("%s: clerk runs %q, want its pin %s with Hive's label", when, got, pin)
	}
}

func (s *backupRun) plans(t *testing.T, m *machine) {
	before := m.startedAll(t)
	p := m.backupPlan(t, "hive backup plan --all --json", 0)
	if len(p.Problems) != 0 {
		t.Fatalf("the plan of the whole host has problems: %q", p.Problems)
	}
	if !sha256Form.MatchString(p.ConfigSHA256) {
		t.Errorf("config digest %q", p.ConfigSHA256)
	}
	if !slices.Equal(p.Stores, wantStores) {
		t.Errorf("the stores are\n%s\nwant\n%s", pretty(p.Stores), pretty(wantStores))
	}
	wantStops := []backup.Stop{{Zone: "alpha", Apps: []string{"api", "web"}}, {Zone: "vault", Apps: []string{"clerk", "ledger", "reckon", "tally"}}}
	if !slices.EqualFunc(p.Stops, wantStops, func(a, b backup.Stop) bool { return a.Zone == b.Zone && slices.Equal(a.Apps, b.Apps) }) {
		t.Errorf("the stops are %+v, want %+v: every active app of a zone with cold data, no other zone", p.Stops, wantStops)
	}
	for _, c := range []struct{ zone, app, key, store string }{
		{"alpha", "api", "api-data", "alpha/volume/api-data"},
		{"vault", "tally", "tally-db", "vault/volume/tally-db"},
		{"vault", "reckon", "tally-db", "vault/volume/tally-db"},
		{"vault", "ledger", "folder:docs", "vault/shared/docs"},
		{"vault", "ledger", "folder:inbox", "vault/shared/inbox"},
		{"vault", "ledger", "ledger-cache", "vault/volume/ledger-cache"},
		{"media", "caller", "bind:/hive", "media/bind/caller/hive"},
	} {
		if got := mountOf(t, p, c.zone, c.app, c.key); got.Store != c.store {
			t.Errorf("%s/%s %s uses store %q, want %s", c.zone, c.app, c.key, got.Store, c.store)
		}
	}
	if folder := mountOf(t, p, "vault", "ledger", "folder:docs"); folder.Policy != backup.PolicyCold || folder.Path != docs || folder.View != docsView {
		t.Errorf("the cold folder is %+v", folder)
	}
	for _, mount := range p.Mounts {
		if mount.Target == "/run/hive" && (mount.Policy != backup.PolicyRuntime || mount.Store != "") {
			t.Errorf("hive's socket is %+v, want runtime and no store", mount)
		}
	}
	var apps []string
	for _, a := range p.Apps {
		apps = append(apps, a.Zone+"/"+a.Name)
		if !recovery.ValidImageID(a.ImageID) || a.ContainerID == "" || a.StartedAt <= 0 || a.State != "running" {
			t.Errorf("%s/%s identity: %+v", a.Zone, a.Name, a)
		}
		if a.ImageID == s.moved {
			t.Errorf("%s/%s is said to run the moved tag", a.Zone, a.Name)
		}
	}
	if slices.Sort(apps); !slices.Equal(apps, backupApps) {
		t.Errorf("the plan's apps are %q", apps)
	}
	raw := m.must(t, asOwner+"owner hive backup plan --all --json 2>/dev/null; true")
	wantsNot(t, "the plan", raw, "written-by-api", "owners-doc", "ledger-synthetic", "letter", appPassword)
	m.backupCmd(t, "hive backup plan --all", 0, "--allow-stop", "vault", "alpha")

	// An app's own scope would stop its peers: zone scope is required.
	scoped := m.backupPlan(t, "hive backup plan --app api --json", 1)
	if !slices.ContainsFunc(scoped.Problems, func(s string) bool { return strings.Contains(s, "--zone alpha") }) {
		t.Errorf("the plan of api alone does not ask for --zone alpha: %q", scoped.Problems)
	}
	m.backupCmd(t, "hive backup prepare --app api --allow-stop --output "+backups, refused, "--zone alpha")
	// No consent, no stop.
	m.backupCmd(t, "hive backup prepare --all --output "+backups, refused, "--allow-stop")
	m.backupCmd(t, "hive backup prepare --zone vault --output "+backups+" --json", refused, "--allow-stop")

	// Owner only: not root, not another user, not a zone, not an app with
	// every right a hive.conf can give, over the socket it was given.
	for _, c := range []string{
		hive + " backup prepare --zone vault --allow-stop --output /root/backups",
		asOwner + "bob hive backup prepare --zone vault --allow-stop --output /home/bob/backups",
		"in-zone media " + hive + " backup prepare --zone vault --allow-stop --output /tmp/backups",
		"in-zone media " + hive + " recovery release",
		"in-zone media podman exec caller /hive backup prepare --zone vault --allow-stop --output /tmp/backups",
		"in-zone media podman exec caller /hive backup plan --all --json",
		"in-zone media podman exec caller /hive recovery release",
	} {
		if out, code := m.sh(c + " 2>&1"); code == 0 {
			t.Errorf("%s was allowed:\n%s", c, out)
		}
	}
	m.must(t, `test ! -e /root/backups && test ! -e /home/bob/backups && test -z "$(ls -A `+backups+`)"`)
	m.put(t, "zones/media/caller/hive.conf", "[rights]\nmay = update backup\n\n[backup]\nbind:/hive = files\n")
	m.sendConfig(t)
	m.backupCmd(t, "hive validate", refused, "cannot be given to an app")

	// No hooks: a script, or a script policy, is refused, not run.
	m.put(t, "zones/media/caller/hive.conf", mayUpdate+"\n[backup]\nbind:/hive = files\n")
	m.put(t, "zones/vault/backup.sh", "touch /tmp/hook-ran\n")
	m.sendConfig(t)
	m.backupCmd(t, "hive validate", refused, "Hive runs no backup scripts")
	m.backupCmd(t, "hive backup plan --all", refused)
	m.drop(t, "zones/vault/backup.sh")
	m.edit(t, "zones/media/shelf/hive.conf", func(s string) string { return strings.Replace(s, "= files", "= script", 1) })
	m.sendConfig(t)
	m.backupCmd(t, "hive validate", refused, "Hive runs no backup scripts")
	m.backupCmd(t, "hive backup plan --all", refused)
	m.edit(t, "zones/media/shelf/hive.conf", func(s string) string { return strings.Replace(s, "= script", "= files", 1) })
	m.sendConfig(t)
	m.backupPlan(t, "hive backup plan --all --json", 0)
	m.must(t, "test ! -e /tmp/hook-ran")

	s.approvals(t, m)
	s.unhealthy(t, m)

	if after := m.startedAll(t); !mapsEqual(after, before) {
		t.Errorf("a refused plan or prepare restarted an app:\nbefore %v\nafter  %v", before, after)
	}
}

func (s *backupRun) captures(t *testing.T, m *machine) {
	m.clearOfTick(t, 600)
	// files only: archived while it runs, no consent, nothing stops.
	before := m.startedAll(t)
	live := m.prepare(t, "--app shelf")
	if after := m.startedAll(t); !mapsEqual(after, before) {
		t.Errorf("a files capture restarted an app:\nbefore %v\nafter  %v", before, after)
	}
	if ids := artifactIDs(m.manifest(t, live.Directory)); !slices.Equal(ids, []string{"image/" + m.runningImage(t, "media", "shelf"), "media/volume/shelf-data"}) {
		t.Errorf("the capture of shelf holds %q", ids)
	}

	// Point a: every zone at once, stopped by zone.
	s.trees = make(map[string]string)
	for _, v := range restoredVolumes {
		s.trees[v[0]+"/"+v[1]] = m.volumeTree(t, v[0], v[1])
	}
	s.docsTree = m.folderTree(t, docs)
	s.images = make(map[string]string)
	for _, app := range backupApps {
		zone, name, _ := strings.Cut(app, "/")
		s.images[app] = m.runningImage(t, zone, name)
	}
	before = m.startedAll(t)
	_, approved := m.approvedPlan(t, "--all")
	s.a = m.prepareInto(t, "--all --allow-stop", backups, approved)
	after := m.startedAll(t)
	for _, app := range backupApps {
		zone, _, _ := strings.Cut(app, "/")
		interrupted := zone == "alpha" || zone == "vault"
		if (after[app] != before[app]) != interrupted {
			t.Errorf("%s: before %s, after %s; interrupted is %v", app, before[app], after[app], interrupted)
		}
	}
	m.healthy(t, "alpha", "api", "web")
	m.healthy(t, "vault", "clerk", "ledger", "reckon", "tally")
	m.active(t, "after a cold capture", 0, "alpha/api", "alpha/web", "vault/clerk", "vault/ledger", "vault/reckon", "vault/tally")
	m.ordered(t, "vault", "tally", "reckon")
	// The capture restarted vault on its pins, not on the moved tag.
	m.pinnedRuns(t, "after a cold capture", s.images["vault/clerk"])
	for _, app := range backupApps {
		zone, name, _ := strings.Cut(app, "/")
		if got := m.runningImage(t, zone, name); got != s.images[app] {
			t.Errorf("after a cold capture, %s runs %s, want %s", app, got, s.images[app])
		}
	}
	s.checkPoint(t, m, s.a)

	// Its configuration and the external input, as the external backup
	// keeps them for a restore.
	m.fetch(t, "tar -C "+configDir+" -cf - .", filepath.Join(s.host, "config-a.tar"))
	m.fetch(t, "tar -C /home/owner -cf - Inbox", filepath.Join(s.host, "inbox.tar"))
	m.fetch(t, "tar -C "+filepath.Dir(s.a.Directory)+" -cf - "+filepath.Base(s.a.Directory), filepath.Join(s.host, "a.tar"))

	// Offline: the service stopped, the generation alone.
	m.must(t, "systemctl stop hive.socket hive.service")
	folder := m.verify(t, s.a.Directory)
	if folder.ManifestSHA256 != s.a.ManifestSHA256 {
		t.Errorf("verify gives %s, prepare gave %s", folder.ManifestSHA256, s.a.ManifestSHA256)
	}
	// Stream the same real images and stores using the digest from prepare.
	command := "bash -o pipefail -c 'tar -C " + s.a.Directory + " -cf - manifest.json manifest.sha256 data | " +
		"hive backup verify --input - --expect-manifest-sha256 " + s.a.ManifestSHA256 + " --json'"
	var stream backup.Result
	if err := json.Unmarshal(m.ownerJSON(t, command, 0, "directory"), &stream); err != nil {
		t.Fatal(err)
	}
	folder.Directory = ""
	if !reflect.DeepEqual(stream, folder) {
		t.Errorf("offline stream verification differs from the folder: %+v, want %+v", stream, folder)
	}
	m.must(t, "systemctl start hive.socket")

	// The capture replaced the containers that its plan named: the approval
	// of that plan is spent.
	m.refusedPrepare(t, "--all --allow-stop --expect-plan-sha256 "+approved, "given to --expect-plan-sha256")

	// Point b, after a change: the restore takes a.
	m.must(t, asOwner+"owner hive shell --app ledger -- sh -c 'echo point-b >/db/records' </dev/null")
	s.b = m.prepare(t, "--all --allow-stop")
	if s.b.Generation == s.a.Generation || s.b.ManifestSHA256 == s.a.ManifestSHA256 {
		t.Fatalf("two points are one: %s", s.b.Generation)
	}
	if got := m.latestIn(t, backups); got != s.b.Directory {
		t.Errorf("LATEST names %s, want %s", got, s.b.Directory)
	}
	if got := m.verify(t, s.a.Directory); got.Generation != s.a.Generation {
		t.Errorf("point a verifies as %s", got.Generation)
	}
	m.fetch(t, "tar -C "+filepath.Dir(s.b.Directory)+" -cf - "+filepath.Base(s.b.Directory), filepath.Join(s.host, "b.tar"))
	testkit.Wants(t, "hive check", m.must(t, asOwner+"owner hive check"), "checks, all hold")
}

// checkPoint looks at a full generation: its result, its manifest, and
// each artifact on the disk.
func (s *backupRun) checkPoint(t *testing.T, m *machine, r backup.Result) {
	t.Helper()
	if !strings.HasPrefix(r.Directory, backups+"/") || r.Generation == "" || len(r.ManifestSHA256) != 64 {
		t.Errorf("the result: %+v", r)
	}
	if want := []string{"media/bind/caller/hive", "vault/shared/inbox"}; !slices.Equal(r.External, want) {
		t.Errorf("the external inputs are %q, want %q", r.External, want)
	}
	raw := m.must(t, "cat "+r.Directory+"/manifest.json")
	if sum := m.must(t, "sha256sum <"+r.Directory+"/manifest.json | cut -d' ' -f1"); sum != r.ManifestSHA256 {
		t.Errorf("manifest.json has SHA-256 %s, the result says %s", sum, r.ManifestSHA256)
	}
	man := m.manifest(t, r.Directory)
	if sum, err := backup.ManifestSum(man); err != nil || sum != r.ManifestSHA256 {
		t.Errorf("the canonical sum is %s (%v), the result says %s", sum, err, r.ManifestSHA256)
	}
	if man.Schema != 2 || man.Generation != r.Generation || man.ConfigSHA256 != r.ConfigSHA256 {
		t.Errorf("manifest header: schema %d, generation %s, config %s", man.Schema, man.Generation, man.ConfigSHA256)
	}
	if !slices.Equal(man.Plan.Stores, wantStores) {
		t.Errorf("the manifest's stores:\n%s", pretty(man.Plan.Stores))
	}
	// One archive per distinct running image and per store that Hive
	// copies: none for a disposable or an external store.
	want := []string{"alpha/volume/api-data", "media/volume/shelf-data", "vault/shared/docs", "vault/volume/ledger-db", "vault/volume/tally-db"}
	images := map[string]bool{}
	for _, id := range s.images {
		images[id] = true
	}
	for id := range images {
		want = append(want, backup.ImageKey(id))
	}
	slices.Sort(want)
	if got := artifactIDs(man); !slices.Equal(got, want) {
		t.Errorf("the artifacts are %q, want %q", got, want)
	}
	for _, a := range man.Artifacts {
		sum := sha256.Sum256([]byte(a.ID))
		if want := "data/" + hex.EncodeToString(sum[:]) + ".tar"; a.Path != want {
			t.Errorf("%s is at %q, want %s", a.ID, a.Path, want)
		}
		file := r.Directory + "/" + a.Path
		got := strings.Fields(m.must(t, "stat -c %s "+file+" && sha256sum <"+file))
		if len(got) < 2 || got[0] != strconv.FormatInt(a.Size, 10) || got[1] != a.SHA256 {
			t.Errorf("%s on disk is %q, the manifest says %d %s", a.ID, got, a.Size, a.SHA256)
		}
		image, isImage := strings.CutPrefix(a.ID, "image/")
		switch {
		case isImage && a.Tree != nil:
			t.Errorf("the image %s has a tree", image)
		case isImage:
			// Saved by its ID: the archive's config is that ID.
			m.must(t, "tar -tf "+file+" | grep -q "+image)
			if image == s.moved {
				t.Errorf("the moved tag's image was archived")
			}
		case a.Tree == nil || a.Tree.Entries < 1 || len(a.Tree.SHA256) != 64:
			t.Errorf("%s has no tree: %+v", a.ID, a.Tree)
		}
	}
	for id, want := range map[string][3]int{
		"vault/volume/ledger-db": {1000, 1000, 0o700},
		"vault/volume/tally-db":  {0, 0, -1},
		// An owner's folder is archived owner-relative: 0:0 stands for the
		// owner who exports or imports it (package portable).
		"vault/shared/docs": {0, 0, 0o755},
	} {
		i := slices.IndexFunc(man.Artifacts, func(a backup.Artifact) bool { return a.ID == id })
		if i < 0 || man.Artifacts[i].Tree == nil {
			continue
		}
		tree := man.Artifacts[i].Tree
		if tree.UID != want[0] || tree.GID != want[1] || want[2] >= 0 && int(tree.Mode&0o7777) != want[2] {
			t.Errorf("the root of %s is %d:%d %o, want %d:%d %o", id, tree.UID, tree.GID, tree.Mode, want[0], want[1], want[2])
		}
	}
	if strings.Contains(raw, s.moved) {
		t.Error("the manifest names the image of the moved tag")
	}
	// A restore finds its destinations from the configuration: nothing
	// names Podman's or a zone's storage, not even a volume's mount.
	// How long the attempt took is no part of it either.
	wantsNot(t, "the manifest", raw, "containers/storage", "/var/lib/hive/zones", appPassword, "backup.sh", `"timings"`)
	for _, mount := range man.Plan.Mounts {
		if mount.Kind == backup.StoreVolume && mount.Path != "" {
			t.Errorf("the volume mount %+v has a path", mount)
		}
	}
	m.must(t, `test -z "$(find `+r.Directory+` ! -user owner -o -perm /o=rwx)"
! grep -rqF '`+appPassword+`' `+r.Directory)
}

// interruptedImport restores point a on a fresh machine and kills the
// owner's command in the middle of the import. The hold stays, nothing
// starts, and nothing retries over the partial store, across a crash.
func (s *backupRun) interruptedImport(t *testing.T, m *machine) {
	in := s.target(t, m, 1004)
	m.must(t, `d=/home/owner/drill
install -d -o owner -g owner -m 700 $d
setsid -f bash -c 'cd /; setpriv --reuid owner --regid owner --init-groups -- hive backup restore --input `+in.a.dir+` --receipt `+in.receiptA+` --json </dev/null >'$d'/out 2>&1 & echo $! >'$d'/pid; wait $!; echo $? >'$d'/status' </dev/null >/dev/null 2>&1
for i in $(seq 100); do [ -s $d/pid ] && break; sleep 0.05; done
pid=$(cat $d/pid)
for i in $(seq 3000); do
	if find /var/lib/hive/zones/vault`+zoneVolumes+`/*/_data -type f -size +1M 2>/dev/null | grep -q .; then
		kill -STOP $pid; kill -KILL $pid; exit 0
	fi
	if [ -s $d/status ]; then echo "the import ended before it was killed"; cat $d/out; exit 1; fi
	sleep 0.01
done
echo "no import began"; cat $d/out; exit 1`)
	time.Sleep(3 * time.Second)
	held := func(when string) {
		t.Helper()
		m.must(t, "! pgrep -x conmon && ! ss -Hltn | grep -E '"+backupPorts+"'")
		for _, c := range []string{
			"hive backup restore --input " + in.a.dir + " --receipt " + in.receiptA,
			"hive recovery release",
			"hive recovery release --dry-run",
		} {
			m.backupCmd(t, c, refused)
		}
		if out, code := m.sh(hive + " apply --all 2>&1"); code == 0 {
			t.Errorf("%s: hive apply ran during a recovery hold:\n%s", when, out)
		}
		m.must(t, "! pgrep -x conmon")
	}
	held("after the kill")
	m.rebootWith(t, "sync; echo b >/proc/sysrq-trigger")
	held("after a crash")
}

// restoreOlder restores point a on another fresh machine: refusals first,
// then a dry run, the import, a reboot, the release of a machine whose views
// are not mounted, and a backup of the recovered machine.
func (s *backupRun) restoreOlder(t *testing.T, m *machine) {
	in := s.target(t, m, 1005)
	restore := "hive backup restore --input " + in.a.dir + " --receipt "
	nothing := func(when string) {
		t.Helper()
		if got := m.must(t, "ls -d /var/lib/hive/zones/*"+zoneVolumes+"/*/ 2>/dev/null || true"); got != "" {
			t.Errorf("%s: volumes exist:\n%s", when, got)
		}
		m.must(t, "! pgrep -x conmon && test ! -e "+docs)
	}

	// What is refused, before anything is imported.
	receipt := func(name string, r backup.Receipt) string {
		data, _ := json.Marshal(r)
		path := "/home/owner/" + name + ".json"
		m.must(t, asOwner+"owner sh -c 'umask 077; cat >"+path+"' <<'RECEIPT'\n"+string(data)+"\nRECEIPT")
		return path
	}
	good := in.a.receipt(s.a)
	wrongSum, short, other := good, good, in.b.receipt(s.b)
	wrongSum.ManifestSHA256 = strings.Repeat("0", 64)
	short.External = short.External[:1]
	for name, r := range map[string]backup.Receipt{"wrong-sum": wrongSum, "short": short, "other-point": other} {
		m.backupCmd(t, restore+receipt(name, r), refused)
		nothing("receipt " + name)
	}
	m.backupCmd(t, "hive backup restore --input "+in.b.dir+" --receipt "+in.receiptA, refused)
	nothing("another generation")
	m.must(t, `set -e
cp -a /home/owner/restore /home/bob/restore && cp /home/owner/receipt-a.json /home/bob/ && chown -R bob:bob /home/bob/restore /home/bob/receipt-a.json`)
	if out, code := m.sh(asOwner + "bob hive backup restore --input /home/bob/restore/" + filepath.Base(in.a.dir) + " --receipt /home/bob/receipt-a.json 2>&1"); code == 0 {
		t.Errorf("bob restored a generation:\n%s", out)
	}
	if out, code := m.sh(hive + " backup restore --input " + in.a.dir + " --receipt " + in.receiptA + " 2>&1"); code == 0 {
		t.Errorf("root restored a generation:\n%s", out)
	}
	nothing("other users")
	corrupt := func(name, change string) string {
		dir := "/home/owner/" + name
		m.must(t, asOwner+`owner sh -ec 'cp -a `+in.a.dir+` `+dir+`; chmod -R u+w `+dir+`; cd `+dir+`; `+change+`'`)
		return dir
	}
	apiData := sha256.Sum256([]byte("alpha/volume/api-data"))
	flipped := corrupt("flipped", "printf x | dd of=data/"+hex.EncodeToString(apiData[:])+".tar bs=1 seek=700 conv=notrunc status=none")
	m.backupCmd(t, "hive backup verify --input "+flipped, refused)
	m.backupCmd(t, "hive backup restore --input "+flipped+" --receipt "+in.receiptA, refused)
	old := corrupt("schema1", `sed -i "s/\"schema\":2,/\"schema\":1,/" manifest.json`)
	m.backupCmd(t, "hive backup verify --input "+old, refused, "schema")
	nothing("a corrupt copy")
	// A populated destination is never overwritten.
	m.must(t, asOwner+"owner sh -c 'mkdir "+docs+" && echo newer >"+docs+"/newer.txt'")
	m.backupCmd(t, restore+in.receiptA, refused)
	if got := m.must(t, "ls -A "+docs+" && cat "+docs+"/newer.txt"); got != "newer.txt\nnewer" {
		t.Errorf("the populated folder became %q", got)
	}
	m.must(t, "rm -r "+docs)
	// The receipt says the external inputs were restored: they must be.
	m.must(t, "mv "+inbox+" /home/owner/away")
	m.backupCmd(t, restore+in.receiptA, refused)
	m.must(t, "mv /home/owner/away "+inbox)
	nothing("a missing external input")
	if out, code := m.sh(hive + " apply --all 2>&1"); code == 0 {
		t.Errorf("hive apply ran during a recovery hold:\n%s", out)
	}

	// A dry run says what would be imported and changes nothing.
	var dry backup.RecoveryResult
	if err := json.Unmarshal(m.ownerJSON(t, restore+in.receiptA+" --dry-run --json", 0, "phase"), &dry); err != nil {
		t.Fatal(err)
	}
	if dry.Phase != "held" || dry.Generation != s.a.Generation || dry.ManifestSHA256 != s.a.ManifestSHA256 || len(dry.Apps) != len(backupApps) {
		t.Errorf("the dry run: %+v", dry)
	}
	for _, id := range []string{"alpha/volume/api-data", "vault/volume/ledger-db", "vault/volume/tally-db", "vault/shared/docs", "media/volume/shelf-data"} {
		if !slices.Contains(dry.Stores, id) {
			t.Errorf("the dry run does not name %s: %q", id, dry.Stores)
		}
	}
	nothing("the dry run")

	// The import: every store, no app.
	var r backup.RecoveryResult
	if err := json.Unmarshal(m.ownerJSON(t, restore+in.receiptA+" --json", 0, "phase"), &r); err != nil {
		t.Fatal(err)
	}
	if r.Phase != "ready" || r.ManifestSHA256 != s.a.ManifestSHA256 {
		t.Errorf("the restore: %+v", r)
	}
	imported := func(when string) {
		t.Helper()
		m.must(t, "! pgrep -x conmon && ! ss -Hltn | grep -E '"+backupPorts+"'")
		for _, v := range restoredVolumes {
			if got := m.volumeTree(t, v[0], v[1]); got != s.trees[v[0]+"/"+v[1]] {
				t.Errorf("%s: %s/%s is\n%s\nwant\n%s", when, v[0], v[1], got, s.trees[v[0]+"/"+v[1]])
			}
		}
		if got := m.volumeTree(t, "vault", "ledger-cache"); !strings.HasPrefix(got, ". ") || strings.Count(got, "\n") != 1 {
			t.Errorf("%s: the disposable cache is not empty:\n%s", when, got)
		}
		if got := m.folderTree(t, docs); got != s.docsTree {
			t.Errorf("%s: the owner's folder is\n%s\nwant\n%s", when, got, s.docsTree)
		}
		if got := m.must(t, "stat -c %u "+docs); got != "1005" {
			t.Errorf("%s: the owner's folder belongs to %s", when, got)
		}
		for _, app := range backupApps {
			zone, _, _ := strings.Cut(app, "/")
			m.must(t, "in-zone "+zone+" podman image exists "+s.images[app])
		}
		if _, code := m.sh("in-zone vault podman image exists " + s.moved); code == 0 {
			t.Errorf("%s: the image of the moved tag is in vault", when)
		}
		// The pin that no record names is retained by Hive's own name.
		kept := recovery.Key{App: "clerk"}.Tag("restored")
		if got := strings.TrimPrefix(m.must(t, "in-zone vault podman image inspect --format '{{.Id}}' "+kept), "sha256:"); got != s.images["vault/clerk"] {
			t.Errorf("%s: %s names %s, want clerk's pin %s", when, kept, got, s.images["vault/clerk"])
		}
		// The zones cannot reach the registry: a start proves the restore.
		if out, code := m.sh("in-zone vault curl -sS -m 5 -o /dev/null https://quay.io/v2/ 2>&1"); code == 0 {
			t.Errorf("%s: vault reaches the registry: %s", when, out)
		}
		// No app of vault starts by the tag: nothing gives it back.
		if out, code := m.sh("in-zone vault podman image exists " + busybox + " 2>&1"); code == 0 {
			t.Errorf("%s: vault has the tag %s: %s", when, busybox, out)
		}
	}
	imported("after the import")
	m.backupCmd(t, restore+in.receiptA, refused)
	if out, code := m.sh(hive + " apply --all 2>&1"); code == 0 {
		t.Errorf("hive apply ran before the release:\n%s", out)
	}
	m.restart(t)
	imported("after a reboot")

	// The release: the apps start on the data, from the archived images,
	// with no registry, and on the views that the release mounts itself.
	s.isolatedBoot(t, m)
	m.healthy(t, "alpha", "api", "web")
	m.healthy(t, "beta", "site")
	m.healthy(t, "vault", "clerk", "ledger", "reckon", "tally")
	m.healthy(t, "media", "caller", "shelf")
	released := func(when string) {
		t.Helper()
		for _, app := range backupApps {
			zone, name, _ := strings.Cut(app, "/")
			if got := m.runningImage(t, zone, name); got != s.images[app] {
				t.Errorf("%s: %s runs %s, want %s", when, app, got, s.images[app])
			}
		}
		for _, v := range restoredVolumes {
			if got := m.volumeTree(t, v[0], v[1]); got != s.trees[v[0]+"/"+v[1]] {
				t.Errorf("%s: %s/%s is\n%s\nwant\n%s", when, v[0], v[1], got, s.trees[v[0]+"/"+v[1]])
			}
		}
		if got := m.must(t, asOwner+"owner hive shell --app ledger -- cat /db/records </dev/null"); got != "point-a" {
			t.Errorf("%s: ledger holds %q, want the older point", when, got)
		}
	}
	released("after the release")
	// The managed releases and the kept pin, rebound to the new zone.
	m.pinnedRuns(t, "after the release", s.images["vault/clerk"])
	if _, code := m.sh("in-zone vault podman image exists " + busybox); code == 0 {
		t.Errorf("after the release, vault has the tag %s", busybox)
	}
	if _, code := m.sh("in-zone vault podman pull -q " + busybox); code == 0 {
		t.Error("the target reaches the registry: the start did not prove an offline restore")
	}
	// The operator admits traffic: hive check wants the zones online.
	m.must(t, "systemctl disable --now hive-test-offline.service && nft delete table inet hive_test_offline")
	testkit.Wants(t, "hive check", m.must(t, asOwner+"owner hive check"), "checks, all hold")
	m.restart(t)
	// A container can be healthy while its unit is still in ExecStartPost.
	// Wait for the units too before asking Hive to plan the next cold copy.
	m.active(t, "after the recovery reboot", 30*time.Second, backupApps...)
	m.healthy(t, "vault", "clerk", "ledger", "reckon", "tally")
	released("after a reboot")

	// The recovered machine backs up again.
	m.must(t, `setpriv --reuid owner --regid owner --init-groups mkdir -m 700 `+backups)
	again := m.prepare(t, "--all --allow-stop")
	if got := m.verify(t, again.Directory); got.Generation != again.Generation {
		t.Errorf("the new point verifies as %s", got.Generation)
	}
	m.healthy(t, "vault", "clerk", "ledger", "reckon", "tally")
}

// targetPoint is a generation as it lies on a target.
type targetPoint struct{ dir string }

func (p targetPoint) receipt(r backup.Result) backup.Receipt {
	return backup.Receipt{Schema: 2, Generation: r.Generation, ManifestSHA256: r.ManifestSHA256, External: r.External}
}

// targetInputs are the generations and the receipt of point a on a target.
type targetInputs struct {
	a, b     targetPoint
	receiptA string
}

// target starts this test's machine again from a fresh disk, as the
// rescue environment leaves it: the owner (another user ID), Hive set up
// in recovery mode, the protected secrets, point a's configuration and
// external input, both generations and a receipt for a. The registry of
// the images is out of reach.
func (s *backupRun) target(t *testing.T, m *machine, owner int) targetInputs {
	t.Helper()
	m.reprovision(t, owner)
	// The owner has a different UID here. Unpack as that owner so even a
	// private configuration stays readable without relaxing its permissions.
	m.must(t, "chown owner:owner "+configDir)
	m.send(t, filepath.Join(s.host, "config-a.tar"), "-C "+configDir)
	m.must(t, asOwner+"owner hive validate --offline --config "+configDir)
	// The zones resolve names with a hosts file of Hive's own: they are
	// cut off by the firewall, at every boot, the loopback and answers to
	// what reaches them aside. Root is not, so the test still runs.
	m.must(t, `printf '0.0.0.0 quay.io\n:: quay.io\n' >>/etc/hosts
cat >/etc/hive-test-offline.nft <<'NFT'
table inet hive_test_offline {
	chain out {
		type filter hook output priority 0; policy accept;
		ct state established,related accept
		oifname "lo" accept
		meta skuid 2000-4294967294 drop
	}
}
NFT
cat >/etc/systemd/system/hive-test-offline.service <<'UNIT'
[Unit]
Description=no registry for the zones of a restored test machine
DefaultDependencies=no
Before=network-pre.target user.slice
Wants=network-pre.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/sbin/nft -f /etc/hive-test-offline.nft

[Install]
WantedBy=sysinit.target
UNIT
systemctl daemon-reload && systemctl enable --now hive-test-offline.service
install -d -o owner -g owner -m 700 /home/owner/restore`)
	m.send(t, filepath.Join(s.host, "inbox.tar"), "-C /home/owner")
	m.send(t, filepath.Join(s.host, "a.tar"), "-C /home/owner/restore")
	m.send(t, filepath.Join(s.host, "b.tar"), "-C /home/owner/restore")
	var in targetInputs
	in.a = targetPoint{"/home/owner/restore/" + filepath.Base(s.a.Directory)}
	in.b = targetPoint{"/home/owner/restore/" + filepath.Base(s.b.Directory)}
	in.receiptA = "/home/owner/receipt-a.json"
	data, _ := json.Marshal(in.a.receipt(s.a))
	m.must(t, asOwner+"owner sh -c 'umask 077; cat >"+in.receiptA+"' <<'RECEIPT'\n"+string(data)+"\nRECEIPT")
	m.must(t, "test ! -e "+docs+" && test -s "+inbox+"/letter.txt && ! getent passwd hive-vault")
	return in
}

// reprovision replaces this test's machine by a fresh one, its disk new,
// set up with "hive setup --recovery" for an owner of the given user ID.
func (m *machine) reprovision(t *testing.T, owner int) {
	t.Helper()
	clock := (time.Now().Unix()/1800+1)*1800 + 60
	starting := m.vm("start")
	starting.Env = append(starting.Env, fmt.Sprintf("HIVE_VM_CLOCK=%d", clock))
	if out, err := starting.CombinedOutput(); err != nil {
		t.Fatalf("starting a fresh machine: %v\n%s", err, out)
	}
	binary, err := program()
	if err != nil {
		t.Fatal(err)
	}
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range [][2]string{
		{binary, fresh},
		{filepath.Join(here, "in-zone"), "/usr/local/bin/in-zone"},
		{filepath.Join(here, "probe"), "/usr/local/bin/probe"},
	} {
		if out, err := m.vm("push", file[0], file[1]).CombinedOutput(); err != nil {
			t.Fatalf("sending %s: %v\n%s", file[0], err, out)
		}
	}
	m.must(t, `timedatectl set-ntp false
hardware=$(cat /sys/class/rtc/rtc0/since_epoch)
(( $(date +%s) - hardware > -5 && $(date +%s) - hardware < 5 )) || date -s "@$hardware" >/dev/null`)
	m.must(t, fmt.Sprintf(`mkdir -p %s && useradd -u %d -m -s /bin/bash owner && useradd -u 1001 -m -s /bin/bash bob && cp /etc/caddy/Caddyfile /root/Caddyfile.package`, configDir, owner))
	m.must(t, fresh+" setup --recovery --owner owner --config "+configDir)
	m.must(t, ownersFiles)
}

// fetch runs a script in the machine and keeps what it prints in a file of
// this computer.
func (m *machine) fetch(t *testing.T, script, file string) {
	t.Helper()
	out, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	cmd := m.vm("ssh", script)
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s: %v", script, err)
	}
}

// send unpacks a tar file of this computer in the machine, as the owner.
func (m *machine) send(t *testing.T, file, tarArgs string) {
	t.Helper()
	if out, err := m.vm("push", file, "/var/tmp/send.tar").CombinedOutput(); err != nil {
		t.Fatalf("sending %s: %v\n%s", file, err, out)
	}
	m.must(t, `chmod 644 /var/tmp/send.tar && setpriv --reuid owner --regid owner --init-groups tar -xpf /var/tmp/send.tar `+tarArgs+` && rm /var/tmp/send.tar`)
}

// volumeTree lists a named volume as its zone sees it: each entry with its
// owner, mode, type and link, and each file's SHA-256.
func (m *machine) volumeTree(t *testing.T, zone, volume string) string {
	t.Helper()
	return m.must(t, `in-zone `+zone+` podman unshare sh -ec 'cd "$(podman volume inspect --format "{{.Mountpoint}}" `+volume+`)"
find . -printf "%p %U:%G %m %y %l\n" | LC_ALL=C sort
find . -type f -exec sha256sum {} + | LC_ALL=C sort -k2'`) + "\n"
}

// folderTree lists a folder of the owner the same way, by user name.
func (m *machine) folderTree(t *testing.T, dir string) string {
	t.Helper()
	return m.must(t, `cd `+dir+` && find . -printf "%p %u:%g %m %y %l\n" | LC_ALL=C sort && find . -type f -exec sha256sum {} + | LC_ALL=C sort -k2`)
}

// runningImage is the ID of the image that an app's container runs.
func (m *machine) runningImage(t *testing.T, zone, name string) string {
	t.Helper()
	return strings.TrimPrefix(m.must(t, `in-zone `+zone+` podman container inspect --format '{{.Image}}' `+name), "sha256:")
}

// startedAll is started for every app of the fixture.
func (m *machine) startedAll(t *testing.T) map[string]string {
	t.Helper()
	// One connection for all of them: the steps ask often.
	lines := strings.Split(m.must(t, `set -e
for app in `+strings.Join(backupApps, " ")+`; do
	in-zone ${app%/*} podman inspect --format '{{.Id}} {{.State.StartedAt}}' ${app#*/} </dev/null
done`), "\n")
	if len(lines) != len(backupApps) {
		t.Fatalf("%d apps of %d answered:\n%s", len(lines), len(backupApps), strings.Join(lines, "\n"))
	}
	out := make(map[string]string)
	for i, app := range backupApps {
		out[app] = lines[i]
	}
	return out
}

// ordered checks that systemd stopped later after first, and started it
// after first was up: the unit's own ordering, no Hive sequence.
func (m *machine) ordered(t *testing.T, zone, first, later string) {
	t.Helper()
	show := func(unit string) []int64 {
		// systemctl show prints properties in its own order: go by name.
		names := []string{"ActiveExitTimestampMonotonic", "InactiveEnterTimestampMonotonic", "InactiveExitTimestampMonotonic", "ActiveEnterTimestampMonotonic"}
		values := map[string]int64{}
		for _, line := range strings.Fields(m.must(t, `in-zone `+zone+` systemctl --user show `+unit+`.service -p `+strings.Join(names, ","))) {
			k, v, _ := strings.Cut(line, "=")
			values[k], _ = strconv.ParseInt(v, 10, 64)
		}
		var v []int64
		for _, n := range names {
			v = append(v, values[n])
		}
		if slices.Contains(v, 0) {
			t.Fatalf("%s timestamps: %v", unit, values)
		}
		return v // active exit, inactive enter, inactive exit, active enter
	}
	f, l := show(first), show(later)
	if l[1] > f[0] {
		t.Errorf("%s was still stopping when %s began to stop: %v %v", later, first, l, f)
	}
	if l[2] < f[3] {
		t.Errorf("%s began to start before %s was up: %v %v", later, first, l, f)
	}
}

// backupCmd runs a command as the owner and checks its exit status (refused:
// any but 0) and what it says.
func (m *machine) backupCmd(t *testing.T, command string, want int, words ...string) string {
	t.Helper()
	out, code := m.sh(asOwner + "owner " + command + " 2>&1")
	if code != want && (want != refused || code == 0) {
		t.Fatalf("%s exited %d, want %d:\n%s", command, code, want, out)
	}
	testkit.Wants(t, command, out, words...)
	t.Logf("%s -> %d\n%s", command, code, out)
	return out
}

// ownerJSON runs a command as the owner that prints JSON, and returns the
// JSON object that holds key: the document itself if it has key, else its
// "result", else the first other member in the order of their names, so
// that the same document always gives the same object. A prepare document
// has "directory" in its result and in its handoff: key finds the result.
func (m *machine) ownerJSON(t *testing.T, command string, want int, key string) json.RawMessage {
	t.Helper()
	out, code := m.sh(asOwner + "owner " + command + " 2>/dev/null")
	if code != want {
		t.Fatalf("%s exited %d, want %d:\n%s", command, code, want, out)
	}
	return jsonWith(t, command, out, key)
}

// jsonWith is the object of what command printed that holds key, found as
// ownerJSON finds it.
func jsonWith(t *testing.T, command, out, key string) json.RawMessage {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("%s printed no JSON: %v\n%s", command, err, out)
	}
	var find func(any) map[string]any
	find = func(v any) map[string]any {
		switch v := v.(type) {
		case map[string]any:
			if _, ok := v[key]; ok {
				return v
			}
			names := slices.Sorted(maps.Keys(v))
			if i := slices.Index(names, "result"); i > 0 {
				names = append(append([]string{"result"}, names[:i]...), names[i+1:]...)
			}
			for _, name := range names {
				if found := find(v[name]); found != nil {
					return found
				}
			}
		case []any:
			for _, child := range v {
				if found := find(child); found != nil {
					return found
				}
			}
		}
		return nil
	}
	found := find(v)
	if found == nil {
		t.Fatalf("%s printed no %q:\n%s", command, key, out)
	}
	raw, _ := json.Marshal(found)
	return raw
}

func (m *machine) backupPlan(t *testing.T, command string, want int) backup.Plan {
	t.Helper()
	var p backup.Plan
	if err := json.Unmarshal(m.ownerJSON(t, command, want, "configSHA256"), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// prepare captures a scope into backups and returns the result.
func (m *machine) prepare(t *testing.T, scope string) backup.Result {
	t.Helper()
	return m.prepareInto(t, scope, backups, "")
}

// prepareInto is prepare into another root. approved is the digest of the
// plan that the capture must be of, or "" for whatever the plan is.
func (m *machine) prepareInto(t *testing.T, scope, root, approved string) backup.Result {
	t.Helper()
	command := "hive backup prepare " + scope + " --output " + root + " --json"
	if approved != "" {
		command += " --expect-plan-sha256 " + approved
	}
	planned := m.backupPlan(t, "hive backup plan "+strings.ReplaceAll(scope, " --allow-stop", "")+" --json", 0)
	out, code := m.sh(asOwner + "owner " + command + " 2>/dev/null")
	if code != 0 {
		now := m.backupPlan(t, "hive backup plan "+strings.ReplaceAll(scope, " --allow-stop", "")+" --json", 0)
		t.Fatalf("%s exited %d:\n%s\nthe planned apps that differ now (container and start of a stopped app aside):\n%s", command, code, out, appChanges(planned, now))
	}
	var doc struct {
		Outcome    string          `json:"outcome"`
		PlanSHA256 string          `json:"planSHA256"`
		Timings    json.RawMessage `json:"timings"`
		Result     backup.Result   `json:"result"`
		// Handoff is what the external backup takes: the same point, and
		// the original path of each external input.
		Handoff struct {
			Generation     string `json:"generation"`
			Directory      string `json:"directory"`
			ManifestSHA256 string `json:"manifestSHA256"`
			ConfigSHA256   string `json:"configSHA256"`
			External       []struct {
				ID   string `json:"id"`
				Path string `json:"path"`
			} `json:"external"`
		} `json:"handoff"`
	}
	if err := json.Unmarshal(jsonWith(t, command, out, "handoff"), &doc); err != nil {
		t.Fatal(err)
	}
	r, h := doc.Result, doc.Handoff
	if doc.Outcome != "prepared" || !strings.HasPrefix(r.Directory, root+"/") || r.Files < 2 || r.Bytes <= 0 || len(r.Artifacts) == 0 {
		t.Fatalf("prepare %s: %s %+v", scope, doc.Outcome, r)
	}
	if !sha256Form.MatchString(doc.PlanSHA256) || approved != "" && doc.PlanSHA256 != approved {
		t.Errorf("prepare %s: planSHA256 is %q, the approved one %q", scope, doc.PlanSHA256, approved)
	}
	checkTimings(t, scope, doc.Timings, planned, r)
	if h.Generation != r.Generation || h.Directory != r.Directory || h.ManifestSHA256 != r.ManifestSHA256 || h.ConfigSHA256 != r.ConfigSHA256 || len(h.External) != len(r.External) {
		t.Errorf("prepare %s: the handoff %+v is not the result %+v", scope, h, r)
	}
	for i, in := range h.External {
		want := slices.IndexFunc(wantStores, func(s backup.Store) bool { return s.ID == in.ID })
		if i >= len(r.External) || in.ID != r.External[i] || want < 0 || !wantStores[want].External || wantStores[want].Path != in.Path {
			t.Errorf("prepare %s: the handoff's external input %+v is not one of the plan", scope, in)
		}
	}
	return r
}

// verify runs "hive backup verify" offline.
func (m *machine) verify(t *testing.T, input string) backup.Result {
	t.Helper()
	var r backup.Result
	if err := json.Unmarshal(m.ownerJSON(t, "hive backup verify --input "+input+" --json", 0, "directory"), &r); err != nil {
		t.Fatal(err)
	}
	if r.Files < 2 || r.Generation == "" {
		t.Errorf("verify %s: %+v", input, r)
	}
	return r
}

func (m *machine) manifest(t *testing.T, dir string) backup.Manifest {
	t.Helper()
	var man backup.Manifest
	if err := json.Unmarshal([]byte(m.must(t, "cat "+dir+"/manifest.json")), &man); err != nil {
		t.Fatal(err)
	}
	return man
}

func (m *machine) latestIn(t *testing.T, root string) string {
	t.Helper()
	return filepath.Join(root, filepath.Base(m.must(t, "cat "+root+"/"+backup.LatestName)))
}

// appChanges lists the apps of two plans whose records differ, apart from
// the new container of an app that the plan stops.
func appChanges(a, b backup.Plan) string {
	stopped := map[string]bool{}
	for _, z := range a.Stops {
		for _, name := range z.Apps {
			stopped[z.Zone+"/"+name] = true
		}
	}
	index := func(p backup.Plan) map[string]backup.App {
		apps := map[string]backup.App{}
		for _, app := range p.Apps {
			if stopped[app.Zone+"/"+app.Name] {
				app.ContainerID, app.StartedAt = "", 0
			}
			apps[app.Zone+"/"+app.Name] = app
		}
		return apps
	}
	x, y := index(a), index(b)
	var out strings.Builder
	for _, k := range slices.Sorted(maps.Keys(x)) {
		before, _ := json.Marshal(x[k])
		after, _ := json.Marshal(y[k])
		if string(before) != string(after) {
			fmt.Fprintf(&out, "%s\n  was %s\n  is  %s\n", k, before, after)
		}
	}
	for k := range y {
		if _, ok := x[k]; !ok {
			fmt.Fprintf(&out, "%s is new\n", k)
		}
	}
	return out.String()
}

func mountOf(t *testing.T, p backup.Plan, zone, app, key string) backup.Mount {
	t.Helper()
	for _, mount := range p.Mounts {
		if mount.Zone == zone && mount.App == app && (mount.Key == key || mount.Name == key) {
			return mount
		}
	}
	t.Fatalf("the plan has no mount %s of %s/%s: %+v", key, zone, app, p.Mounts)
	return backup.Mount{}
}

func artifactIDs(man backup.Manifest) []string {
	var ids []string
	for _, a := range man.Artifacts {
		ids = append(ids, a.ID)
	}
	slices.Sort(ids)
	return ids
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func pretty(v any) string {
	data, _ := json.MarshalIndent(v, "", "  ")
	return string(data)
}
