package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/wire"
)

func releaseCommand(verb string) func(Env, options, []string) int {
	return func(env Env, o options, rest []string) int {
		action := verb
		if verb == "recovery" {
			action = "status"
		}
		zoneStatus := action == "status" && o.app.zone != ""
		var app string
		if !zoneStatus {
			var ok bool
			app, ok = oneApp(env, "release "+action, rest)
			if !ok {
				return exitUsage
			}
		}
		if o.releaseDigest != "" && ((verb != "rollback" && verb != "retry") || !recovery.ValidDigest(o.releaseDigest)) {
			return usage(env, "Give the full sha256: release digest shown by hive release status --app "+app+".")
		}
		c := env.service()
		if c == nil {
			socket := env.Socket
			if socket == "" {
				socket = wire.Socket
			}
			return releaseError(env, o, app, action, "refused", fmt.Errorf("Hive's service socket is missing at %s.", socket),
				suggestion{"Review how to set up the service on this host.", "hive setup --help"})
		}
		method, path, operation := "GET", wire.Recovery, verb
		q := url.Values{"app": {app}}
		if verb == "update" {
			method, path = "POST", wire.UpdateOnly
		} else if verb != "recovery" {
			method = "POST"
			if o.releaseDigest != "" {
				operation += "-to"
				q.Set("digest", o.releaseDigest)
			}
			q.Set("action", operation)
		}
		var r recovery.Result
		var err error
		if zoneStatus {
			var results []recovery.Result
			err = c.JSON(context.Background(), method, path, url.Values{"zone": {o.app.zone}}, &results)
			if err == nil {
				if releaseZoneAnswer(results, o.app.zone) {
					return reportReleaseZone(env, o, results)
				}
				err = errors.New("Unexpected zone release response. Check hive version --service.")
			}
		} else {
			err = c.JSON(context.Background(), method, path, q, &r)
			if err == nil && (!releaseAnswer(r, operation, app) || o.releaseDigest != "" && r.OK && r.CurrentDigest != o.releaseDigest) {
				err = errors.New("Unexpected release response.")
			}
		}
		if err != nil {
			if refused, ok := errors.AsType[*client.Refused](err); ok && refused.Status >= 400 && refused.Status < 500 {
				if verb == "update" && refused.Status == 404 {
					return releaseError(env, o, app, action, "refused", fmt.Errorf("%w\nNo zone fallback. Check the app name.", err),
						suggestion{"Compare client and service versions for single-app update support.", "hive version --service"})
				}
				return releaseError(env, o, app, action, "refused", err)
			}
			if zoneStatus {
				return releaseError(env, o, app, action, "unknown", err,
					suggestion{"Check which apps are running in this zone.", "hive status --zone " + o.app.zone})
			}
			if method == "GET" {
				return releaseError(env, o, app, action, "unknown", err, inspectApp(app))
			}
			// A lost answer does not cancel an accepted operation.
			return releaseError(env, o, app, action, "unknown", err, inspectRelease(app), inspectApp(app),
				suggestion{"Review recent deployment attempts before retrying.", "hive history --app " + app})
		}
		report := describeRelease(r, action, o.releaseDigest)
		if o.json {
			if document(env, report) != exitDone {
				return exitRefused
			}
		} else if r.OK {
			report.print(env.Stdout)
		} else {
			report.print(env.Stderr)
		}
		if !r.OK {
			return exitRefused
		}
		return exitDone
	}
}

// Without a valid response there is no record, zone or hold to report.
func releaseError(env Env, o options, app, action, outcome string, err error, next ...suggestion) int {
	scope, target := "app", app
	if action == "status" && o.app.zone != "" {
		scope, target = "zone", o.app.zone
	}
	message := "Hive refused the " + action + " request. No changes were made."
	if outcome == "unknown" {
		message = "Hive could not confirm the " + action + " outcome. The operation may still be running."
		if action == "status" {
			message = "Hive could not read the saved release."
		}
	}
	if o.json {
		reply := map[string]any{"ok": false, scope: target, "scope": scope, "action": action, "outcome": outcome, "state": "unknown", "error": err.Error(), "message": message}
		if action == "update" {
			reply["intent"] = "owner_trial"
		}
		if refused, ok := errors.AsType[*client.Refused](err); ok {
			reply["status"] = refused.Status
		}
		if outcome == "refused" || action == "status" {
			reply["changed"] = false
		}
		if o.releaseDigest != "" {
			reply["requestedReleaseDigest"] = o.releaseDigest
		}
		if len(next) != 0 {
			reply["next"] = next
		}
		document(env, reply)
	} else {
		look.Headline(env.Stderr, strings.ToUpper(outcome), target, message)
		fmt.Fprintf(env.Stderr, "\n%s\n", look.Bad(env.Stderr, err.Error()))
		printSuggestions(env.Stderr, next)
	}
	return exitRefused
}

// Only accept a result that belongs to the requested app and operation.
// Older services may refuse a request. Never retry under a broader scope.
func releaseAnswer(r recovery.Result, action, app string) bool {
	if r.App != app || r.InProgress && (action != "recovery" || r.Pending == "") ||
		r.AttemptedDigest != "" && !recovery.ValidDigest(r.AttemptedDigest) ||
		r.PinImage != "" && r.PinImage != r.Pin() {
		return false
	}
	if r.Outcome == recovery.Failed {
		return !r.OK && r.Error != "" && (r.Version == 0 && r.Record.Equal(recovery.Record{Key: r.Key}) || r.Check(r.Key) == nil)
	}
	if r.Error != "" || r.OK && action != "recovery" && r.Pending != "" {
		return false
	}
	if r.Version == 0 {
		return action == "recovery" && r.Outcome == recovery.Status && r.OK && r.Record.Equal(recovery.Record{Key: r.Key}) && r.Key.Valid()
	}
	if r.Check(r.Key) != nil {
		return false
	}
	switch action {
	case "recovery":
		return r.OK && r.Outcome == recovery.Status
	case "hold":
		return r.OK && r.Outcome == recovery.Held && r.Held
	case "resume":
		return r.OK && r.Outcome == recovery.Resumed && !r.Held
	case "rollback-to":
		return r.OK && (r.Outcome == recovery.Reverted || r.Outcome == recovery.Current) && r.Held && r.Pending == ""
	case "rollback":
		return r.OK && r.Outcome == recovery.Reverted && r.Held
	case "retire":
		return r.OK && r.Outcome == recovery.Retired && r.Pinned
	case "restore":
		return r.OK && r.Outcome == recovery.Recovered && r.Held && r.Pending == ""
	case "retry", "retry-to", "update", "replace":
		if r.Outcome == recovery.Rejected {
			return !r.OK && (action == "update" || action == "replace")
		}
		return r.OK && r.Pending == "" && (r.Outcome == recovery.Promoted || (action == "update" && r.Outcome == recovery.Current))
	}
	return false
}
