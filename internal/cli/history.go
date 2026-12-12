package cli

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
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
		fmt.Fprintf(env.Stdout, "HISTORY   %s   No deployments found in the retained journal.\n", app)
		fmt.Fprintln(env.Stdout, "Skipped checks and unchanged images can leave no record.")
		printSuggestions(env.Stdout, next)
		return exitDone
	}
	fmt.Fprintf(env.Stdout, "HISTORY   %s   Newest first. Each row shows the app after the attempt.\n\n", app)
	w := tabwriter.NewWriter(env.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "LOCAL TIME\tZONE\tRESULT\tREVISION\tSTATE\tHEALTH\tDURATION")
	for _, d := range entries {
		outcome := strings.ReplaceAll(d.Outcome, "_", " ")
		if d.Outcome == recovery.Restored && imageDigest.MatchString(d.AttemptedDigest) {
			outcome += fmt.Sprintf(" (tried %.12s)", strings.TrimPrefix(d.AttemptedDigest, "sha256:"))
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%.12s\t%s\t%s\t%s\n", d.Time.Local().Format(time.DateTime),
			d.Zone, outcome, historyField(d.ContainerRevision), historyField(d.State), historyField(d.Health),
			time.Duration(d.DurationMS)*time.Millisecond)
	}
	if err := w.Flush(); err != nil {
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
