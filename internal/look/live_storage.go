package look

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/plan"
)

// LiveStorage pairs the Podman volume inventory with a separate kernel
// observation of host views. The client adds recognizable declarations.
type LiveStorage struct {
	App         string        `json:"app,omitempty"`
	Zone        string        `json:"zone,omitempty"`
	Source      string        `json:"source"`
	Time        time.Time     `json:"time"`
	Complete    bool          `json:"complete"`
	Problem     string        `json:"problem,omitempty"`
	Zones       []StorageZone `json:"zones"`
	ViewSource  string        `json:"viewSource,omitempty"`
	ViewProblem string        `json:"viewProblem,omitempty"`
	Views       []LiveView    `json:"views"`
}

// A view is identified by app/folder, independently of zone membership.
// Equal access flags say nothing about the identity of the source.
type LiveView struct {
	View           string `json:"view"`
	Access         string `json:"access"`           // ro, rw, absent, unknown
	DeclaredAccess string `json:"declaredAccess"`   // ro, rw, none, unknown
	Unused         bool   `json:"unused,omitempty"` // no declared Volume= consumes the view
}

type StorageZone struct {
	Zone    string       `json:"zone"`
	Problem string       `json:"problem,omitempty"`
	Volumes []LiveVolume `json:"volumes"`
}

type LiveVolume struct {
	Name       string      `json:"name"`
	Present    bool        `json:"present"`
	Comparison string      `json:"comparison"`
	Claims     []VolumeUse `json:"claims"`
	References []VolumeUse `json:"references"`
}

type VolumeUse struct {
	Container string `json:"container"`
	State     string `json:"state,omitempty"`
	Target    string `json:"target"`
	Access    string `json:"access"`
}

var storageName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)

func newLiveVolume(name string) LiveVolume {
	return LiveVolume{Name: name, Comparison: "unknown", Claims: []VolumeUse{}, References: []VolumeUse{}}
}

// ParseVolumes accepts the two projections emitted by the zone command.
// Discard an incomplete or inconsistent zone rather than reporting its
// partially observed volumes as unreferenced.
func (z *StorageZone) ParseVolumes(out string) error {
	bad := errors.New("Inconsistent or oversized Podman inventory. Retry after updates settle.")
	volumes := map[string]bool{}
	uses := map[string][]VolumeUse{}
	decoder := json.NewDecoder(strings.NewReader(out))
	decoder.DisallowUnknownFields()
	for i := 0; ; i++ {
		var row struct {
			Name, Container, State, Target string
			RW, Anonymous                  *bool
		}
		err := decoder.Decode(&row)
		if err == io.EOF {
			break
		}
		if err != nil || i >= 1024 || !storageName.MatchString(row.Name) {
			return bad
		}
		if row.Anonymous != nil {
			if _, exists := volumes[row.Name]; exists || row.RW != nil || row.Container != "" {
				return bad
			}
			volumes[row.Name] = *row.Anonymous
			continue
		}
		if row.RW == nil || !storageName.MatchString(row.Container) || !storageName.MatchString(row.State) || !strings.HasPrefix(row.Target, "/") || len(row.Target) > 4096 {
			return bad
		}
		access := "ro"
		if *row.RW {
			access = "rw"
		}
		uses[row.Name] = append(uses[row.Name], VolumeUse{Container: row.Container, State: row.State, Access: access, Target: row.Target})
	}
	for name := range uses {
		if _, ok := volumes[name]; !ok {
			return bad
		}
	}
	z.Volumes = []LiveVolume{}
	for name, anonymous := range volumes {
		if anonymous {
			continue
		}
		v := newLiveVolume(name)
		v.Present = true
		v.References = append(v.References, uses[name]...)
		z.Volumes = append(z.Volumes, v)
	}
	z.order()
	return nil
}

func (z *StorageZone) order() {
	slices.SortFunc(z.Volumes, func(a, b LiveVolume) int { return cmp.Compare(a.Name, b.Name) })
	for _, v := range z.Volumes {
		slices.SortFunc(v.References, func(a, b VolumeUse) int {
			return cmp.Or(cmp.Compare(a.Container, b.Container), cmp.Compare(a.Target, b.Target))
		})
	}
}

// CompareViews accepts nil when the declarations cannot be read. An older
// service omitting views is different from a successful empty inventory.
func (s *LiveStorage) CompareViews(d *plan.Desired) {
	if s.ViewProblem == "" && (s.ViewSource != "mountinfo" || s.Views == nil) {
		s.ViewProblem = "No mount inventory from the service. Check the installed Hive version."
	}
	if s.ViewProblem != "" {
		s.Complete = false
		s.Views = []LiveView{}
	}
	if d == nil {
		return
	}
	byName := map[string]int{}
	for i, v := range s.Views {
		byName[v.View] = i
		s.Views[i].DeclaredAccess = "none"
	}
	for _, f := range d.Folders() {
		key := f.App + "/" + f.Name
		i, ok := byName[key]
		if !ok {
			access := "absent"
			if s.ViewProblem != "" {
				access = "unknown"
			}
			i = len(s.Views)
			s.Views = append(s.Views, LiveView{View: key, Access: access})
		}
		v := &s.Views[i]
		v.DeclaredAccess = "rw"
		if f.ReadOnly {
			v.DeclaredAccess = "ro"
		}
		v.Unused = !f.Used
	}
	slices.SortFunc(s.Views, func(a, b LiveView) int { return cmp.Compare(a.View, b.View) })
}

func missingStorageZone(name string) StorageZone {
	return StorageZone{Zone: name, Problem: "No installed zone account. " + MissingZoneAdvice(name).Inline()}
}

// Compare never merges identical volume names from different zones.
func (s *LiveStorage) Compare(declared Storage) {
	// Identify an unexplained gap before missing declarations add their
	// own zone problems. Filtering those zones must not erase the gap.
	if !s.Complete && s.Problem == "" && s.ViewProblem == "" && !slices.ContainsFunc(s.Zones, func(z StorageZone) bool { return z.Problem != "" }) {
		s.Problem = "The service reported an incomplete storage inventory."
	}
	for _, m := range declared.Mounts {
		if m.Kind != config.VolumeNamed {
			continue
		}
		i := slices.IndexFunc(s.Zones, func(z StorageZone) bool { return z.Zone == m.Zone })
		if i < 0 {
			s.Zones = append(s.Zones, missingStorageZone(m.Zone))
			s.Complete = false
			continue
		}
		z := &s.Zones[i]
		if z.Problem != "" {
			continue
		}
		j := slices.IndexFunc(z.Volumes, func(v LiveVolume) bool { return v.Name == m.Name })
		if j < 0 {
			j = len(z.Volumes)
			z.Volumes = append(z.Volumes, newLiveVolume(m.Name))
		}
		v := &z.Volumes[j]
		v.Claims = append(v.Claims, VolumeUse{Container: m.App, Target: m.Target, Access: m.Access})
	}
	slices.SortFunc(s.Zones, func(a, b StorageZone) int { return cmp.Compare(a.Zone, b.Zone) })
	for i := range s.Zones {
		z := &s.Zones[i]
		z.order()
		for j := range z.Volumes {
			v := &z.Volumes[j]
			v.Comparison = v.compare()
		}
	}
}

// Keep host-wide problems when excluding other zones' failures.
func (s *LiveStorage) keepZone(name string, declared bool) bool {
	i := slices.IndexFunc(s.Zones, func(row StorageZone) bool { return row.Zone == name })
	if i < 0 {
		if !declared {
			return false
		}
		s.Complete = false
		s.Zones = []StorageZone{missingStorageZone(name)}
		return true
	}
	only := s.Zones[i]
	s.Complete = only.Problem == "" && s.Problem == "" && s.ViewProblem == ""
	s.Zones = []StorageZone{only}
	return true
}

// ForZone keeps every named volume, even in a zone no longer declared.
// View names have no zone. Include all views of each declared app in this
// zone, including views left mounted after a share was removed.
func (s *LiveStorage) ForZone(d *plan.Desired, name string) bool {
	var apps map[string]bool
	if d != nil {
		for _, z := range d.Zones {
			if z.Name == name {
				apps = map[string]bool{}
				for _, a := range z.Apps {
					apps[a.Name] = true
				}
				break
			}
		}
	} else if s.ViewProblem == "" {
		s.ViewProblem = "Cannot match views to a zone without the configuration."
	}
	if !s.keepZone(name, apps != nil) {
		return false
	}
	s.Zone = name
	s.Views = slices.DeleteFunc(s.Views, func(v LiveView) bool {
		app, _, ok := strings.Cut(v.View, "/")
		return !ok || !apps[app]
	})
	return true
}

// ForApp keeps declared volumes and those used by a same-named
// container, even after an edit changes the proposed source. Include
// every other reference, including consumers in stopped containers. A
// missing declaration cannot identify the original owner of retained data.
func (s *LiveStorage) ForApp(d *plan.Desired, app string) bool {
	for _, z := range d.Zones {
		if !slices.ContainsFunc(z.Apps, func(a plan.App) bool { return a.Name == app }) {
			continue
		}
		s.App = app
		s.Views = slices.DeleteFunc(s.Views, func(v LiveView) bool { return !strings.HasPrefix(v.View, app+"/") })
		s.keepZone(z.Name, true)
		only := &s.Zones[0]
		only.Volumes = slices.DeleteFunc(only.Volumes, func(v LiveVolume) bool {
			matches := func(c VolumeUse) bool { return c.Container == app }
			return !slices.ContainsFunc(v.Claims, matches) && !slices.ContainsFunc(v.References, matches)
		})
		return true
	}
	return false
}

func (v LiveVolume) compare() string {
	switch {
	case !v.Present:
		return "missing"
	case len(v.Claims) == 0 && len(v.References) == 0:
		return "retained"
	case len(v.Claims) == 0:
		return "unclaimed"
	case len(v.References) == 0:
		return "unattached"
	case len(v.References) != len(v.Claims):
		return "different"
	}
	expected := map[VolumeUse]int{}
	for _, c := range v.Claims {
		if c.Access == "unknown" {
			return "unknown"
		}
		expected[c]++
	}
	for _, ref := range v.References {
		ref.State = ""
		if expected[ref] == 0 {
			return "different"
		}
		expected[ref]--
	}
	return "matching"
}

func (s LiveStorage) Write(w io.Writer) {
	t, interactive := w.(Terminal)
	if interactive {
		state, color := "LIVE", accent
		if !s.Complete {
			state, color = "PARTIAL", bad
		}
		t.headline(state, cmp.Or(s.App, s.Zone, "HOST"), "Live storage inventory.", color)
		Section(w, "Named volumes", "Podman")
	}
	note := func(text string) { fmt.Fprintln(w, Muted(w, Prose(w, text, 0))) }
	if s.App != "" {
		note(fmt.Sprintf("Named volumes declared by %s or used by its same-named container. Omit the app to see retained data.", s.App))
	}
	if interactive {
		note("A reference can belong to a stopped container.")
	} else {
		note("Podman named volumes. A reference can belong to a stopped container.")
	}
	note("No sizes or file inspection. Unclaimed or retained volumes may still be needed.")
	if s.Problem != "" {
		Warn(w, s.Problem)
	}
	for _, z := range s.Zones {
		if z.Problem != "" {
			fmt.Fprintln(w, Prose(w, Bold(w, z.Zone)+"  "+Warning(w, "UNKNOWN")+"  "+z.Problem, 0))
			continue
		}
		if len(z.Volumes) == 0 {
			message := "No named volumes."
			if s.App != "" {
				message = "No recognized named volumes for " + s.App + "."
			}
			fmt.Fprintln(w, Prose(w, Bold(w, z.Zone)+"  "+message, 0))
		}
		for _, v := range z.Volumes {
			comparison := Warning(w, v.Comparison)
			if v.Comparison == "matching" {
				comparison = Good(w, v.Comparison)
			}
			fmt.Fprintln(w, Prose(w, Bold(w, fmt.Sprintf("%s/%q", z.Zone, v.Name))+"  "+comparison, 0))
			switch v.Comparison {
			case "unattached":
				fmt.Fprintln(w, "  "+Warning(w, Prose(w, "Already exists. Starting the app can reuse old data.", 2)))
			case "missing":
				fmt.Fprintln(w, "  "+Warning(w, Prose(w, "Absent at inspection. Check again before starting the app.", 2)))
			}
			for _, ref := range v.References {
				ref.print(w, true)
			}
			if v.Comparison != "matching" {
				for _, c := range v.Claims {
					c.print(w, false)
				}
			}
		}
	}

	if interactive {
		Section(w, "Shared folder views", "host, app/folder")
		note("Other mounts and open files may still give access.")
	} else {
		note("Shared folder views on the host (app/folder). Other mounts and open files may still give access.")
	}
	if s.Zone != "" {
		note("Views follow current app declarations. Use hive storage --live to see views left by removed apps.")
	}
	if s.ViewProblem != "" {
		fmt.Fprintln(w, Warning(w, Prose(w, "UNKNOWN  "+s.ViewProblem, 0)))
	} else if len(s.Views) == 0 {
		note("No shared folder views mounted in this selection.")
	}
	for _, v := range s.Views {
		const unused = "no declared Volume=, zone access possible"
		if interactive {
			color := ""
			if v.Access != v.DeclaredAccess || v.Access == "unknown" {
				color = warning
			}
			t.line("", 0, []part{{value: v.View, color: bold}, {"host", v.Access, color}, {"declared", v.DeclaredAccess, ""}})
			if v.Unused {
				fmt.Fprintln(w, "  "+Warning(w, Prose(w, unused, 2)))
			}
		} else {
			extra := ""
			if v.Unused {
				extra = "  " + unused
			}
			fmt.Fprintf(w, "%s  host %s  declared %s%s\n", v.View, v.Access, v.DeclaredAccess, extra)
		}
	}
	if slices.ContainsFunc(s.Views, func(v LiveView) bool { return v.DeclaredAccess == "none" }) {
		Warn(w, "Undeclared views remain mounted. Review hive apply --all --dry-run. If a zone is missing, restore its config and revoke the share before removing the zone.")
	}
	if len(s.Views) > 0 {
		note("Mount flags alone cannot identify the source. Use hive check for configured views.")
	}
}

func (u VolumeUse) print(w io.Writer, observed bool) {
	if t, ok := w.(Terminal); ok {
		label := "Declared"
		parts := []part{{value: u.Container}}
		if observed {
			label = "Podman"
			parts = append(parts, part{value: State(w, u.State)})
		}
		t.line(label, len("Declared"), append(parts, part{value: fmt.Sprintf("%q", u.Target)}, part{value: u.Access}))
	} else if observed {
		fmt.Fprintf(w, "  Podman    %s  %s  %q  %s\n", u.Container, u.State, u.Target, u.Access)
	} else {
		fmt.Fprintf(w, "  Declared  %s  %q  %s\n", u.Container, u.Target, u.Access)
	}
}
