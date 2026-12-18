package backup

import (
	"errors"
	"fmt"
	"time"
)

// ObservationRetry is the total extra time allowed to clarify one
// inconclusive observation. The initial query has its usual timeout.
const ObservationRetry = 5 * time.Second

// Failure identifies an operation and the specific reason it could not
// finish. Only structured fields are shared with automation. Cause is
// for the owner and can include a local error such as a full output disk.
type Failure struct {
	Code     string `json:"code"`
	Phase    string `json:"phase"`
	Zone     string `json:"zone,omitempty"`
	App      string `json:"app,omitempty"`
	Artifact string `json:"artifact,omitempty"`
	Cause    error  `json:"-"`
}

func (e *Failure) Error() string {
	if e.Cause == nil {
		return e.Code
	}
	return e.Cause.Error()
}

func (e *Failure) Unwrap() error { return e.Cause }

// ChangeFailure reports a failed plan comparison. Mention a specific replacement
// whenever both observations identify the same app. The caller still
// compares the complete plans, including stores and unrelated apps.
func (p Plan) ChangeFailure(now Plan, phase, message string) *Failure {
	before := make(map[string]App, len(p.Apps))
	for _, a := range p.Apps {
		before[a.Zone+"/"+a.Name] = a
	}
	for _, a := range now.Apps {
		name := a.Zone + "/" + a.Name
		old, ok := before[name]
		if !ok {
			continue
		}
		var code, what string
		switch {
		case old.ImageID != "" && a.ImageID != "" && a.ImageID != old.ImageID:
			code, what = "image_changed", "runs a different image"
		case old.ContainerID != "" && a.ContainerID != "" && a.ContainerID != old.ContainerID:
			code, what = "container_changed", "runs a different container"
		case old.ContainerID != "" && old.ContainerID == a.ContainerID && a.StartedAt != old.StartedAt:
			code, what = "container_changed", "restarted"
		default:
			continue
		}
		return &Failure{Code: code, Phase: phase, App: a.Name, Zone: a.Zone, Cause: fmt.Errorf("%s. %s %s", message, name, what)}
	}
	return &Failure{Code: CodePlanChanged, Phase: phase, Cause: errors.New(message)}
}

// Timings describe one attempt, including work before a failure. The
// service measures the exports and interruptions. The owner measures
// the whole command, local archive verification and the final recheck.
// Durations are elapsed milliseconds. No clocks are shared between hosts.
type Timings struct {
	TotalMS        int64        `json:"totalMs"`
	PlanMS         int64        `json:"planMs"`
	ImagesMS       int64        `json:"imagesMs"`
	ImageBytes     int64        `json:"imageBytes"`
	DiskImages     []DiskImage  `json:"diskImages,omitempty"`
	FilesMS        int64        `json:"filesMs"`
	FileBytes      int64        `json:"fileBytes"`
	Zones          []ZoneTiming `json:"zones"`
	VerifyMS       int64        `json:"verifyMs"`
	RecheckMS      int64        `json:"recheckMs"`
	EstimatedBytes int64        `json:"estimatedBytes"`
}

// DiskImage records an image successfully exported with Podman's usual
// temporary storage, and why the RAM path was skipped or retried. It is
// a property of the capture, never part of the stored generation.
type DiskImage struct {
	ImageID string `json:"imageId"`
	Reason  string `json:"reason"`
}

// ZoneTiming is recorded only once a stop is requested. Stop and Restart
// are separate confirmations. A failed stop can leave an app running.
type ZoneTiming struct {
	Zone      string   `json:"zone"`
	Apps      []string `json:"apps"`
	Stop      string   `json:"stop"`
	Restart   string   `json:"restart"`
	StopMS    int64    `json:"stopMs"`
	CopyMS    int64    `json:"copyMs"`
	CopyBytes int64    `json:"copyBytes"`
	StartMS   int64    `json:"startMs"`
	HealthMS  int64    `json:"healthMs"`
	// A streamed copy can wait for its receiver only while its buffer is
	// full. This wait is part of CopyMS. Draining after the copy never
	// counts against the zone's allowance.
	BufferWaitMS      int64 `json:"bufferWaitMs,omitempty"`
	PeakBufferedBytes int64 `json:"peakBufferedBytes,omitempty"`
}
