package backup

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/Sheraff/hive/internal/recovery"
)

// A reference, as the planner reads Image= lines: a registry host (a dot,
// a port or "localhost"), a repository, an optional tag, an optional
// sha256 digest. A short name has no host of that form.
var imageRef = regexp.MustCompile(`^([a-z0-9][a-z0-9.-]*(?::[0-9]{1,5})?)((?:/[a-z0-9]+(?:[._-]+[a-z0-9]+)*)+)(?::([A-Za-z0-9_][A-Za-z0-9_.-]{0,127}))?(?:@(sha256:[0-9a-f]{64}))?$`)

type ref struct{ name, tag, digest string }

// qualified parses a fully qualified reference. Short names, image IDs
// and Hive's own release names are not.
func qualified(s string) (ref, bool) {
	m := imageRef.FindStringSubmatch(s)
	if len(s) > 512 || m == nil || !(strings.ContainsAny(m[1], ".:") || m[1] == "localhost") ||
		strings.HasPrefix(s, recovery.Local) || strings.HasPrefix(s, "localhost/hive-recovery:") {
		return ref{}, false
	}
	return ref{name: m[1] + m[2], tag: m[3], digest: m[4]}, true
}

// Names lists the local names Podman needs to start an unmanaged image.
// A full image ID needs neither a tag nor a digest binding.
type Names struct {
	Tags   []string
	Digest string
}

// ImageNames is shared by planning and restore. Fail before a stop or
// import if a short name cannot be reconstructed offline.
func ImageNames(image, running, id string) (Names, error) {
	var names Names
	switch {
	case recovery.ValidImageID(image):
		if image != id {
			return names, fmt.Errorf("pins image %s but ran %s", image, id)
		}
		return names, nil
	case strings.Contains(image, "@"):
		r, ok := qualified(image)
		if !ok || r.digest == "" {
			return names, fmt.Errorf("cannot bind the digest of %q offline: it is not a fully qualified registry reference", image)
		}
		names.Digest = r.name + "@" + r.digest
		return names, nil
	}
	if r, ok := qualified(image); ok {
		names.Tags = append(names.Tags, image)
		if r.tag == "" {
			names.Tags[0] += ":latest"
		}
		// Its declared name is sufficient. Podman may report an unrelated
		// alias for the same ID, which this app should never move.
		return names, nil
	}
	// A short name resolves through the registries Podman searches. Bind
	// the full name that it resolved to when the backup was taken.
	if r, ok := qualified(running); ok && r.tag != "" && r.digest == "" {
		names.Tags = append(names.Tags, running)
	}
	if len(names.Tags) == 0 {
		return names, fmt.Errorf("cannot bind %q offline: it is a short name and the backup recorded no full name for it", image)
	}
	return names, nil
}
