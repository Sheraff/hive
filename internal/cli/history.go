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
)

func history(env Env, o options, rest []string) int {
	app, ok := oneApp(env, "history", rest)
	if !ok {
		return exitUsage
	}
	query := url.Values{"app": {app}}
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
	if err := c.JSON(context.Background(), "GET", wire.History, query, &entries); err != nil {
		return failed(env, err)
	}
	if entries == nil || slices.ContainsFunc(entries, func(d look.Deployment) bool { return d.App != app || d.Time.IsZero() }) {
		return failed(env, fmt.Errorf("Unexpected deployment history for %s. Check hive version --service.", app))
	}
	return historyResult(env, o.json, app, entries)
}

func historyResult(env Env, asJSON bool, app string, entries []look.Deployment) int {
	var next []suggestion
	switch {
	case len(entries) == 0:
		entries = []look.Deployment{}
		next = []suggestion{inspectApp(app)}
	case entries[0].Outcome == recovery.Failed:
		next = []suggestion{{"Check the container and its health after the failed deployment.", "hive diagnose --app " + app}, inspectLogs(app)}
	case entries[0].Outcome == recovery.Restored:
		next = []suggestion{inspectRelease(app)}
	}
	if asJSON {
		result := map[string]any{"app": app, "entries": entries}
		if len(next) > 0 {
			result["next"] = next
		}
		return document(env, result)
	}
	if len(entries) == 0 {
		look.Headline(env.Stdout, "HISTORY", app, "No deployments found in the retained journal.")
		fmt.Fprintln(env.Stdout, look.Muted(env.Stdout, look.Prose(env.Stdout, "Skipped checks and unchanged images can leave no record.", 0)))
		printSuggestions(env.Stdout, next)
		return exitDone
	}
	look.Headline(env.Stdout, "HISTORY", app, "Newest first. Each row shows the app after the attempt.")
	fmt.Fprintln(env.Stdout)
	rows := [][]string{{"LOCAL TIME", "ZONE", "RESULT", "REVISION", "STATE", "HEALTH", "DURATION"}}
	for _, d := range entries {
		outcome := strings.ReplaceAll(d.Outcome, "_", " ")
		if d.Outcome == recovery.Restored && imageDigest.MatchString(d.AttemptedDigest) {
			outcome += fmt.Sprintf(" (tried %.12s)", strings.TrimPrefix(d.AttemptedDigest, "sha256:"))
		}
		rows = append(rows, []string{d.Time.Local().Format(time.DateTime), d.Zone, outcome,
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
