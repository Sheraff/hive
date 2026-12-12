package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zone"
)

var gitRevision = regexp.MustCompile("^[0-9a-fA-F]{7,64}$")

var imageDigest = regexp.MustCompile("^sha256:[0-9a-f]{64}$")

type observation struct {
	RequestedReleaseDigest string       `json:"requestedReleaseDigest,omitempty"`
	VerifiedDigest         string       `json:"verifiedDigest,omitempty"`
	RequestedDigest        string       `json:"requestedDigest,omitempty"`
	App                    string       `json:"app"`
	Zone                   string       `json:"zone,omitempty"`
	Requested              string       `json:"requested"`
	Matched                bool         `json:"matched"`
	State                  string       `json:"state,omitempty"`
	Health                 string       `json:"health,omitempty"`
	Revision               string       `json:"revision,omitempty"`
	Problem                string       `json:"problem,omitempty"`
	ImageDigest            string       `json:"imageDigest,omitempty"`
	Next                   []suggestion `json:"next,omitempty"`

	latestCheckFailed bool
}

func (o *observation) observe(p look.Status) error {
	if p.App != o.App || len(p.Zones) != 1 || len(p.Zones[0].Apps) != 1 || p.Zones[0].Apps[0].Name != o.App {
		return fmt.Errorf("expected a status snapshot of %s", o.App)
	}
	z := p.Zones[0]
	a := z.Apps[0]
	if z.Name != "" && !zone.ValidName(z.Name) || a.Zone != "" && a.Zone != z.Name {
		return fmt.Errorf("unexpected zone in the status snapshot of %s", o.App)
	}
	o.Zone, o.State, o.Health = z.Name, a.State, a.Health
	o.latestCheckFailed = a.LatestCheckFailed()
	o.Problem, o.Next = a.InspectionProblem(), nil
	if o.Problem != "" {
		o.Health = ""
	}
	r := a.Release
	o.VerifiedDigest = ""
	if r != nil {
		o.VerifiedDigest = r.VerifiedDigest
		if r.Problem != "" || r.Pending {
			o.Problem = r.Description()
			o.Next = []suggestion{inspectRelease(o.App)}
		}
	}
	o.Revision, o.ImageDigest, o.Matched = "", "", false
	if a.Detail != nil {
		o.ImageDigest = a.Detail.ImageDigest
		rev := a.Detail.Revision
		if (len(rev) == 40 || len(rev) == 64) && gitRevision.MatchString(rev) {
			o.Revision = strings.ToLower(rev)
		}
	}
	revOK := o.Requested == "" || (strings.HasPrefix(o.Revision, o.Requested) && (len(o.Requested) != 40 || len(o.Revision) == 40))
	digestOK := o.RequestedDigest == "" || o.ImageDigest == o.RequestedDigest
	// The service compares the observed local image ID to the verified
	// release and marks any mismatch as a problem in this same sample.
	releaseOK := o.RequestedReleaseDigest == "" || o.VerifiedDigest == o.RequestedReleaseDigest
	// Explain a missing build without vetoing one that is already running.
	if o.Problem == "" && (!digestOK || !releaseOK || (!revOK && o.RequestedDigest == "" && o.RequestedReleaseDigest == "")) {
		switch {
		case p.ConfigError != "":
			o.Problem = "Hive cannot load the configuration for updates."
			o.Next = []suggestion{{"Check the configuration files for errors.", "hive validate"}}
		case !releaseOK && o.VerifiedDigest == "":
			o.Problem = "No verified release was reported for this app."
			o.Next = []suggestion{inspectRelease(o.App)}
		case !digestOK && o.RequestedDigest == o.VerifiedDigest:
			o.Problem = "The saved release matches this digest. Hive could not match the container digest."
			o.Next = []suggestion{{"Check a saved release with --release-digest or a published image with --digest.", "hive wait --help"}}
		case r != nil && (slices.Contains(r.Rejected, o.RequestedDigest) || slices.Contains(r.Rejected, o.RequestedReleaseDigest)):
			o.Problem = "Hive rejected the requested digest and will skip it during automatic updates."
			o.Next = []suggestion{inspectRelease(o.App)}
		case r != nil && r.Held:
			o.Problem = r.Description()
			o.Next = []suggestion{inspectRelease(o.App)}
		}
	}
	o.Matched = revOK && digestOK && releaseOK && a.Up() && o.Problem == "" && (a.Health == "" || a.Health == "healthy") && a.ImageID != ""
	return nil
}

func waitCommand(env Env, o options, rest []string) int {
	name, ok := oneApp(env, "wait", rest)
	if !ok {
		return exitUsage
	}
	if o.revision == "" && o.digest == "" && o.releaseDigest == "" {
		return usage(env, "hive wait needs --revision, --digest or --release-digest.")
	}
	if o.releaseDigest != "" && !imageDigest.MatchString(o.releaseDigest) {
		return usage(env, "--release-digest needs the full sha256: digest. Find saved images with hive release status --app "+name+".")
	}
	if o.digest != "" && !imageDigest.MatchString(o.digest) {
		return usage(env, "--digest needs sha256: followed by 64 lowercase hexadecimal digits.")
	}
	if o.revision != "" && !gitRevision.MatchString(o.revision) {
		return usage(env, "hive wait needs --revision with 7 to 64 hexadecimal digits.")
	}
	if o.timeout == "" {
		o.timeout = "2m"
	}
	duration, err := time.ParseDuration(o.timeout)
	if err != nil || duration <= 0 {
		return usage(env, "--timeout needs a positive duration such as 120s.")
	}
	c, ok := asked(env, "wait")
	if !ok {
		return exitRefused
	}
	ctx, cancel := context.WithTimeout(context.Background(), duration)
	defer cancel()
	result := observation{App: name, Requested: strings.ToLower(o.revision), RequestedDigest: o.digest, RequestedReleaseDigest: o.releaseDigest}
	matched := errors.New("matched")
	err = c.Watch(ctx, wire.Status, url.Values{"stats": {"0"}, "app": {name}, "watch": {"1"}, "interval": {"1"}}, func(data []byte) error {
		var picture look.Status
		if err := json.Unmarshal(data, &picture); err != nil {
			return err
		}
		if err := result.observe(picture); err != nil {
			return err
		}
		if result.Matched {
			return matched
		}
		return nil
	})
	if err != matched && ctx.Err() == nil {
		return failed(env, err)
	}
	return result.finish(env, o.json, duration)
}

func (o observation) finish(env Env, asJSON bool, duration time.Duration) int {
	target := o.App
	if o.Zone != "" {
		target = o.Zone + "/" + o.App
	}
	if !o.Matched && len(o.Next) == 0 {
		o.Next = []suggestion{
			{"Check the app's configuration, container and health.", "hive diagnose --app " + o.App},
			{"See whether the deployment failed or rolled back.", "hive history --app " + o.App},
		}
	}
	if asJSON {
		if document(env, o) != exitDone {
			return exitRefused
		}
	} else if o.Matched {
		w := env.Stdout
		_, interactive := w.(look.Terminal)
		message, meaning := "The requested build is running.", "READY"
		if interactive && o.Health == "healthy" && o.latestCheckFailed {
			message += " " + latestCheckWarning
			meaning = "UNKNOWN"
		} else if o.Health == "healthy" {
			message += " Its health check passed."
		}
		look.HeadlineAs(w, "READY", target, message, meaning)
		if interactive {
			look.Section(w, "Running build", "")
		}
		imageFields(w, 8, o.identity(o.Revision, o.ImageDigest, o.VerifiedDigest))
	} else {
		w := env.Stderr
		look.Headline(w, "TIMEOUT", target, fmt.Sprintf("Hive waited %s for the requested build.", duration))
		look.Section(w, "Expected", "")
		imageFields(w, 8, o.identity(o.Requested, o.RequestedDigest, o.RequestedReleaseDigest))
		if o.State == "" {
			fmt.Fprintln(w)
			look.Warn(w, "Hive received no status for this app.")
		} else {
			fields := [][2]string{{"State", look.State(w, o.State)}}
			_, interactive := w.(look.Terminal)
			warnProbe := interactive && o.Health == "healthy" && o.latestCheckFailed
			if warnProbe {
				fields = append(fields, [2]string{"Health", look.Warning(w, o.Health)})
			} else if o.Health != "" {
				fields = append(fields, [2]string{"Health", look.State(w, o.Health)})
			}
			look.Section(w, "Last observation", "")
			imageFields(w, 8, append(fields, o.identity(o.Revision, o.ImageDigest, o.VerifiedDigest)...))
			if warnProbe {
				look.Warn(w, latestCheckWarning)
			}
		}
		if o.Problem != "" {
			fmt.Fprintln(w)
			look.Warn(w, o.Problem)
		}
		printSuggestions(w, o.Next)
	}
	if !o.Matched {
		return exitRefused
	}
	return exitDone
}

// Only report the kinds of identity the caller asked to verify.
func (o observation) identity(revision, digest, release string) [][2]string {
	var fields [][2]string
	if o.Requested != "" {
		if revision == "" {
			revision = "full revision label unavailable"
		}
		fields = append(fields, [2]string{"Revision", revision})
	}
	if o.RequestedDigest != "" {
		if !imageDigest.MatchString(digest) {
			digest = "image digest unavailable"
		}
		fields = append(fields, [2]string{"Image", digest})
	}
	if o.RequestedReleaseDigest != "" {
		if !imageDigest.MatchString(release) {
			release = "verified release unavailable"
		}
		fields = append(fields, [2]string{"Release", release})
	}
	return fields
}
