package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zone"
)

const recoveryBusy = "A release operation is already in progress in this zone. Try again when it ends."

func (s *Server) recovery(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		fail(w, http.StatusBadRequest, "Invalid recovery request.")
		return
	}
	if r.Method == "GET" && q.Has("zone") {
		if len(q) != 1 || len(q["zone"]) != 1 || !zone.ValidName(q.Get("zone")) {
			fail(w, http.StatusBadRequest, "Choose one zone or one app for release status.")
			return
		}
		z, err := s.installedTarget("", q.Get("zone"))
		if err != nil {
			answer(w, err)
			return
		}
		results := make([]recovery.Result, 0, len(z.Apps))
		for _, app := range z.Apps {
			body, err := s.State.ReadFile(app.Container.Path)
			results = append(results, s.zoneReleaseStatus(z, &app, body, err))
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(results)
		return
	}
	action, target := "status", ""
	if r.Method == "POST" && r.URL.Path == wire.UpdateOnly {
		action = "update"
	} else if r.Method == "POST" {
		action = q.Get("action")
		switch action {
		case "hold", "resume", "retry", "rollback", "retire", "restore", "replace":
		case "rollback-to", "retry-to":
			if len(q["digest"]) != 1 || !recovery.ValidDigest(q.Get("digest")) {
				fail(w, http.StatusBadRequest, "Expected one complete saved release digest.")
				return
			}
			action, target = strings.TrimSuffix(action, "-to"), q.Get("digest")
			q.Del("digest")
		default:
			fail(w, http.StatusBadRequest, "Expected hold, resume, retry, rollback, restore, replace or retire.")
			return
		}
	}
	appOnly := action == "status" || action == "update"
	if len(q["app"]) != 1 || (appOnly && len(q) != 1) || (!appOnly && (len(q) != 2 || len(q["action"]) != 1)) {
		fail(w, http.StatusBadRequest, "Choose one app and at most one action.")
		return
	}
	if msg := zone.NotAName("an app", q.Get("app")); msg != "" {
		fail(w, http.StatusBadRequest, msg)
		return
	}
	if action == "status" {
		// Prefer the actual installed policy even if a draft moves the
		// same app name to another zone. Pins use the checks below.
		z, err := s.installedApp(q.Get("app"))
		if err != nil {
			answer(w, err)
			return
		}
		for _, app := range z.Apps {
			if app.Name == q.Get("app") {
				if result, ok := s.installedRelease(z, &app); ok {
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(result)
					return
				}
			}
		}
	} else {
		end, ok := s.gate.begin("the " + action + " of " + q.Get("app"))
		if !ok {
			fail(w, http.StatusConflict, busy)
			return
		}
		defer end()
	}
	_, z, app, err := s.ready(q.Get("app"))
	if err != nil {
		answer(w, err)
		return
	}
	if app.ReleaseSource == "" && (app.RecoveryPin == "" || (action != "status" && action != "retire")) {
		fail(w, http.StatusConflict, "This app has no Hive update policy. See hive help updates.")
		return
	}
	var result recovery.Result
	if action == "status" {
		result = s.release(r.Context(), z, app, action, target)
	} else {
		release, ok := s.updates.reserve(z.UID, app.Name)
		if !ok {
			fail(w, http.StatusConflict, recoveryBusy)
			return
		}
		defer release()
		changed := s.changeRelease(z, app, action, target)
		if changed.err != nil {
			answer(w, changed.err)
			return
		}
		result = changed.release
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

// Called only with both the apply gate and the zone reservation.
// Disconnecting a caller must not interrupt a restart or its verification.
func (s *Server) changeRelease(z *plan.Zone, app *plan.App, action, target string) updateResult {
	if s.base.Err() != nil {
		return updateResult{err: &problem{http.StatusServiceUnavailable, "Hive is stopping."}}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.base), updateLimit)
	defer cancel()
	began := s.Now()
	r := s.release(ctx, z, app, action, target)
	result := updateResult{release: r}
	if r.Error != "" {
		s.Log.Printf("%s %s/%s: %s", action, z.Name, app.Name, r.Error)
	}
	switch action {
	case "automatic", "update", "replace", "rollback", "retry", "restore":
		// A preflight refusal, an unavailable registry or a timer finding
		// the same interrupted decision is not a new deployment attempt.
		// The error above stays visible in the service log.
		if r.Outcome == recovery.Failed && r.AttemptedDigest == "" {
			return result
		}
		switch r.Outcome {
		case recovery.Held, recovery.Rejected, recovery.Skipped, recovery.Current:
			return result
		}
		result.seen = s.appsOf(ctx, &looker{s: s, unmeasured: true}, z)[app.Name]
		s.recordRelease(r, result.seen, began)
	}
	return result
}

func (s *Server) release(ctx context.Context, z *plan.Zone, app *plan.App, action, target string) recovery.Result {
	k := recovery.Key{Zone: z.Name, UID: z.UID, App: app.Name, Source: app.ReleaseSource}
	if s.Releases == nil || (!k.Valid() && app.RecoveryPin == "") || !s.hasReleaseUnit(app) {
		return recovery.Result{Record: recovery.Record{Key: k}, Policy: app.Policy, Outcome: recovery.Failed, Error: "The installed unit is missing or differs from the draft. Preview the changes with hive apply --app " + app.Name + " --dry-run."}
	}
	c := recovery.Controller{Key: k, Policy: app.Policy, TargetDigest: target, PinImage: app.RecoveryPin, Store: s.Releases, Run: func(args ...string) (string, error) {
		text, _, code, err := s.askFor(ctx, updateLimit, z.UID, false, args...)
		if err != nil || code != 0 {
			return "", errors.New("zone command failed")
		}
		return text, nil
	}}
	if s.LocalImages != nil && recovery.ValidLocalSource(k.Source) && app.Policy == recovery.Manual {
		switch action {
		case "update", "replace", "retry":
			c.LocalStore = s.LocalImages(ctx, z)
		}
	}
	result := c.Operate(action)
	if action == "status" && result.Pending != "" {
		result.InProgress = s.updates.active(z.UID, app.Name)
	}
	return result
}

// installedRelease only receives paths from installed(), which verifies
// the parent and unit ownership and derives names from local accounts.
// No command runs in the zone. Selection and mutation still require the
// complete plan and matching installed bytes in release().
func (s *Server) installedRelease(z *plan.Zone, a *plan.App) (recovery.Result, bool) {
	if s.Releases == nil {
		return recovery.Result{}, false
	}
	body, err := s.State.ReadFile(a.Container.Path)
	if err != nil {
		return recovery.Result{}, false
	}
	ref, policy := config.InstalledPolicy(body, z.Name, a.Name)
	if ref == "" {
		return recovery.Result{}, false
	}
	return s.managedReleaseStatus(recovery.Key{Zone: z.Name, UID: z.UID, App: a.Name, Source: ref}, policy), true
}

func (s *Server) managedReleaseStatus(k recovery.Key, policy recovery.Policy) recovery.Result {
	c := recovery.Controller{Key: k, Policy: policy, Store: s.Releases}
	r := c.Operate("status")
	r.InProgress = r.Pending != "" && s.updates.active(k.UID, k.App)
	return r
}

// Account for every installed app, even if a sibling's record cannot be
// read. Unmanaged units have no saved release unless the installed image
// matches a verified pin awaiting retirement. This never runs a zone command.
// The caller read the installed Quadlet: body and readErr are what it got.
func (s *Server) zoneReleaseStatus(z *plan.Zone, a *plan.App, body []byte, readErr error) recovery.Result {
	k := recovery.Key{Zone: z.Name, UID: z.UID, App: a.Name}
	failed := func(message string) recovery.Result {
		return recovery.Result{Record: recovery.Record{Key: k}, Outcome: recovery.Failed, Error: message}
	}
	if readErr != nil {
		return failed("Cannot read the installed Quadlet.")
	}
	ref, policy := config.InstalledPolicy(body, z.Name, a.Name)
	if ref != "" {
		k.Source = ref
		if s.Releases == nil {
			return failed("The release store is unavailable.")
		}
		return s.managedReleaseStatus(k, policy)
	}
	image, _ := config.NativeImage(body)
	if strings.Contains(image, "@sha256:") || recovery.ValidImageID(image) {
		if s.Releases == nil {
			return failed("The release store is unavailable.")
		}
		saved, err := s.Releases.Read(k)
		if err != nil {
			return failed(err.Error())
		}
		if saved.Version != 0 {
			if saved.Pin() != image {
				return failed("The installed image differs from the saved pin.")
			}
			return recovery.Result{Record: saved, Outcome: recovery.Status, OK: true, Pinned: true, PinImage: image}
		}
	}
	return recovery.Result{Record: recovery.Record{Key: k}, Outcome: "unmanaged", OK: true}
}

// Only the literal installed, root-owned unit may select a managed
// release. Editing the owner's draft must never authorize a rollout.
func (s *Server) hasReleaseUnit(app *plan.App) bool {
	name := app.Container.Path
	if ok, err := s.rootOwned(filepath.Dir(name), state.Dir); err != nil || !ok {
		return false
	}
	if ok, err := s.rootOwned(name, state.File); err != nil || !ok {
		return false
	}
	contents, err := s.State.ReadFile(name)
	return err == nil && bytes.Equal(contents, app.Container.Content)
}

// A newly installed managed unit and its native predecessor can refer
// to the same image ID. Check the running policy as well as the image.
func managedContainer(c look.Container, boot string) bool {
	return c.Image == boot && c.Labels["io.containers.autoupdate"] == ""
}

// Compare the saved release with the observation already taken for the
// owner. A simultaneous rollout can change either between the two reads.
func describeRelease(r recovery.Result, a look.App) *look.Release {
	if !r.OK || r.Outcome != recovery.Status {
		return &look.Release{Problem: "Cannot read the managed release record."}
	}
	info := &look.Release{
		Local: recovery.ValidLocalSource(r.Source), Policy: r.Policy, Held: r.Held, Pinned: r.Pinned,
		Pending: r.Pending != "", InProgress: r.InProgress,
		VerifiedDigest: r.CurrentDigest, PreviousDigest: r.PreviousDigest, PreviousImageID: r.Previous,
	}
	for _, img := range r.Rejected {
		info.Rejected = append(info.Rejected, img.Digest)
	}
	switch {
	case r.Version == 0:
		info.Problem = "No verified release recorded yet."
	case info.Pending && r.InProgress:
		info.Problem = "Deployment in progress."
	case info.Pending:
		info.RecoveryRequired = true
		info.RestoreDigest = r.RestoreTarget().Digest
		info.Problem = "Recovery required. The interrupted deployment may have changed data."
	case a.Container != nil && a.Container.State == "running" && a.ImageID != r.Current:
		info.Problem = "The observed image differs from the verified release. Recheck after any rollout."
	case !r.Pinned && a.Container != nil && a.Container.State == "running" && !managedContainer(*a.Container, r.Key.Tag("boot")):
		info.Problem = fmt.Sprintf("The running container still uses a different image reference or update policy. After any rollout, review hive apply --app %s --refresh --dry-run.", a.Name)
	}
	return info
}
