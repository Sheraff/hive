package reconcile

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/plan"
)

func TestFailedActionIdentity(t *testing.T) {
	z := &plan.Zone{Name: "proxy", Apps: []plan.App{{Name: "notes", Unit: "notes.service", Container: plan.File{Content: []byte("file material")}}}}
	for _, test := range []struct {
		what string
		c    diff.Change
		want applyFailure
	}{
		{execute.NotUp, diff.Change{Scope: z.Name, Zone: z, Unit: "notes.service"}, applyFailure{"zone-not-up", "proxy", "proxy", "notes"}},
		{execute.Failed, diff.Change{Scope: diff.Proxy}, applyFailure{"proxy-batch", "proxy", "", ""}},
		{execute.Failed, diff.Change{Kind: diff.InstallFile, Scope: z.Name, Zone: z, File: &z.Apps[0].Container}, applyFailure{diff.InstallFile, "proxy", "proxy", "notes"}},
		{execute.Failed, diff.Change{Kind: diff.ZoneStart, Scope: z.Name, Zone: z, Unit: "notes.service"}, applyFailure{diff.ZoneStart, "proxy", "proxy", "notes"}},
		{execute.Failed, diff.Change{Kind: diff.ZoneStop, Scope: z.Name, Zone: z, Unit: "removed.service"}, applyFailure{diff.ZoneStop, "proxy", "proxy", ""}},
		{execute.Failed, diff.Change{Kind: diff.ZoneReload, Scope: z.Name, Zone: z}, applyFailure{diff.ZoneReload, "proxy", "proxy", ""}},
	} {
		test.c.Text = "description-canary"
		f := failedAction(execute.Event{What: test.what, Change: test.c, Err: errors.New("error-canary")})
		if f != test.want {
			t.Errorf("%v want %v", f, test.want)
		}
		b, err := json.Marshal(f)
		if err != nil || strings.Contains(string(b), "canary") || strings.Contains(string(b), "file material") || strings.Contains(string(b), "ZmlsZSBtYXRlcmlhbA") {
			t.Fatal(err, string(b))
		}
	}
}
