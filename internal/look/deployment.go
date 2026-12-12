package look

import "time"

// Deployment records Podman's result and, separately, what the zone
// reported at the end of the run. Container metadata can be absent, or
// identify the restored build after a rollback.
type Deployment struct {
	Time       time.Time `json:"time"`
	Zone       string    `json:"zone"`
	App        string    `json:"app"`
	Outcome    string    `json:"outcome"`
	DurationMS int64     `json:"durationMs"`
	State      string    `json:"state,omitempty"`
	Health     string    `json:"health,omitempty"`
	// These digests come from the release record. They are separate from
	// the image ID and revision observed after the operation.
	AttemptedDigest   string `json:"attemptedDigest,omitempty"`
	VerifiedDigest    string `json:"verifiedDigest,omitempty"`
	ImageID           string `json:"imageId,omitempty"`
	ContainerRevision string `json:"containerRevision,omitempty"`
}
