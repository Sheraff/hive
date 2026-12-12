package look

import (
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/plan"
)

// VolumeOf is one Volume= or Mount= line of an app's file, as "hive status
// <app>" shows it. For a named volume it adds where the files are on this
// machine, worked out from the zone's home (plan.Zone.VolumePath). For the
// view of a shared folder it names the folder itself and whose it is.
func VolumeOf(z *plan.Zone, app *plan.App, v config.Volume) Volume {
	out := Volume{Kind: v.Kind, Target: v.Target, Options: v.Options, Line: v.Line}
	switch v.Kind {
	case config.VolumeNamed:
		out.Name, out.Path = v.Source, z.VolumePath(v.Source)
	case config.VolumeBind:
		out.Path = v.Source
		if f := app.Folder(v.Source); f != nil {
			out.Kind, out.Path, out.View = VolumeShared, f.Path, f.View
			out.Owner, out.As = f.Owner.Name, fmt.Sprintf("%d:%d", f.AsUID, f.AsGID)
		}
	case config.VolumeUnit:
		out.Name = v.Source
	}
	return out
}

// Storage is a declaration inventory. No directory, data or runtime is read.
type Storage struct {
	Offline bool           `json:"offline,omitempty"`
	Source  string         `json:"source"`
	Config  string         `json:"config"`
	App     string         `json:"app,omitempty"`
	Mounts  []StorageMount `json:"mounts"`
	Notes   []string       `json:"notes"`
}

// StorageMount deliberately omits raw options and opaque Mount= lines,
// which can carry credentials. Access describes the declaration only.
type StorageMount struct {
	Zone       string   `json:"zone"`
	App        string   `json:"app"`
	Kind       string   `json:"kind"`
	Name       string   `json:"name,omitempty"`
	Path       string   `json:"path,omitempty"`
	Target     string   `json:"target,omitempty"`
	Access     string   `json:"access"`
	View       string   `json:"view,omitempty"`
	ViewAccess string   `json:"viewAccess,omitempty"`
	AlsoUsedBy []string `json:"alsoUsedBy,omitempty"`
	Removal    string   `json:"removal"`
}

func declaredAccess(v Volume) string {
	switch v.Kind {
	case config.VolumeNamed, config.VolumeBind, config.VolumeAnonymous, VolumeShared:
		switch v.Options {
		case "ro":
			return "ro"
		case "", "rw":
			return "rw"
		}
	}
	return "unknown"
}

func storageRow(z *plan.Zone, a *plan.App, v Volume) StorageMount {
	r := StorageMount{Zone: z.Name, App: a.Name, Kind: v.Kind, Name: v.Name, Path: v.Path, Target: v.Target, Access: declaredAccess(v)}
	switch v.Kind {
	case config.VolumeNamed:
		r.Removal = "App removal keeps the volume. Pruning this zone deletes it."
	case config.VolumeBind:
		r.Removal = "Host path. Check other users and backups separately."
		if v.Path == config.SocketDir {
			r.Removal = "Hive service socket. A read-only mount still permits authorized requests."
		}
	case VolumeShared:
		r.View = v.View
		r.ViewAccess = "rw"
		if a.Folder(v.View).ReadOnly {
			r.ViewAccess = "ro"
		}
		r.Removal = "Removing the view leaves the owner's folder in place."
	case config.VolumeAnonymous:
		r.Removal = "Anonymous volume. Check the running container before replacement."
	default:
		r.Removal = "Unresolved source. Review the Quadlet and runtime before removal."
	}
	return r
}

// InspectStorage finds claims across the full config before filtering.
// Compare path components, including nested binds and views. A named
// volume's expected path already includes its zone.
func InspectStorage(folder string, d *plan.Desired, app string) (Storage, bool) {
	s := Storage{Source: "declared", Config: folder, App: app, Mounts: []StorageMount{}, Notes: []string{
		"Declared storage only. Check volumes and mounted views with hive storage --live on the target.",
		"Check live mounts and backups before removal. Other users, aliases and unparsed options can hide dependencies.",
	}}
	found := app == ""
	var all []StorageMount
	for i := range d.Zones {
		z := &d.Zones[i]
		for j := range z.Apps {
			a := &z.Apps[j]
			found = found || a.Name == app
			for _, v := range a.Volumes {
				all = append(all, storageRow(z, a, VolumeOf(z, a, v.ForInventory())))
			}
			for _, f := range a.Folders {
				if !f.Used {
					r := storageRow(z, a, Volume{Kind: VolumeShared, Path: f.Path, View: f.View})
					r.Access = "unused"
					all = append(all, r)
				}
			}
		}
	}
	for _, r := range all {
		if app != "" && app != r.App {
			continue
		}
		for _, other := range all {
			if r.App == other.App || r.Path == "" || other.Path == "" {
				continue
			}
			left, right := directoryPrefix(r.Path), directoryPrefix(other.Path)
			if strings.HasPrefix(left, right) || strings.HasPrefix(right, left) {
				name := other.Zone + "/" + other.App
				if !slices.Contains(r.AlsoUsedBy, name) {
					r.AlsoUsedBy = append(r.AlsoUsedBy, name)
				}
			}
		}
		s.Mounts = append(s.Mounts, r)
	}
	return s, found
}

func directoryPrefix(name string) string {
	return strings.TrimSuffix(path.Clean(name), "/") + "/"
}

// Write lists each declared source beside its access and retention notes.
func (s Storage) Write(w io.Writer) {
	for _, note := range s.Notes {
		fmt.Fprintln(w, note)
	}
	if len(s.Mounts) == 0 {
		fmt.Fprintln(w, "No storage declarations found.")
	}
	for _, m := range s.Mounts {
		source := m.Path
		if m.Name != "" {
			source = m.Name
		}
		if source == "" {
			source = "?"
		}
		target := m.Target
		if target == "" {
			target = "-"
		}
		fmt.Fprintf(w, "\n%s/%s  %s  %s -> %s  [%s]\n", m.Zone, m.App, m.Kind, source, target, m.Access)
		if m.Name != "" && m.Path != "" {
			fmt.Fprintf(w, "  Expected at %s\n", m.Path)
		}
		if m.View != "" {
			fmt.Fprintf(w, "  View at %s [%s]\n", m.View, m.ViewAccess)
		}
		if len(m.AlsoUsedBy) > 0 {
			fmt.Fprintln(w, "  Also declared by", strings.Join(m.AlsoUsedBy, ", "))
		}
		fmt.Fprintln(w, " ", m.Removal)
	}
}
