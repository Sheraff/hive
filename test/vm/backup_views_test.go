//go:build vm

package vm

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/plan"
)

// The steps of TestBackup about the approval of a plan and about a release
// that finds the views of the shared folders not mounted.

// ledgerViews are the views of ledger's shared folders, as a release names
// them.
var ledgerViews = []string{"ledger/docs", "ledger/inbox"}

// approvedPlan is the plan of a scope, without problems, and the digest
// that "prepare --expect-plan-sha256" takes.
func (m *machine) approvedPlan(t *testing.T, scope string) (backup.Plan, string) {
	t.Helper()
	command := "hive backup plan " + scope + " --json"
	var doc struct {
		backup.Plan
		PlanSHA256 string `json:"planSHA256"`
		Next       []struct {
			Command string `json:"command"`
		} `json:"next"`
	}
	if err := json.Unmarshal(m.ownerJSON(t, command, 0, "configSHA256"), &doc); err != nil {
		t.Fatal(err)
	}
	if !sha256Form.MatchString(doc.PlanSHA256) || doc.PlanSHA256 != doc.Plan.SHA256() {
		t.Fatalf("%s: planSHA256 is %q, the plan it prints has %q", command, doc.PlanSHA256, doc.Plan.SHA256())
	}
	if len(doc.Next) == 0 || !strings.Contains(doc.Next[0].Command, "--expect-plan-sha256 "+doc.PlanSHA256) {
		t.Fatalf("%s: suggested prepare dropped its guard: %+v", command, doc.Next)
	}
	return doc.Plan, doc.PlanSHA256
}

// refusedPrepare checks that a prepare is refused before any app stops and
// before anything is written as a generation.
func (m *machine) refusedPrepare(t *testing.T, arguments string, words ...string) {
	t.Helper()
	const written = "find " + backups + " -mindepth 1 -maxdepth 1 ! -name '.hive-backup-root' ! -name .lock | sort"
	apps, files := m.startedAll(t), m.must(t, written)
	command := "hive backup prepare " + arguments + " --output " + backups + " --json"
	// Hive's own refusal, not one of a command line that it does not know.
	m.backupCmd(t, command, refused, append(words, `"outcome": "refused"`)...)
	if now := m.startedAll(t); !mapsEqual(now, apps) {
		t.Errorf("%s was refused and restarted an app:\nbefore %v\nafter  %v", command, apps, now)
	}
	if now := m.must(t, written); now != files {
		t.Errorf("%s was refused and left in %s:\n%s\nbefore:\n%s", command, backups, now, files)
	}
}

// approvals: a prepare that names a plan runs that plan or none, and the
// digest is no consent to stop.
func (s *backupRun) approvals(t *testing.T, m *machine) {
	_, sum := m.approvedPlan(t, "--zone vault")
	if _, again := m.approvedPlan(t, "--zone vault"); again != sum {
		t.Errorf("two plans of the same machine have the digests %s and %s", sum, again)
	}
	_, other := m.approvedPlan(t, "--zone alpha")
	if other == sum {
		t.Error("the plans of two zones have one digest")
	}
	m.refusedPrepare(t, "--zone vault --allow-stop --expect-plan-sha256 "+strings.Repeat("0", 64), "given to --expect-plan-sha256")
	m.refusedPrepare(t, "--zone vault --allow-stop --expect-plan-sha256 "+other, "given to --expect-plan-sha256")
	m.refusedPrepare(t, "--zone vault --expect-plan-sha256 "+sum, "--allow-stop")
}

// unhealthy: an app that a capture would stop is sick. Its restart could
// not be confirmed, so neither a plan nor a prepare goes on. A scope that
// does not stop it does.
func (s *backupRun) unhealthy(t *testing.T, m *machine) {
	const www, away = "/tmp/www/hostname", "/tmp/www/hostname.away"
	// What the health check asks for is gone: each check fails at once,
	// and the app stays up. Podman gives an app up at the third.
	m.inApp(t, "alpha/api", "mv "+www+" "+away)
	m.must(t, "for i in 1 2 3 4; do in-zone alpha podman healthcheck run api || true; done")
	if got := m.must(t, "in-zone alpha podman inspect --format '{{.State.Health.Status}}' api"); got != "unhealthy" {
		t.Fatalf("api is %q, want unhealthy", got)
	}
	p := m.backupPlan(t, "hive backup plan --zone alpha --json", 1)
	if !slices.ContainsFunc(p.Problems, func(s string) bool { return strings.Contains(s, "alpha/api") && strings.Contains(s, "health") }) {
		t.Errorf("the plan does not name the sick app: %q", p.Problems)
	}
	m.refusedPrepare(t, "--zone alpha --allow-stop", "alpha/api", `"code": "app_unhealthy"`, `"zones": []`)
	m.approvedPlan(t, "--zone media")
	m.inApp(t, "alpha/api", "mv "+away+" "+www)
	m.must(t, "in-zone alpha podman healthcheck run api")
	m.healthy(t, "alpha", "api", "web")
	m.approvedPlan(t, "--zone alpha")
}

// checkTimings looks at what a successful prepare of a plan says of its
// time. raw is the "timings" of its document.
func checkTimings(t *testing.T, scope string, raw json.RawMessage, p backup.Plan, r backup.Result) {
	t.Helper()
	fields := func(what string, raw json.RawMessage, names ...string) map[string]json.RawMessage {
		t.Helper()
		var has map[string]json.RawMessage
		if err := json.Unmarshal(raw, &has); err != nil {
			t.Fatalf("prepare %s: %s cannot be read (%v): %s", scope, what, err, raw)
		}
		for _, name := range names {
			if _, ok := has[name]; !ok {
				t.Errorf("prepare %s: %s has no %s: %s", scope, what, name, raw)
			}
		}
		return has
	}
	top := fields("timings", raw, "totalMs", "estimatedBytes", "imagesMs", "imageBytes", "filesMs", "fileBytes", "zones", "verifyMs", "recheckMs")
	var zones []json.RawMessage
	if json.Unmarshal(top["zones"], &zones) != nil || zones == nil {
		t.Errorf("prepare %s: timings.zones is no list: %s", scope, raw)
	}
	for _, zone := range zones {
		fields("a zone of timings", zone, "zone", "apps", "stop", "restart", "stopMs", "copyMs", "copyBytes", "startMs", "healthMs")
	}
	var got backup.Timings
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}

	within := func(what string, ms int64) {
		t.Helper()
		if ms < 0 || ms > got.TotalMS {
			t.Errorf("prepare %s: %s is %d ms of %d", scope, what, ms, got.TotalMS)
		}
	}
	if got.TotalMS <= 0 || got.EstimatedBytes <= 0 {
		t.Errorf("prepare %s: the total is %d ms, the estimate %d bytes", scope, got.TotalMS, got.EstimatedBytes)
	}
	within("images", got.ImagesMS)
	within("files", got.FilesMS)
	within("verify", got.VerifyMS)
	within("recheck", got.RecheckMS)

	// Each byte belongs to just one kind of copy, including a shared
	// folder whose bytes never went through the service.
	stores := map[string]backup.Store{}
	for _, st := range p.Stores {
		stores[st.ID] = st
	}
	cold := map[string]int64{}
	var images, running int64
	for _, a := range r.Artifacts {
		switch {
		case strings.HasPrefix(a.ID, "image/"):
			images += a.Size
		case stores[a.ID].Policy == backup.PolicyFiles:
			running += a.Size
		default:
			cold[stores[a.ID].Zone] += a.Size
		}
	}
	if got.ImageBytes != images {
		t.Errorf("prepare %s: imageBytes is %d, the archived images have %d", scope, got.ImageBytes, images)
	}
	if got.FileBytes != running {
		t.Errorf("prepare %s: fileBytes is %d, want %d", scope, got.FileBytes, running)
	}

	if len(got.Zones) != len(p.Stops) {
		t.Fatalf("prepare %s: timings name %d zones, the plan stops %d: %s", scope, len(got.Zones), len(p.Stops), raw)
	}
	for _, stop := range p.Stops {
		i := slices.IndexFunc(got.Zones, func(z backup.ZoneTiming) bool { return z.Zone == stop.Zone })
		if i < 0 {
			t.Errorf("prepare %s: timings do not name zone %s: %s", scope, stop.Zone, raw)
			continue
		}
		z := got.Zones[i]
		if z.CopyBytes != cold[stop.Zone] {
			t.Errorf("prepare %s: zone %s reports %d bytes, want %d", scope, stop.Zone, z.CopyBytes, cold[stop.Zone])
		}
		if !slices.Equal(slices.Sorted(slices.Values(z.Apps)), slices.Sorted(slices.Values(stop.Apps))) || z.Stop != "confirmed" || z.Restart != "confirmed" {
			t.Errorf("prepare %s: the timing of zone %s is %+v, want %q stopped and restarted, both confirmed", scope, stop.Zone, z, stop.Apps)
		}
		within(stop.Zone+" stop", z.StopMS)
		within(stop.Zone+" copy", z.CopyMS)
		within(stop.Zone+" start", z.StartMS)
		within(stop.Zone+" health", z.HealthMS)
	}
}

// recoveryReport is what "hive recovery release" prints, with --dry-run or
// without.
type recoveryReport struct {
	Outcome string                `json:"outcome"`
	Result  backup.RecoveryResult `json:"result"`
}

// recovery runs "hive recovery release", which must succeed, and checks
// what it says: its outcome, the phase, point a and the views.
func (s *backupRun) recovery(t *testing.T, m *machine, when, flags, outcome, phase string, mounts []string) {
	t.Helper()
	command := "hive recovery release" + flags + " --json"
	var doc recoveryReport
	if err := json.Unmarshal(m.ownerJSON(t, command, 0, "result"), &doc); err != nil {
		t.Fatal(err)
	}
	r := doc.Result
	if doc.Outcome != outcome || r.Phase != phase || r.Generation != s.a.Generation || r.ManifestSHA256 != s.a.ManifestSHA256 {
		t.Errorf("%s, %s: %+v, want %s, phase %s, of point a", when, command, doc, outcome, phase)
	}
	if got := slices.Sorted(slices.Values(r.Mounts)); !slices.Equal(got, mounts) {
		t.Errorf("%s, %s: the views to mount are %q, want %q", when, command, got, mounts)
	}
}

// heldNow is everything that a look at a held machine must leave as it is:
// the hold, the accounts, the units of the machine and of the zones, the
// views and what is mounted there, the owner's folders and the volumes. No
// app has a container that runs.
func (m *machine) heldNow(t *testing.T) string {
	t.Helper()
	return m.must(t, `set -eu -o pipefail
if pgrep -x conmon; then echo "an app runs"; exit 1; fi
sha256sum /var/lib/hive/restore.json /etc/passwd /etc/group
systemctl show --property=Id,ActiveState,UnitFileState,DropInPaths,NeedDaemonReload `+plan.MountUnit(docsView)+` `+plan.MountUnit(inboxView)+`
findmnt -rn -o TARGET,SOURCE,OPTIONS | { grep -F `+plan.FoldersDir+` || true; }
find `+plan.SystemUnitsDir+` ! -type d -printf '%p %y %m %s %l %T@\n' | LC_ALL=C sort
for dir in `+plan.QuadletsDir+` `+plan.FoldersDir+` `+docs+` `+docs+`.away `+inbox+` `+plan.HomesDir+`/*`+zoneVolumes+`; do
	[ ! -e $dir ] || find $dir -printf '%p %y %m %U:%G %s %i %T@\n' | LC_ALL=C sort
done`)
}

// isolatedBoot leaves a ready machine as a boot into an isolated target
// does, with nothing mounted that the normal boot mounts for hive: here the
// units of the two views alone are stopped. A release says which views it
// will mount, is refused as long as a folder, a unit or a mount is not the
// one the recovery made, and mounts them itself.
func (s *backupRun) isolatedBoot(t *testing.T, m *machine) {
	unit := plan.MountUnit(docsView)
	checked := func(when string, mounts []string) {
		t.Helper()
		before := m.heldNow(t)
		s.recovery(t, m, when, " --dry-run", "checked", "ready", mounts)
		if after := m.heldNow(t); after != before {
			t.Errorf("%s: a dry run changed the machine:\n%s\nbefore:\n%s", when, after, before)
		}
	}
	mounted := func(when string, want bool) {
		t.Helper()
		for _, view := range []string{docsView, inboxView} {
			if got := m.mountOf(t, view); (got != "") != want {
				t.Fatalf("%s: %s is mounted as %q, want it mounted: %v", when, view, got, want)
			}
		}
	}
	mounted("after a normal boot", true)
	checked("after a normal boot", nil)
	// A correct current mount can conceal a wrong unit for the next boot.
	// The override on disk matters even before a daemon-reload.
	override := plan.SystemUnitsDir + "/" + unit + ".d"
	m.must(t, "mkdir "+override+" && printf '[Mount]\\nWhat="+inbox+"\\n' >"+override+"/other.conf")
	for _, command := range []string{"hive recovery release --dry-run --json", "hive recovery release --json"} {
		m.backupCmd(t, command, refused, docsView, `"recoveryPhase": "ready"`)
	}
	mounted("after refusing an override", true)
	m.must(t, "rm "+override+"/other.conf && rmdir "+override)

	m.must(t, "systemctl stop "+unit+" "+plan.MountUnit(inboxView))
	mounted("after an isolated boot", false)
	checked("after an isolated boot", ledgerViews)
	for _, c := range []string{asOwner + "bob hive", hive} {
		if out, code := m.sh(c + " recovery release --dry-run --json 2>&1"); code == 0 {
			t.Errorf("%s looked at the release:\n%s", c, out)
		}
	}

	state := func(want string) string {
		return until(10, `[ "$(systemctl is-active `+unit+`)" = `+want+` ]`, unit+" is "+want)
	}
	for _, c := range []struct{ when, spoil, mend, says string }{
		{"the folder is missing", "mv " + docs + " " + docs + ".away", "mv " + docs + ".away " + docs, docs},
		{"the unit mounts another folder",
			"mkdir " + plan.SystemUnitsDir + "/" + unit + ".d && printf '[Mount]\\nWhat=" + inbox + "\\n' >" + plan.SystemUnitsDir + "/" + unit + ".d/other.conf && systemctl daemon-reload",
			"rm -r " + plan.SystemUnitsDir + "/" + unit + ".d && systemctl daemon-reload", docsView},
		{"another folder is mounted", "mount --bind " + inbox + " " + docsView + "\n" + state("active"),
			"umount " + docsView + "\n" + state("inactive"), docsView},
	} {
		m.must(t, "set -e\n"+c.spoil)
		before := m.heldNow(t)
		for _, command := range []string{"hive recovery release --dry-run --json", "hive recovery release --json"} {
			m.backupCmd(t, command, refused, c.says, `"recoveryPhase": "ready"`)
			if after := m.heldNow(t); after != before {
				t.Errorf("%s: %s was refused and changed the machine:\n%s\nbefore:\n%s", c.when, command, after, before)
			}
		}
		m.must(t, "set -e\n"+c.mend)
	}
	mounted("after the refusals", false)
	checked("after the refusals", ledgerViews)

	// Nobody mounts anything: the release does.
	s.recovery(t, m, "after an isolated boot", "", "released", "released", ledgerViews)
	mounted("after the release", true)
	for _, c := range [][2]string{{docs, docsView}, {inbox, inboxView}} {
		if got := strings.Fields(m.must(t, "stat -c %d:%i "+c[0]+" "+c[1])); len(got) != 2 || got[0] != got[1] {
			t.Errorf("%s and its view %s are %q, want one folder", c[0], c[1], got)
		}
	}
	m.must(t, "systemctl is-active "+unit+" "+plan.MountUnit(inboxView)+" && systemctl is-enabled "+unit+" "+plan.MountUnit(inboxView))
	// ledger reads what is private to the owner too, through the mapping.
	if got := m.inApp(t, "vault/ledger", "cat /docs/readme.txt /docs/private/note /inbox/letter.txt /db/records"); got != "owners-doc\nprivate\nletter\npoint-a" {
		t.Errorf("ledger was started on other files:\n%s", got)
	}
	m.refusedInApp(t, "vault/ledger", "touch /inbox/new")
	// The hold is gone, and there is nothing left to release.
	m.must(t, "test ! -e /var/lib/hive/restore.json")
	m.backupCmd(t, "hive recovery release --dry-run --json", refused)
}
