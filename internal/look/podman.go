package look

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Sheraff/hive/internal/recovery"
)

// Container is what Podman says about one container ("podman ps").
type Container struct {
	Name  string `json:"name"`
	ID    string `json:"id"`
	State string `json:"state"` // running, exited, created, ...
	// Health is "healthy", "unhealthy", "starting", or "" for a container
	// without a health check.
	Health    string            `json:"health"`
	Status    string            `json:"status"` // Podman's own sentence: "Up 4 hours (healthy)"
	StartedAt int64             `json:"startedAt"`
	ExitCode  int               `json:"exitCode"`
	Image     string            `json:"image"`
	ImageID   string            `json:"imageId"`
	Labels    map[string]string `json:"-"`
	// Networks are the named networks Podman actually reports for the container.
	Networks []string `json:"networks,omitempty"`
	// Decode published ports only for an app advertising metrics. A bad
	// mapping must not make the entire zone's status unreadable.
	published json.RawMessage
}

// ParseContainers reads the output of "podman ps --all --format json".
// Podman prints "[]" when there is none: an empty answer is an error. The
// errors never quote the answer.
func ParseContainers(text string) ([]Container, error) {
	var raw []struct {
		Names     []string
		Id        string
		State     string
		Status    string
		StartedAt int64
		ExitCode  int
		Image     string
		ImageID   string
		Labels    map[string]string
		Networks  []string
		Ports     json.RawMessage
	}
	unreadable := errors.New("Podman's list of containers cannot be read.")
	if json.Unmarshal([]byte(text), &raw) != nil || raw == nil {
		return nil, unreadable
	}
	var out []Container
	for _, r := range raw {
		if len(r.Names) == 0 || r.Names[0] == "" {
			return nil, unreadable
		}
		c := Container{Name: r.Names[0], ID: r.Id, State: r.State, Status: r.Status,
			StartedAt: r.StartedAt, ExitCode: r.ExitCode, Image: r.Image, ImageID: r.ImageID, Labels: r.Labels, Networks: r.Networks,
			published: r.Ports}
		// The health is only in the sentence: "Up 4 hours (healthy)".
		if open := strings.LastIndex(r.Status, "("); open >= 0 && strings.HasSuffix(r.Status, ")") {
			switch word := r.Status[open+1 : len(r.Status)-1]; word {
			case "healthy", "unhealthy", "starting":
				c.Health = word
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// StatsFormat is the --format of "podman stats --no-stream" that
// ParseSamples reads: plain numbers, where Podman's own JSON has "94.21kB".
const StatsFormat = "{{.ContainerStats.Name}}|{{.ContainerStats.ContainerID}}|{{.ContainerStats.CPUNano}}|{{.ContainerStats.MemUsage}}|{{.ContainerStats.MemLimit}}|{{.ContainerStats.PIDs}}|{{.ContainerStats.SystemNano}}"

// ParseSamples reads the output of "podman stats" with StatsFormat. The
// result is by container name. Lines it cannot read are skipped.
func ParseSamples(text string) map[string]Sample {
	samples := map[string]Sample{}
	for line := range strings.Lines(text) {
		f := strings.Split(strings.TrimSpace(line), "|")
		if len(f) != 7 {
			continue
		}
		var n [5]int64
		ok := true
		for i := range n {
			var err error
			if n[i], err = strconv.ParseInt(f[i+2], 10, 64); err != nil {
				ok = false
			}
		}
		if ok {
			samples[f[0]] = Sample{Name: f[0], ContainerID: f[1], CPUNano: n[0], MemoryBytes: n[1], MemoryLimit: n[2], Processes: int(n[3]), AtNano: n[4]}
		}
	}
	return samples
}

// Release is reported separately from the live container. Recovery
// required means a pending decision no longer has a running operation.
type Release struct {
	Pinned           bool            `json:"pinned,omitempty"` // The release record still backs an installed immutable pin.
	Local            bool            `json:"local,omitempty"`  // The source is an owner build and can never be automatic.
	Policy           recovery.Policy `json:"policy,omitempty"`
	VerifiedDigest   string          `json:"verifiedDigest,omitempty"`
	PreviousDigest   string          `json:"previousDigest,omitempty"`
	PreviousImageID  string          `json:"previousImageId,omitempty"`
	Rejected         []string        `json:"rejected,omitempty"`
	Held             bool            `json:"held"`
	Pending          bool            `json:"pending"`
	InProgress       bool            `json:"inProgress"`
	RecoveryRequired bool            `json:"recoveryRequired"`
	RestoreDigest    string          `json:"restoreDigest,omitempty"`
	Problem          string          `json:"problem,omitempty"`
}

func (r Release) Summary(app string) string {
	return r.Description() + " " + r.review(app).Inline()
}

// Unsettled means that the running image is not confirmed as the saved
// release. Pins, holds and rejected builds are advisory: the current
// release can be healthy with any of them.
func (r Release) Unsettled() bool {
	return r.Problem != "" || r.Pending || r.InProgress || r.RecoveryRequired
}

// HoldsUpdates says that the saved hold stops automatic updates now. Held
// alone can be inert: pins, local builds and manual apps have no automatic
// updates to stop.
func (r Release) HoldsUpdates() bool {
	return r.Held && !r.Pinned && !r.Local && r.Policy != recovery.Manual
}

// A local build can only be updated by its owner. A saved hold has no
// effect there. On a manual registry image it would apply again after a
// switch to automatic updates, so it still deserves a review.
func (r Release) needsAttention() bool {
	return r.Unsettled() || len(r.Rejected) > 0 || !r.Pinned && (!r.Policy.Valid() || r.Held && !r.Local)
}

// Description reports saved release state without suggesting a command.
func (r Release) Description() string {
	if r.InProgress {
		return "Deployment in progress. Wait for it to finish."
	}
	if r.RecoveryRequired {
		return "Recovery required. " + r.interruption()
	}
	if r.Problem != "" {
		return strings.TrimSuffix(r.Problem, ".") + "."
	}
	if r.Pending {
		return "Deployment pending."
	}
	if r.Pinned {
		return "Image pinned. The saved release is still available."
	}
	words := "Automatic updates enabled"
	switch {
	case r.Policy == recovery.Manual && r.Held && !r.Local:
		words = "Manual updates only. A pause is saved for automatic updates"
	case r.Policy == recovery.Manual:
		words = "Manual updates only"
	case r.HoldsUpdates():
		words = "Automatic updates on hold"
	case r.Policy != recovery.Automatic:
		words = "Update policy unknown"
	}
	switch len(r.Rejected) {
	case 0:
	case 1:
		words += ", skipping 1 rejected build"
	default:
		words += fmt.Sprintf(", skipping %d rejected builds", len(r.Rejected))
	}
	return words + "."
}

func (r Release) interruption() string {
	warning := "The interrupted deployment may have changed data. Further starts are blocked."
	if r.Policy == recovery.Manual {
		return "Manual updates only. " + warning
	}
	if r.HoldsUpdates() {
		return "Automatic updates on hold. " + warning
	}
	return warning
}

// InspectionProblem checks the zone sample against the later inspection
// of that specific container. A replacement can happen between the two.
func (a App) InspectionProblem() string {
	if a.State != Running && (a.Container == nil || a.Container.State != "running") {
		return ""
	}
	if a.Detail == nil || a.Detail.InspectedState == "" {
		return "The service did not supply the inspected state. Check the installed Hive version."
	}
	if a.Detail.InspectedState != "running" {
		return "The sampled container was no longer confirmed running at inspection."
	}
	if h := a.Detail.HealthCheck; h != nil {
		if h.Status != a.Health {
			return "Container health changed during inspection. Check status again."
		}
	} else if a.Health != "" {
		return "The container health could not be confirmed at inspection."
	}
	return ""
}

// Detail contains the extra facts shown by "hive status --app APP".
type Detail struct {
	// Source and Installed are the app's .container file, in the config
	// folder and where Podman reads it.
	Source    string `json:"source"`
	Installed string `json:"installed"`
	// ProxyChecked distinguishes a comparison from an older service that
	// omits it. ProxyProblem explains drift or an unreadable installed file.
	ProxyChecked bool   `json:"proxyChecked,omitempty"`
	ProxyProblem string `json:"proxyProblem,omitempty"`
	// Secrets are the names of the app's secret files, the ones its
	// .container file names, and SecretsFrom the folder they are in. Names
	// only: what a secret holds is never part of an answer.
	Secrets     []string `json:"secrets"`
	SecretsFrom string   `json:"secretsFrom,omitempty"`
	// Volumes are what the app's .container file mounts: its Volume= lines,
	// then its Mount= lines. Left out for an app that mounts nothing.
	Volumes []Volume `json:"volumes,omitempty"`
	// From Podman, when the container exists.
	InspectedState   string `json:"inspectedState,omitempty"`
	ContainerCreated int64  `json:"containerCreated,omitempty"`
	ImageDigest      string `json:"imageDigest,omitempty"`
	ImageCreated     int64  `json:"imageCreated,omitempty"`
	// Revision is the image's label org.opencontainers.image.revision:
	// usually the commit it was built from.
	Revision    string `json:"revision,omitempty"`
	MemoryLimit int64  `json:"memoryLimit,omitempty"`
	// ZoneMemory is the most memory that everything the app's zone runs
	// may take together, as the kernel has it. 0: no such limit.
	ZoneMemory  int64        `json:"zoneMemory,omitempty"`
	Processes   int          `json:"processes,omitempty"`
	HealthCheck *HealthCheck `json:"healthCheck,omitempty"`
	// Recent is the end of the journal about the unit: the app's output,
	// and what systemd did to the unit.
	Recent []LogLine `json:"recent"`
}

// Volume is one thing an app has mounted, as its .container file says. It
// is read from the file, not asked of Podman: it is there for an app that
// does not run, too.
type Volume struct {
	// Kind is "volume" (a named volume of the zone), "bind" (a folder or
	// file of the machine), "shared" (a folder of the machine's owner that
	// the app shares, through a view), "anonymous" (a volume without a name), "unit"
	// (the volume of a .volume file, which hive does not install), and for
	// a line that hive does not take apart "other" or, for a Mount= line,
	// "mount".
	Kind string `json:"kind"`
	// Name is the volume's name, for a "volume" and a "unit".
	Name string `json:"name,omitempty"`
	// Path is where it is on this machine: the path the file names for a
	// "bind", and for a "volume" the folder in the zone's home where
	// Podman keeps the volume's files.
	Path string `json:"path,omitempty"`
	// Target is where the app sees it, in the container.
	Target string `json:"target,omitempty"`
	// Options are what follows the second colon, as written: "ro", "Z,U".
	Options string `json:"options,omitempty"`
	// Line is the line of the file, as written: "Volume=web-data:/data".
	Line string `json:"line"`
	// For a "shared" folder: Path is the folder itself, View where the
	// app's view of it is mounted, Owner whose folder it is, and As the
	// IDs that the owner's files appear under in the view, which are the
	// app's process on this machine.
	View  string `json:"view,omitempty"`
	Owner string `json:"owner,omitempty"`
	As    string `json:"as,omitempty"`
}

// VolumeShared is the Kind of a folder of the machine's owner that an app
// shares.
const VolumeShared = "shared"

// HealthCheck is the state of a container's health check.
type HealthCheck struct {
	Status        string `json:"status"`
	FailingStreak int    `json:"failingStreak"`
	// The last run.
	LastAt       int64  `json:"lastAt,omitempty"`
	LastMillis   int64  `json:"lastMillis,omitempty"`
	LastExitCode int    `json:"lastExitCode"`
	LastOutput   string `json:"lastOutput,omitempty"`
}

// ParseInspect reads the output of "podman inspect --type container
// --format json" for one container into d.
func ParseInspect(text string, d *Detail) error {
	var raw []struct {
		Created     time.Time
		ImageDigest string
		State       struct {
			Status string
			Health *struct {
				Status        string
				FailingStreak int
				Log           []struct {
					Start, End time.Time
					ExitCode   int
					Output     string
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(text), &raw); err != nil {
		return fmt.Errorf("Podman's description of the container cannot be read: %w", err)
	}
	if len(raw) == 0 {
		return nil
	}
	r := raw[0]
	d.InspectedState = r.State.Status
	d.ContainerCreated = r.Created.Unix()
	d.ImageDigest = r.ImageDigest
	if h := r.State.Health; h != nil && h.Status != "" {
		d.HealthCheck = &HealthCheck{Status: h.Status, FailingStreak: h.FailingStreak}
		if n := len(h.Log); n > 0 {
			last := h.Log[n-1]
			d.HealthCheck.LastAt = last.Start.Unix()
			d.HealthCheck.LastMillis = last.End.Sub(last.Start).Milliseconds()
			d.HealthCheck.LastExitCode = last.ExitCode
			d.HealthCheck.LastOutput = strings.TrimSpace(last.Output)
		}
	}
	return nil
}

// ParseImage reads the output of "podman image inspect --format json" for
// one image into d.
func ParseImage(text string, d *Detail) error {
	var raw []struct {
		Created time.Time
		Labels  map[string]string
	}
	if err := json.Unmarshal([]byte(text), &raw); err != nil {
		return fmt.Errorf("Podman's description of the image cannot be read: %w", err)
	}
	if len(raw) == 0 {
		return nil
	}
	d.ImageCreated = raw[0].Created.Unix()
	d.Revision = raw[0].Labels["org.opencontainers.image.revision"]
	return nil
}
