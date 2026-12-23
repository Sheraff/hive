package reconcile

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/zone"
)

// A preview exposes descriptions only. A diff.Change also points at file
// contents and entire plans, which never belong on the wire.
type previewChange struct {
	Effect string    `json:"effect,omitempty"`
	Kind   diff.Kind `json:"kind"`
	Scope  string    `json:"scope"`
	Zone   string    `json:"zone,omitempty"`
	Text   string    `json:"text"`
}

type previewResult struct {
	ApplyTarget
	Code      string            `json:"code,omitempty"`
	Error     string            `json:"error,omitempty"`
	Next      []look.Suggestion `json:"next,omitempty"`
	Changed   bool              `json:"changed"`
	Guard     *Guard            `json:"guard,omitempty"`
	Config    string            `json:"config"`
	Preflight string            `json:"preflight"`
	Changes   []previewChange   `json:"changes"`
	Refusals  []string          `json:"refusals"`
	Notes     []string          `json:"notes"`
}

// Preview compares the host with a draft or the installed configuration.
func Preview(env Env, o Request) int {
	var diag bytes.Buffer
	if o.JSON {
		env.Stderr = &diag
	}
	p := previewResult{ApplyTarget: o.Target(), Config: o.Config, Preflight: "blocked", Changes: []previewChange{}, Refusals: []string{}, Notes: []string{}}
	finish := func() int {
		if !o.JSON {
			return exitRefused
		}
		if diag.Len() > 0 {
			p.Refusals = append(p.Refusals, strings.TrimSpace(diag.String()))
		}
		if len(p.Refusals) > 0 {
			p.Code, p.Error = "preview_refused", p.Refusals[0]
			if p.Guard != nil && p.Guard.outside() {
				p.Code = "outside_target"
			}
		}
		enc := json.NewEncoder(env.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(p); err != nil || len(p.Refusals) > 0 {
			return exitRefused
		}
		return exitDone
	}
	m, ok := loadForApply(env, o)
	if !ok {
		return finish()
	}
	p.Config = m.Folder
	result, err := diff.Compare(m.Desired, env.State)
	if err != nil {
		unreadable(env, err)
		return finish()
	}

	// Never give an alternate directory to privileged native validators.
	// Only the config selected by the installed settings is eligible for apply.
	if len(result.Refusals) == 0 {
		if o.Config != "" || env.Machine == nil {
			p.Preflight = "skipped"
		} else {
			v, err := env.Machine.Check(m.Desired, execute.Options{Preview: true})
			if err != nil {
				result.Refusals = append(result.Refusals, fmt.Sprintf("The files to install could not be checked: %v", err))
			}
			result.Refusals = append(result.Refusals, v.Refusals...)
			result.Notes = append(result.Notes, v.Notes...)
			p.Preflight = "failed"
			if len(result.Refusals) == 0 {
				p.Preflight = "passed"
			}
		}
	}
	if len(result.Refusals) == 0 {
		p.Guard, err = o.guardPlan(m.Desired, result)
		if err == nil && (p.Guard == nil || p.Guard.Allowed) {
			err = p.Guard.requireAbsent(env, m.Desired, o.NewVolumes...)
			if err == nil {
				for _, name := range o.NewVolumes {
					result.Notes = append(result.Notes, fmt.Sprintf("Volume %s was absent at inspection. Keep --require-new-volume %s on apply to repeat this check.", name, name))
				}
			}
		}
		if err != nil {
			result.Refusals = append(result.Refusals, err.Error())
		}
	}
	if p.Preflight == "passed" && len(result.Refusals) == 0 && len(result.Changes) == 0 && len(o.NewVolumes) == 0 {
		if zone.ValidName(o.Scope) || strings.HasPrefix(o.Scope, "zone:") {
			result.Notes = append(result.Notes, "If apply was interrupted, running apps may still use old settings. See hive help rollout for --app APP --refresh.")
		}
	}
	p.Refusals = append(p.Refusals, result.Refusals...)
	p.Notes = append(p.Notes, m.withNotes(result.Notes)...)
	if len(result.Refusals) == 0 {
		for i, change := range result.Changes {
			item := previewChange{Kind: change.Kind, Scope: change.Scope, Text: change.Text}
			if p.Guard != nil {
				item.Effect = p.Guard.Effects[i]
			}
			if change.Zone != nil {
				item.Zone = change.Zone.Name
			}
			p.Changes = append(p.Changes, item)
		}
		if p.Guard != nil && !p.Guard.Allowed {
			p.Refusals = append(p.Refusals, p.Guard.reason())
			p.Next = []look.Suggestion{o.review("Resolve unrelated changes and preview again with the same safeguards.")}
		} else if p.Preflight == "passed" && len(p.Changes) > 0 {
			p.Next = []look.Suggestion{{
				Purpose: "After review, apply with the same safeguards. Hive checks the plan again.",
				Command: "hive apply" + o.ScopeFlags(),
			}}
		}
	}
	if !o.JSON {
		return p.report(env)
	}
	return finish()
}

// Present the same checked plan as the JSON response. A refusal is never
// an offer to apply a subset of the actions.
func (p previewResult) report(env Env) int {
	out := env.Stdout
	if len(p.Refusals) > 0 {
		refused(env.Stderr, p.ApplyTarget, p.Refusals, p.Guard)
		if len(p.Changes) == 0 {
			return exitRefused
		}
	} else {
		look.Headline(out, "PREVIEW", p.label(), "No changes made.")
	}
	switch p.Preflight {
	case "passed":
		const passed = "Preflight passed for nft, Quadlet and Caddy."
		const later = "DNS and live checks run during apply."
		if t, ok := out.(look.Terminal); ok && t.Width > 0 && len(passed)+1+len(later) > t.Width {
			fmt.Fprintln(out, look.Good(out, look.Prose(out, passed, 0)))
			fmt.Fprintln(out, look.Muted(out, look.Prose(out, later, 0)))
		} else {
			fmt.Fprintln(out, look.Good(out, passed), look.Muted(out, later))
		}
	case "skipped":
		look.Warn(out, "Comparison only. Native checks require the installed configuration and service.")
	}
	configField(out, p.Config)
	if len(p.Changes) == 0 {
		fmt.Fprintln(out, look.Muted(out, "Nothing to change."))
	} else {
		title := fmt.Sprintf("Planned changes (%d)", len(p.Changes))
		if _, ok := out.(look.Terminal); ok {
			look.Section(out, title, "")
		} else {
			fmt.Fprintln(out, title)
		}
		for _, change := range p.Changes {
			printChange(out, change.Kind, change.Scope, change.Text, change.Effect)
		}
	}
	if len(p.Refusals) > 0 {
		look.PrintSuggestions(env.Stderr, p.Next)
		return exitRefused
	}
	PrintNotes(out, p.Notes)
	look.PrintSuggestions(out, p.Next)
	return exitDone
}
