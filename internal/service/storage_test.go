package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sheraff/hive/internal/cli"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/proxy/proxytest"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestFreshVolumesOneInventoryPerRequest(t *testing.T) {
	w := releaseWorld(t)
	file := filepath.Join(w.folder, "zones/shared/demo-clock/demo-clock.container")
	unit, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(string(unit), "[Container]\n", "[Container]\nVolume=db:/db\nVolume=index:/index\n", 1)
	if err := os.WriteFile(file, []byte(updated), 0644); err != nil {
		t.Fatal(err)
	}
	args := []string{"apply", "--json", "--app", "demo-clock", "--require-new-volume", "db", "--require-new-volume", "index"}
	for _, tc := range []struct {
		preview bool
		list    string
		exit    int
		allowed bool
		want    string
	}{
		{true, "db-old\nindex-old\n", 0, true, "Volume index was absent"},
		{false, "unrelated\nindex\n", 0, false, "volume index already exists in zone shared"},
		{true, "index\n", 0, false, "volume index already exists in zone shared"},
		{false, "unrelated\n", 1, false, "cannot verify volume names in zone shared"},
	} {
		var calls atomic.Int32
		w.set(func(s *Server) {
			s.Machine = machineFunc{Machine: w.zones, inZone: func(_ context.Context, uid int, r Run) (int, error) {
				calls.Add(1)
				if uid != sharedID || !r.Silent || !slices.Equal(r.Command, []string{"/usr/bin/podman", "volume", "ls", "--format", "{{.Name}}"}) {
					t.Errorf("unexpected command in %d: %v", uid, r.Command)
					return 1, nil
				}
				io.WriteString(r.Stdout, tc.list)
				return tc.exit, nil
			}}
		})
		argv := args
		if tc.preview {
			argv = append(argv, "--dry-run")
		}
		out, diag, code := w.hive(argv...)
		var got struct {
			Guard struct {
				Allowed    bool
				NewVolumes []string
			}
		}
		if calls.Load() != 1 || (code == 0) != tc.allowed || json.Unmarshal([]byte(out), &got) != nil ||
			got.Guard.Allowed != tc.allowed || !slices.Equal(got.Guard.NewVolumes, []string{"db", "index"}) ||
			!strings.Contains(out+diag, tc.want) || len(w.changer.Done) != 0 {
			t.Fatal(tc, calls.Load(), code, out, diag, w.changer.Done)
		}
	}
}

func TestLiveStorageViews(t *testing.T) {
	w := startShared(t)
	w.set(func(s *Server) {
		s.Machine = machineFunc{Machine: w.zones, inZone: func(ctx context.Context, uid int, r Run) (int, error) {
			if uid != mediaID || len(r.Command) != 4 || r.Command[3] != "hive-storage" {
				t.Errorf("unexpected invocation %v", r.Command)
				return 1, nil
			}
			return 0, nil
		}}
		w.state.Mounts["/var/lib/hive/folders/tunes-old/retained"] = state.Mount{Mounted: true, ReadOnly: true}
		w.state.Denied = []string{sharedMusic, sharedView}
	})
	run := func(code int, args ...string) string {
		t.Helper()
		var out, diag bytes.Buffer
		env := cli.Env{Stdout: &out, Stderr: &diag, SettingsPath: w.server.SettingsPath, State: w.state, Socket: w.socket, Adapt: proxytest.Adapt}
		got := cli.Run(append([]string{"storage", "--live"}, args...), env)
		if got != code || strings.Contains(out.String(), sharedMusic) || strings.Contains(out.String(), sharedView) || len(w.changer.Done) != 0 {
			t.Fatalf("exit %d, want %d, out %s, err %s", got, code, out.String(), diag.String())
		}
		return out.String()
	}
	check := func(code int, want ...look.LiveView) {
		t.Helper()
		raw := run(code, "--app", "tunes", "--json")
		var s look.LiveStorage
		if json.Unmarshal([]byte(raw), &s) != nil || s.ViewSource != "mountinfo" || s.Views == nil || s.Complete != (code == 0) || len(s.Views) != len(want) || (s.ViewProblem != "") != (code != 0) {
			t.Fatal(raw)
		}
		for i, v := range want {
			if s.Views[i] != v {
				t.Fatalf("want %+v, got %s", v, raw)
			}
		}
	}
	testkit.Wants(t, "unfiltered", run(0), "tunes-old/retained  host ro  declared none", "tunes/music  host rw  declared rw")
	check(0, look.LiveView{View: "tunes/music", Access: "rw", DeclaredAccess: "rw"})
	const unit = "zones/media/tunes/tunes.container"
	withoutMount := strings.ReplaceAll(sharedConfig[unit], "Volume="+sharedView+":/music\n", "")
	withoutMount = strings.ReplaceAll(withoutMount, "AssertPathIsMountPoint="+sharedView+"\n", "")
	if err := os.WriteFile(filepath.Join(w.folder, unit), []byte(withoutMount), 0644); err != nil {
		t.Fatal(err)
	}
	check(0, look.LiveView{View: "tunes/music", Access: "rw", DeclaredAccess: "ro", Unused: true})
	w.set(func(*Server) { w.state.Denied = append(w.state.Denied, "/proc/self/mountinfo") })
	check(1, look.LiveView{View: "tunes/music", Access: "unknown", DeclaredAccess: "ro", Unused: true})
	w.set(func(*Server) { w.state.Denied = nil; delete(w.state.Mounts, sharedView) })
	check(0, look.LiveView{View: "tunes/music", Access: "absent", DeclaredAccess: "ro", Unused: true})
	w.set(func(*Server) { w.state.Mounts[sharedView] = state.Mount{Mounted: true} })
	if err := os.Remove(filepath.Join(w.folder, "zones/media/tunes/hive.conf")); err != nil {
		t.Fatal(err)
	}
	check(0, look.LiveView{View: "tunes/music", Access: "rw", DeclaredAccess: "none"})
	w.set(func(*Server) { delete(w.state.Mounts, sharedView) })
	check(0)
	testkit.Wants(t, "after revocation", run(0, "--app", "tunes"), "No shared folder views mounted", "open files")
	w.caller.Store(mediaID)
	if out, diag, code := w.hive("storage", "--live"); code != 1 || out != "" || !strings.Contains(diag, "may not ask for") {
		t.Fatal(code, out, diag)
	}
}
