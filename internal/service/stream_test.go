package service

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/wire"
)

// A scoped preview with an unrelated change exercises both streams over
// the real client and service. Piping either stream leaves the other alone.
func TestPreviewTerminalStreams(t *testing.T) {
	d := desired(t, fixture)
	f := statetest.Debian()
	statetest.PlaceSecrets(f, d)
	w := startOn(t, f, d)
	c := client.New(w.socket)
	q := url.Values{"intent": {"scoped"}, "scope": {"demo-clock"}}
	run := func(interactiveOut, interactiveErr, color bool) (string, string) {
		t.Helper()
		var out, diag bytes.Buffer
		dest := func(b *bytes.Buffer, interactive bool) io.Writer {
			if interactive {
				return look.Terminal{Writer: b, Width: 70, Color: color}
			}
			return b
		}
		code, err := c.Stream(t.Context(), "POST", wire.PreviewApply, q, dest(&out, interactiveOut), dest(&diag, interactiveErr))
		if err != nil || code != 1 || len(w.changer.Done) != 0 {
			t.Fatalf("expected refusal without writes, got exit %d, %v", code, err)
		}
		return out.String(), diag.String()
	}
	plain, plainErr := run(false, false, false)
	styled, styledErr := run(true, true, true)
	if !strings.Contains(styled, "\x1b[") || !strings.Contains(styledErr, "\x1b[") ||
		!strings.Contains(styledErr, "REFUSED") || !strings.Contains(styledErr, "hive apply --app demo-clock --dry-run") {
		t.Fatalf("missing styling or guarded suggestion:\n%s\n%s", styled, styledErr)
	}
	if out, diag := run(false, true, true); out != plain || diag != styledErr {
		t.Fatal("redirecting stdout changed the diagnostics or decorated a pipe")
	}
	if out, diag := run(true, false, true); out != styled || diag != plainErr {
		t.Fatal("redirecting stderr changed the plan or decorated a pipe")
	}
	sgr := regexp.MustCompile(`\x1b\[[0-9;]*m`)
	if out, diag := run(true, true, false); out != sgr.ReplaceAllString(styled, "") || diag != sgr.ReplaceAllString(styledErr, "") {
		t.Fatal("NO_COLOR changed the layout")
	}
	q.Set(wire.JSON, "1")
	if out, diag := run(true, true, true); !json.Valid([]byte(out)) || diag != "" || strings.Contains(out, "\\u001b") {
		t.Fatal("terminal options leaked into structured output")
	}
}

func TestStreamIgnoresIrrelevantTerminalHints(t *testing.T) {
	for _, path := range []string{
		wire.Logs, wire.Signal, wire.SignalResult, wire.RestartResult, wire.UpdateAllResult, wire.UpdateZoneResult,
		wire.PreviewApply + "?json=1", wire.Apply + "?json=1",
	} {
		r := httptest.NewRequest("POST", path, nil)
		r.Header.Set(wire.StdoutTerminal, "80;color")
		r.Header.Set(wire.StderrTerminal, "80;color")
		s := newStream(httptest.NewRecorder(), r)
		for _, w := range []io.Writer{s.Out(), s.Err()} {
			if _, styled := w.(look.Terminal); styled {
				t.Errorf("unexpected terminal for %s", path)
			}
		}
	}
	for _, hint := range []string{"", "0", "-1", "65536;color", "no", "80;unknown", "80;color;color"} {
		if _, styled := streamOutput(io.Discard, hint).(look.Terminal); styled {
			t.Errorf("accepted invalid hint %q", hint)
		}
	}
}
