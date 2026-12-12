package service

import (
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
)

func diffChange(text string) diff.Change { return diff.Change{Text: text} }

// countingChanger counts the changes it is asked to make.
type countingChanger struct{ done int }

var _ execute.Machine = (*countingChanger)(nil)

func (c *countingChanger) Check(*plan.Desired, execute.Options) (execute.Verdict, error) {
	return execute.Verdict{}, nil
}
func (c *countingChanger) Do(diff.Change) error                 { c.done++; return nil }
func (c *countingChanger) Proxy(changes []diff.Change) error    { c.done += len(changes); return nil }
func (c *countingChanger) WaitForUnit(*plan.Zone, string) error { c.done++; return nil }
func (c *countingChanger) DeleteZone(state.User) error          { c.done++; return nil }
