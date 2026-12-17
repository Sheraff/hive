package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sheraff/hive/internal/capped"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/proxy"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/zone"
)

// How long one question to a zone may take.
const askTimeout = 30 * time.Second

// separator is the line between the answers of a script that asks a zone
// several things at once. Neither systemd nor Podman prints such a line:
// in JSON a line break inside a text is written "\n".
const separator = "----hive----"

// Read the unit and container snapshots even when the caller has no
// use for resource counters. Preserve the final separator in both modes.
// The script's exit status says which of the two failed: 1 for the units,
// 2 for the containers, 3 for both. The counters never change it.
const stateScript = `failed=0
systemctl --user show --timestamp=unix --property=` + look.UnitProperties + ` -- "$@" || failed=1
echo ` + separator + `
podman ps --all --format json || failed=$((failed + 2))
echo ` + separator + `
`

// statusScript asks a zone everything "hive status" shows, in one run: a
// zone is entered once per look, not once per question. Its arguments are
// the pause between the two measurements, then the units to ask about.
// Nothing of a caller is ever part of the script's text.
//
// Podman's own percentage for a container is an average since the
// container started. hive wants what the app uses now, so it measures
// twice and takes the difference.
const statusScript = `pause=$1; shift
measure() { podman stats --no-stream --format '` + look.StatsFormat + `' 2>/dev/null; echo ` + separator + `; }
[ "$pause" = 0 ] || measure
` + stateScript + `[ "$pause" = 0 ] || sleep "$pause"
measure
exit "$failed"`

// Inspect only the immutable IDs from the same ps sample. A replacement
// must never inherit the old health. A stopped app can lack either ID.
const inspectScript = `[ -n "$2" ] && podman inspect --type container --format json -- "$2" 2>/dev/null || echo '[]'
echo ` + separator + `
[ -n "$3" ] && podman image inspect --format json -- "$3" 2>/dev/null || echo '[]'
echo ` + separator

const detailScript = inspectScript + `
journalctl --user --no-pager --quiet -o json --output-fields=` + look.JournalFields + ` -n 10 -u "$1.service"`

// statusCommand is the command that runs statusScript.
func statusCommand(pause string, units []string) []string {
	script := statusScript
	if pause == "none" {
		script = "shift\n" + stateScript + `exit "$failed"`
	}
	return append([]string{"sh", "-c", script, "hive-status", pause}, units...)
}

func detailCommand(app, containerID, imageID string, recent bool) []string {
	script := inspectScript
	if recent {
		script = detailScript
	}
	return []string{"sh", "-c", script, "hive-detail", app, containerID, imageID}
}

// What the service keeps of one answer of a zone (askFor). The longest
// answers are the ones of the status scripts: a few thousand bytes for each
// container of the zone.
const (
	askLimit    = 1 << 20
	askErrLimit = 64 << 10
)

// errTooMuch says that a zone printed more than the service reads.
var errTooMuch = fmt.Errorf("the zone printed more than hive reads of an answer (%d bytes), and its command was stopped there", askLimit)

// ask runs a command in a zone and returns what it printed, as far as the
// service reads (askFor).
func (s *Server) ask(ctx context.Context, uid int, silent bool, command ...string) (stdout, stderr string, status int, err error) {
	return s.askFor(ctx, askTimeout, uid, silent, command...)
}

// askFor runs a command in a zone, for a time at most, and returns what it
// printed. A zone decides how much its commands print, and the service is
// root and has no limit of memory: it keeps askLimit bytes of the output
// and askErrLimit bytes of the error output. A command that prints more
// output than that is stopped there, and the answer is an error
// (errTooMuch); error output beyond its limit is dropped.
func (s *Server) askFor(ctx context.Context, most time.Duration, uid int, silent bool, command ...string) (stdout, stderr string, status int, err error) {
	ctx, cancel := context.WithTimeout(ctx, most)
	defer cancel()
	out, errOut := &capped.Writer{Left: askLimit, Over: cancel}, &capped.Writer{Left: askErrLimit}
	status, err = s.Machine.InZone(ctx, uid, Run{Command: command, Stdout: out, Stderr: errOut, Silent: silent})
	if out.Cut() {
		return "", errOut.String(), -1, errTooMuch
	}
	return out.String(), errOut.String(), status, err
}

// looker makes the status picture, again and again when it is watched. It
// keeps the last measurement of each zone, so that the next look can say
// what each app used since.
type looker struct {
	s        *Server
	diagnose bool   // include installed apps outside the config
	zoneName string // limit every sample to this zone
	// A readiness check needs no stats calls or sampling delay.
	unmeasured  bool
	skipJournal bool // wait and diagnose use the inspections alone
	// The zones are asked at the same time, so last has a lock.
	mu   sync.Mutex
	last map[string]map[string]look.Sample
}

// lastOf is the measurement the look before made of a zone, nil if none.
func (l *looker) lastOf(zone string) map[string]look.Sample {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.last[zone]
}

// keep keeps a zone's measurement for the next look.
func (l *looker) keep(zone string, samples map[string]look.Sample) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last = map[string]map[string]look.Sample{}
	}
	l.last[zone] = samples
}

// look asks the selected zones and builds the picture.
func (l *looker) look(ctx context.Context, appName string) (look.Status, error) {
	m, err := l.snapshot(appName)
	if err != nil {
		return look.Status{}, err
	}
	return l.lookAt(ctx, m, appName)
}

// lookAt measures the running apps against one snapshot of the config.
func (l *looker) lookAt(ctx context.Context, m snapshot, appName string) (look.Status, error) {
	s := l.s
	zones := m.desired.Zones
	var only *plan.App
	if appName != "" {
		z, app, err := m.app(appName)
		if err != nil {
			return look.Status{}, err
		}
		zones, only = []plan.Zone{*z}, app
	} else if l.zoneName != "" {
		// Select after merging installed apps, before entering any zone.
		i := slices.IndexFunc(zones, func(z plan.Zone) bool { return z.Name == l.zoneName })
		if i < 0 {
			if m.configError != "" {
				return look.Status{}, &problem{http.StatusConflict, fmt.Sprintf("No installed apps found in zone %s. Hive could not load the configuration. See hive validate.", l.zoneName)}
			}
			return look.Status{}, &problem{http.StatusNotFound, fmt.Sprintf("There is no zone %s in the configuration or installed apps. See hive status.", l.zoneName)}
		}
		zones = zones[i : i+1]
	}

	answers := map[string]look.ZoneAnswers{}
	details := map[string]*look.Detail{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := range zones {
		z := &zones[i]
		wg.Go(func() {
			a := look.ZoneAnswers{State: look.ZoneMissing}
			if m.created[z.Name] {
				a = l.zone(ctx, z)
			}
			var d *look.Detail
			if only != nil && a.State == look.ZoneRunning {
				var target look.Container
				for _, c := range a.Containers {
					if c.Name == only.Name {
						target = c
					}
				}
				d = l.detail(ctx, z, only, target)
			}
			mu.Lock()
			answers[z.Name] = a
			if d != nil {
				details[only.Name] = d
			}
			mu.Unlock()
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return look.Status{}, err
	}

	// The hostnames, as Caddy reads the proxy's files of the config.
	var sites *proxy.Picture
	var sitesErr error
	if m.cfg != nil {
		sites, sitesErr = s.sites(m.machine)
	}

	// Read recovery facts from installed zones even when the draft is
	// broken or the same name is about to move to a new zone.
	releases := map[[2]string]recovery.Result{}
	var of []look.ZoneOf
	for _, z := range zones {
		zoneOf := look.ZoneOf{Name: z.Name, User: z.User, UID: z.UID}
		for _, a := range z.Apps {
			if only == nil || a.Name == only.Name {
				file := m.quadlets[a.Container.Path]
				app := look.AppOf{Name: a.Name, Unit: a.Unit, Ports: a.Ports,
					Network: a.Network, NetworkAliases: a.NetworkAliases, Quadlet: file.state}
				if a.Source != "" {
					app.Hostnames, app.PrivateHostnames = sites.Of(a.Name), sites.PrivateOf(a.Name)
				}
				if !l.diagnose || app.Quadlet == look.QuadletMatching {
					app.Start = a.Start
				}
				if l.diagnose && app.Quadlet != look.QuadletDesired && s.Releases != nil {
					// A native pin can still have a saved release and rollback
					// image until the owner retires the record.
					if r := s.zoneReleaseStatus(&z, &a, file.content, file.err); r.Pinned || r.Source != "" {
						releases[[2]string{z.Name, a.Name}] = r
					}
				}
				zoneOf.Apps = append(zoneOf.Apps, app)
			}
		}
		of = append(of, zoneOf)
	}
	status := look.Build(s.Now(), m.folder, of, answers)
	status.Zone = l.zoneName
	if len(releases) > 0 {
		for _, z := range status.Zones {
			for i := range z.Apps {
				app := &z.Apps[i]
				if r, ok := releases[[2]string{z.Name, app.Name}]; ok {
					app.Release = describeRelease(r, *app)
				}
			}
		}
	}
	status.ConfigError = m.configError
	if only != nil {
		// Containers outside the selected app are not strays.
		status.Zones[0].Strays = nil
	}
	if note := sites.Note(sitesErr); note != "" {
		status.Notes = append(status.Notes, note)
	}
	if only != nil {
		status.App = only.Name
		app := &status.Zones[0].Apps[0]
		d := details[only.Name]
		if d == nil {
			d = &look.Detail{Recent: []look.LogLine{}}
		}
		if only.Source != "" {
			d.Source = m.folder + "/" + only.Source
			if l.diagnose {
				d.ProxyChecked = true
				d.ProxyProblem = s.proxyProblem(m.desired.Proxy, only.Name)
			}
		}
		if app.Quadlet != look.QuadletDesired {
			d.Installed = only.Container.Path
		}
		d.Secrets = []string{}
		for _, secret := range only.Secrets {
			d.Secrets = append(d.Secrets, secret.File)
			d.SecretsFrom = filepath.Dir(secret.Path)
		}
		for _, v := range only.Volumes {
			d.Volumes = append(d.Volumes, look.VolumeOf(&zones[0], only, v))
		}
		if sample, ok := l.lastOf(zones[0].Name)[only.Name]; ok && app.MemoryBytes != nil {
			d.MemoryLimit, d.Processes = sample.MemoryLimit, sample.Processes
		}
		// What the kernel holds the whole zone to; "max" is no number.
		if memory, _, err := s.Machine.Memory(zones[0].UID); err == nil {
			d.ZoneMemory, _ = strconv.ParseInt(memory, 10, 64)
		}
		app.Detail = d
		if l.diagnose {
			status.Next, status.Explore = status.Suggestions()
		}
	}
	return status, nil
}

// zone asks one zone. What cannot be asked is said in the answer: the
// picture still lists the zone's apps.
func (l *looker) zone(ctx context.Context, z *plan.Zone) look.ZoneAnswers {
	units := make([]string, len(z.Apps))
	for i, a := range z.Apps {
		units[i] = a.Unit
	}
	// The first look measures twice, a moment apart. A later one measures
	// once and compares with the look before.
	before := l.lastOf(z.Name)
	first := before == nil && !l.unmeasured
	pause := "0"
	if l.unmeasured {
		pause = "none"
	} else if first {
		pause = "0.4"
	}
	out, errOut, status, err := l.s.ask(ctx, z.UID, true, statusCommand(pause, units)...)
	switch {
	case errors.Is(err, ErrZoneStopped):
		return look.ZoneAnswers{State: look.ZoneStopped, Note: fmt.Sprintf("The user manager %s is not running.", z.Manager)}
	case err != nil:
		return look.ZoneAnswers{State: look.ZoneUnknown, Note: err.Error()}
	}
	parts := strings.Split(out, separator+"\n")
	if !first {
		parts = append([]string{""}, parts...)
	}
	// A sample counts only as a whole: without its units or containers, an
	// app could look absent when nobody could ask about it.
	unknown := func(note string) look.ZoneAnswers {
		l.s.Log.Printf("status of zone %s: %s Exit status %d: %q", z.Name, note, status, short(strings.TrimSpace(errOut), 500))
		return look.ZoneAnswers{State: look.ZoneUnknown, Note: note}
	}
	if len(parts) < 4 || status < 0 || status > 3 {
		return unknown("The zone's answer is incomplete.")
	}
	observed, ok := readUnits(parts[1], units, status&1 != 0)
	if !ok {
		return unknown("systemd did not report the state of every app's unit.")
	}
	if status&2 != 0 {
		return unknown("Podman could not list the containers.")
	}
	containers, err := look.ParseContainers(parts[2])
	if err != nil {
		return unknown(err.Error())
	}
	a := look.ZoneAnswers{State: look.ZoneRunning, Units: observed, Containers: containers}
	if !l.unmeasured {
		if first {
			before = look.ParseSamples(parts[0])
		}
		a.Before, a.After = before, look.ParseSamples(parts[3])
		l.keep(z.Name, a.After)
	}
	return a
}

// readUnits reads what systemd said about the named units, and reports
// whether it said enough about each. "systemctl show" can fail because a
// unit is not installed. Its answer then holds if it names such a unit.
func readUnits(text string, names []string, failed bool) (units map[string]look.Unit, ok bool) {
	units = look.ParseUnits(text)
	absent := false
	for _, name := range names {
		u := units[name]
		if u.Load == "not-found" {
			absent = true
		} else if u.Load == "" || u.Active == "" || u.Sub == "" {
			return nil, false
		}
	}
	return units, !failed || absent
}

// detail asks a zone for the extra facts shown by "hive status --app APP".
// What cannot be read is left out.
func (l *looker) detail(ctx context.Context, z *plan.Zone, app *plan.App, target look.Container) *look.Detail {
	d := &look.Detail{Recent: []look.LogLine{}, InspectedState: look.Unknown}
	if l.skipJournal && target.ID == "" && target.ImageID == "" {
		return d
	}
	cmd := detailCommand(app.Name, target.ID, target.ImageID, !l.skipJournal)
	out, _, _, err := l.s.ask(ctx, z.UID, true, cmd...)
	if err != nil {
		return d
	}
	parts := strings.Split(out, separator+"\n")
	if len(parts) != 3 {
		return d
	}
	look.ParseInspect(parts[0], d)
	look.ParseImage(parts[1], d)
	for line := range strings.SplitSeq(parts[2], "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if entry, err := look.ParseLogLine(line); err == nil {
			d.Recent = append(d.Recent, entry)
		}
	}
	return d
}

// noteRecovery explains a held host even after the connection to the
// restoring client has gone away. No manifest or host paths are exposed.
func (s *Server) noteRecovery(status *look.Status) {
	if !s.Hold.Active() {
		if s.restartPending.Load() {
			status.Notes = append(status.Notes, "An interrupted backup has a pending restart. Hive will retry. Check the service log.")
		}
		return
	}
	state, err := s.Hold.State()
	phase := state.Phase
	if err != nil {
		phase = "unknown"
	}
	var note string
	switch phase {
	case phaseHeld:
		note = "Recovery is held. Check the generation and receipt with hive backup restore --dry-run before importing."
	case phaseImporting:
		note = "Recovery is importing. If the import was interrupted, restore again on a fresh target."
	case phaseReady:
		note = "Recovery is ready and no app has started. Check the restored data, then review hive recovery release --dry-run. Keep the host isolated until hive recovery release succeeds."
	case phaseReleasing:
		note = "Recovery is releasing. Some apps may have started. Keep the host isolated, fix what failed and run hive recovery release again."
	case "unknown":
		note = "Recovery is held but its state cannot be read. Inspect the Hive service log before continuing."
	default:
		return // released between the two reads
	}
	status.RecoveryPhase = phase
	status.Notes = append(status.Notes, note)
}

// status answers GET /v1/status.
func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	app, selected := q.Get("app"), q.Get("zone")
	if len(q["app"])+len(q["zone"]) > 1 ||
		q.Has("app") && !zone.ValidName(app) || q.Has("zone") && !zone.ValidName(selected) {
		fail(w, http.StatusBadRequest, "Status accepts at most one app or zone name.")
		return
	}
	l := &looker{s: s, diagnose: true, zoneName: selected, unmeasured: q.Get("stats") == "0", skipJournal: q.Get("recent") == "0"}
	first, err := l.look(r.Context(), app)
	if err != nil {
		answer(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	encoder := json.NewEncoder(w)
	s.noteRecovery(&first)
	if q.Get("watch") == "" {
		encoder.Encode(first)
		return
	}
	// Watched: one picture per line, until the caller goes away.
	interval := 2 * time.Second
	if seconds, err := strconv.ParseFloat(q.Get("interval"), 64); err == nil && seconds >= 0.5 && seconds <= 3600 {
		interval = time.Duration(seconds * float64(time.Second))
	}
	flusher, _ := w.(http.Flusher)
	send := func(status look.Status) {
		encoder.Encode(status)
		if flusher != nil {
			flusher.Flush()
		}
	}
	send(first)
	for {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(interval):
		}
		status, err := l.look(r.Context(), app)
		if err != nil {
			// The caller went away, or the config changed under the
			// watch and has a problem: the stream ends.
			return
		}
		s.noteRecovery(&status)
		send(status)
	}
}
