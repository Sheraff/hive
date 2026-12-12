package look

import "github.com/Sheraff/hive/internal/config"

type appField struct {
	label string
	parts []part
	wrap  bool
}

type appFields []appField

func (fields *appFields) add(label, value string) *appField {
	*fields = append(*fields, appField{label: label, parts: []part{{value: value}}})
	return &(*fields)[len(*fields)-1]
}

func (fields *appFields) prose(label, text, color string) {
	*fields = append(*fields, appField{label: label, parts: []part{{value: text, color: color}}, wrap: true})
}

func (f *appField) more(label, value, color string) {
	f.parts = append(f.parts, part{label, value, color})
}

func (t Terminal) appFields(title, hint string, fields appFields) {
	if len(fields) == 0 {
		return
	}
	Section(t, title, hint)
	width := 0
	for _, f := range fields {
		width = max(width, textWidth(f.label))
	}
	for _, f := range fields {
		if f.wrap {
			p := &f.parts[0]
			p.value = Prose(t, p.value, width+4)
		}
		t.line(f.label, width, f.parts)
	}
}

// The service state alone doesn't tell us whether the app is healthy.
func appHealthColor(a App) string {
	if a.Health == "unhealthy" || a.Detail != nil && a.Detail.HealthCheck != nil && a.Detail.HealthCheck.Status == "unhealthy" {
		return bad
	}
	if a.Up() && a.Health == "healthy" && a.InspectionProblem() == "" && !a.LatestCheckFailed() {
		return good
	}
	return warning
}

func (t Terminal) appHeader(a App, state, target, message string) {
	color := appHealthColor(a)
	if a.State == Failed || a.showsRecovery() {
		color = bad
	}
	t.headline(state, target, message, color)
}

func updateColor(r *Release) string {
	switch {
	case r.InProgress:
		return warning
	case r.Problem != "" || r.RecoveryRequired || r.Pending:
		return bad
	case r.Held || len(r.Rejected) > 0 || !r.Policy.Valid():
		return warning
	default:
		return accent
	}
}

func (fields *appFields) mount(v Volume) {
	options := ""
	if v.Options != "" {
		options = " (" + v.Options + ")"
	}
	target := " -> " + v.Target + options
	switch v.Kind {
	case config.VolumeNamed:
		fields.add("volume", v.Name+target)
		fields.add("host path", v.Path)
	case config.VolumeBind:
		fields.add("bind", v.Path+target)
	case VolumeShared:
		fields.add("shared", v.Path+target).more("owner", v.Owner, "")
		fields.add("view", v.View).more("app UID:GID", v.As, "")
	case config.VolumeAnonymous:
		fields.add("volume", "anonymous"+target)
	case config.VolumeUnit:
		fields.add("volume", v.Name+target).more("", "Hive does not install this .volume file.", warning)
	default:
		fields.add("mount", v.Line)
	}
}
