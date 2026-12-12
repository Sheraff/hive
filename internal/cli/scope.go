package cli

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
)

type updateMember struct {
	Eligible   bool   `json:"eligible"`
	Name       string `json:"name"`
	AutoUpdate string `json:"autoUpdate"`
}
type updateZone struct {
	Name string         `json:"name"`
	Apps []updateMember `json:"apps"`
}

// A dry run describes the declared policy and targets. Holds, rejections,
// installed units and registry contents are live checks.
func updateScope(env Env, o options, scope, target string) int {
	intent, label := "automatic_check", "HOST"
	if scope == "app" {
		intent, label = "owner_trial", target
	} else if scope == "zone" {
		label = "Zone " + target
	}
	reply := map[string]any{"action": "update", "intent": intent, "source": "declared", "scope": scope, "target": target, "changed": false, "liveChecks": false}
	if target != "" {
		reply[scope] = target
	}
	list := "hive list"
	if o.offline {
		reply["offline"] = true
		list += " --offline"
	}
	if o.config != "" {
		reply["config"] = o.config
		list += " --config " + draftArgument(o.config)
	}
	refuse := func(reason string, next ...suggestion) int {
		if o.json {
			reply["outcome"], reply["error"] = "refused", reason
			if len(next) > 0 {
				reply["next"] = next
			}
			document(env, reply)
		} else {
			look.Headline(env.Stderr, "REFUSED", label, "Cannot preview this update.")
			fmt.Fprintf(env.Stderr, "\n%s\n", look.Bad(env.Stderr, reason))
			printSuggestions(env.Stderr, next)
		}
		return exitRefused
	}
	host := env.local()
	var diag bytes.Buffer
	host.Stderr = &diag
	m, ok := o.inspect(host, o.settings(env), "")
	if !ok {
		return refuse(strings.TrimSpace(diag.String()))
	}
	reply["config"] = m.Folder
	var localSource, localID string
	zones := []updateZone{}
	for _, z := range m.Config.Zones {
		if scope == "zone" && z.Name != target {
			continue
		}
		if scope == "app" && !slices.ContainsFunc(z.Apps, func(a config.App) bool { return a.Name == target }) {
			continue
		}
		row := updateZone{Name: z.Name, Apps: []updateMember{}}
		for _, a := range z.Apps {
			if scope == "app" {
				if a.Name != target {
					continue
				}
				reply["zone"] = z.Name
				label = z.Name + "/" + target
				if !a.Policy.Valid() {
					return refuse(target+" has no Hive update policy.", suggestion{"Review how to enroll the app.", "hive help updates"})
				}
				if recovery.ValidLocalSource(a.Image) {
					localSource = a.Image
					reply["localImage"] = localSource
					if !o.offline {
						build, err := env.localBuild(m.Desired, localSource)
						if err != nil {
							return refuse(err.Error(), suggestion{"Review the local image requirements.", "hive help updates"})
						}
						localID = build.id
						reply["localImageId"] = localID
					}
				}
			}
			row.Apps = append(row.Apps, updateMember{Name: a.Name, AutoUpdate: a.AutoUpdate(), Eligible: scope == "app" || a.Policy == "automatic"})
		}
		zones = append(zones, row)
	}
	if target != "" && len(zones) == 0 {
		return refuse(fmt.Sprintf("No %s %s in %s.", scope, target, m.Folder), suggestion{"Find declared apps and zones in this folder.", list})
	}
	if o.json {
		reply["zones"] = zones
		if scope == "all" {
			reply["pruneDanglingImages"] = true
		}
		if scope == "app" {
			reply["only"] = true
		}
		return document(env, reply)
	}
	w := env.Stdout
	_, interactive := w.(look.Terminal)
	if scope == "app" {
		look.Headline(w, "PREVIEW", label, fmt.Sprintf("Owner trial for this app only (%s policy).", zones[0].Apps[0].AutoUpdate))
	} else {
		look.Headline(w, "PREVIEW", label, "Automatic update check.")
	}
	source := "Declared policy"
	if o.offline {
		source = "Offline draft"
	}
	if interactive {
		look.Section(w, source, "No changes made.")
		look.Fields(w, [][2]string{{"Config", m.Folder}})
	} else {
		fmt.Fprintf(w, "\n%s in %s. No changes made.\n", source, m.Folder)
	}
	look.Warn(w, "Hive did not check installed units, pauses, rejected images or the registry.")
	note := func(text string) { fmt.Fprintln(w, look.Prose(w, text, 0)) }
	if localSource != "" {
		fields := [][2]string{{"Local image", localSource}}
		if localID != "" {
			fields = append(fields, [2]string{"Owner image ID", localID})
		} else {
			fields = append(fields, [2]string{"Owner image ID", look.Muted(w, "Not inspected offline.")})
		}
		fmt.Fprintln(w)
		look.Fields(w, fields)
		note("The update checks the tag again. If startup fails, you choose what runs next.")
		return exitDone
	}
	if scope == "app" {
		note("A live trial can install an image even if you paused automatic updates.")
		note("The pause stays in place. If startup fails, you choose what runs next.")
		return exitDone
	}
	if len(zones) == 0 {
		note("No zones declared.")
		return exitDone
	}
	note("Hive skips paused apps and images that failed to start or that you rolled back.")
	note("If startup fails, Hive tries to restore the last verified image.")
	if scope == "all" {
		note("A successful machine-wide check also removes dangling images in idle managed zones.")
	}
	for _, z := range zones {
		look.Section(w, "Zone "+z.Name, "")
		if len(z.Apps) == 0 {
			fmt.Fprintln(w, "  No apps declared.")
		}
		var fields [][2]string
		for _, app := range z.Apps {
			policy := "skip, no Hive update policy"
			switch app.AutoUpdate {
			case "automatic":
				policy = "check for new images automatically"
			case "manual":
				policy = "skip, manual updates"
			case "local", "registry", "unknown":
				policy = "skip, native AutoUpdate= is outside Hive"
			}
			if interactive {
				if !app.Eligible {
					policy = look.Muted(w, policy)
				}
				fields = append(fields, [2]string{app.Name, policy})
			} else {
				fmt.Fprintf(w, "  %s  %s\n", app.Name, policy)
			}
		}
		describeFields(w, fields)
	}
	return exitDone
}
