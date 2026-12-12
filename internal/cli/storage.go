package cli

import (
	"context"
	"fmt"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/reconcile"
	"github.com/Sheraff/hive/internal/wire"
)

func storageCommand(env Env, o options, rest []string) int {
	if len(rest) > 1 {
		return usage(env, "hive storage [--app APP] [--config DIR] [--json]")
	}
	target := ""
	if len(rest) == 1 {
		target = rest[0]
		if !named(env, "an app", target) {
			return exitUsage
		}
	}
	if o.live {
		if o.offline {
			return usage(env, "For a draft, use --offline --config DIR without --live. On the target, omit both --offline and --config to inspect live volumes and mounts.")
		}
		if o.config != "" {
			return usage(env, "hive storage --live checks the installed configuration. Omit --config to inspect live volumes and mounts.")
		}
		return liveStorage(env, o, target)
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
	s, ok := look.InspectStorage(m.Folder, m.Desired, target)
	if !ok {
		return o.suggestList(env, m.Folder, fmt.Sprintf("No app %s in %s.", target, m.Folder),
			suggestion{"Find declared apps in this configuration.", "hive list"})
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
func liveStorage(env Env, o options, target string) int {
	c, ok := asked(env, "storage --live")
	if !ok {
		return exitRefused
	}
	var s look.LiveStorage
	if err := c.JSON(context.Background(), "GET", wire.Storage, nil, &s); err != nil {
		return failed(env, err)
	}
	m, ok := reconcile.Inspect(env.local(), "", reconcile.ReadSettings(env.local()), "")
	if ok {
		declared, _ := look.InspectStorage(m.Folder, m.Desired, "")
		s.Compare(declared)
		s.CompareViews(m.Desired)
		if target != "" && !s.ForApp(m.Desired, target) {
			return failed(env, fmt.Errorf("No declared app %s. Use hive storage --live to see retained volumes and views.", target))
		}
	} else {
		if target != "" {
			return failed(env, fmt.Errorf("Cannot select %s without config. Use hive storage --live for volume and view metadata.", target))
		}
		s.CompareViews(nil)
		s.Complete = false
		s.Problem = "Config unavailable. Claims and comparisons are unknown."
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
