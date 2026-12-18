//go:build vm

package vm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/testkit"
	"github.com/Sheraff/hive/internal/zone"
)

const (
	// streamTools holds what the owner runs to receive a stream.
	streamTools = "/opt/hive-stream"
	// streamedTo is where the receiver rebuilds the generation. It makes
	// the folder itself.
	streamedTo = backups + "/streamed"
	// synthetic is extra cold data of alpha, many times a buffer of 1 MiB.
	synthetic = 16 << 20
	// fits leaves room for the rest of the archive in the 1 MiB queue.
	fits = 768 << 10
)

// TestBackupStream streams backups of TestBackup's machine, where alpha and
// then vault have cold data. A receiver that stalls, trickles or refuses the
// second zone must cost alpha one short interruption, and vault none. Then
// a real receiver stores a point with Restic and rebuilds it, and a fresh
// machine is restored from that.
//
//	HIVE_VM_STREAM_RESTIC=/absolute/path/to/restic \
//	  go test -tags vm -v -count=1 -timeout 60m -run '^TestBackupStream$' ./test/vm
func TestBackupStream(t *testing.T) {
	restic := os.Getenv("HIVE_VM_STREAM_RESTIC")
	if restic == "" {
		t.Skip("set HIVE_VM_STREAM_RESTIC to the absolute path of a Restic that runs on Debian 13")
	}
	if info, err := os.Stat(restic); !filepath.IsAbs(restic) || err != nil || !info.Mode().IsRegular() {
		t.Fatalf("HIVE_VM_STREAM_RESTIC=%s is not the absolute path of a program (%v)", restic, err)
	}
	s := &backupRun{host: t.TempDir()}
	chain(t,
		step{"a machine with its apps", installed},
		step{"zones of cold, files and disposable stores", s.fixture},
		step{"the receivers", func(t *testing.T, m *machine) { m.sendStreamTools(t, restic) }},
		step{"receivers that stall, trickle or refuse", streamFaults},
		step{"a streamed point, rebuilt and verified", s.streamed},
		step{"the streamed point on a fresh target, released", s.restoreOlder},
	)
}

func (m *machine) sendStreamTools(t *testing.T, restic string) {
	m.must(t, "install -d -m 755 "+streamTools+" && touch /run/hive-stream-guest")
	source := filepath.Join(filepath.Dir(m.script), "..", "recovery", "stream-capture")
	for name, file := range map[string]string{
		"guest.py":    filepath.Join(source, "guest.py"),
		"receiver.py": filepath.Join(source, "receiver.py"),
		"restic":      restic,
	} {
		if out, err := m.vm("push", file, streamTools+"/"+name).CombinedOutput(); err != nil {
			t.Fatalf("sending %s: %v\n%s", file, err, out)
		}
	}
	// The owner reads them, even from a private checkout.
	t.Log(m.must(t, "chmod 755 "+streamTools+"/*\n"+asOwner+"owner "+streamTools+"/restic version"))
}

// streamRun is what guest.py says of one streamed prepare of the whole host.
type streamRun struct {
	plan     backup.Plan
	approved string

	// Of a synthetic receiver: the frames it got, without the data, and how
	// many bytes of cold archives it read.
	Frames    []string   `json:"frames"`
	ColdBytes int64      `json:"coldBytes"`
	Hive      streamExit `json:"hive"`
	Receiver  streamExit `json:"receiver"`

	// doc is what Hive printed, timings its "timings".
	doc struct {
		Outcome    string          `json:"outcome"`
		Code       string          `json:"code"`
		Zone       string          `json:"zone"`
		PlanSHA256 string          `json:"planSHA256"`
		Timings    json.RawMessage `json:"timings"`
		Result     backup.Result   `json:"result"`
		Handoff    struct {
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
	timings backup.Timings
}

type streamExit struct {
	Status int    `json:"status"`
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
}

// stream plans the whole host and streams that plan to a receiver.
func (m *machine) stream(t *testing.T, mode string, bufferMiB int, flags string) streamRun {
	t.Helper()
	var r streamRun
	r.plan, r.approved = m.approvedPlan(t, "--all")
	command := fmt.Sprintf("python3 -I %s/guest.py %s --hive %s --plan %s --buffer-mib %d%s", streamTools, mode, hive, r.approved, bufferMiB, flags)
	script := "owner " + command
	if mode == "crash" {
		// Interrupt the service in this disposable guest only, once the
		// receiver has read cold bytes and the durable journal is present.
		script = `set -e
test -f /run/hive-stream-guest && test ! -e /home/owner/receiving || exit 1
` + script + ` &
driver=$!
for i in {1..1200}; do
    if test -f /home/owner/receiving; then
        test -s /var/lib/hive/capture.json
        systemctl kill -s KILL hive.service
        wait "$driver"
        exit
    fi
    kill -0 "$driver"
    sleep .05
done
exit 1`
	}
	out, code := m.sh(asOwner + script)
	if code != 0 {
		t.Fatalf("%s exited %d:\n%s", command, code, out)
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("%s: %v\n%s", command, err, out)
	}
	t.Logf("%s\nframes %q, %d cold bytes\nhive exited %d\n%s%s\nreceiver exited %d\n%s%s", command, r.Frames, r.ColdBytes,
		r.Hive.Status, r.Hive.Stdout, r.Hive.Stderr, r.Receiver.Status, r.Receiver.Stdout, r.Receiver.Stderr)
	if err := json.Unmarshal([]byte(r.Hive.Stdout), &r.doc); err != nil {
		t.Fatalf("%s: hive printed no JSON document: %v", mode, err)
	}
	if err := json.Unmarshal(r.doc.Timings, &r.timings); err != nil {
		t.Fatalf("%s: hive's timings: %v", mode, err)
	}
	return r
}

// interruptedOnly checks that each app of these zones was replaced since
// before and is up again, and that no other app was touched.
func (m *machine) interruptedOnly(t *testing.T, when string, before map[string]string, zones ...string) {
	t.Helper()
	after := m.startedAll(t)
	for _, app := range backupApps {
		zone, _, _ := strings.Cut(app, "/")
		if want := slices.Contains(zones, zone); (after[app] != before[app]) != want {
			t.Errorf("%s: %s was %s, is %s; interrupted should be %v", when, app, before[app], after[app], want)
		}
	}
	m.healthy(t, "alpha", "api", "web")
	m.healthy(t, "vault", "clerk", "ledger", "reckon", "tally")
	m.active(t, when, 0, "alpha/api", "alpha/web", "vault/clerk", "vault/ledger", "vault/reckon", "vault/tally")
	for _, port := range []int{20000, 20001} {
		m.answers(t, port)
	}
}

// A failure during or just after alpha must leave vault alone. A failure
// copying vault's owner folder must bring both zones back.
func streamFaults(t *testing.T, m *machine) {
	m.clearOfTick(t, 900)
	m.inApp(t, "alpha/api", fmt.Sprintf("yes api-synthetic | head -c %d >/data/synthetic", synthetic))
	for _, c := range []struct {
		mode, code, zone string
		last             string // the last frame but for data
	}{
		{"stall", "buffer_wait_exceeded", "alpha", "B alpha/volume/api-data"},
		{"trickle", "buffer_wait_exceeded", "alpha", "B alpha/volume/api-data"},
		{"resume", "receiver_failed", "vault", "Z alpha>vault"},
		{"disconnect", "receiver_failed", "alpha", "B alpha/volume/api-data"},
		{"refuse", "receiver_failed", "vault", "Z alpha>vault"},
	} {
		if c.mode == "refuse" {
			m.inApp(t, "alpha/api", fmt.Sprintf("[ $(wc -c </data/synthetic) = %d ] && head -c %d /dev/zero >/data/synthetic", synthetic, fits))
		}
		before := m.startedAll(t)
		r := m.stream(t, c.mode, 1, "")
		if r.Hive.Status == 0 || r.doc.Outcome != "failed" || r.doc.Code != c.code || r.doc.Zone != c.zone {
			t.Errorf("%s: hive exited %d with outcome %q, code %q, zone %q; want failed, %s, %s", c.mode, r.Hive.Status, r.doc.Outcome, r.doc.Code, r.doc.Zone, c.code, c.zone)
		}
		if !slices.Contains(r.Frames, "L >alpha") || r.Frames[len(r.Frames)-1] != c.last {
			t.Errorf("%s: the frames are %q, want alpha allowed and %q last", c.mode, r.Frames, c.last)
		}
		// A zone is in the timings once its stop was asked for.
		if len(r.timings.Zones) != 1 {
			t.Fatalf("%s: the timings name %d zones, want alpha alone: %s", c.mode, len(r.timings.Zones), r.doc.Timings)
		}
		z := r.timings.Zones[0]
		if z.Zone != "alpha" || z.Stop != "confirmed" || z.Restart != "confirmed" {
			t.Errorf("%s: the interruption is %+v, want alpha stopped and restarted, both confirmed", c.mode, z)
		}
		switch c.mode {
		case "resume", "disconnect":
			// Both readers paused with the queue full. Only one resumed
			// and took the complete archive before refusing the next zone.
			if z.PeakBufferedBytes != 1<<20 || z.BufferWaitMS <= 0 || z.BufferWaitMS >= 5000 {
				t.Errorf("%s: expected a full buffer and time left after the pause: %+v", c.mode, z)
			}
			if c.mode == "resume" && (r.ColdBytes <= synthetic || r.ColdBytes != z.CopyBytes) {
				t.Errorf("resume: receiver read %d bytes, copy was %d", r.ColdBytes, z.CopyBytes)
			}
		case "refuse":
			// The receiver waited seven seconds before reading the first
			// cold data, then refused the next zone after alpha recovered.
			if z.BufferWaitMS != 0 || z.CopyMS >= 5000 || r.ColdBytes <= fits || r.ColdBytes != z.CopyBytes {
				t.Errorf("refuse: alpha sent %d bytes and should have restarted without waiting for space: %+v", r.ColdBytes, z)
			}
		default:
			// Well before the 90 seconds of a stalled receiver, too.
			if z.BufferWaitMS < 5000 || z.CopyMS >= 20000 {
				t.Errorf("%s: alpha waited %d ms in a copy of %d ms, want the copy abandoned soon after 5000 ms of waiting", c.mode, z.BufferWaitMS, z.CopyMS)
			}
		}
		// Only a limit on the sum of the waits stops a receiver that keeps
		// freeing space.
		if c.mode == "trickle" && r.ColdBytes <= 2<<20 {
			t.Errorf("trickle: the receiver read only %d bytes: it stalled", r.ColdBytes)
		}
		m.interruptedOnly(t, c.mode, before, "alpha")
		m.must(t, `test -z "$(ls -A `+backups+`)"`)
		if t.Failed() {
			return
		}
	}
	// With the service gone there is no final report. Its replacement
	// must recover the journal before anyone asks Hive to do more work.
	m.inApp(t, "alpha/api", fmt.Sprintf("head -c %d /dev/zero >/data/synthetic", synthetic))
	before := m.startedAll(t)
	r := m.stream(t, "crash", 1, "")
	if r.Hive.Status != 1 || r.doc.Outcome != "failed" || r.timings.Zones != nil ||
		r.ColdBytes == 0 || slices.Contains(r.Frames, "M") || r.doc.Handoff.Generation != "" {
		t.Fatalf("unexpected result after losing the service: %s", r.Hive.Stdout)
	}
	m.settled(t, "service crash during streaming", 120*time.Second, "alpha", "api", "web")
	m.interruptedOnly(t, "service crash", before, "alpha")
	m.must(t, "test ! -e /var/lib/hive/capture.json")
	m.inApp(t, "alpha/api", fmt.Sprintf("[ $(wc -c </data/synthetic) = %d ] && rm /data/synthetic", synthetic))

	// No bytes of an owner folder pass through the service. Its own
	// producer stall timer cannot rescue this copy.
	m.must(t, asOwner+"owner sh -ec 'head -c 16777216 /dev/zero >"+docs+"/synthetic'")
	before = m.startedAll(t)
	r = m.stream(t, "owner", 1, "")
	if r.Hive.Status != 1 || r.doc.Code != "buffer_wait_exceeded" || r.doc.Zone != "vault" ||
		len(r.timings.Zones) != 2 || len(r.Frames) == 0 || r.Frames[len(r.Frames)-1] != "B vault/shared/docs" {
		t.Fatalf("the owner folder did not hit the limit: %s", r.Hive.Stdout)
	}
	for i, z := range r.timings.Zones {
		if z.Stop != "confirmed" || z.Restart != "confirmed" || (z.BufferWaitMS >= 5000) != (i == 1) || z.CopyMS >= 20000 {
			t.Errorf("owner stall: unexpected interruption %+v", z)
		}
	}
	m.interruptedOnly(t, "owner stall", before, "alpha", "vault")
	m.must(t, asOwner+"owner rm "+docs+"/synthetic")
	m.must(t, "test -z \"$(ls -A "+backups+")\"")
	testkit.Wants(t, "hive check", m.must(t, asOwner+"owner hive check"), "checks, all hold")
}

// streamed makes point a of restoreOlder from a stream. Point b, the other
// generation that the restore must tell apart, is a small ordinary one.
func (s *backupRun) streamed(t *testing.T, m *machine) {
	m.clearOfTick(t, 600)
	s.trees, s.images = map[string]string{}, map[string]string{}
	for _, v := range restoredVolumes {
		s.trees[v[0]+"/"+v[1]] = m.volumeTree(t, v[0], v[1])
	}
	s.docsTree = m.folderTree(t, docs)
	for _, app := range backupApps {
		zone, name, _ := strings.Cut(app, "/")
		s.images[app] = m.runningImage(t, zone, name)
	}
	before := m.startedAll(t)
	const bufferMiB = 4
	// With enough guest memory, force a retry of the shared image after
	// its stream has opened. Restic must receive one complete archive.
	mb, _ := strconv.Atoi(os.Getenv("HIVE_VM_MEMORY_MB"))
	const alphaUID = 2000
	if mb >= 4096 {
		m.changeScratchSize(t, alphaUID, 1)
	}
	run := m.stream(t, "real", bufferMiB, " --receiver "+streamTools+"/receiver.py --restic "+streamTools+"/restic --output "+streamedTo+" --config "+configDir)
	if mb >= 4096 {
		m.changeScratchSize(t, alphaUID, zone.ImageScratchBytes>>20)
		if !slices.Contains(run.timings.DiskImages, backup.DiskImage{ImageID: s.images["alpha/api"], Reason: "full"}) {
			t.Errorf("expected a retry for the shared image, got %+v", run.timings.DiskImages)
		}
	}
	if run.Hive.Status != 0 || run.Receiver.Status != 0 {
		t.Fatalf("hive exited %d, the receiver %d", run.Hive.Status, run.Receiver.Status)
	}
	m.interruptedOnly(t, "after the stream", before, "alpha", "vault")
	m.ordered(t, "vault", "tally", "reckon")
	m.pinnedRuns(t, "after the stream", s.images["vault/clerk"])

	// The same document as for a folder, without the folder.
	r, h := run.doc.Result, run.doc.Handoff
	var stored struct {
		OK             bool   `json:"ok"`
		Outcome        string `json:"outcome"`
		Generation     string `json:"generation"`
		PlanSHA256     string `json:"planSHA256"`
		ManifestSHA256 string `json:"manifestSHA256"`
	}
	if err := json.Unmarshal([]byte(run.Receiver.Stdout), &stored); err != nil || !stored.OK || stored.Outcome != "verified" ||
		stored.PlanSHA256 != run.approved || stored.Generation != r.Generation || stored.ManifestSHA256 != r.ManifestSHA256 {
		t.Fatalf("receiver and sender disagree: %s", run.Receiver.Stdout)
	}
	if run.doc.Outcome != "streamed" || run.doc.PlanSHA256 != run.approved || r.Directory != "" || r.Generation == "" {
		t.Fatalf("the stream: outcome %q of plan %s, %+v", run.doc.Outcome, run.doc.PlanSHA256, r)
	}
	if h.Directory != "" || h.Generation != r.Generation || h.ManifestSHA256 != r.ManifestSHA256 || h.ConfigSHA256 != r.ConfigSHA256 || len(h.External) != len(r.External) {
		t.Errorf("the handoff %+v is not the result %+v", h, r)
	}
	for i, in := range h.External {
		planned := slices.ContainsFunc(wantStores, func(st backup.Store) bool { return st.External && st.ID == in.ID && st.Path == in.Path })
		if !planned || i >= len(r.External) || in.ID != r.External[i] {
			t.Errorf("the handoff's external input %+v is not one of the plan", in)
		}
	}
	checkTimings(t, "--all, streamed", run.doc.Timings, run.plan, r)
	for _, z := range run.timings.Zones {
		if z.BufferWaitMS >= 5000 || z.PeakBufferedBytes <= 0 || z.PeakBufferedBytes > bufferMiB<<20 {
			t.Errorf("zone %s waited %d ms, with at most %d bytes in a buffer of %d MiB", z.Zone, z.BufferWaitMS, z.PeakBufferedBytes, bufferMiB)
		}
	}

	// What the receiver rebuilt is that generation, as an ordinary folder.
	s.a = r
	s.a.Directory = streamedTo + "/" + r.Generation
	s.checkPoint(t, m, s.a)
	if folder := m.verify(t, s.a.Directory); !reflect.DeepEqual(folder, s.a) {
		t.Errorf("the rebuilt folder verifies as %+v, want %+v", folder, s.a)
	}
	s.b = m.prepareInto(t, "--app shelf", "/home/owner/ordinary", "")

	m.fetch(t, "tar -C "+configDir+" -cf - .", filepath.Join(s.host, "config-a.tar"))
	m.fetch(t, "tar -C /home/owner -cf - Inbox", filepath.Join(s.host, "inbox.tar"))
	for name, point := range map[string]backup.Result{"a.tar": s.a, "b.tar": s.b} {
		m.fetch(t, "tar -C "+filepath.Dir(point.Directory)+" -cf - "+filepath.Base(point.Directory), filepath.Join(s.host, name))
	}
	testkit.Wants(t, "hive check", m.must(t, asOwner+"owner hive check"), "checks, all hold")
}
