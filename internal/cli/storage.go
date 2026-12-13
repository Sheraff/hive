package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/reconcile"
	"github.com/Sheraff/hive/internal/wire"
)

func storageCommand(env Env, o options, _ []string) int {
	if o.live {
		if o.offline {
			return usage(env, "For a draft, use --offline --config DIR without --live. On the target, omit both --offline and --config to inspect live volumes and mounts.")
		}
		if o.config != "" {
			return usage(env, "hive storage --live checks the installed configuration. Omit --config to inspect live volumes and mounts.")
		}
		return liveStorage(env, o)
	}
	m, ok := o.inspect(env.local(), o.settings(env), "")
	if !ok {
		return exitRefused
	}
	if o.offline {
		// Compute paths from the draft alone. Never execute this plan.
		desired, problems := plan.Build(m.Config, m.IDs, nil, "", plan.Sharing{Config: m.Folder})
		if len(problems) > 0 {
			return failed(env, fmt.Errorf("draft storage: %s", problems[0]))
		}
		m.Desired = desired
	}
	s, ok := look.InspectStorage(m.Folder, m.Desired, o.appName, o.app.zone)
	if !ok {
		if o.app.zone != "" {
			return o.suggestList(env, m.Folder, fmt.Sprintf("No zone %s in %s.", o.app.zone, m.Folder),
				suggestion{"Find declared zones in this configuration.", "hive list"})
		}
		return o.noDeclaredApp(env, m.Folder)
	}
	if o.offline {
		s.Offline = true
		s.Notes = append(s.Notes, "Offline draft. Owner, existing volumes and permissions are unknown.")
	}
	if o.json {
		return document(env, s)
	}
	s.Write(env.Stdout)
	return exitDone
}

// Compare on the client. The service never opens a caller-supplied path.
func liveStorage(env Env, o options) int {
	c, ok := asked(env, "storage --live")
	if !ok {
		return exitRefused
	}
	var s look.LiveStorage
	if err := c.JSON(context.Background(), "GET", wire.Storage, nil, &s); err != nil {
		return failed(env, err)
	}
	var desired *plan.Desired
	local := env.local()
	if o.json {
		// The inventory reports missing claims and comparisons itself.
		local.Stderr = io.Discard
	}
	m, ok := reconcile.Inspect(local, "", reconcile.ReadSettings(local), "")
	if ok {
		desired = m.Desired
		declared, _ := look.InspectStorage(m.Folder, desired, "", "")
		s.Compare(declared)
	} else {
		if o.appName != "" {
			return failed(env, fmt.Errorf("Cannot select %s without config. Use hive storage --live for volume and view metadata.", o.appName))
		}
		s.Complete = false
		s.Problem = "Config unavailable. Claims and comparisons are unknown. See hive validate."
	}
	s.CompareViews(desired)
	if o.appName != "" && !s.ForApp(desired, o.appName) {
		return failed(env, fmt.Errorf("No declared app %s. Use hive storage --live to see retained volumes and views.", o.appName))
	}
	if o.app.zone != "" && !s.ForZone(desired, o.app.zone) {
		if desired == nil {
			return failed(env, fmt.Errorf("No installed zone %s found. Config unavailable. See hive validate.", o.app.zone))
		}
		return failed(env, fmt.Errorf("No zone %s found. Use hive storage --live to see installed zones.", o.app.zone))
	}
	if o.json {
		if document(env, s) != exitDone {
			return exitRefused
		}
	} else {
		s.Write(env.Stdout)
	}
	if !s.Complete {
		return exitRefused
	}
	return exitDone
}
