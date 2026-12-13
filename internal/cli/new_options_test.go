package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestNewAudiobookshelf(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                     "import sites/*.caddy\n",
		"zones/media/.gitkeep":          "",
		"zones/other/old/old.container": "[Container]\nVolume=shelf-config:/data\n",
	})
	args := []string{"new", "--app", "shelf", "--zone", "media", "--offline", "--config", dir,
		"--image", "ghcr.io/advplyr/audiobookshelf:latest", "--port", "13378", "--health", "/ping",
		"--volume", "/config", "--volume=/metadata", "--volume-name", "records",
		"--env", "PORT=13378", "--volume", "/audiobooks", "--volume-name=library",
		"--volume=shows:/podcasts", "--env=TZ=Europe/Paris"}
	want := []config.DraftVolume{
		{Name: "shelf-config", Target: "/config"}, {Name: "records", Target: "/metadata"},
		{Name: "library", Target: "/audiobooks"}, {Name: "shows", Target: "/podcasts"},
	}
	const guards = "--require-new-volume shelf-config --require-new-volume records --require-new-volume library --require-new-volume shows"
	const settings = "Volume=shelf-config:/config\nVolume=records:/metadata\nVolume=library:/audiobooks\nVolume=shows:/podcasts\nEnvironment=PORT=13378\nEnvironment=TZ=Europe/Paris\n"
	preview, diag, code := runEnv(t, Env{}, append(args, "--dry-run")...)
	if code != exitDone || !strings.Contains(preview, addedLines([]byte(settings))) {
		t.Fatal(code, preview, diag)
	}
	testkit.Wants(t, "draft notes", diag, "plain text", "hive help files", guards)
	file := filepath.Join(dir, "zones/media/shelf/shelf.container")
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("preview wrote the draft", err)
	}
	type result struct {
		VolumeName string
		Volumes    []config.DraftVolume
		Files      []draftFile
		Next       []suggestion
	}
	run := func(extra ...string) result {
		t.Helper()
		out, diag, code := runEnv(t, Env{}, append(args, extra...)...)
		var got result
		if code != exitDone || diag != "" || json.Unmarshal([]byte(out), &got) != nil ||
			got.VolumeName != "" || !slices.Equal(got.Volumes, want) || len(got.Files) != 2 {
			t.Fatal(code, out, diag)
		}
		return got
	}
	dry := run("--json", "--dry-run")
	written := run("--json")
	if len(written.Next) != 2 || written.Next[1].Command != "hive apply --app shelf "+guards+" --dry-run" || written.Files[1].Content != "" {
		t.Fatalf("unexpected write result: %+v", written)
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != dry.Files[1].Content || !strings.Contains(preview, addedLines(data)) ||
		strings.Count(string(data), "Volume=") != 4 || strings.Count(string(data), "Environment=") != 2 {
		t.Fatal(err, string(data), preview, dry)
	}
	if out, diag, code := runEnv(t, Env{}, "validate", "--offline", "--config", dir); code != exitDone {
		t.Fatal(code, out, diag)
	}
}

func TestNewVolumeOptions(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                   "import sites/*.caddy\n",
		"zones/media/db/db.container": "[Container]\nMount=type=volume,source=shelf-used,target=/data,volume-opt=password=hidden\n",
	})
	args := []string{"new", "--app", "shelf", "--zone", "media", "--config", dir, "--offline",
		"--image", "registry.example/shelf:main", "--health-command", "ready"}
	for _, invalid := range [][]string{
		{"--volume", "one:/books", "--volume-name", "two"},
		{"--volume-name", "one", "--volume", "/books", "--volume", "/data"},
		{"--volume", "/books", "--volume-name", "one", "--volume-name", "two"},
		{"--volume", "one:/books", "--volume", "two:/books"},
		{"--volume", "/books", "--volume", "/books/fiction"},
		{"--volume", "/books/fiction", "--volume", "/books"},
		{"--volume", "/books", "--volume", "/other/books"},
		{"--volume", "/books", "--volume", "shelf-books:/other"},
		{"--volume", "one:/books", "--volume", "/other", "--volume-name", "one"},
		{"--volume", "/books", "--volume", "/other", "--volume-name", "bad.name"},
		{"--volume", ":/books"}, {"--volume", "books:"}, {"--volume", "host:/books:ro"},
		{"--volume", "books:/tmp/../books"}, {"--volume", "/host:/books"},
		{"--volume", "/books", "--volume", "x:/books\nUser=root"},
		{"--volume", "/.cache"}, {"--volume", "/" + strings.Repeat("x", 58)},
	} {
		out, diag, code := runEnv(t, Env{}, append(args, invalid...)...)
		if code != exitUsage || !strings.Contains(diag, "--volume") {
			t.Errorf("%q returned %d, %s %s", invalid, code, out, diag)
		}
	}
	out, diag, code := runEnv(t, Env{}, append(args, "--volume", "/data", "--volume", "/used", "--json")...)
	if code != exitRefused || diag != "" || !strings.Contains(out, "volume_claimed") ||
		!strings.Contains(out, "shelf-used") || strings.Contains(out, "hidden") {
		t.Fatal(code, out, diag)
	}
	if _, err := os.Stat(filepath.Join(dir, "zones/media/shelf")); !os.IsNotExist(err) {
		t.Fatal("refusal wrote an app", err)
	}
	for _, volume := range [][]string{
		{"--volume", "/.cache", "--volume-name", "cache"},
		{"--volume-name", "cache", "--volume", "/.cache"},
		{"--volume", "cache:/.cache"},
	} {
		out, diag, code := runEnv(t, Env{}, append(append(args, volume...), "--dry-run", "--json")...)
		var got struct {
			VolumeName string
			Volumes    []config.DraftVolume
		}
		if code != exitDone || diag != "" || json.Unmarshal([]byte(out), &got) != nil || got.VolumeName != "cache" ||
			!slices.Equal(got.Volumes, []config.DraftVolume{{Name: "cache", Target: "/.cache"}}) || strings.Contains(out, "previous name") {
			t.Fatal(code, out, diag)
		}
	}
}

func TestNewEnvironment(t *testing.T) {
	dir := testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", "zones/media/.gitkeep": ""})
	args := []string{"new", "--app", "worker", "--zone", "media", "--config", dir, "--offline",
		"--image", "registry.example/worker:main", "--health-command", "ready"}
	t.Setenv("EMPTY", "hidden")
	out, diag, code := runEnv(t, Env{}, append(args, "--dry-run", "--env", "EMPTY=", "--env=_URL2=https://web:1234/x?a=b&c=d")...)
	if code != exitDone || strings.Contains(out+diag, "hidden") ||
		!strings.Contains(out, "+Environment=EMPTY=\n+Environment=_URL2=https://web:1234/x?a=b&c=d\n") {
		t.Fatal(code, out, diag)
	}
	for _, bad := range []string{
		"EMPTY", "=hidden", "1KEY=hidden", "KEY*=hidden", "KEY-NAME=hidden", "PORT=hidden",
		"KEY=hidden\nUser=root", "KEY=hidden\r", "KEY=hidden\t", "KEY=hidden\x00",
		"KEY=hidden NEXT=two", "KEY=hidden\\", "KEY=hidden%N", "KEY=hidden${HOME}",
		"KEY='hidden'", `KEY="hidden"`, "KEY=hidden;true",
	} {
		for _, jsonMode := range []bool{false, true} {
			argv := append(args, "--env", "PORT=1234", "--env", bad)
			if jsonMode {
				argv = append(argv, "--json")
			}
			out, diag, code := runEnv(t, Env{}, argv...)
			if code != exitUsage || strings.Contains(out+diag, "hidden") || !strings.Contains(out+diag, "--env") ||
				jsonMode && (diag != "" || !json.Valid([]byte(out))) {
				t.Errorf("%q returned %d, %s %s", bad, code, out, diag)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "zones/media/worker")); !os.IsNotExist(err) {
		t.Fatal("rejected environment created files", err)
	}
}
