package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

const ownerTag = "localhost/notes:dev"

func localFixture(t *testing.T) (Env, string, []string) {
	t.Helper()
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                        publicCaddyfile,
		"zones/shared/peer/peer.container": "[Container]\nImage=registry.example/team/peer:main\n",
	})
	env := listEnv(t, statetest.Debian())
	env.SettingsPath = settingsFor(t, dir)
	env.InspectLocal = func(plan.Owner, string) (string, error) {
		t.Fatal("unexpected owner image inspection")
		return "", nil
	}
	return env, dir, []string{"new", "--app", "notes", "--zone", "shared", "--local-image", ownerTag}
}

func TestLocalHTTP(t *testing.T) {
	env, dir, base := localFixture(t)
	id := strings.Repeat("a", 64)
	calls := 0
	env.InspectLocal = func(owner plan.Owner, image string) (string, error) {
		if owner.UID != 1000 || !owner.Found || image != ownerTag {
			t.Fatalf("wrong owner or source: %+v %q", owner, image)
		}
		calls++
		return id + " " + `{"53/udp":{},"8080/tcp":{},"65536/tcp":{},"080/tcp":{},"0/tcp":{},"22/sctp":{},"shell/tcp":{}}`, nil
	}
	out, diag, code := runEnv(t, env, append(base, "--host", "notes.example.org", "--dry-run")...)
	if code != 0 || diag != "" {
		t.Fatal(code, diag, out)
	}
	testkit.Wants(t, "local HTTP preview", out, "8080", "EXPOSE", "--port", "policy = manual", "UID 1000", "read-only", "PublishPort=127.0.0.1:20000:8080", "/internal/health", "import hive_internal")
	out, diag, code = runEnv(t, env, append(base, "--health", "/ready", "--json")...)
	if code != 0 || diag != "" {
		t.Fatal(code, diag, out)
	}
	var reply struct {
		LocalImage, LocalImageID, PortSource, Updates string
		ContainerPort                                 int
		Changed                                       bool
	}
	if err := json.Unmarshal([]byte(out), &reply); err != nil || reply.LocalImage != ownerTag || reply.LocalImageID != id || reply.ContainerPort != 8080 || reply.PortSource != "image" || reply.Updates != "manual" || !reply.Changed {
		t.Fatal(err, out)
	}
	where := filepath.Join(dir, "zones/shared/notes")
	body, err := os.ReadFile(filepath.Join(where, "notes.container"))
	if err != nil || strings.Contains(string(body), "PublishPort=") {
		t.Fatal(err, string(body))
	}
	testkit.Wants(t, "internal HTTP", string(body), "Image="+ownerTag, "http://127.0.0.1:8080/ready")
	if _, err := os.Stat(filepath.Join(where, "proxy.caddy")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	out, diag, code = runEnv(t, env, "release", "update", "--app", "notes", "--dry-run", "--json")
	if code != 0 || diag != "" || calls != 3 {
		t.Fatal(code, diag, out, calls)
	}
	testkit.Wants(t, "update preview", out, id, ownerTag, `"intent": "owner_trial"`, `"changed": false`)
	for _, args := range [][]string{{"--zone", "shared"}, {"--all"}, {"--app", "notes", "--config", dir, "--offline"}} {
		out, diag, code = runEnv(t, env, append([]string{"release", "update", "--dry-run"}, args...)...)
		if code != 0 || diag != "" || calls != 3 || strings.Contains(out, id) {
			t.Fatal(code, diag, out, calls)
		}
	}
}

func TestLocalPortChoice(t *testing.T) {
	env, dir, base := localFixture(t)
	for _, tc := range []struct{ ports, why string }{
		{`{"9090/tcp":{},"53/udp":{},"10000/tcp":{},"80/tcp":{}}`, "80, 9090, 10000"},
		{`{"53/udp":{}}`, "no TCP port"},
		{"null", "no TCP port"},
		{"bad-metadata", "Could not read"},
	} {
		env.InspectLocal = func(plan.Owner, string) (string, error) { return strings.Repeat("a", 64) + " " + tc.ports, nil }
		out, diag, code := runEnv(t, env, append(base, "--health", "/ready")...)
		if code != exitRefused || out != "" {
			t.Fatal(code, out, diag)
		}
		testkit.Wants(t, "inference refused", diag, "No files written", tc.why, "--port")
		if strings.Contains(tc.why, "10000") {
			out, diag, code := runEnv(t, env, append(base, "--health", "/ready", "--json")...)
			var result struct {
				ExposedTCPPorts [3]int
				Code            string
				Changed         bool
			}
			if code != exitRefused || diag != "" || json.Unmarshal([]byte(out), &result) != nil || result.Changed || result.Code != "http_port_required" || result.ExposedTCPPorts != [3]int{80, 9090, 10000} {
				t.Fatal(code, diag, out)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "zones/shared/notes")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestLocalExplicitChoices(t *testing.T) {
	env, dir, base := localFixture(t)
	for _, tc := range []struct {
		extra []string
		want  string
	}{
		{[]string{"--port", "9090", "--updates", "manual"}, "9090/internal/health"},
		{[]string{"--health-command", "node ready.mjs"}, "HealthCmd=node ready.mjs"},
		{[]string{"--port", "8080", "--offline", "--config", dir}, "8080/internal/health"},
	} {
		args := append([]string{"--dry-run"}, base...)
		out, diag, code := runEnv(t, env, append(args, tc.extra...)...)
		if code != 0 || strings.Contains(out, "PublishPort=") || strings.Contains(out, "from image EXPOSE") {
			t.Fatal(code, out, diag)
		}
		testkit.Wants(t, "explicit local build", out, tc.want, "policy = manual")
	}
	for _, opts := range [][]string{
		{}, {"--image", "registry.example/app:main", "--port", "1234"}, {"--updates", "automatic", "--port", "1234"},
		{"--port", "0"}, {"--host", "notes.example.org", "--health-command", "true"}, {"--health", "badpath"},
	} {
		if out, diag, code := runEnv(t, env, append(base, opts...)...); code != exitUsage {
			t.Fatal(opts, code, out, diag)
		}
	}
	for _, image := range []string{"localhost:5000/app:latest", "localhost/app", "localhost/hive-recovery/notes:boot", "localhost/hive-recovery:dev", "localhost/app@sha256:" + strings.Repeat("a", 64)} {
		if out, diag, code := runEnv(t, env, append(base[:len(base)-1:len(base)-1], image, "--port", "80")...); code != exitUsage {
			t.Fatal(image, code, out, diag)
		}
	}
	out, diag, code := runEnv(t, env, "new", "--zone", "shared", "--app", "notes", "--image", "localhost:5000/notes:dev", "--port", "8080", "--dry-run")
	if code != 0 || !strings.Contains(out, "policy = automatic") {
		t.Fatal(code, out, diag)
	}
}

func TestLocalReleaseReport(t *testing.T) {
	r := releaseFixture()
	r.Source, r.Policy = ownerTag, recovery.Manual
	r.PinImage = r.Pin()
	var out strings.Builder
	describeRelease(r, "recovery", "").print(&out)
	testkit.Wants(t, "saved local image", out.String(), "zone's image store", r.CurrentDigest, r.Current, "Pull=never")
	r.Outcome = recovery.Current
	if got := describeRelease(r, "update", "").Message; !strings.Contains(got, "local build") || strings.Contains(got, "published") {
		t.Fatal(got)
	}
	out.Reset()
	r.Outcome, r.Held = recovery.Reverted, true
	describeRelease(r, "rollback", "").print(&out)
	testkit.Wants(t, "local rollback", out.String(), "skip the image you left", "hive wait --app notes --release-digest "+r.CurrentDigest)
	if strings.Contains(out.String(), "updates resume") || strings.Contains(out.String(), "automatic updates") {
		t.Fatal(out.String())
	}
}
