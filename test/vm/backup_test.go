//go:build vm

package vm

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/testkit"
)

// TestBackup runs "hive backup" as the owner runs it, on synthetic apps only:
// the app api of the zone alpha with an export of its own, and a zone vault
// whose backup.sh exports both of its apps at once. Each script reaches its
// data through "hive shell --app". The exports land in the owner's own
// folder, are verified with the service stopped, and one is imported into a
// new volume to see the bytes come back.
func TestBackup(t *testing.T) {
	chain(t,
		step{"a machine with its apps", installed},
		step{"a zone of synthetic apps with export scripts", backupMachine},
		step{"plans and what prepare refuses", backupPlans},
		step{"a scoped export, verified offline", backupScoped},
		step{"a coordinated zone export, imported again", backupZone},
		step{"a failed export and tampered copies", backupFailures},
		step{"a full disk, an interrupted export and a change during a hook", backupDrills},
	)
}

const (
	backups  = "/home/owner/backups"
	docs     = "/home/owner/Docs"
	docsView = views + "/ledger/docs"
	busybox  = "quay.io/prometheus/busybox:latest"
	// refused stands for any exit status but 0.
	refused = -1
)

var (
	ledger = appFile{name: "ledger", port: 20310, who: "User=1000:1000\n",
		mounts: []string{"ledger-db:/db", "ledger-cache:/cache", docsView + ":/docs:ro"}, bare: true,
		command: "sh -c 'test -e /db/blob || head -c 4096 /dev/urandom >/db/blob; echo ledger-synthetic >/db/records; exec httpd -f -p 8080 -h /etc'"}
	tally = appFile{name: "tally", port: 20311, mounts: []string{"tally-db:/db"},
		command: "sh -c 'echo tally-synthetic >/db/records; exec httpd -f -p 8080 -h /etc'"}
)

// The scripts are the owner's, run by "hive backup prepare" as the owner.
const (
	apiBackup = `set -eu
hive shell --app api -- cat /data/hello </dev/null >"$HIVE_BACKUP_DIR/hello"
echo "$HIVE_BACKUP_ZONE/$HIVE_BACKUP_APP $(id -un)" >"$HIVE_BACKUP_DIR/who"
`
	vaultBackup = `set -eu
cd "$HIVE_BACKUP_DIR"
hive shell --app ledger -- tar -C /db -cf - . </dev/null >ledger.tar
hive shell --app tally -- tar -C /db -cf - . </dev/null >tally.tar
echo "$HIVE_BACKUP_ZONE/$HIVE_BACKUP_APP $(id -un)" >who
`
	vaultVerify = `set -eu
cd "$HIVE_BACKUP_DIR"
tar -tf ledger.tar | grep -qx './blob'
tar -tf tally.tar | grep -qx './records'
`
)

// backupMachine adds the zone vault, the scripts, and every policy but one:
// ledger-cache is not classified yet.
func backupMachine(t *testing.T, m *machine) {
	m.must(t, `setpriv --reuid owner --regid owner --init-groups sh -ec 'umask 022; mkdir -p `+docs+`; echo owners-doc >`+docs+`/readme.txt'`)
	m.put(t, "zones/alpha/api/hive.conf", "[backup]\napi-data = script\n")
	m.put(t, "zones/alpha/api/backup.sh", apiBackup)
	// Only the view is a mount point to assert: the volumes are bare.
	m.put(t, "zones/vault/ledger/ledger.container", strings.Replace(ledger.text(), "\n\n[Container]", "\nAssertPathIsMountPoint="+docsView+"\n\n[Container]", 1))
	m.put(t, "zones/vault/ledger/hive.conf", shares("docs = "+docs+"\n")+"\n[backup]\nledger-db = script\nfolder:docs = files\n")
	m.put(t, "zones/vault/tally/tally.container", tally.text())
	m.put(t, "zones/vault/tally/hive.conf", "[backup]\ntally-db = script\n")
	m.put(t, "zones/vault/backup.sh", vaultBackup)
	m.put(t, "zones/vault/verify.sh", vaultVerify)
	m.sendConfig(t)
	m.applyOK(t)
	m.healthy(t, "vault", "ledger", "tally")
	m.must(t, `setpriv --reuid owner --regid owner --init-groups mkdir -m 700 `+backups)
}

func backupPlans(t *testing.T, m *machine) {
	// The whole host: one mount has no policy, so the plan is refused, but
	// it still shows every mount and job.
	m.backupCmd(t, "hive backup plan", 1, "ledger-cache")
	p := m.backupPlan(t, "hive backup plan --all --json", 1)
	if !slices.ContainsFunc(p.Problems, func(s string) bool { return strings.Contains(s, "ledger-cache") }) {
		t.Errorf("the missing policy is not a problem: %q", p.Problems)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(p.ConfigSHA256) {
		t.Errorf("config digest %q", p.ConfigSHA256)
	}
	folder := mountOf(t, p, "vault", "ledger", "folder:docs")
	if folder.Policy != backup.PolicyFiles || folder.Path != docs || folder.View != docsView {
		t.Errorf("the shared folder is %+v, want its source %s, its view %s and policy files", folder, docs, docsView)
	}
	if c := mountOf(t, p, "vault", "ledger", "ledger-cache"); c.Policy != "" {
		t.Errorf("an absent policy became %q", c.Policy)
	}
	jobs := jobsOf(p)
	if want := []string{"alpha/api", "vault/"}; !slices.Equal(jobs, want) {
		t.Errorf("the jobs are %q, want %q (one for api, one for the whole zone vault)", jobs, want)
	}
	for _, j := range p.Jobs {
		if j.App == "" && !slices.Equal(j.Apps, []string{"ledger", "tally"}) {
			t.Errorf("the zone job covers %q", j.Apps)
		}
		if len(j.PrepareSHA256) != 64 || (j.Zone == "vault") != (j.VerifySHA256 != "") {
			t.Errorf("job %s/%s hashes: %+v", j.Zone, j.App, j)
		}
	}
	for _, a := range p.Apps {
		if a.Zone+"/"+a.Name == "alpha/api" && (a.ImageID == "" || a.ContainerID == "" || a.Job != "app") {
			t.Errorf("api's identity is missing: %+v", a)
		}
	}
	raw := m.must(t, asOwner+"owner hive backup plan --all --json 2>/dev/null; true")
	wantsNot(t, "the plan", raw, "hive shell", "written-by-api", "owners-doc")

	// Scoped: api alone is unaffected by the zone vault.
	scoped := m.backupPlan(t, "hive backup plan --app api --json", 0)
	if len(scoped.Problems) != 0 || !slices.Equal(jobsOf(scoped), []string{"alpha/api"}) || scoped.Scope.App != "api" {
		t.Errorf("the plan of api: %+v", scoped)
	}
	m.backupCmd(t, "hive backup plan --zone vault", 1, "ledger-cache")

	// What prepare refuses, before any script runs.
	m.backupCmd(t, "hive backup prepare --app ledger --output "+backups, refused, "--zone vault")
	m.backupCmd(t, "hive backup prepare --all --output "+backups, refused, "ledger-cache")
	if out, code := m.sh(hive + " backup prepare --app api --output /root/backups 2>&1"); code == 0 {
		t.Errorf("root prepared an export:\n%s", out)
	}
	if out, code := m.sh(asOwner + "bob hive backup prepare --app api --output /home/bob/backups 2>&1"); code == 0 {
		t.Errorf("bob prepared an export:\n%s", out)
	}
	m.must(t, `test ! -e /root/backups && test ! -e /home/bob/backups && test -z "$(ls -A `+backups+`)"`)
}

// backupScoped exports api alone while vault still lacks a policy, and
// verifies it with hive's service stopped.
func backupScoped(t *testing.T, m *machine) {
	dir := m.prepare(t, "--app api")
	if got := m.must(t, "cat "+dir+"/data/alpha/api/hello "+dir+"/data/alpha/api/who"); got != "written-by-api\nalpha/api owner" {
		t.Errorf("the export of api holds %q", got)
	}
	m.must(t, `test -s `+dir+`/manifest.json && test ! -e `+dir+`/data/vault
test -z "$(find `+backups+` ! -user owner -o -perm /o=rwx)"
! grep -rqF '`+appPassword+`' `+backups)
	m.latest(t, dir)

	m.must(t, "systemctl stop hive.socket hive.service")
	for _, input := range []string{backups, dir} {
		got := m.verify(t, input)
		if got != dir {
			t.Errorf("verify --input %s verified %s, want %s", input, got, dir)
		}
	}
	m.must(t, "systemctl start hive.socket")
}

// backupZone classifies the last mount, exports the whole host, and brings
// ledger's database back into a fresh volume.
func backupZone(t *testing.T, m *machine) {
	m.edit(t, "zones/vault/ledger/hive.conf", func(s string) string { return s + "ledger-cache = disposable\n" })
	m.sendConfig(t)
	m.applyOK(t)
	p := m.backupPlan(t, "hive backup plan --json", 0)
	if c := mountOf(t, p, "vault", "ledger", "ledger-cache"); c.Policy != backup.PolicyDisposable || len(p.Problems) != 0 {
		t.Errorf("after the policy: %+v, problems %q", c, p.Problems)
	}
	previous := m.latestDir(t)
	dir := m.prepare(t, "--all")
	if dir == previous {
		t.Fatalf("a second export reused %s", dir)
	}
	m.latest(t, dir)
	if got := m.must(t, "cat "+dir+"/data/vault/who "+dir+"/data/alpha/api/hello"); got != "vault/ owner\nwritten-by-api" {
		t.Errorf("the zone export holds %q", got)
	}
	m.must(t, "test ! -e "+dir+"/data/vault/ledger && test ! -e "+dir+"/data/vault/tally")
	if got := m.verify(t, previous); got != previous {
		t.Errorf("the earlier export verifies as %s", got)
	}

	// A synthetic import into a new volume of another zone.
	live := strings.Fields(m.must(t, asOwner+"owner hive shell --app ledger -- sha256sum /db/blob </dev/null"))[0]
	m.must(t, "cat "+dir+"/data/vault/ledger.tar | in-zone beta podman run --rm -i --network=none -v backup-import:/restore "+busybox+" tar -xf - -C /restore")
	imported := m.must(t, "in-zone beta podman run --rm --network=none -v backup-import:/restore "+busybox+" sh -c 'sha256sum /restore/blob; cat /restore/records'")
	m.must(t, "in-zone beta podman volume rm backup-import")
	if fields := strings.Fields(imported); len(fields) != 3 || fields[0] != live || fields[2] != "ledger-synthetic" {
		t.Errorf("the import gave %q, the live blob is %s", imported, live)
	}
}

// backupFailures: a script that fails publishes nothing, and a copy that
// was changed does not verify.
func backupFailures(t *testing.T, m *machine) {
	good := m.latestDir(t)
	generations := m.must(t, "ls "+backups)
	m.put(t, "zones/vault/backup.sh", vaultBackup+"echo partial >partial\nexit 3\n")
	m.sendConfig(t)
	m.backupCmd(t, "hive backup prepare --all --output "+backups, refused)
	m.latest(t, good)
	if got := m.verify(t, backups); got != good {
		t.Errorf("after a failed export the output verifies as %s", got)
	}
	if now := m.must(t, "ls "+backups); now != generations {
		t.Errorf("a failed export left:\n%s\nbefore:\n%s", now, generations)
	}
	m.must(t, "! grep -rqx partial "+backups)

	for name, change := range map[string]string{
		"changed": `printf x >>"$C/data/alpha/api/hello"`,
		"extra":   `echo more >"$C/data/alpha/api/more"`,
		"missing": `rm "$C/data/vault/tally.tar"`,
	} {
		dup := "/home/owner/" + name
		m.must(t, `setpriv --reuid owner --regid owner --init-groups sh -ec 'C=`+dup+`; cp -a `+good+` "$C"; chmod -R u+w "$C"; `+strings.ReplaceAll(change, "'", `'\''`)+`'`)
		m.backupCmd(t, "hive backup verify --input "+dup, refused)
		m.must(t, "rm -rf "+dup)
	}
	if got := m.verify(t, good); got != good {
		t.Errorf("the original verifies as %s", got)
	}
}

// The drills export api into a tmpfs of its own, small and private to this
// guest, so that filling it fills nothing else. What the hook does is read
// from drillDir/mode: "fill" writes until the disk is full and still exits
// 0; "hold" leaves an incomplete export and waits for drillDir/go.
const (
	small    = "/home/owner/small"
	drillDir = "/home/owner/drill"
	drillAPI = apiBackup + `case "$(cat ` + drillDir + `/mode 2>/dev/null || true)" in
fill) head -c 4M /dev/zero >fill 2>/dev/null || true ;;
hold)
	echo partial >partial
	touch ` + drillDir + `/started
	i=0
	until [ -e ` + drillDir + `/go ] || [ $i -ge 600 ]; do sleep 0.1; i=$((i + 1)); done ;;
esac
`
)

// backupDrills: a disk that fills up, an export stopped by Ctrl-C or by a
// kill, and a configuration that changes while a hook runs. Each time the
// previous LATEST stays where it was and verifies, and no partial
// generation is published or selected.
func backupDrills(t *testing.T, m *machine) {
	m.put(t, "zones/vault/backup.sh", vaultBackup)
	m.put(t, "zones/alpha/api/backup.sh", drillAPI)
	m.sendConfig(t)
	m.must(t, `set -e
mkdir -m 700 `+small+` && chown owner:owner `+small+`
mount -t tmpfs -o size=256k,mode=0700,uid=1000,gid=1000 hive-drill `+small+`
setpriv --reuid owner --regid owner --init-groups mkdir -p `+drillDir)
	good := m.prepareInto(t, "--app api", small)
	if got := m.latestIn(t, small); got != good {
		t.Fatalf("LATEST names %s, want %s", got, good)
	}
	used := func() string { return m.must(t, "df --output=used "+small+" | tail -1") }
	kept := func(what, listing, space string) {
		t.Helper()
		if got := m.latestIn(t, small); got != good {
			t.Errorf("after %s LATEST names %s, want %s", what, got, good)
		}
		if got := m.verify(t, small); got != good {
			t.Errorf("after %s the root verifies as %s, want %s", what, got, good)
		}
		if now := m.must(t, "ls -A "+small); listing != "" && now != listing {
			t.Errorf("after %s the root holds:\n%s\nbefore:\n%s", what, now, listing)
		}
		if space != "" && used() != space {
			t.Errorf("after %s %s KiB are used, before %s", what, used(), space)
		}
		if out, code := m.sh("pgrep -u owner -af /proc/self/fd/3"); code == 0 {
			t.Errorf("after %s hook processes still run:\n%s", what, out)
		}
		m.must(t, "! grep -rqsx partial "+small+"/[0-9]*")
	}

	// The disk fills while the hook writes; the hook itself succeeds, and
	// Hive's own writes are the ones that fail.
	listing, space := m.must(t, "ls -A "+small), used()
	m.must(t, "echo fill >"+drillDir+"/mode")
	out := m.backupCmd(t, "hive backup prepare --app api --output "+small+" --json", refused, `"outcome": "failed"`, "no space left on device")
	wantsNot(t, "a failed export", out, `"directory"`)
	kept("a full disk", listing, space)

	// Ctrl-C while the export is incomplete: the hook is stopped and the
	// unfinished generation removed.
	m.must(t, "echo hold >"+drillDir+"/mode")
	out = m.held(t, "kill -INT $pid")
	testkit.Wants(t, "an interrupted export", out, "exit=1", `"outcome": "interrupted"`, "cancelled")
	kept("Ctrl-C", listing, space)

	// A change of the configuration while the hook runs: the hook finishes,
	// the final check refuses to publish.
	out = m.held(t, "echo '# changed' >>"+configDir+"/zones/alpha/api/backup.sh; touch "+drillDir+"/go")
	testkit.Wants(t, "a change during a hook", out, "exit=1", `"outcome": "failed"`, "changed while the exports ran")
	kept("a change during a hook", listing, space)
	m.sendConfig(t)

	// A kill leaves the unfinished generation behind, but it is never
	// selected, and the next export publishes past it.
	out = m.held(t, "kill -KILL $pid")
	testkit.Wants(t, "a killed export", out, "exit=137")
	kept("a kill", "", "")
	staged := m.must(t, "ls -d "+small+"/.staging-*")
	t.Logf("a kill left %s:\n%s", staged, m.must(t, "find "+staged+" | sort"))
	m.backupCmd(t, "hive backup verify --input "+staged, refused)

	m.must(t, "rm -f "+drillDir+"/mode")
	next := m.prepareInto(t, "--app api", small)
	if next == good {
		t.Fatal("the export after the drills reused " + good)
	}
	if got := m.latestIn(t, small); got != next {
		t.Errorf("LATEST names %s after a good export, want %s", got, next)
	}
	if got := m.verify(t, small); got != next {
		t.Errorf("the root verifies as %s, want %s", got, next)
	}
	if got := m.verify(t, good); got != good {
		t.Errorf("the first generation verifies as %s", got)
	}
}

// held starts an export of api whose hook holds, runs action (with $pid,
// the hive command) once the hook has written part of its export, and
// returns the command's exit status and what it printed.
func (m *machine) held(t *testing.T, action string) string {
	t.Helper()
	out := m.must(t, `d=`+drillDir+`
rm -f $d/started $d/go
cd /
setpriv --reuid owner --regid owner --init-groups -- hive backup prepare --app api --output `+small+` --json </dev/null >$d/out 2>&1 &
pid=$!
for i in $(seq 300); do [ -e $d/started ] && break; sleep 0.1; done
if [ ! -e $d/started ]; then kill -KILL $pid; echo "the hook never started"; cat $d/out; exit 1; fi
test -s `+small+`/.staging-*/data/alpha/api/partial || { kill -KILL $pid; echo "no partial export"; exit 1; }
`+action+`
wait $pid
echo "exit=$?"
cat $d/out`)
	t.Logf("%s ->\n%s", action, out)
	return out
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
// JSON object that holds key, wherever the envelope has it.
func (m *machine) ownerJSON(t *testing.T, command string, want int, key string) json.RawMessage {
	t.Helper()
	out, code := m.sh(asOwner + "owner " + command + " 2>/dev/null")
	if code != want {
		t.Fatalf("%s exited %d, want %d:\n%s", command, code, want, out)
	}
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
			for _, child := range v {
				if found := find(child); found != nil {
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

// prepare exports a scope into backups, then returns the generation.
func (m *machine) prepare(t *testing.T, scope string) string {
	t.Helper()
	return m.prepareInto(t, scope, backups)
}

func (m *machine) prepareInto(t *testing.T, scope, root string) string {
	t.Helper()
	var r backup.Result
	if err := json.Unmarshal(m.ownerJSON(t, "hive backup prepare "+scope+" --output "+root+" --json", 0, "directory"), &r); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(r.Directory, root+"/") || r.Files < 2 || r.Bytes <= 0 {
		t.Fatalf("prepare %s: %+v", scope, r)
	}
	return r.Directory
}

// verify runs "hive backup verify" and returns the generation it verified.
func (m *machine) verify(t *testing.T, input string) string {
	t.Helper()
	var r backup.Result
	if err := json.Unmarshal(m.ownerJSON(t, "hive backup verify --input "+input+" --json", 0, "directory"), &r); err != nil {
		t.Fatal(err)
	}
	if r.Files < 2 {
		t.Errorf("verify %s: %+v", input, r)
	}
	return r.Directory
}

// latestDir is the generation that LATEST names, as a full path.
func (m *machine) latestDir(t *testing.T) string {
	t.Helper()
	return m.latestIn(t, backups)
}

func (m *machine) latestIn(t *testing.T, root string) string {
	t.Helper()
	return filepath.Join(root, filepath.Base(m.must(t, "cat "+root+"/LATEST")))
}

func (m *machine) latest(t *testing.T, dir string) {
	t.Helper()
	if got := m.latestDir(t); got != dir {
		t.Errorf("LATEST names %s, want %s", got, dir)
	}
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

func jobsOf(p backup.Plan) []string {
	var jobs []string
	for _, j := range p.Jobs {
		jobs = append(jobs, j.Zone+"/"+j.App)
	}
	slices.Sort(jobs)
	return jobs
}
