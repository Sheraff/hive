package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/recovery"
)

// Restrict only the settings on which image selection and startup depend.
// Preserve other operator settings, including resource limits and labels.
func (a App) checkManaged() error {
	if a.Policy.Valid() && !recovery.ValidSource(a.Image) {
		return fmt.Errorf("managed updates require an explicitly tagged registry image or localhost/NAME:TAG for a manual local build")
	}
	if a.Policy.Valid() && !(recovery.Key{Source: a.Image}).ValidPolicy(a.Policy) {
		return fmt.Errorf("local images require policy = manual in hive.conf")
	}
	localPin := !a.Policy.Valid() && recovery.ValidImageID(a.Image)
	text := string(a.Container)
	if strings.Contains(text, "\\\n") || strings.Contains(text, "\r") {
		return fmt.Errorf("managed updates require single-line Quadlet settings with LF endings")
	}
	var after []string
	counts := map[string]int{}
	for _, s := range settings(a.Container) {
		switch s.Key {
		case "AutoUpdate":
			return fmt.Errorf("remove AutoUpdate= from the Quadlet. Set policy = automatic or manual in hive.conf for a tagged image")
		case "Label":
			if strings.Contains(s.Value, recovery.PinLabel) {
				return fmt.Errorf("Hive reserves the %s label for verified local image pins", recovery.PinLabel)
			}
			if s.Value == "" || strings.Contains(s.Value, "io.containers.autoupdate") || strings.ContainsAny(s.Value, "\\%") {
				return fmt.Errorf("keep the Podman auto-update label under Hive's control")
			}
		case "Image", "ContainerName", "HealthCmd":
			if s.Key == "HealthCmd" && strings.EqualFold(s.Value, "none") {
				return fmt.Errorf("managed updates require a health command")
			}
			counts[s.Key]++
			if s.Section != "[Container]" || counts[s.Key] > 1 || s.Value == "" {
				return fmt.Errorf("managed updates need a single %s setting in [Container]", s.Key)
			}
			if s.Key == "ContainerName" && s.Value != a.Name {
				return fmt.Errorf("managed updates require ContainerName=%s", a.Name)
			}
		case "ExecStartPost":
			if s.Section != "[Service]" {
				return fmt.Errorf("managed updates need the startup checks in [Service]")
			}
			after = append(after, s.Key+"="+s.Value)
		case "Pull":
			counts[s.Key]++
			if !localPin || s.Section != "[Container]" || s.Value != "never" || counts[s.Key] > 1 {
				return fmt.Errorf("managed updates do not support Pull=. Use Pull=never only when leaving Hive with a local image ID")
			}
		case "PodmanArgs", "GlobalArgs", "ExecStart", "ExecStartPre", "ExecCondition", "LabelFile", "Notify", "ServiceName", "Rootfs", "ImageVolume", "ReloadCmd", "AutoUpdateAuthfile":
			return fmt.Errorf("managed updates do not support %s=. Keep the standard scaffold for this policy", s.Key)
		}
	}
	if localPin && counts["Pull"] != 1 {
		return fmt.Errorf("a local image ID requires Pull=never")
	}
	if counts["Image"] != 1 || counts["ContainerName"] != 1 || counts["HealthCmd"] != 1 {
		return fmt.Errorf("managed updates require Image=, ContainerName=%s and a health command", a.Name)
	}
	services := 0
	for line := range strings.SplitSeq(text, "\n") {
		if strings.TrimSpace(line) == "[Service]" {
			services++
		}
	}
	if services != 1 {
		return fmt.Errorf("managed updates need a single [Service] section")
	}
	if !a.Start.WaitsHealthy || !slices.Equal(after, []string{WaitLine, StayLine}) {
		return fmt.Errorf("managed updates need the standard readiness gate from hive new, %q followed by %q", WaitLine, StayLine)
	}
	return nil
}

const selector = "ExecCondition=/usr/local/bin/hive select-release "

// InstalledPolicy recognizes the selector for read-only diagnostics when
// the draft is missing, invalid or changed. Never use it to authorize a
// deployment. That requires an exact match to the full installed file.
func InstalledPolicy(content []byte, zone, app string) (string, recovery.Policy) {
	prefix := selector + zone + " " + app + " "
	image, policy := "", recovery.Policy("")
	for line := range strings.SplitSeq(string(content), "\n") {
		if suffix, ok := strings.CutPrefix(line, prefix); ok {
			ref, word, _ := strings.Cut(suffix, " ")
			if image != "" || !recovery.ValidSource(ref) || !(recovery.Key{Source: ref}).ValidPolicy(recovery.Policy(word)) {
				return "", ""
			}
			image, policy = ref, recovery.Policy(word)
		}
	}
	return image, policy
}

// InstalledContainer preserves the authored source. Include the policy in
// the installed selector so an unapplied draft cannot enable a manual app.
func (a App) InstalledContainer() []byte {
	managed := a.Policy.Valid()
	if !managed && (!recovery.ValidImageID(a.Image) || a.RecoveryPin() == "") {
		return a.Container
	}
	key := recovery.Key{Zone: a.Zone, App: a.Name, Source: a.Image}
	lines := strings.Split(string(a.Container), "\n")
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		name, _, ok := strings.Cut(line, "=")
		switch {
		case ok && strings.TrimSpace(name) == "Image":
			if managed {
				lines[i] = "Image=" + key.Tag("boot") + "\nPull=never\nLabel=io.containers.autoupdate="
			} else {
				// Podman may report a different tag as ImageName when
				// started by ID. Mark the installed native pin explicitly.
				lines[i] = raw + "\nLabel=" + recovery.PinLabel + "=" + a.Image
			}
		case managed && line == "[Service]":
			lines[i] = line + "\n" + selector + a.Zone + " " + a.Name + " " + a.Image + " " + string(a.Policy)
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

// CheckNewRelease checks both directions. A new ordinary app can also
// conflict with a sibling that already has an exclusive image tag.
func (z Zone) CheckNewRelease(app App) error {
	var l loader
	l.container(&app, app.ContainerPath(), settings(app.Container))
	z.Apps = append(slices.Clone(z.Apps), app)
	l.releaseZone(z)
	if len(l.problems) > 0 {
		return errors.New(strings.Join(l.problems, "\n"))
	}
	return nil
}

func (l *loader) releaseZone(z Zone) {
	for _, a := range z.Apps {
		if !a.Policy.Valid() {
			if a.AutoUpdate() != "" {
				l.warnings = append(l.warnings, fmt.Sprintf("%s: native AutoUpdate= is outside Hive's update checks. Remove AutoUpdate= and set [updates] policy = automatic or manual in %s to enroll.", a.Name, a.HiveConfPath()))
			}
			continue
		}
		for _, other := range z.Apps {
			if other.Name != a.Name && ((other.Policy == "" && a.Image == upstreamTag(other.Image)) || strings.HasPrefix(other.Image, recovery.Local)) {
				l.problem(a.ContainerPath(), "a managed upstream tag cannot be shared with an unmanaged app. Hive also reserves its local release names. Check %s.", other.ContainerPath())
			}
		}
		if err := a.checkManaged(); err != nil {
			l.problem(a.ContainerPath(), "%v", err)
		}
	}
}

// RecoveryPin recognizes the narrow, immutable escape from a managed
// release. Reuse the same layout checks, with AutoUpdate absent.
func (a App) RecoveryPin() string {
	if !a.Policy.Valid() && (strings.Contains(a.Image, "@sha256:") || recovery.ValidImageID(a.Image)) && a.checkManaged() == nil {
		return a.Image
	}
	return ""
}

// An untagged registry reference can use the same local :latest tag.
func upstreamTag(ref string) string {
	if recovery.ValidSource(ref + ":latest") {
		return ref + ":latest"
	}
	return ref
}

// NativeImage reports the upstream tag and whether the file requests
// the one-start refresh from the rollout guide. Do not infer a refresh
// from arbitrary Podman arguments or combined update policies.
func NativeImage(content []byte) (string, bool) {
	lines := settings(content)
	ref := upstreamTag(image(lines))
	refresh := false
	for _, s := range lines {
		switch s.Key {
		case "Pull":
			if s.Section != "[Container]" || s.Value != "always" || refresh {
				return ref, false
			}
			refresh = true
		case "AutoUpdate", "PodmanArgs", "GlobalArgs", "Label", "LabelFile":
			return ref, false
		}
	}
	return ref, refresh
}
