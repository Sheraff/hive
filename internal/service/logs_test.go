package service

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/wire"
)

func TestZoneLogs(t *testing.T) {
	w := start(t)
	w.zones.journal = `{"MESSAGE":"tick\ntock","CONTAINER_NAME":"demo-clock","CONTAINER_ID":"aa","__REALTIME_TIMESTAMP":"1000000","_CMDLINE":"private"}
{"MESSAGE":"plot","CONTAINER_NAME":"demo-graph","CONTAINER_ID":"bb","__REALTIME_TIMESTAMP":"2000000"}
{"MESSAGE":"private","CONTAINER_NAME":"sso","CONTAINER_ID":"cc"}
{"MESSAGE":"private","SYSLOG_IDENTIFIER":"demo-clock","CONTAINER_ID":"aa"}
{"MESSAGE":"private","CONTAINER_NAME":"demo-graph"}
{"MESSAGE":"slow","CONTAINER_NAME":"demo-clock","CONTAINER_ID":"aa","PRIORITY":"3","__REALTIME_TIMESTAMP":"3000000"}
{"MESSAGE":"ready","CONTAINER_NAME":"demo-graph","CONTAINER_ID":"dd","__REALTIME_TIMESTAMP":"4000000"}
`
	out, diag, code := w.hive("logs", "--zone", "shared", "-n4", "--since=-1h")
	if code != 0 || out != "1970-01-01 00:00:01 [demo-clock] tick\n                    [demo-clock] tock\n"+
		"1970-01-01 00:00:02 [demo-graph] plot\n1970-01-01 00:00:04 [demo-graph] ready\n" ||
		diag != "1970-01-01 00:00:03 [demo-clock] slow\n-- a new container of demo-graph: dd --\n" {
		t.Fatal(code, out, diag)
	}
	if ran := w.zones.commands(); len(ran) != 1 || ran[0] != "2000: journalctl --user --no-pager --quiet -o json "+
		"--output-fields=MESSAGE,PRIORITY,CONTAINER_ID,CONTAINER_NAME --lines=4 --since=-1h CONTAINER_NAME=demo-clock CONTAINER_NAME=demo-graph" {
		t.Fatal(ran)
	}
}

func TestZoneLogsOnlyInstalledApps(t *testing.T) {
	w := start(t)
	const dir = plan.QuadletsDir + "/2000/"
	w.state.Remove(dir + "demo-clock.container")
	w.state.PutFile(dir+"extra.container", 0o644, sharedID, sharedID, nil)
	w.zones.journal = `{"MESSAGE":"private","CONTAINER_NAME":"extra","CONTAINER_ID":"cc"}`
	out, diag, code := w.hive("logs", "--zone", "shared", "--since", "today")
	if code != 0 || out != "" || !strings.Contains(diag, "no output") {
		t.Fatal(code, out, diag)
	}
	w.state.Remove(dir + "demo-graph.container")
	for _, name := range []string{"shared", "unknown"} {
		if msg := w.refusal("logs --zone " + name); !strings.Contains(msg, "No installed apps found in zone "+name) {
			t.Error(msg)
		}
	}
	if ran := w.zones.commands(); len(ran) != 1 || !strings.HasSuffix(ran[0], "--lines=all --since=today CONTAINER_NAME=demo-graph") {
		t.Fatal(ran)
	}
}

func TestFollowZoneLogs(t *testing.T) {
	w := start(t)
	w.zones.journal = `{"MESSAGE":"one","CONTAINER_NAME":"demo-clock","CONTAINER_ID":"aa"}` + "\n"
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	reading := &signalWriter{seen: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := client.New(w.socket).Stream(ctx, "GET", wire.LogsZone, map[string][]string{"zone": {"shared"}, "follow": {"1"}}, reading, io.Discard)
		done <- err
	}()
	select {
	case <-reading.seen:
		stop()
	case <-ctx.Done():
		t.Fatal("received no output while following")
	}
	if err := <-done; err == nil {
		t.Error("canceled follow ended successfully")
	}
	select {
	case <-w.zones.follow:
	case <-time.After(5 * time.Second):
		t.Fatal("zone reader did not stop")
	}
}
