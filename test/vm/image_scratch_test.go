//go:build vm

package vm

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/imagearchive"
	"github.com/Sheraff/hive/internal/inzone"
	"github.com/Sheraff/hive/internal/zone"
)

// TestImageScratch backs up a small OCI image and two large images, one
// OCI and one Docker. Shrinking the private tmpfs forces a retry on disk
// for only the large images. Every generation must verify offline, with
// all apps still running and no temporary files left behind.
//
// The scratch needs a zone and a machine with 2 GiB to spare, so a guest of
// the default 2 GiB is too small:
//
//	HIVE_VM_MEMORY_MB=4096 go test -tags vm -v -count=1 -timeout 30m -run '^TestImageScratch$' ./test/vm
func TestImageScratch(t *testing.T) {
	if mb, _ := strconv.Atoi(os.Getenv("HIVE_VM_MEMORY_MB")); mb < scratchGuestMB {
		t.Skipf("the RAM scratch needs a guest of at least %d MiB: set HIVE_VM_MEMORY_MB=4096", scratchGuestMB)
	}
	s := &scratchRun{}
	chain(t,
		step{"a machine with its apps", installed},
		step{"a zone with OCI and Docker images", s.setUp},
		step{"all images saved in RAM", s.inRAM},
		step{"only the large images need a disk retry", s.full},
		step{"the scratch at its size again", s.restored},
		step{"low headroom or an unsafe mount selects disk before saving", s.diskOnly},
	)
}

const (
	scratchGuestMB = 3072
	// Both large images include this much random data.
	scratchBlob = 64 << 20
	scratchOut  = "/home/owner/scratch-backups"
	// scratchWatchFile is where scratchWatchScript writes, in the guest.
	scratchWatchFile = "/root/scratch-watch"
	scratchScope     = "--zone scratch"
	// The zone publishes in the block of user ID 2005.
	scratchPort = 20500
	// scratchSavePattern matches the command line of Podman's save, and not the
	// systemd-run that carries it.
	scratchSavePattern = `'^(/usr/bin/)?podman image save '`
)

type scratchRun struct {
	uid                  int
	small, large, docker string
	// vartmp is what the user manager's private /var/tmp held before the
	// first capture: Podman's temporary path when it saves on the disk.
	vartmp string
}

// setUp builds the images in a zone of their own, from the busybox that its
// first app pulled, and then runs one app of each and no other.
func (s *scratchRun) setUp(t *testing.T, m *machine) {
	m.put(t, "zones/scratch/base/base.container", appFile{name: "base", port: scratchPort}.text())
	m.sendConfig(t)
	m.applyOK(t)
	m.healthy(t, "scratch", "base")
	var err error
	if s.uid, err = strconv.Atoi(m.must(t, "id -u hive-scratch")); err != nil {
		t.Fatal(err)
	}

	// The installed drop-in mounts the scratch with exactly hive's line, in
	// the user manager's namespace only.
	m.must(t, fmt.Sprintf("grep -Fqx '%s' %s", zone.ImageScratchSetting(s.uid), zone.DropIn(s.uid)))
	s.mounted(t, m, "1572864k")
	m.must(t, "! findmnt -n --mountpoint "+zone.ImageScratchPath(s.uid))

	build := func(tag, format, context, file string) string {
		t.Helper()
		m.must(t, `in-zone scratch podman build --pull=never --format `+format+` -q -t `+tag+` `+context+` <<'FILE' >/dev/null
`+file+`
FILE`)
		got := strings.Fields(m.must(t, "in-zone scratch podman image inspect --format '{{.Id}} {{.ManifestType}} {{len .RootFS.Layers}}' "+tag))
		if format == "docker" {
			if len(got) != 3 || got[1] != imagearchive.DockerManifest || got[2] == "1" {
				t.Fatalf("%s is %q, want a multi-layer Docker image", tag, got)
			}
		} else if len(got) != 3 || got[1] != imagearchive.OCIManifest || got[2] != "1" {
			t.Fatalf("%s is %q, want a one-layer OCI image", tag, got)
		}
		return got[0]
	}
	s.small = build("localhost/scratch-small:one", "oci --squash-all", "-", "FROM "+busybox+"\nLABEL hive.test=scratch-small")
	// The build reads its context in the zone's home, the only one it sees.
	context := "/var/lib/hive/zones/scratch/scratch-build"
	m.must(t, fmt.Sprintf(`set -e
install -d -m 700 -o hive-scratch -g hive-scratch %[1]s
head -c %[2]d /dev/urandom >%[1]s/blob
printf 'FROM %[3]s\nCOPY blob /blob\n' >%[1]s/Containerfile
chown hive-scratch:hive-scratch %[1]s/blob %[1]s/Containerfile`, context, scratchBlob, busybox))
	s.large = build("localhost/scratch-large:one", "oci --squash-all", "-f "+context+"/Containerfile "+context, "")
	s.docker = build("localhost/scratch-docker:one", "docker", "-f "+context+"/Containerfile "+context, "")
	m.must(t, "rm -r "+context)

	m.drop(t, "zones/scratch/base")
	for i, app := range []struct{ name, id string }{{"small", s.small}, {"large", s.large}, {"docker", s.docker}} {
		m.put(t, "zones/scratch/"+app.name+"/"+app.name+".container",
			appFile{name: app.name, port: scratchPort + 1 + i, image: app.id, extra: "Pull=never\n"}.text())
	}
	m.sendConfig(t)
	m.applyOK(t)
	m.healthy(t, "scratch", "docker", "large", "small")
	m.must(t, "setpriv --reuid owner --regid owner --init-groups mkdir -m 700 "+scratchOut)
	if p := m.backupPlan(t, "hive backup plan "+scratchScope+" --json", 0); len(p.Stops) != 0 || len(p.Problems) != 0 {
		t.Fatalf("the plan of the zone stops %+v, problems %q", p.Stops, p.Problems)
	}
	s.vartmp = s.leftAfterSave(t, m)
}

// inRAM: all saves in the scratch, each in a folder of its own and under
// its own memory cap, without swap.
func (s *scratchRun) inRAM(t *testing.T, m *machine) {
	m.clearOfTick(t, 300)
	if need := inzone.ImageScratchMemoryMax + 256<<20; s.available(t, m) < need {
		t.Fatalf("the guest has less than %d bytes available, which the RAM scratch needs: give it more memory (HIVE_VM_MEMORY_MB)", need)
	}
	timings, watched := s.capture(t, m)
	if len(timings.DiskImages) != 0 {
		t.Fatalf("saves went through the disk: %+v (\"memory\": the guest or the zone lacks memory)", timings.DiskImages)
	}
	s.inScratch(t, watched, s.large, true)
	s.inScratch(t, watched, s.docker, true)
	s.inScratch(t, watched, s.small, false)
	if watched.peak < scratchBlob {
		t.Errorf("the scratch held at most %d bytes, less than the large image's layer", watched.peak)
	}
}

// changeScratchSize affects just one guest user manager's private tmpfs.
func (m *machine) changeScratchSize(t *testing.T, uid int, mib int64) {
	t.Helper()
	m.must(t, fmt.Sprintf("nsenter -t $(systemctl show -p MainPID --value %s) -m mount -o remount,size=%dM %s",
		zone.Manager(uid), mib, zone.ImageScratchPath(uid)))
}

// Each large save fills the scratch before it offers a byte, then runs
// again on disk. The small image in the same capture still fits in RAM.
func (s *scratchRun) full(t *testing.T, m *machine) {
	m.clearOfTick(t, 300)
	m.changeScratchSize(t, s.uid, 32)
	s.mounted(t, m, "32768k")
	since := m.must(t, "date +%s")
	timings, watched := s.capture(t, m)
	want := diskUses("full", s.large, s.docker)
	if !slices.Equal(timings.DiskImages, want) {
		t.Errorf("the timings name %+v on the disk, want %+v", timings.DiskImages, want)
	}
	s.inScratch(t, watched, s.small, false)
	for _, id := range []string{s.large, s.docker} {
		if !slices.ContainsFunc(watched.saves, func(a scratchSave) bool { return a.image == id && a.tmpdir == "-" }) {
			t.Errorf("no save of %.12s was seen without the scratch: %+v", id, watched.saves)
		}
	}
	for _, a := range watched.saves {
		if a.image == s.small && a.tmpdir == "-" {
			t.Errorf("the small image was saved on the disk too: %+v", a)
		}
	}
	journal := m.must(t, "journalctl -u hive.service --since=@"+since+" --no-pager -o cat | grep -F 'using disk for temporary files' || true")
	if strings.Count(journal, "(full)") != 2 || !strings.Contains(journal, s.large[:12]) || !strings.Contains(journal, s.docker[:12]) {
		t.Errorf("the service's journal says of saves through the disk:\n%s", journal)
	}
}

// Once the scratch is back at its normal size, all images use RAM again.
func (s *scratchRun) restored(t *testing.T, m *machine) {
	m.clearOfTick(t, 300)
	m.changeScratchSize(t, s.uid, zone.ImageScratchBytes>>20)
	s.mounted(t, m, "1572864k")
	since := m.must(t, "date +%s")
	s.inRAM(t, m)
	if out := m.must(t, "journalctl -u hive.service --since=@"+since+" --no-pager -o cat | grep -F 'using disk for temporary files' || true"); out != "" {
		t.Errorf("the service says:\n%s", out)
	}
}

func diskUses(reason string, ids ...string) []backup.DiskImage {
	slices.Sort(ids)
	var uses []backup.DiskImage
	for _, id := range ids {
		uses = append(uses, backup.DiskImage{ImageID: id, Reason: reason})
	}
	return uses
}

// Exercise the two cases where Podman should skip the RAM path altogether.
// Change only the disposable zone's limits and its private mount namespace.
func (s *scratchRun) diskOnly(t *testing.T, m *machine) {
	m.clearOfTick(t, 300)
	check := func(reason string) {
		t.Helper()
		timings, watch := s.capture(t, m)
		want := diskUses(reason, s.large, s.small, s.docker)
		if !slices.Equal(timings.DiskImages, want) || watch.peak != 0 {
			t.Errorf("want %v and no temporary files in RAM, got %v and %d bytes", want, timings.DiskImages, watch.peak)
		}
	}
	manager := zone.Manager(s.uid)
	m.must(t, "systemctl set-property --runtime "+manager+" MemoryMax=2G")
	check("memory")
	m.must(t, "systemctl set-property --runtime "+manager+" MemoryMax=4G")

	// Keep the installed configuration, but hide the private mount under
	// a tmpfs with swap allowed. Inspecting the file alone would miss this.
	ns := "nsenter -m -t $(systemctl show -p MainPID --value " + manager + ") "
	dir := zone.ImageScratchPath(s.uid)
	m.must(t, ns+fmt.Sprintf("mount -t tmpfs -o size=256M,uid=%d,gid=%d,mode=0700,nosuid,nodev,noexec tmpfs %s", s.uid, s.uid, dir))
	check("unavailable")
	m.must(t, ns+"umount "+dir)
}

// mounted checks the scratch as the user manager sees it: a tmpfs of that
// size, the zone user's alone, nothing in it runs, never in swap.
func (s *scratchRun) mounted(t *testing.T, m *machine, size string) {
	t.Helper()
	got := m.must(t, fmt.Sprintf("nsenter -t $(systemctl show -p MainPID --value %s) -m findmnt -n -o FSTYPE,OPTIONS --mountpoint %s",
		zone.Manager(s.uid), zone.ImageScratchPath(s.uid)))
	fstype, options, _ := strings.Cut(got, " ")
	have := strings.Split(strings.TrimSpace(options), ",")
	for _, want := range []string{"rw", "nosuid", "nodev", "noexec", "size=" + size, "mode=700",
		"uid=" + strconv.Itoa(s.uid), "gid=" + strconv.Itoa(s.uid), "noswap"} {
		if !slices.Contains(have, want) {
			t.Errorf("the scratch is mounted %q, without %s", got, want)
		}
	}
	if fstype != "tmpfs" {
		t.Errorf("the scratch is mounted %q", got)
	}
}

// available is MemAvailable of the guest, in bytes.
func (s *scratchRun) available(t *testing.T, m *machine) int64 {
	t.Helper()
	kib, err := strconv.ParseInt(m.must(t, "awk '$1 == \"MemAvailable:\" {print $2}' /proc/meminfo"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return kib << 10
}

// capture prepares a generation of the zone, while scratchWatchScript
// looks on, and checks that it holds all three images and verifies offline,
// that no app was interrupted and that nothing of the saves is left.
func (s *scratchRun) capture(t *testing.T, m *machine) (backup.Timings, scratchWatched) {
	t.Helper()
	starts := func() string {
		return m.started(t, "scratch", "small") + m.started(t, "scratch", "large") + m.started(t, "scratch", "docker") + m.started(t, "alpha", "api")
	}
	started := starts()
	planned := m.backupPlan(t, "hive backup plan "+scratchScope+" --json", 0)
	command := "hive backup prepare " + scratchScope + " --output " + scratchOut + " --json"
	s.watch(t, m)
	out, code := m.sh(asOwner + "owner " + command + " 2>/dev/null")
	watched := s.watched(t, m)
	t.Logf("%s -> %d\n%s\nwatched: %+v", command, code, out, watched)
	if code != 0 {
		t.Fatalf("%s exited %d", command, code)
	}
	var doc struct {
		Outcome string          `json:"outcome"`
		Stops   []backup.Stop   `json:"stops"`
		Timings json.RawMessage `json:"timings"`
		Result  backup.Result   `json:"result"`
	}
	if err := json.Unmarshal(jsonWith(t, command, out, "handoff"), &doc); err != nil {
		t.Fatal(err)
	}
	r := doc.Result
	if doc.Outcome != "prepared" || len(doc.Stops) != 0 || !strings.HasPrefix(r.Directory, scratchOut+"/") {
		t.Fatalf("prepare %s: %s, stops %+v, %+v", scratchScope, doc.Outcome, doc.Stops, r)
	}
	checkTimings(t, scratchScope, doc.Timings, planned, r)
	var timings backup.Timings
	if err := json.Unmarshal(doc.Timings, &timings); err != nil {
		t.Fatal(err)
	}
	var images []string
	for _, a := range r.Artifacts {
		if id, ok := strings.CutPrefix(a.ID, backup.ImageKey("")); ok {
			images = append(images, id)
			if (id == s.large || id == s.docker) && a.Size < scratchBlob {
				t.Errorf("the archive of the large image has %d bytes", a.Size)
			}
		}
	}
	if want := []string{s.large, s.small, s.docker}; !slices.Equal(slices.Sorted(slices.Values(images)), slices.Sorted(slices.Values(want))) {
		t.Errorf("the generation holds the images %q, want %q", images, want)
	}
	if v := m.verify(t, r.Directory); v.ManifestSHA256 != r.ManifestSHA256 || v.Generation != r.Generation {
		t.Errorf("%s verifies as %+v, want %+v", r.Directory, v, r)
	}
	if now := starts(); now != started {
		t.Errorf("the capture restarted an app: %s, then %s", started, now)
	}
	m.healthy(t, "scratch", "docker", "large", "small")
	if left := s.leftAfterSave(t, m); s.vartmp != "" && left != s.vartmp {
		t.Errorf("the zone's /var/tmp held:\n%s\nand holds:\n%s", s.vartmp, left)
	}
	return timings, watched
}

// leftAfterSave checks that no save runs and that the scratch is empty, and
// returns what the user manager's /var/tmp holds. It prints a line at
// least, so that an empty /var/tmp is not taken for "not yet known".
func (s *scratchRun) leftAfterSave(t *testing.T, m *machine) string {
	t.Helper()
	return m.must(t, fmt.Sprintf(`set -e
root=/proc/$(systemctl show -p MainPID --value %s)/root
dir=$root%s
if pgrep -u %d -af %s; then echo "a save still runs"; exit 1; fi
if [ -n "$(ls -A $dir)" ]; then echo "the scratch holds:"; ls -lA $dir; exit 1; fi
read -r total free < <(stat -f -c '%%b %%f' $dir)
if [ "$total" != "$free" ]; then echo "the scratch has $((total - free)) blocks in use"; exit 1; fi
echo "/var/tmp:"
ls -A $root/var/tmp`, zone.Manager(s.uid), zone.ImageScratchPath(s.uid), s.uid, scratchSavePattern))
}

// scratchWatchScript runs in the guest while a capture runs. It samples the
// space in use in the zone's scratch, through the user manager's own view
// of the machine, and writes the largest. For each save that Podman runs,
// one line: the image, the unit, its memory and swap caps, its TMPDIR, and
// the mode and owner of that folder.
const scratchWatchScript = `uid=$1 out=$2
mgr=$(systemctl show -p MainPID --value user@$uid.service)
dir=/proc/$mgr/root/run/user/$uid/hive-image
peak=0 seen=' '
: >$out.ready
while [ ! -e $out.stop ]; do
	read -r total free size < <(stat -f -c '%b %f %S' $dir)
	used=$(( (total - free) * size ))
	(( used > peak )) && peak=$used
	for pid in $(pgrep -u $uid -f ` + scratchSavePattern + `); do
		[[ $seen == *" $pid "* ]] && continue
		seen+="$pid "
		cg=$(sed -n 's/^0:://p' /proc/$pid/cgroup 2>/dev/null)
		tmp=$(tr '\0' '\n' </proc/$pid/environ 2>/dev/null | sed -n 's/^TMPDIR=//p')
		id=$(tr '\0' '\n' </proc/$pid/cmdline 2>/dev/null | grep -E '^[0-9a-f]{64}$' | head -n 1)
		max=$(cat /sys/fs/cgroup$cg/memory.max 2>/dev/null)
		swap=$(cat /sys/fs/cgroup$cg/memory.swap.max 2>/dev/null)
		mode=
		[ -n "$tmp" ] && mode=$(stat -c '%a:%u' /proc/$mgr/root$tmp 2>/dev/null)
		unit=${cg##*/}
		echo "save ${id:--} ${unit:--} ${max:--} ${swap:--} ${tmp:--} ${mode:--}" >>$out
	done
	sleep 0.005
done
echo "peak $peak" >>$out
`

// scratchSave is one save that scratchWatchScript saw; "-" is what it could not
// read.
type scratchSave struct {
	image, unit, memoryMax, swapMax, tmpdir, folder string
}

type scratchWatched struct {
	saves []scratchSave
	peak  int64
}

func (s *scratchRun) watch(t *testing.T, m *machine) {
	t.Helper()
	w := scratchWatchFile
	m.must(t, `rm -f `+w+` `+w+`.ready `+w+`.stop
setsid -f bash -c `+carried(scratchWatchScript)+` watch `+strconv.Itoa(s.uid)+` `+w+` </dev/null >/dev/null 2>&1
for i in $(seq 200); do [ -e `+w+`.ready ] && exit 0; sleep .05; done
exit 1`)
}

func (s *scratchRun) watched(t *testing.T, m *machine) scratchWatched {
	t.Helper()
	w := scratchWatchFile
	out := m.must(t, `touch `+w+`.stop
for i in $(seq 200); do grep -q '^peak ' `+w+` && break; sleep .05; done
cat `+w)
	var got scratchWatched
	units := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) == 2 && f[0] == "peak":
			got.peak, _ = strconv.ParseInt(f[1], 10, 64)
		case len(f) == 7 && f[0] == "save":
			// A process of Podman's own, in the same unit, is the same save.
			if !units[f[2]] {
				units[f[2]] = true
				got.saves = append(got.saves, scratchSave{f[1], f[2], f[3], f[4], f[5], f[6]})
			}
		default:
			t.Fatalf("scratchWatchScript wrote %q:\n%s", line, out)
		}
	}
	if !strings.Contains(out, "peak ") {
		t.Fatalf("scratchWatchScript did not end:\n%s", out)
	}
	return got
}

// inScratch checks each save of the image that was seen: in a folder of
// the scratch of its own, which is its TMPDIR, and under the memory cap of
// a save in RAM, without swap. The large image takes long enough that its
// save must have been seen.
func (s *scratchRun) inScratch(t *testing.T, w scratchWatched, image string, mustSee bool) {
	t.Helper()
	seen := false
	for _, a := range w.saves {
		if a.image != image {
			continue
		}
		seen = true
		unit, ok := strings.CutSuffix(a.unit, ".service")
		if !ok || !strings.HasPrefix(unit, "hive-call-") || a.tmpdir != zone.ImageScratchPath(s.uid)+"/"+unit ||
			a.folder != "700:"+strconv.Itoa(s.uid) || a.memoryMax != strconv.FormatInt(inzone.ImageScratchMemoryMax, 10) || a.swapMax != "0" {
			t.Errorf("a save of %.12s ran as %+v", image, a)
		}
	}
	if mustSee && !seen {
		t.Errorf("no save of %.12s was seen: %+v", image, w.saves)
	}
}
