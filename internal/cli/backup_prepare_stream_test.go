package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/testkit"
)

const streamedGeneration = "20261217T030000Z-0123abcd"

// streamedResult is a complete streamed generation: it has no folder.
func streamedResult() backup.Result {
	r := generationResult(streamedGeneration)
	r.Directory = ""
	r.Timings.Zones = []backup.ZoneTiming{{Zone: "media", Apps: []string{"notes"}, Stop: "confirmed", Restart: "confirmed",
		BufferWaitMS: 1200, PeakBufferedBytes: 4096}}
	return r
}

// streams replaces the stream function and counts its runs. The fake
// channel is open, and must be checked before the service is asked.
func (h *backupHost) streams(t *testing.T, run func(p backup.Plan, fd, bufferBytes int, allowStop bool, recheck func(backup.Plan) error) (backup.Result, error)) *int {
	n := new(int)
	h.env.backup.channel = func(int) error { return nil }
	h.env.backup.prepareStream = func(_ context.Context, p backup.Plan, fd, bufferBytes int, allowStop bool, remote backup.Remote, recheck func(backup.Plan) error) (backup.Result, error) {
		*n++
		if remote != h.remote {
			t.Error("the stream got another service")
		}
		return run(p, fd, bufferBytes, allowStop, recheck)
	}
	return n
}

func unexpectedStream(backup.Plan, int, int, bool, func(backup.Plan) error) (backup.Result, error) {
	return backup.Result{}, errors.New("unexpected")
}

func TestPrepareStreamUsage(t *testing.T) {
	h := newBackupHost(t)
	ran := h.streams(t, unexpectedStream)
	base := []string{"backup", "prepare", "--all", "--allow-stop"}
	sum := []string{"--expect-plan-sha256", strings.Repeat("a", 64)}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no target":           {sum, "--output DIR"},
		"both targets":        {append([]string{"--stream-fd", "3", "--output", "dir"}, sum...), "Choose one"},
		"no plan":             {[]string{"--stream-fd", "3"}, "--expect-plan-sha256"},
		"short plan":          {[]string{"--stream-fd", "3", "--expect-plan-sha256", "abc"}, "--expect-plan-sha256"},
		"no number":           {append([]string{"--stream-fd"}, sum...), "--stream-fd"},
		"empty number":        {append([]string{"--stream-fd="}, sum...), "--stream-fd"},
		"stdin":               {append([]string{"--stream-fd", "0"}, sum...), "3 or higher"},
		"stdout":              {append([]string{"--stream-fd", "1"}, sum...), "3 or higher"},
		"stderr":              {append([]string{"--stream-fd", "2"}, sum...), "3 or higher"},
		"negative":            {append([]string{"--stream-fd", "-3"}, sum...), "3 or higher"},
		"leading zero":        {append([]string{"--stream-fd", "03"}, sum...), "3 or higher"},
		"plus":                {append([]string{"--stream-fd", "+3"}, sum...), "3 or higher"},
		"hexadecimal":         {append([]string{"--stream-fd", "0x3"}, sum...), "3 or higher"},
		"space":               {append([]string{"--stream-fd", " 3"}, sum...), "3 or higher"},
		"line feed":           {append([]string{"--stream-fd", "3\n"}, sum...), "3 or higher"},
		"too large":           {append([]string{"--stream-fd", "4294967299"}, sum...), "3 or higher"},
		"fd twice":            {append([]string{"--stream-fd", "3", "--stream-fd", "4"}, sum...), "twice"},
		"buffer, folder":      {[]string{"--output", "dir", "--buffer-mib", "8"}, "--stream-fd"},
		"buffer alone":        {append([]string{"--buffer-mib", "8"}, sum...), "--stream-fd"},
		"no buffer":           {append([]string{"--stream-fd", "3", "--buffer-mib", "0"}, sum...), "1 to 512"},
		"large buffer":        {append([]string{"--stream-fd", "3", "--buffer-mib", "513"}, sum...), "1 to 512"},
		"negative buffer":     {append([]string{"--stream-fd", "3", "--buffer-mib", "-1"}, sum...), "1 to 512"},
		"buffer with a unit":  {append([]string{"--stream-fd", "3", "--buffer-mib", "64M"}, sum...), "1 to 512"},
		"buffer leading zero": {append([]string{"--stream-fd", "3", "--buffer-mib", "064"}, sum...), "1 to 512"},
		"empty buffer":        {append([]string{"--stream-fd", "3", "--buffer-mib="}, sum...), "--buffer-mib"},
	} {
		args := append(slices.Clone(base), tc.args...)
		if out, diag, code := runEnv(t, h.env, args...); code != exitUsage || out != "" || !strings.Contains(diag, tc.want) {
			t.Errorf("%s: %d %q %q", name, code, out, diag)
		}
		out, diag, code := runEnv(t, h.env, append(args, "--json")...)
		if r := decode(t, out); code != exitUsage || diag != "" || r["outcome"] != "usage" {
			t.Errorf("%s --json: %d %q %q", name, code, out, diag)
		}
	}
	if *ran != 0 || h.requests.Load() != 0 {
		t.Errorf("a usage error had an effect: %d streams, %d requests", *ran, h.requests.Load())
	}
}

func TestPrepareStream(t *testing.T) {
	h := newBackupHost(t)
	wantFD, wantBuffer := 3, 512<<20
	ran := h.streams(t, func(p backup.Plan, fd, bufferBytes int, allowStop bool, recheck func(backup.Plan) error) (backup.Result, error) {
		if fd != wantFD || bufferBytes != wantBuffer || !allowStop || len(p.Stops) != 1 || len(p.Stores) != 2 {
			t.Errorf("the stream got fd %d, %d bytes, %v, %+v", fd, bufferBytes, allowStop, p)
		}
		if err := recheck(p); err != nil {
			return backup.Result{}, err
		}
		return streamedResult(), nil
	})
	digest := plannedDigest(t, h)
	asked := h.requests.Load()
	checked := 0
	h.env.backup.channel = func(fd int) error {
		if checked++; fd != wantFD || h.requests.Load() != asked {
			t.Errorf("fd %d was checked after %d requests", fd, h.requests.Load()-asked)
		}
		return nil
	}
	args := []string{"backup", "prepare", "--all", "--allow-stop", "--stream-fd", "3", "--expect-plan-sha256", digest}
	out, diag, code := runEnv(t, h.env, append(args, "--json")...)
	r := decode(t, out)
	if code != exitDone || diag != "" || *ran != 1 || checked != 1 || r["ok"] != true || r["outcome"] != "streamed" || r["planSHA256"] != digest {
		t.Fatal(code, out, diag)
	}
	if next, ok := r["next"].([]any); !ok || len(next) != 0 {
		t.Fatal("a streamed generation is nothing to act on here", out)
	}
	if h := r["handoff"].(map[string]any); h["directory"] != "" || h["generation"] != streamedGeneration || h["manifestSHA256"] != manifestID || h["configSHA256"] != configSum {
		t.Fatal(out)
	}
	var d prepareDocument
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.Handoff.External, []externalInput{{ID: syncStore, Path: "/srv/sync-data"}}) || len(d.Stops) != 1 ||
		len(d.Timings.Zones) != 1 || d.Timings.Zones[0].BufferWaitMS != 1200 || d.Timings.Zones[0].PeakBufferedBytes != 4096 {
		t.Fatalf("%+v", d)
	}

	asked = h.requests.Load()
	wantFD, wantBuffer = 17, 64<<20
	args[5] = "17"
	out, diag, code = runEnv(t, h.env, append(args, "--buffer-mib", "64")...)
	testkit.Wants(t, "streamed", out, "STREAMED", streamedGeneration, manifestID, digest, "started again", "External inputs", syncStore, "/srv/sync-data",
		"waited 1.2s for space, peak 4096 bytes", "kept no copy on this host", "not a finished backup")
	testkit.Wants(t, "progress", diag, "will stop 1 app(s) in zone(s) media", "5 seconds in total")
	for _, not := range []string{"PREPARED", "LATEST", "--output", "backup verify", "Pin this folder"} {
		if strings.Contains(out+diag, not) {
			t.Errorf("%q in %s%s", not, out, diag)
		}
	}
	if code != exitDone {
		t.Fatal(code)
	}
}

// Streaming has the same guards before any effect as a folder has.
func TestPrepareStreamRefusals(t *testing.T) {
	h := newBackupHost(t)
	ran := h.streams(t, unexpectedStream)
	digest := plannedDigest(t, h, "--zone", "media")
	args := []string{"backup", "prepare", "--zone", "media", "--stream-fd", "9", "--expect-plan-sha256", digest, "--json"}
	for _, extra := range [][]string{nil, {"--buffer-mib", "64"}} {
		out, diag, code := runEnv(t, h.env, append(args, extra...)...)
		want := "hive backup prepare " + strings.Join(append([]string{"--zone", "media", "--allow-stop", "--stream-fd", "9"}, extra...), " ") + " --expect-plan-sha256 " + digest
		r := decode(t, out)
		if code != exitRefused || diag != "" || r["code"] != "permission_required" || r["output"] != nil ||
			r["next"].([]any)[0].(map[string]any)["command"] != want {
			t.Fatal(code, out, diag)
		}
	}
	args = append(args, "--allow-stop")

	h.env.backup.identity = func() (identity, error) { return identity{UID: 1001, EUID: 1001, Name: "kim"}, nil }
	if out, _, code := runEnv(t, h.env, args...); code != exitRefused || decode(t, out)["code"] != "permission_required" {
		t.Fatal(code, out)
	}
	h.env.backup.identity = func() (identity, error) { return identity{UID: 1000, EUID: 1000, Name: "sam"}, nil }

	asked := h.requests.Load()
	h.env.backup.channel = func(int) error { return errors.New("Not a socket.") }
	if out, _, code := runEnv(t, h.env, args...); code != exitRefused || decode(t, out)["code"] != "invalid_stream" || h.requests.Load() != asked {
		t.Fatal(code, out)
	}
	h.env.backup.channel = func(int) error { return nil }

	h.env.backup.build = h.plan(func(p *backup.Plan) { p.Apps[0].StartedAt++ })
	if out, _, code := runEnv(t, h.env, args...); code != exitRefused || decode(t, out)["code"] != "plan_changed" {
		t.Fatal(code, out)
	}
	h.env.backup.build = h.plan(refusedBy(backup.CodeAppUnhealthy, "media", "notes"))
	if out, _, code := runEnv(t, h.env, args...); code != exitRefused || decode(t, out)["code"] != "app_unhealthy" {
		t.Fatal(code, out)
	}
	if *ran != 0 || h.remote.captures.Load() != 0 {
		t.Fatalf("a refused stream ran: %d", *ran)
	}
}

func TestPrepareStreamFailures(t *testing.T) {
	zones := []backup.ZoneTiming{{Zone: "media", Apps: []string{"notes"}, Stop: "confirmed", Restart: "confirmed", BufferWaitMS: 5000}}
	for name, tc := range map[string]struct {
		err   error
		extra []string
		code  string
		wants []string
		not   []string
	}{
		"waited too long": {&backup.Failure{Code: "buffer_wait_exceeded", Phase: "copy", Zone: "media", Cause: errors.New("the copy waited too long")}, nil, "buffer_wait_exceeded",
			[]string{"The copy waited too long.", "5 seconds in total", "even if data keeps moving", "steady receiver", "hive status --zone media", "hive backup plan --all", "restart confirmed", "waited 5s for space"}, []string{"--buffer-mib"}},
		"waited, small buffer": {&backup.Failure{Code: "buffer_wait_exceeded", Phase: "copy", Zone: "media"}, []string{"--buffer-mib", "8"}, "buffer_wait_exceeded",
			[]string{"A larger --buffer-mib, up to 512"}, nil},
		"receiver failed":    {&backup.Failure{Code: "receiver_failed", Phase: "copy"}, nil, "receiver_failed", []string{"Check the backup program that reads the stream"}, []string{"5 seconds in total of waiting"}},
		"receiver stalled":   {&backup.Failure{Code: "receiver_stalled", Phase: "copy"}, nil, "receiver_stalled", []string{"Check the backup program that reads the stream"}, []string{"5 seconds in total of waiting"}},
		"checkpoint refused": {&backup.Failure{Code: "checkpoint_refused", Phase: "before_stop"}, nil, "checkpoint_refused", []string{"Check the backup program that reads the stream"}, nil},
		"checkpoint timeout": {&backup.Failure{Code: "checkpoint_timeout", Phase: "before_stop"}, nil, "checkpoint_timeout", []string{"Check the backup program that reads the stream"}, nil},
		"older service":      {&backup.Failure{Code: "stream_unsupported", Phase: "preflight"}, nil, "stream_unsupported", []string{"client and service both support streaming"}, nil},
		"no buffer":          {&backup.Failure{Code: "buffer_unavailable", Phase: "capture"}, nil, "buffer_unavailable", []string{"memory limits", "LimitMEMLOCK", "smaller --buffer-mib"}, nil},
		"full disk":          {&os.PathError{Op: "read", Path: "x", Err: syscall.ENOSPC}, nil, "capture_failed", []string{"Review the plan"}, []string{"over quota"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newBackupHost(t)
			h.streams(t, func(backup.Plan, int, int, bool, func(backup.Plan) error) (backup.Result, error) {
				return backup.Result{Timings: &backup.Timings{Zones: zones}}, tc.err
			})
			args := append([]string{"backup", "prepare", "--all", "--allow-stop", "--stream-fd", "3", "--expect-plan-sha256", plannedDigest(t, h)}, tc.extra...)
			out, diag, code := runEnv(t, h.env, append(args, "--json")...)
			if r := decode(t, out); code != exitRefused || diag != "" || r["ok"] != false || r["outcome"] != "failed" || r["code"] != tc.code ||
				r["output"] != nil || r["directory"] != nil || r["timings"] == nil {
				t.Fatal(code, out, diag)
			}
			out, diag, code = runEnv(t, h.env, args...)
			if code != exitRefused || out != "" {
				t.Fatal(code, out)
			}
			testkit.Wants(t, name, diag, append(tc.wants, "not a backup: discard")...)
			for _, not := range append(tc.not, "--output", "LATEST", "Earlier generations", "backup verify") {
				if strings.Contains(diag, not) {
					t.Errorf("%q in %s", not, diag)
				}
			}
		})
	}

	// A changed plan after the capture fails the stream too.
	h := newBackupHost(t)
	digest := plannedDigest(t, h)
	h.streams(t, func(p backup.Plan, _, _ int, _ bool, recheck func(backup.Plan) error) (backup.Result, error) {
		return backup.Result{}, recheck(p)
	})
	first := h.builds.Load() + 1
	h.env.backup.build = h.plan(func(p *backup.Plan) {
		if h.builds.Load() > first {
			p.ConfigSHA256 = strings.Repeat("0", 64)
		}
	})
	out, _, code := runEnv(t, h.env, "backup", "prepare", "--all", "--allow-stop", "--stream-fd", "3", "--expect-plan-sha256", digest, "--json")
	if r := decode(t, out); code != exitRefused || r["code"] != "plan_changed" || r["phase"] != "recheck" {
		t.Fatal(code, out)
	}
}

// Only a result that identifies what was sent is handed on.
func TestPrepareStreamHandoff(t *testing.T) {
	for name, change := range map[string]func(*backup.Result){
		"folder":         func(r *backup.Result) { r.Directory = "/backup/" + streamedGeneration },
		"no generation":  func(r *backup.Result) { r.Generation = "" },
		"no manifest":    func(r *backup.Result) { r.ManifestSHA256 = "" },
		"other config":   func(r *backup.Result) { r.ConfigSHA256 = strings.Repeat("0", 64) },
		"external left":  func(r *backup.Result) { r.External = nil },
		"external added": func(r *backup.Result) { r.External = append(r.External, "tools/bind/sync/other") },
	} {
		t.Run(name, func(t *testing.T) {
			h := newBackupHost(t)
			h.streams(t, func(backup.Plan, int, int, bool, func(backup.Plan) error) (backup.Result, error) {
				r := streamedResult()
				change(&r)
				return r, nil
			})
			out, _, code := runEnv(t, h.env, "backup", "prepare", "--all", "--allow-stop", "--stream-fd", "3", "--expect-plan-sha256", plannedDigest(t, h), "--json")
			if r := decode(t, out); code != exitRefused || r["outcome"] != "failed" || r["code"] != "handoff_failed" || r["directory"] != nil || r["handoff"] != nil {
				t.Fatal(code, out)
			}
		})
	}
	// The empty folder of a stream is no success for --output.
	h := newBackupHost(t)
	h.env.backup.prepare = func(context.Context, backup.Plan, string, bool, backup.Remote, func(backup.Plan) error) (backup.Result, error) {
		return streamedResult(), nil
	}
	out, _, code := runEnv(t, h.env, "backup", "prepare", "--all", "--allow-stop", "--output", filepath.Join(t.TempDir(), "out"), "--json")
	if r := decode(t, out); code != exitRefused || r["code"] != "handoff_failed" {
		t.Fatal(code, out)
	}
}

func TestInheritedSocket(t *testing.T) {
	ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	socket, err := ln.(*net.UnixListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	if err := inheritedSocket(int(socket.Fd())); err != nil {
		t.Error(err)
	}
	file, err := os.Create(filepath.Join(t.TempDir(), "file"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, fd := range []int{int(file.Fd()), 1 << 30} {
		if err := inheritedSocket(fd); err == nil || !strings.Contains(err.Error(), "--stream-fd "+strconv.Itoa(fd)) {
			t.Errorf("fd %d: %v", fd, err)
		}
	}
}
