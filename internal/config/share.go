package config

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/Sheraff/hive/internal/zone"
)

// ShareEdit is a single addition to an existing or new section. Never
// include the rest of the file, which may contain sensitive settings.
type ShareEdit struct {
	File    string `json:"file"`
	Section string `json:"section"`
	Line    string `json:"line"`
}

var simpleShare = regexp.MustCompile(`^/home/[A-Za-z0-9_-]+/[A-Za-z0-9 _./-]+$`)

// The two file snapshots may contain
// unrelated secrets. A nil Before means the file must not exist.
type SharePlan struct {
	Zone            string
	ZoneApps        []string
	Access          string // "ro" by default, "rw" only with --writable
	Edits           []ShareEdit
	Container, Conf DraftEdit `json:"-"`
}
type DraftEdit struct {
	File          string
	Before, After []byte
}

// PreviewShare is intentionally narrower than a hand-written share. Paths
// are compared lexically. No filesystem operation belongs here.
func (c *Config) PreviewShare(draft, app, source, target string, writable bool) (*SharePlan, error) {
	name, ok := strings.CutPrefix(target, "/")
	if !ok || !zone.ValidName(name) {
		return nil, fmt.Errorf("--at needs a top-level /name, using %s", zone.NameRule)
	}
	switch name {
	case "bin", "boot", "dev", "etc", "lib", "proc", "root", "run", "sbin", "sys", "tmp", "usr", "var":
		return nil, fmt.Errorf("choose a dedicated mount target instead of a system directory")
	}
	if !simpleShare.MatchString(source) || strings.TrimSpace(source) != source {
		return nil, fmt.Errorf("hive share needs a simple folder below /home/<owner>, such as /home/ada/Music")
	}
	if why := folderPathProblem(source); why != "" {
		return nil, fmt.Errorf("%s", why)
	}
	overlap := func(a, b string) bool { return a == b || within(a, b) || within(b, a) }
	if overlap(source, draft) {
		return nil, fmt.Errorf("the shared folder overlaps the config folder")
	}
	var selected App
	var zoneApps []string
	for _, z := range c.Zones {
		for _, a := range z.Apps {
			if a.Name == app {
				selected = a
				for _, member := range z.Apps {
					zoneApps = append(zoneApps, member.Name)
				}
			}
			for _, f := range a.Folders {
				if a.Name == app && f.Name == name {
					return nil, fmt.Errorf("folder name %s is already declared in %s. Review hive storage --app %s and see hive share --help to change its source or revoke access", name, a.HiveConfPath(), app)
				}
				if overlap(source, f.Path) {
					return nil, fmt.Errorf("the source overlaps a share of %s. Review hive storage before sharing it again", a.Name)
				}
			}
			for _, v := range a.Volumes {
				v = v.ForInventory()
				if v.Kind == VolumeBind && overlap(source, path.Clean(v.Source)) {
					return nil, fmt.Errorf("the source overlaps a bind mount of %s. Review hive storage", a.Name)
				}
				if a.Name != app {
					continue
				}
				if v.Kind == VolumeMount || v.Kind == VolumeOther || !strings.HasPrefix(v.Target, "/") || strings.ContainsAny(v.Target, "\\\"'%$") {
					return nil, fmt.Errorf("cannot verify an existing mount target in %s. Review the file manually", a.ContainerPath())
				}
				if overlap(target, path.Clean(v.Target)) {
					return nil, fmt.Errorf("%s overlaps an existing mount target in %s", target, a.ContainerPath())
				}
			}
		}
	}
	if selected.Name == "" {
		return nil, fmt.Errorf("no app %s in the draft", app)
	}
	if err := selected.canPreviewShare(); err != nil {
		return nil, err
	}
	view := ViewPath(app, name)
	access := "ro"
	if writable {
		access = "rw"
	}
	edits := []ShareEdit{
		{selected.HiveConfPath(), sectionFolders, name + " = " + source},
		{selected.ContainerPath(), "Unit", assertKey + "=" + view},
		{selected.ContainerPath(), "Container", "Volume=" + view + ":" + target + ":" + access},
	}
	plan := &SharePlan{Zone: selected.Zone, ZoneApps: zoneApps, Access: access, Edits: edits}
	var err error
	plan.Container, err = mergeShare(selected.Container, edits[1:])
	if err != nil {
		return nil, err
	}
	plan.Conf, err = mergeShare(selected.hiveConf, edits[:1])
	if err != nil {
		return nil, err
	}
	return plan, nil
}

// Reuse the loader's settings and identity checks. Leave ambiguous layouts
// to the owner rather than interpreting more Quadlet syntax.
func (a App) canPreviewShare() error {
	if strings.Contains(string(a.Container), "\\\n") || strings.Contains(string(a.Container), "\\\r\n") {
		return fmt.Errorf("review continued lines in %s manually", a.ContainerPath())
	}
	lines := settings(a.Container)
	seen := map[string]bool{}
	for _, s := range lines {
		switch s.Key {
		case "User", "Group":
			if s.Section == "[Container]" && s.Value != "" && !seen[s.Key] {
				seen[s.Key] = true
				continue
			}
		case "PodmanArgs", "Tmpfs", "Secret", "Rootfs", "ImageVolume":
		case "Volume", "Mount":
			if s.Section == "[Container]" && s.Value != "" {
				continue
			}
		case assertKey:
			if s.Section == "[Unit]" && s.Value != "" {
				continue
			}
		default:
			if !resetsAssertions(s) {
				continue
			}
		}
		return fmt.Errorf("review %s= in %s manually before adding a share. See hive help folders for the required edits", s.Key, a.ContainerPath())
	}
	if _, problems := identity(lines); !seen["User"] || len(problems) > 0 {
		return fmt.Errorf("confirm an explicit numeric User= and group in [Container] with default ID mapping in %s. The preview cannot infer the image user", a.ContainerPath())
	}
	return nil
}

// Do not reformat the user's unit. Insert immediately below a unique
// heading, or add a new section. Reject ambiguous line endings.
func mergeShare(before []byte, edits []ShareEdit) (DraftEdit, error) {
	file := edits[0].File
	data := string(before)
	if strings.ContainsAny(data, "\r\x00") || strings.HasSuffix(data, "\\") {
		return DraftEdit{}, fmt.Errorf("review the line endings of %s manually", file)
	}
	for _, e := range edits {
		heading := "[" + e.Section + "]"
		found := false
		var b strings.Builder
		for line := range strings.Lines(data) {
			b.WriteString(line)
			if strings.TrimSpace(line) != heading {
				continue
			}
			if found {
				return DraftEdit{}, fmt.Errorf("review repeated %s sections in %s manually", heading, file)
			}
			found = true
			if !strings.HasSuffix(line, "\n") {
				b.WriteByte('\n')
			}
			fmt.Fprintln(&b, e.Line)
		}
		if !found {
			if data != "" && !strings.HasSuffix(data, "\n") {
				b.WriteByte('\n')
			}
			if data != "" && !strings.HasSuffix(data, "\n\n") {
				b.WriteByte('\n')
			}
			fmt.Fprintln(&b, heading)
			fmt.Fprintln(&b, e.Line)
		}
		data = b.String()
	}
	return DraftEdit{File: file, Before: before, After: []byte(data)}, nil
}
