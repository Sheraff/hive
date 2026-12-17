//go:build restic

package backup

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/portable"
)

// TestVerifyStreamReadsResticDump exercises both CLI inputs against one
// generation. Restic runs only in the private test tree and inherits no
// repository, credentials or other settings from the caller.
func TestVerifyStreamReadsResticDump(t *testing.T) {
	restic, err := exec.LookPath(cmp.Or(os.Getenv("HIVE_TEST_RESTIC"), "restic"))
	if err != nil {
		t.Fatal(err)
	}
	work := privateDir(t)
	hive := filepath.Join(work, "hive")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", hive, ".")
	build.Dir = "../.."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building hive: %v\n%s", err, out)
	}
	cfg := filepath.Join(work, "config")
	r := resticGeneration(t, cfg)
	// Restic represents extended attributes with an extra tar header.
	archive := artifactFile(r, "notes/volume/editor")
	if err := os.Chmod(archive, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Setxattr(archive, "user.hive", []byte("a\nb=c\x00"), 0); err != nil && !errors.Is(err, syscall.ENOTSUP) {
		t.Fatal(err)
	}
	root, gen := filepath.Split(r.Directory)
	run := func(t *testing.T, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), restic, append([]string{"--no-cache", "--quiet", "--repo", filepath.Join(work, "repo")}, args...)...)
		cmd.Dir = root
		cmd.Env = []string{"RESTIC_PASSWORD=test", "HOME=" + work, "TMPDIR=" + work}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("restic %v: %v\n%s", args, err, &stderr)
		}
		return out
	}
	run(t, "init")
	run(t, "backup", gen)
	file := filepath.Join(work, ManifestName)
	if err := os.WriteFile(file, run(t, "dump", "latest:/"+gen, ManifestName), 0o600); err != nil {
		t.Fatal(err)
	}
	verify := func(t *testing.T, input string, stdin []byte, success bool, flags ...string) Result {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), hive, append([]string{"backup", "verify", "--json", "--config", cfg, "--input", input}, flags...)...)
		cmd.Dir, cmd.Env, cmd.Stdin = work, []string{}, bytes.NewReader(stdin)
		out, err := cmd.Output()
		var d struct {
			OK, ViaLatest  bool
			Input, Outcome string
			Result         Result
			ConfigCheck    struct{ Match bool }
		}
		if json.Unmarshal(out, &d) != nil || d.Input != input || d.ViaLatest || d.OK != success {
			t.Fatalf("%s: %v\n%s", input, err, out)
		}
		if success {
			if err != nil || d.Outcome != "verified" || !d.ConfigCheck.Match {
				t.Fatalf("verification: %v\n%s", err, out)
			}
		} else if err == nil || cmd.ProcessState.ExitCode() != 1 || d.Outcome != "failed" {
			t.Fatalf("wanted a refusal: %v\n%s", err, out)
		}
		return d.Result
	}
	want := verify(t, r.Directory, nil, true)
	if want.Directory != r.Directory || want.ManifestSHA256 != r.ManifestSHA256 || want.Generation != gen {
		t.Fatalf("wrong generation: %+v", want)
	}
	want.Directory = ""
	for name, args := range map[string][]string{
		"contents": {"latest:/" + gen, "/"},
		"folder":   {"latest", "/" + gen},
	} {
		t.Run(name, func(t *testing.T) {
			data := run(t, append([]string{"dump", "--archive", "tar"}, args...)...)
			flags := []string{"--expect-manifest-sha256", r.ManifestSHA256, "--manifest", file}
			got := verify(t, "-", data, true, flags...)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("stream %+v\nfolder %+v", got, want)
			}
			verify(t, "-", data, false, flags[:2]...) // Restic sends data first.
			verify(t, "-", data[:len(data)/2], false, flags...)
			verify(t, "-", data, false, "--expect-manifest-sha256", strings.Repeat("0", 64), "--manifest", file)
		})
	}
}

// Use Hive's real prepare, tree and image checks with a synthetic service.
func resticGeneration(t *testing.T, folder string) Result {
	t.Helper()
	writeTree(t, folder, map[string]string{
		"Caddyfile":                           "import sites/*.caddy\n",
		"zones/notes/editor/editor.container": "[Container]\nImage=registry.example/team/editor:main\nVolume=editor:/data\n",
		"zones/notes/editor/hive.conf":        "[backup]\neditor = files\n",
	})
	cfg, problems := config.Load(os.DirFS(folder))
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	f := &fixture{editor: privateDir(t)}
	writeTree(t, f.editor, map[string]string{"record": "saved in the volume\n"})
	id, image := syntheticImage(t)
	const store = "notes/volume/editor"
	p := Plan{
		ConfigSHA256: cfg.BackupDigest(),
		Apps:         []App{{Zone: "notes", Name: "editor", ZoneUID: 2001, Image: "registry.example/team/editor:main", ImageID: id, ContainerID: "editor", State: "running", StartedAt: 100}},
		Mounts:       []Mount{{Zone: "notes", App: "editor", Kind: StoreVolume, Name: "editor", Target: "/data", Access: "rw", Policy: PolicyFiles, Store: store}},
		Stores:       []Store{{ID: store, Zone: "notes", Kind: StoreVolume, Name: "editor", Policy: PolicyFiles}},
	}
	f.capture = func(ctx context.Context, _ CaptureRequest, sink Sink) (CaptureReport, error) {
		if err := sink(ImageKey(id), func(w io.Writer) error { _, err := w.Write(image); return err }); err != nil {
			return CaptureReport{}, err
		}
		return CaptureReport{}, sink(store, func(w io.Writer) error { return portable.Export(ctx, f.editor, false, w) })
	}
	r, err := Prepare(t.Context(), p, privateDir(t), false, f, func(Plan) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return r
}
