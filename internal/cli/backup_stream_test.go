package cli

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/testkit"
)

// streamEnv is a machine without Hive, whose stream holds "stream".
func streamEnv(t *testing.T) Env {
	env := Env{SettingsPath: filepath.Join(t.TempDir(), "absent"), Stdin: strings.NewReader("stream")}
	env.backup.verify = func(_ context.Context, in string) (backup.Result, error) {
		t.Errorf("read the folder %s", in)
		return backup.Result{}, errors.New("unexpected")
	}
	env.backup.restore = func(context.Context, string, string, bool, backup.Local, backup.Remote) (backup.RecoveryResult, error) {
		t.Error("restore ran")
		return backup.RecoveryResult{}, errors.New("unexpected")
	}
	env.backup.verifyStream = func(context.Context, io.Reader, io.Reader, string) (backup.Result, error) {
		t.Error("read the stream")
		return backup.Result{}, errors.New("unexpected")
	}
	return env
}

func TestBackupStreamUsage(t *testing.T) {
	stream := []string{"backup", "verify", "--input", "-"}
	sum := []string{"--expect-manifest-sha256", manifestID}
	join := func(parts ...[]string) (all []string) {
		for _, p := range parts {
			all = append(all, p...)
		}
		return all
	}
	for name, args := range map[string][]string{
		"no digest":                stream,
		"no digest, attached":      {"backup", "verify", "--input=-"},
		"no digest, manifest":      join(stream, []string{"--manifest", "m"}),
		"digest without value":     join(stream, []string{"--expect-manifest-sha256"}),
		"digest before a flag":     join(stream, []string{"--expect-manifest-sha256", "--config", "c"}),
		"blank digest":             join(stream, []string{"--expect-manifest-sha256="}),
		"spaces for a digest":      join(stream, []string{"--expect-manifest-sha256", "  "}),
		"short digest":             join(stream, []string{"--expect-manifest-sha256", manifestID[1:]}),
		"long digest":              join(stream, []string{"--expect-manifest-sha256", manifestID + "d"}),
		"upper case digest":        join(stream, []string{"--expect-manifest-sha256", strings.ToUpper(manifestID)}),
		"prefixed digest":          join(stream, []string{"--expect-manifest-sha256", "sha256:" + manifestID}),
		"digest and a line feed":   join(stream, []string{"--expect-manifest-sha256", manifestID + "\n"}),
		"digest twice":             join(stream, sum, sum),
		"input twice":              join(stream, sum, []string{"--input", "-"}),
		"manifest twice":           join(stream, sum, []string{"--manifest", "m", "--manifest", "m"}),
		"manifest without a value": join(stream, sum, []string{"--manifest"}),
		"blank manifest":           join(stream, sum, []string{"--manifest="}),
		"spaces for a manifest":    join(stream, sum, []string{"--manifest", " "}),
		"manifest on stdin":        join(stream, sum, []string{"--manifest", "-"}),
		"an argument":              join(stream, sum, []string{"extra"}),
		"no input":                 join([]string{"backup", "verify"}, sum),
		"digest for a folder":      join([]string{"backup", "verify", "--input", "dir"}, sum),
		"manifest for a folder":    {"backup", "verify", "--input", "dir", "--manifest", "m"},
		"folder named -":           join([]string{"backup", "verify", "--input", "./-"}, sum),
		"restore from a stream":    {"backup", "restore", "--input", "-", "--receipt", "r"},
		"restore, attached":        {"backup", "restore", "--input=-", "--receipt", "r", "--dry-run"},
		"restore with a digest":    join([]string{"backup", "restore", "--input", "dir", "--receipt", "r"}, sum),
		"restore with a manifest":  {"backup", "restore", "--input", "dir", "--receipt", "r", "--manifest", "m"},
		"prepare with a digest":    join([]string{"backup", "prepare", "--all", "--output", "dir"}, sum),
		"plan with a manifest":     {"backup", "plan", "--manifest", "m"},
	} {
		t.Run(name, func(t *testing.T) {
			out, diag, code := runEnv(t, streamEnv(t), args...)
			if code != exitUsage || out != "" || !strings.Contains(diag, "--help") {
				t.Errorf("%d %q %q", code, out, diag)
			}
			out, diag, code = runEnv(t, streamEnv(t), append(args, "--json")...)
			if r := decode(t, out); code != exitUsage || diag != "" || r["ok"] != false || r["outcome"] != "usage" {
				t.Errorf("--json: %d %q %q", code, out, diag)
			}
		})
	}
}

func TestBackupVerifyStream(t *testing.T) {
	// A folder named "-" must not be taken for the stream's generation.
	t.Chdir(t.TempDir())
	if err := os.Mkdir("-", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("m.json", []byte("separate"), 0o400); err != nil {
		t.Fatal(err)
	}
	fresh := func(wantManifest bool) Env {
		env := streamEnv(t)
		env.backup.verifyStream = func(_ context.Context, src, manifest io.Reader, sum string) (backup.Result, error) {
			data, err := io.ReadAll(src)
			if err != nil || string(data) != "stream" || sum != manifestID {
				t.Errorf("stream %q %v, digest %s", data, err, sum)
			}
			if !wantManifest && manifest != nil {
				t.Error("a manifest that was not given is not nil")
			} else if wantManifest {
				if data, err := io.ReadAll(manifest); err != nil || string(data) != "separate" {
					t.Errorf("manifest %q %v", data, err)
				}
			}
			r := generationResult("")
			r.Generation = "20261215T030000Z-0123abcd"
			return r, nil
		}
		return env
	}
	args := []string{"backup", "verify", "--input", "-", "--expect-manifest-sha256", manifestID}
	for _, extra := range [][]string{nil, {"--manifest", "m.json"}} {
		out, diag, code := runEnv(t, fresh(extra != nil), append(append([]string{"--json"}, args...), extra...)...)
		r := decode(t, out)
		result := r["result"].(map[string]any)
		if code != exitDone || diag != "" || r["ok"] != true || r["outcome"] != "verified" || r["input"] != "-" || r["viaLatest"] != false ||
			result["directory"] != "" || result["manifestSHA256"] != manifestID || result["files"] != 4.0 || r["configCheck"] != nil {
			t.Fatal(code, out, diag)
		}
		out, diag, code = runEnv(t, fresh(extra != nil), append(args, extra...)...)
		testkit.Wants(t, "verified stream", out, "VERIFIED", "standard input", "20261215T030000Z-0123abcd", manifestID, "2, 1 of them images",
			syncStore, "SHA-256 you expected", "Nothing from the stream was saved", "Not checked: the external inputs")
		if code != exitDone || diag != "" || strings.Contains(out, "LATEST") || strings.Contains(out, "selected by") {
			t.Fatal(code, out, diag)
		}
	}
	// --config is compared with the digest the stream's manifest records.
	folder := testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", "zones/media/notes/notes.container": notesUnit})
	out, diag, code := runEnv(t, fresh(false), append(args, "--config", folder, "--json")...)
	r := decode(t, out)
	if code != exitRefused || diag != "" || r["outcome"] != "mismatch" || r["input"] != "-" || r["directory"] != nil ||
		r["configCheck"].(map[string]any)["recordedSHA256"] != configSum {
		t.Fatal(code, out, diag)
	}
	found := r["configCheck"].(map[string]any)["foundSHA256"].(string)
	env := fresh(false)
	inner := env.backup.verifyStream
	env.backup.verifyStream = func(ctx context.Context, src, manifest io.Reader, sum string) (backup.Result, error) {
		r, err := inner(ctx, src, manifest, sum)
		r.ConfigSHA256 = found
		return r, err
	}
	out, _, code = runEnv(t, env, append(args, "--config", folder, "--json")...)
	if r := decode(t, out); code != exitDone || r["configCheck"].(map[string]any)["match"] != true {
		t.Fatal(code, out)
	}
	// A damaged stream.
	env = streamEnv(t)
	env.backup.verifyStream = func(context.Context, io.Reader, io.Reader, string) (backup.Result, error) {
		return backup.Result{}, errors.New("backup stream: it is cut short")
	}
	out, diag, code = runEnv(t, env, append(args, "--json")...)
	if r := decode(t, out); code != exitRefused || diag != "" || r["ok"] != false || r["outcome"] != "failed" || r["input"] != "-" || !strings.Contains(out, "cut short") {
		t.Fatal(code, out, diag)
	}
	if out, diag, code = runEnv(t, env, args...); code != exitRefused || out != "" || !strings.Contains(diag, "cut short") {
		t.Fatal(code, out, diag)
	}
}

// The separate manifest is a plain file. Nothing else is opened for
// long, and the stream is not read.
func TestBackupStreamManifestFile(t *testing.T) {
	dir := t.TempDir()
	plain, link, fifo := filepath.Join(dir, "plain"), filepath.Join(dir, "link"), filepath.Join(dir, "fifo")
	if err := errors.Join(os.WriteFile(plain, nil, 0o400), os.Symlink(plain, link), syscall.Mkfifo(fifo, 0o600)); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		link: "symbolic link", fifo: "not a regular file", dir: "not a regular file", "/dev/null": "not a regular file",
		"/dev/stdin": "symbolic link", filepath.Join(dir, "absent"): "no such file",
	} {
		out, diag, code := runEnv(t, streamEnv(t), "backup", "verify", "--input", "-", "--expect-manifest-sha256", manifestID, "--manifest", name, "--json")
		if r := decode(t, out); code != exitRefused || diag != "" || r["outcome"] != "failed" || !strings.Contains(r["error"].(string), want) {
			t.Errorf("%s: %d %q %q", name, code, out, diag)
		}
	}
}

// The real verifier is the one that reads, with the digest it was given.
func TestBackupStreamRealVerifier(t *testing.T) {
	env := streamEnv(t)
	env.backup.verifyStream = nil
	var data bytes.Buffer
	w := tar.NewWriter(&data)
	if err := errors.Join(w.WriteHeader(&tar.Header{Name: "data/x", Typeflag: tar.TypeReg, Mode: 0o400}), w.Close()); err != nil {
		t.Fatal(err)
	}
	env.Stdin = &data
	out, diag, code := runEnv(t, env, "backup", "verify", "--input", "-", "--expect-manifest-sha256", manifestID, "--json")
	if r := decode(t, out); code != exitRefused || diag != "" || r["outcome"] != "failed" || !strings.Contains(r["error"].(string), "manifest.json") {
		t.Fatal(code, out, diag)
	}
}

// announced says on stderr that the stream is about to be read: the
// command handles signals by then.
type announced struct{ io.Reader }

func (a announced) Read(p []byte) (int, error) {
	os.Stderr.WriteString("reading\n")
	return a.Reader.Read(p)
}

// A signal ends the command while it waits on an input that never ends.
// It runs in a process of its own, with a real blocked standard input.
func TestBackupStreamSignals(t *testing.T) {
	args := []string{"backup", "verify", "--input", "-", "--expect-manifest-sha256", manifestID}
	if mode := os.Getenv("HIVE_TEST_STREAM"); mode != "" {
		if mode == "json" {
			args = append(args, "--json")
		}
		os.Exit(Run(args, Env{Stdin: announced{os.Stdin}, Stdout: os.Stdout, Stderr: os.Stderr}))
	}
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		for _, mode := range []string{"json", "text"} {
			t.Run(sig.String()+" "+mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBackupStreamSignals$")
				cmd.Env = append(os.Environ(), "HIVE_TEST_STREAM="+mode)
				var out bytes.Buffer
				cmd.Stdout = &out
				in, err := cmd.StdinPipe() // held open, never written
				if err != nil {
					t.Fatal(err)
				}
				defer in.Close()
				diag, err := cmd.StderrPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				lines := bufio.NewReader(diag)
				if line, err := lines.ReadString('\n'); line != "reading\n" {
					t.Errorf("%q %v", line, err)
				}
				sent := time.Now()
				if err := cmd.Process.Signal(sig); err != nil {
					t.Error(err)
				}
				rest, _ := io.ReadAll(lines)
				cmd.Wait()
				if took := time.Since(sent); took > 5*time.Second || cmd.ProcessState.ExitCode() != exitRefused {
					t.Fatalf("%v after %v: %s%s", cmd.ProcessState, took, out.String(), rest)
				}
				if mode == "text" {
					if out.Len() != 0 || !strings.Contains(string(rest), "Interrupted") {
						t.Fatalf("%q %q", out.String(), rest)
					}
				} else if r := decode(t, out.String()); r["outcome"] != "interrupted" || r["ok"] != false || r["input"] != "-" || len(rest) != 0 {
					t.Fatalf("%q %q", out.String(), rest)
				}
			})
		}
	}
}
