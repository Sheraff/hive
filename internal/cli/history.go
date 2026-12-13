package cli

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zone"
)

func history(env Env, o options, _ []string) int {
	path, scope, target := wire.History, "app", o.appName
	if o.app.zone != "" {
		path, scope, target = wire.HistoryZone, "zone", o.app.zone
	}
	query := url.Values{scope: {target}}
	if o.lines != "" {
		n, err := strconv.Atoi(o.lines)
		if err != nil || n < 1 || n > 100 {
			return usage(env, "-n needs a number from 1 to 100.")
		}
		query.Set("lines", o.lines)
	}
	c, ok := asked(env, "history")
	if !ok {
		return exitRefused
	}
	var entries []look.Deployment
	if err := c.JSON(context.Background(), "GET", path, query, &entries); err != nil {
		return failed(env, err)
	}
	if entries == nil || slices.ContainsFunc(entries, func(d look.Deployment) bool {
		return d.Time.IsZero() || !zone.ValidName(d.App) ||
			scope == "app" && d.App != target || scope == "zone" && d.Zone != target
	}) {
		return failed(env, fmt.Errorf("Unexpected deployment history for %s %s. Check hive version --service.", scope, target))
	}
	return historyResult(env, o.json, scope, target, entries)
}

func historyResult(env Env, asJSON bool, scope, target string, entries []look.Deployment) int {
	title, column := target, "ZONE"
	var next []suggestion
	switch {
	case scope == "zone":
		title, column = "zone "+target, "APP"
		// A historical app may now belong to another zone.
		if len(entries) == 0 || entries[0].Outcome == recovery.Failed || entries[0].Outcome == recovery.Restored {
			next = []suggestion{{"Check which apps are running in this zone.", "hive status --zone " + target}}
		}
	case len(entries) == 0:
		next = []suggestion{inspectApp(target)}
	case entries[0].Outcome == recovery.Failed:
		next = []suggestion{{"Check the container and its health after the failed deployment.", "hive diagnose --app " + target}, inspectLogs(target)}
	case entries[0].Outcome == recovery.Restored:
		next = []suggestion{inspectRelease(target)}
	}
	if asJSON {
		result := map[string]any{scope: target, "entries": entries}
		if len(next) > 0 {
			result["next"] = next
		}
		return document(env, result)
	}
	if len(entries) == 0 {
		look.Headline(env.Stdout, "HISTORY", title, "No deployments found in the retained journal.")
		fmt.Fprintln(env.Stdout, look.Muted(env.Stdout, look.Prose(env.Stdout, "Skipped checks and unchanged images can leave no record.", 0)))
		printSuggestions(env.Stdout, next)
		return exitDone
	}
	look.Headline(env.Stdout, "HISTORY", title, "Newest first. Each row shows the app after the attempt.")
	fmt.Fprintln(env.Stdout)
	rows := [][]string{{"LOCAL TIME", column, "RESULT", "REVISION", "STATE", "HEALTH", "DURATION"}}
	for _, d := range entries {
		name := d.Zone
		if scope == "zone" {
			name = d.App
		}
		outcome := strings.ReplaceAll(d.Outcome, "_", " ")
		if d.Outcome == recovery.Restored && imageDigest.MatchString(d.AttemptedDigest) {
			outcome += fmt.Sprintf(" (tried %.12s)", strings.TrimPrefix(d.AttemptedDigest, "sha256:"))
		}
		rows = append(rows, []string{d.Time.Local().Format(time.DateTime), name, outcome,
			fmt.Sprintf("%.12s", historyField(d.ContainerRevision)), historyField(d.State), historyField(d.Health),
			(time.Duration(d.DurationMS) * time.Millisecond).String()})
	}
	if err := look.Columns(env.Stdout, rows); err != nil {
		return failed(env, err)
	}
	printSuggestions(env.Stdout, next)
	return exitDone
}

func historyField(value string) string {
	if value == "" {
		return "-"
	}
	return value
}
