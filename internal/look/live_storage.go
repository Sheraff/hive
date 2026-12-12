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

// Compare never merges identical volume names from different zones.
func (s *LiveStorage) Compare(declared Storage) {
	for _, m := range declared.Mounts {
		if m.Kind != config.VolumeNamed {
			continue
		}
		i := slices.IndexFunc(s.Zones, func(z StorageZone) bool { return z.Zone == m.Zone })
		if i < 0 {
			s.Zones = append(s.Zones, StorageZone{Zone: m.Zone, Problem: "No installed zone account. Check hive apply --all --dry-run."})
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
		i := slices.IndexFunc(s.Zones, func(row StorageZone) bool { return row.Zone == z.Name })
		if i < 0 {
			s.Complete = false
			s.Zones = []StorageZone{{Zone: z.Name, Problem: "No installed zone account. Check hive apply --all --dry-run."}}
			return true
		}
		only := s.Zones[i]
		only.Volumes = slices.DeleteFunc(only.Volumes, func(v LiveVolume) bool {
			matches := func(c VolumeUse) bool { return c.Container == app }
			return !slices.ContainsFunc(v.Claims, matches) && !slices.ContainsFunc(v.References, matches)
		})
		s.Zones = []StorageZone{only}
		s.Complete = only.Problem == "" && s.Problem == "" && s.ViewProblem == ""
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
	if s.App != "" {
		fmt.Fprintf(w, "Named volumes declared by %s or used by its same-named container. Omit the app to see retained data.\n", s.App)
	}
	fmt.Fprintln(w, "Podman named volumes. A reference can belong to a stopped container.")
	fmt.Fprintln(w, "No sizes or file inspection. Unclaimed or retained volumes may still be needed.")
	if s.Problem != "" {
		fmt.Fprintln(w, s.Problem)
	}
	for _, z := range s.Zones {
		if z.Problem != "" {
			fmt.Fprintf(w, "%s  UNKNOWN  %s\n", z.Zone, z.Problem)
			continue
		}
		if len(z.Volumes) == 0 {
			if s.App != "" {
				fmt.Fprintf(w, "%s  No recognized named volumes for %s.\n", z.Zone, s.App)
			} else {
				fmt.Fprintf(w, "%s  No named volumes.\n", z.Zone)
			}
		}
		for _, v := range z.Volumes {
			fmt.Fprintf(w, "%s/%q  %s\n", z.Zone, v.Name, v.Comparison)
			switch v.Comparison {
			case "unattached":
				fmt.Fprintln(w, "  Already exists. Starting the app can reuse old data.")
			case "missing":
				fmt.Fprintln(w, "  Absent at inspection. Check again before starting the app.")
			}
			for _, ref := range v.References {
				fmt.Fprintf(w, "  Podman    %s  %s  %q  %s\n", ref.Container, ref.State, ref.Target, ref.Access)
			}
			if v.Comparison != "matching" {
				for _, c := range v.Claims {
					fmt.Fprintf(w, "  Declared  %s  %q  %s\n", c.Container, c.Target, c.Access)
				}
			}
		}
	}

	fmt.Fprintln(w, "Shared folder views on the host (app/folder). Other mounts and open files may still give access.")
	if s.ViewProblem != "" {
		fmt.Fprintln(w, "UNKNOWN  "+s.ViewProblem)
	} else if len(s.Views) == 0 {
		fmt.Fprintln(w, "No shared folder views mounted in this selection.")
	}
	for _, v := range s.Views {
		extra := ""
		if v.Unused {
			extra = "  no declared Volume=, zone access possible"
		}
		fmt.Fprintf(w, "%s  host %s  declared %s%s\n", v.View, v.Access, v.DeclaredAccess, extra)
	}
	if slices.ContainsFunc(s.Views, func(v LiveView) bool { return v.DeclaredAccess == "none" }) {
		fmt.Fprintln(w, "Undeclared views remain mounted. Review hive apply --all --dry-run. If a zone is missing, restore its config and revoke the share before removing the zone.")
	}
	if len(s.Views) > 0 {
		fmt.Fprintln(w, "Mount flags alone cannot identify the source. Use hive check for configured views.")
	}
}
