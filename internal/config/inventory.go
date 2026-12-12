package config

import (
	"regexp"
	"strings"
)

// Keep generated volume names literal in both the unit and the
// initial rollout check. An existing Quadlet may use a broader syntax.
var newVolume = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

func ValidNewVolume(name string) bool { return newVolume.MatchString(name) }

// ForInventory recognizes the simple bind and named volume forms of Mount=
// for display and collision warnings only. Keep the original kind for
// unsupported options and quoting. This never changes what Hive installs.
func (v Volume) ForInventory() Volume {
	if v.Kind != VolumeMount || strings.ContainsAny(v.Line, "\\\"'%") {
		return v
	}
	var kind, source, target, options string
	for part := range strings.SplitSeq(strings.TrimPrefix(v.Line, "Mount="), ",") {
		key, value, found := strings.Cut(part, "=")
		switch {
		case key == "type" && kind == "" && found:
			kind = value
		case (key == "source" || key == "src") && source == "" && found:
			source = value
		case (key == "target" || key == "dst" || key == "destination") && target == "" && found:
			target = value
		case (part == "ro" || part == "readonly" || part == "ro=true" || part == "readonly=true") && options == "":
			options = "ro"
		case (part == "rw" || part == "ro=false" || part == "readonly=false") && options == "":
			options = "rw"
		default:
			return v
		}
	}
	named := kind == VolumeNamed && volumeNameForm.MatchString(source) && !strings.HasSuffix(source, ".volume")
	bind := kind == VolumeBind && strings.HasPrefix(source, "/")
	if !strings.HasPrefix(target, "/") || (!named && !bind) {
		return v
	}
	return Volume{Line: v.Line, Kind: kind, Source: source, Target: target, Options: options}
}

// MayClaim also catches a literal source in a Mount with options the
// inventory cannot interpret. Keep the opaque option text private.
func (v Volume) MayClaim(name string) bool {
	parsed := v.ForInventory()
	if parsed.Kind == VolumeNamed {
		return parsed.Source == name
	}
	if parsed.Kind != VolumeMount && parsed.Kind != VolumeOther {
		return false
	}
	for _, field := range strings.FieldsFunc(v.Line, func(r rune) bool {
		return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-", r)
	}) {
		if field == name {
			return true
		}
	}
	return false
}
