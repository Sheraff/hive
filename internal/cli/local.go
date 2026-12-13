package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/ports"
	"github.com/Sheraff/hive/internal/proxy"
	"github.com/Sheraff/hive/internal/reconcile"
)

func document(env Env, value any) int {
	encoder := json.NewEncoder(env.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return failed(env, err)
	}
	return exitDone
}

type validation struct {
	Config   string       `json:"config"`
	Offline  bool         `json:"offline,omitempty"`
	Valid    bool         `json:"valid"`
	Problems []string     `json:"problems"`
	Notes    []string     `json:"notes"`
	Next     []suggestion `json:"next,omitempty"`
}

const offlinePorts = "Offline draft. Port assignments ignore existing host accounts. Confirm with hive ports on the target."

func (o options) settings(env Env) reconcile.SettingsFile {
	if o.offline {
		return reconcile.SettingsFile{}
	}
	return reconcile.ReadSettings(env.local())
}

func (o options) inspect(env reconcile.Env, set reconcile.SettingsFile, asked string) (*reconcile.Model, bool) {
	if o.offline {
		return reconcile.InspectDraft(env, o.config, asked)
	}
	return reconcile.Inspect(env, o.config, set, asked)
}

// Target validation requires a readable proxy picture. Offline validation
// never invokes Caddy, which could resolve imports outside the draft.
func validate(env Env, o options, rest []string) int {
	if len(rest) > 0 {
		return usage(env, "Use hive validate --config DIR to check another folder.")
	}
	result := validation{Config: o.config, Offline: o.offline, Problems: []string{}, Notes: []string{}}
	if o.offline {
		result.Notes = append(result.Notes, offlinePorts,
			"Caddy routes and private hostnames are unchecked.")
	}
	var diag bytes.Buffer
	check := env.local()
	check.Stderr = &diag
	set := o.settings(env)
	if !errors.Is(set.Err, fs.ErrNotExist) && set.Broken(check) {
		result.Problems = append(result.Problems, strings.TrimSpace(diag.String()))
	} else if m, ok := o.inspect(check, set, ""); !ok {
		result.Problems = append(result.Problems, strings.TrimSpace(diag.String()))
	} else {
		result.Config = m.Folder
		result.Notes = append(result.Notes, m.Config.Warnings...)
		if o.offline {
			if hint := draftRoutes(m.Config); hint != "" {
				result.Notes = append(result.Notes, hint)
			}
		} else {
			if env.Adapt == nil {
				result.Problems = append(result.Problems, errNoCaddy.Error())
			} else if sites, err := proxy.Look(m.Desired.Proxy.Set(), env.Adapt); err != nil {
				result.Problems = append(result.Problems, sites.Note(err))
			} else {
				result.Problems = append(result.Problems, sites.Problems...)
			}
		}
	}
	result.Valid = len(result.Problems) == 0
	if result.Valid {
		switch {
		case o.offline:
			result.Next = []suggestion{{"On the target host, check the routes and port assignments for these files.", "hive validate --config " + draftArgument(o.config)}}
		case o.config != "":
			result.Next = []suggestion{{"Choose the change to preview. Keep --config " + draftArgument(o.config) + " to compare this folder.", "hive apply --help"}}
		default:
			result.Next = []suggestion{{"Choose what you expect to change before comparing these files with the host.", "hive apply --help"}}
		}
	}
	if o.json {
		if document(env, result) != 0 {
			return exitRefused
		}
	} else {
		for _, problem := range result.Problems {
			fmt.Fprintln(env.Stderr, look.Bad(env.Stderr, problem))
		}
		if result.Valid && o.offline {
			look.Headline(env.Stdout, "VALID", result.Config, "Config structure and port blocks passed offline checks.")
		} else if result.Valid {
			look.Headline(env.Stdout, "VALID", result.Config, "Configuration and Caddy routes passed local checks.")
			fmt.Fprintln(env.Stdout, look.Muted(env.Stdout, look.Prose(env.Stdout, "No running services or installed files were checked.", 0)))
		}
		reconcile.PrintNotes(env.Stdout, result.Notes)
		printSuggestions(env.Stdout, result.Next)
	}
	if !result.Valid {
		return exitRefused
	}
	return exitDone
}

func printPortBlock(t look.Terminal, z ports.Zone) {
	look.Section(t, z.Name, look.Prose(t, z.Account(), 2))
	fields := [][2]string{{"block", fmt.Sprintf("%d-%d", z.First, z.Last)}}
	bindings := z.Bindings()
	for _, used := range bindings {
		address := config.LocalAddress
		if used.Open {
			address = config.OpenAddress
		}
		mapping := fmt.Sprintf("%s:%d -> %d", address, used.Port, used.Container)
		if used.Open {
			mapping = look.Warning(t, mapping+"   open to the network")
		}
		fields = append(fields, [2]string{used.App, mapping})
	}
	if len(bindings) == 0 {
		fields = append(fields, [2]string{"published", look.Muted(t, z.EmptyMessage())})
	}
	free := look.Warning(t, "none, the block is full")
	if next, ok := z.Next(); ok {
		free = look.Bold(t, fmt.Sprint(next))
	}
	look.Fields(t, append(fields, [2]string{"next free", free}))
}

type portBlock struct {
	Name  string       `json:"name"`
	First int          `json:"first"`
	Last  int          `json:"last"`
	Next  *int         `json:"next"`
	Used  []ports.Used `json:"used"`
}

func portJSON(env Env, zones []ports.Zone, asked string, o options) int {
	blocks := []portBlock{}
	for _, z := range zones {
		if asked != "" && z.Name != asked {
			continue
		}
		z.App = o.appName
		b := portBlock{Name: z.Name, First: z.First, Last: z.Last, Used: z.Bindings()}
		if port, ok := z.Next(); ok {
			b.Next = &port
		}
		blocks = append(blocks, b)
	}
	data := map[string]any{"zones": blocks}
	if o.appName != "" {
		data["app"] = o.appName
	}
	if o.offline {
		data["offline"] = true
		data["notes"] = []string{offlinePorts}
	}
	return document(env, data)
}
