package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func job(zone, app, prepare, verify string) Job {
	j := Job{Zone: zone, App: app, Prepare: []byte(prepare), PrepareSHA256: digest([]byte(prepare))}
	if verify != "" {
		j.Verify = []byte(verify)
		j.VerifySHA256 = digest(j.Verify)
	}
	return j
}

func testPlan(jobs ...Job) Plan {
	return Plan{Scope: Scope{Zone: "shared"}, ConfigSHA256: strings.Repeat("ab", 32), Jobs: jobs}
}

func ok() error { return nil }

func shorten(t *testing.T, limit time.Duration) {
	t.Helper()
	p, v, g := prepareLimit, verifyLimit, stopGrace
	prepareLimit, verifyLimit, stopGrace = limit, limit, 200*time.Millisecond
	t.Cleanup(func() { prepareLimit, verifyLimit, stopGrace = p, v, g })
}

// nothingPublished checks that a failed run left the root as it was: no
// generation, no staging folder, no LATEST.
func nothingPublished(t *testing.T, root string, before ...string) {
	t.Helper()
	entries, _ := os.ReadDir(root)
	allowed := map[string]bool{rootMarker: true, lockName: true}
	for _, b := range before {
		allowed[b] = true
	}
	for _, e := range entries {
		if !allowed[e.Name()] {
			t.Errorf("a failed run left %s", e.Name())
		}
	}
}

const envScript = `set -eu
printf 'dump of %s/%s\n' "$HIVE_BACKUP_ZONE" "$HIVE_BACKUP_APP" > dump.sql
mkdir -p nested/empty
env | sort > nested/env
test "$PWD" = "$HIVE_BACKUP_DIR"
`

func TestPrepareAndVerify(t *testing.T) {
	t.Setenv("RESTIC_PASSWORD", "hunter2")
	t.Setenv("GIT_ASKPASS", "/bin/false")
	root := filepath.Join(t.TempDir(), "out")
	p := testPlan(
		job("shared", "notes", envScript, `test -s "$HIVE_BACKUP_DIR/dump.sql" && ! touch "$HIVE_BACKUP_DIR/new" 2>/dev/null`),
		job("media", "", envScript, ""),
	)
	rechecked := 0
	r, err := Prepare(context.Background(), p, root, func() error { rechecked++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if rechecked != 1 || filepath.Dir(r.Directory) != root || !generationForm.MatchString(filepath.Base(r.Directory)) {
		t.Fatalf("rechecked %d times, result %+v", rechecked, r)
	}
	if r.Files != 4 || r.Bytes == 0 || !hashForm.MatchString(r.ManifestSHA256) || len(r.Exports) != 2 || !r.Exports[0].VerifyHook || r.Exports[1].VerifyHook {
		t.Fatalf("result %+v", r)
	}
	if r.Exports[0].Directory != "data/shared/notes" || r.Exports[1].Directory != "data/media" {
		t.Fatalf("export folders %+v", r.Exports)
	}
	latest, _ := os.ReadFile(filepath.Join(root, LatestName))
	if string(latest) != filepath.Base(r.Directory)+"\n" {
		t.Fatalf("LATEST is %q", latest)
	}
	env, _ := os.ReadFile(filepath.Join(r.Directory, "data/media/nested/env"))
	for _, want := range []string{"HIVE_BACKUP_ZONE=media\n", "HIVE_BACKUP_APP=\n", "HIVE_BACKUP_DIR=" + filepath.Join(filepath.Dir(r.Directory)), "PATH=", "HOME="} {
		if !strings.Contains(string(env), want) {
			t.Errorf("hook environment lacks %q:\n%s", want, env)
		}
	}
	for _, leak := range []string{"RESTIC_PASSWORD", "GIT_ASKPASS", "hunter2"} {
		if strings.Contains(string(env), leak) {
			t.Errorf("hook environment inherited %s", leak)
		}
	}
	info, _ := os.Stat(filepath.Join(r.Directory, "data/shared/notes/dump.sql"))
	if info.Mode().Perm() != 0o400 {
		t.Errorf("published file mode %v", info.Mode())
	}
	if info, _ := os.Stat(r.Directory); info.Mode().Perm() != 0o700 {
		t.Errorf("generation mode %v", info.Mode())
	}
	var m Manifest
	data, _ := os.ReadFile(filepath.Join(r.Directory, ManifestName))
	if err := json.Unmarshal(data, &m); err != nil || m.Schema != 1 || m.Hive.SHA256 == "" || len(m.Plan.Jobs) != 2 || m.Plan.Jobs[0].PrepareSHA256 == "" {
		t.Fatalf("manifest %v: %s", err, data)
	}
	if bytes.Contains(data, []byte("dump of")) || bytes.Contains(data, []byte("set -eu")) {
		t.Error("manifest holds data or script text")
	}
	line, _ := os.ReadFile(filepath.Join(r.Directory, ChecksumName))
	if string(line) != digest(data)+"  manifest.json\n" || digest(data) != r.ManifestSHA256 {
		t.Errorf("%s is %q, result says %s", ChecksumName, line, r.ManifestSHA256)
	}
	// Tools without Hive can check the manifest.
	if sum, err := exec.LookPath("sha256sum"); err == nil {
		cmd := exec.Command(sum, "--check", "--strict", "--quiet", ChecksumName)
		cmd.Dir = r.Directory
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("sha256sum: %v %s", err, out)
		}
	}
	for _, in := range []string{root, r.Directory} {
		v, err := Verify(context.Background(), in)
		if err != nil {
			t.Fatalf("verify %s: %v", in, err)
		}
		if v.Directory != r.Directory || v.Files != r.Files || v.Bytes != r.Bytes || !v.Created.Equal(r.Created) || v.ManifestSHA256 != r.ManifestSHA256 {
			t.Errorf("verify %s: %+v, prepared %+v", in, v, r)
		}
	}

	// A second run keeps the first generation and moves LATEST.
	r2, err := Prepare(context.Background(), p, root, ok)
	if err != nil {
		t.Fatal(err)
	}
	if r2.Directory == r.Directory {
		t.Fatal("same generation twice")
	}
	if v, err := Verify(context.Background(), root); err != nil || v.Directory != r2.Directory {
		t.Fatalf("latest: %+v %v", v, err)
	}
	if _, err := Verify(context.Background(), r.Directory); err != nil {
		t.Fatalf("first generation: %v", err)
	}
	// The owner can delete a generation as a whole.
	if err := os.RemoveAll(r.Directory); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareRefusals(t *testing.T) {
	shorten(t, 3*time.Second)
	good := `echo data > out`
	cases := map[string]struct {
		plan    Plan
		recheck func() error
		want    string
	}{
		"failing script":     {testPlan(job("shared", "notes", `echo secret-token >&2; exit 3`, "")), ok, "exit status 3"},
		"no output":          {testPlan(job("shared", "notes", `true`, "")), ok, "wrote nothing"},
		"empty file":         {testPlan(job("shared", "notes", `: > empty`, "")), ok, "wrote nothing"},
		"symlink":            {testPlan(job("shared", "notes", good+"; ln -s /etc/passwd link", "")), ok, "symbolic link"},
		"replaced job dir":   {testPlan(job("shared", "notes", `cd ..; rmdir notes; ln -s /tmp notes`, "")), ok, "symbolic link"},
		"hard link":          {testPlan(job("shared", "notes", good+"; ln out again", "")), ok, "hard links"},
		"fifo":               {testPlan(job("shared", "notes", good+"; mkfifo pipe", "")), ok, "named pipe"},
		"socket":             {testPlan(job("shared", "notes", good+`; python3 -c 'import socket; socket.socket(socket.AF_UNIX).bind("s")'`, "")), ok, "socket"},
		"outside its folder": {testPlan(job("shared", "notes", good+"; echo x > ../../stray", "")), ok, "outside every export"},
		"top of generation":  {testPlan(job("shared", "notes", good+"; echo x > ../../../stray", "")), ok, "not part of a generation"},
		"verify fails":       {testPlan(job("shared", "notes", good, `exit 1`)), ok, "verify.sh failed"},
		"verify modifies":    {testPlan(job("shared", "notes", good, `echo more > "$HIVE_BACKUP_DIR/out"`)), ok, "verify.sh failed"},
		"timeout":            {testPlan(job("shared", "notes", `sleep 30`, "")), ok, "did not finish within 3s"},
		"leaked process":     {testPlan(job("shared", "notes", good+"; sleep 30 >/dev/null 2>&1 &", "")), ok, "left processes running"},
		"background job":     {testPlan(job("shared", "notes", good+"; sleep 30 &", "")), ok, "left processes running"},
		"recheck":            {testPlan(job("shared", "notes", good, "")), func() error { return errors.New("container replaced") }, "container replaced"},
		"no recheck":         {testPlan(job("shared", "notes", good, "")), nil, "check the plan again"},
		"problems":           {Plan{ConfigSHA256: strings.Repeat("ab", 32), Jobs: []Job{job("shared", "notes", good, "")}, Problems: []string{"x"}}, ok, "1 problem"},
		"script without job": {scriptPlan(), ok, "no export job covers the script data db of shared/notes"},
		"job of other data":  {scriptPlan(job("shared", "notes", good, "")), ok, "no export job covers"},
		"no digest":          {Plan{Jobs: []Job{job("shared", "notes", good, "")}}, ok, "configuration digest"},
		"bad name":           {testPlan(job("..", "notes", good, "")), ok, "invalid name"},
		"twice":              {testPlan(job("shared", "notes", good, ""), job("shared", "notes", good, "")), ok, "more than one job"},
		"zone and app":       {testPlan(job("shared", "notes", good, ""), job("shared", "", good, "")), ok, "more than one job"},
		"stale script":       {testPlan(Job{Zone: "shared", App: "notes", Prepare: []byte(good), PrepareSHA256: digest([]byte("other"))}), ok, "not the ones the plan names"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			root := privateDir(t)
			start := time.Now()
			_, err := Prepare(context.Background(), c.plan, root, c.recheck)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if strings.Contains(err.Error(), "secret-token") {
				t.Errorf("error repeats hook output: %v", err)
			}
			if time.Since(start) > 10*time.Second {
				t.Errorf("took %s", time.Since(start))
			}
			nothingPublished(t, root)
		})
	}
}

func TestPrepareCancelled(t *testing.T) {
	root := privateDir(t)
	ctx, cancel := context.WithCancel(context.Background())
	marker := filepath.Join(t.TempDir(), "started")
	go func() {
		for {
			if _, err := os.Stat(marker); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	start := time.Now()
	_, err := Prepare(ctx, testPlan(job("shared", "notes", "echo x > out; touch "+marker+"; sleep 30", "")), root, ok)
	if err == nil || !strings.Contains(err.Error(), "cancelled") || time.Since(start) > 15*time.Second {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
	nothingPublished(t, root)
}

// A failed run leaves an earlier generation and LATEST alone.
func TestFailureKeepsPrevious(t *testing.T) {
	root := privateDir(t)
	r, err := Prepare(context.Background(), testPlan(job("shared", "notes", "echo x > out", "")), root, ok)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(context.Background(), testPlan(job("shared", "notes", "exit 1", "")), root, ok); err == nil {
		t.Fatal("failure accepted")
	}
	nothingPublished(t, root, filepath.Base(r.Directory), LatestName)
	if v, err := Verify(context.Background(), root); err != nil || v.Directory != r.Directory {
		t.Fatalf("%+v %v", v, err)
	}
}

func TestOutputRoot(t *testing.T) {
	p := testPlan(job("shared", "notes", "echo x > out", ""))
	dir := privateDir(t)

	foreign := filepath.Join(dir, "home")
	os.Mkdir(foreign, 0o700)
	os.WriteFile(filepath.Join(foreign, "thesis.tex"), []byte("x"), 0o600)
	if _, err := Prepare(context.Background(), p, foreign, ok); err == nil || !strings.Contains(err.Error(), "other files") {
		t.Errorf("foreign folder: %v", err)
	}

	for _, mode := range []os.FileMode{0o777, 0o770, 0o720, 0o702} {
		open := filepath.Join(dir, "open"+mode.String())
		os.Mkdir(open, 0o700)
		os.Chmod(open, mode) // the group is the owner's own, still refused
		if _, err := Prepare(context.Background(), p, open, ok); err == nil || !strings.Contains(err.Error(), "writable only by you") {
			t.Errorf("%v folder: %v", mode, err)
		}
	}
	readable := filepath.Join(dir, "readable")
	os.Mkdir(readable, 0o700)
	os.Chmod(readable, 0o755)
	if _, err := Prepare(context.Background(), p, readable, ok); err != nil {
		t.Errorf("0755 folder: %v", err)
	}

	link := filepath.Join(dir, "link")
	os.Symlink(t.TempDir(), link)
	if _, err := Prepare(context.Background(), p, link, ok); err == nil || !strings.Contains(err.Error(), "not a folder") {
		t.Errorf("link: %v", err)
	}

	if _, err := Prepare(context.Background(), p, filepath.Join(dir, "missing", "out"), ok); err == nil {
		t.Error("made missing parents")
	}

	locked := filepath.Join(dir, "locked")
	if _, err := Prepare(context.Background(), p, locked, ok); err != nil {
		t.Fatal(err)
	}
	f, _ := os.Open(filepath.Join(locked, lockName))
	defer f.Close()
	syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	if _, err := Prepare(context.Background(), p, locked, ok); err == nil || !strings.Contains(err.Error(), "another backup") {
		t.Errorf("locked: %v", err)
	}
}

// scriptPlan has script data shared/notes:db, and the given jobs.
func scriptPlan(jobs ...Job) Plan {
	p := testPlan(jobs...)
	p.Mounts = []Mount{{Zone: "shared", App: "notes", Kind: "volume", Key: "db", Name: "db", Access: "rw", Policy: PolicyScript}}
	return p
}

// Hook output goes nowhere: an export may print the data it exports.
func TestHookOutputIsDiscarded(t *testing.T) {
	root := privateDir(t)
	script := `echo secret-token; echo secret-token >&2; printf '%s\n' "$(readlink /proc/$$/fd/0)" "$(readlink /proc/$$/fd/1)" "$(readlink /proc/$$/fd/2)" > out`
	r, err := Prepare(context.Background(), testPlan(job("shared", "notes", script, "")), root, ok)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := os.ReadFile(filepath.Join(r.Directory, "data/shared/notes/out"))
	if string(out) != "/dev/null\n/dev/null\n/dev/null\n" {
		t.Errorf("hook standard files: %q", out)
	}
	data, _ := json.Marshal(r)
	if bytes.Contains(data, []byte("secret-token")) {
		t.Error("result holds hook output")
	}
	_, err = Prepare(context.Background(), testPlan(job("shared", "notes", "echo secret-token >&2; exit 7", "")), root, ok)
	if err == nil || !strings.Contains(err.Error(), "shared/notes backup.sh failed with exit status 7") || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("failure: %v", err)
	}
}

// A plan without script data gives a generation of metadata only.
func TestPrepareMetadataOnly(t *testing.T) {
	root := privateDir(t)
	p := testPlan()
	p.Mounts = []Mount{{Zone: "shared", App: "notes", Kind: "volume", Key: "files", Name: "files", Access: "rw", Policy: PolicyFiles}}
	r, err := Prepare(context.Background(), p, root, ok)
	if err != nil {
		t.Fatal(err)
	}
	if r.Files != 0 || r.Bytes != 0 || len(r.Exports) != 0 || r.Exports == nil || !hashForm.MatchString(r.ManifestSHA256) {
		t.Fatalf("result %+v", r)
	}
	entries, _ := os.ReadDir(filepath.Join(r.Directory, "data"))
	if len(entries) != 0 {
		t.Errorf("data holds %v", entries)
	}
	var m Manifest
	data, _ := os.ReadFile(filepath.Join(r.Directory, ManifestName))
	if err := json.Unmarshal(data, &m); err != nil || len(m.Plan.Mounts) != 1 || m.Plan.Mounts[0].Policy != PolicyFiles {
		t.Fatalf("manifest %v: %s", err, data)
	}
	v, err := Verify(context.Background(), root)
	if err != nil || v.Directory != r.Directory || v.ManifestSHA256 != r.ManifestSHA256 || v.Files != 0 {
		t.Fatalf("verify: %+v %v", v, err)
	}
}

// A hard link to one of the owner's files elsewhere is refused before
// anything changes that file.
func TestHardLinkOutsideIsNotTouched(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "thesis.tex")
	if err := os.WriteFile(outside, []byte("chapter one\n"), 0o664); err != nil {
		t.Fatal(err)
	}
	os.Chmod(outside, 0o664)
	for name, script := range map[string]string{
		"top":    "echo x > out; ln " + outside + " linked",
		"nested": "mkdir -p a/b; echo x > a/out; ln " + outside + " a/b/linked",
		"alone":  "ln " + outside + " linked",
	} {
		t.Run(name, func(t *testing.T) {
			root := privateDir(t)
			_, err := Prepare(context.Background(), testPlan(job("shared", "notes", script, "")), root, ok)
			if err == nil || !strings.Contains(err.Error(), "hard links") {
				t.Fatalf("got %v", err)
			}
			info, err := os.Stat(outside)
			if err != nil || info.Mode().Perm() != 0o664 {
				t.Fatalf("outside file: %v %v", info.Mode(), err)
			}
			if st := info.Sys().(*syscall.Stat_t); st.Nlink != 1 {
				t.Errorf("outside file still has %d links", st.Nlink)
			}
			if data, _ := os.ReadFile(outside); string(data) != "chapter one\n" {
				t.Errorf("outside file changed: %q", data)
			}
			nothingPublished(t, root)
		})
	}
}

// Once the generation exists, a failure says where it is.
func TestInstalledButNotSynced(t *testing.T) {
	root := privateDir(t)
	p := testPlan(job("shared", "notes", "echo x > out", ""))
	old := syncRoot
	syncRoot = func(string) error { return errors.New("disk on fire") }
	r, err := Prepare(context.Background(), p, root, ok)
	syncRoot = old
	if err == nil || r.Directory == "" || !strings.Contains(err.Error(), r.Directory+" is complete") ||
		!strings.Contains(err.Error(), "LATEST was not moved") || !strings.Contains(err.Error(), "disk on fire") {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := os.Lstat(filepath.Join(root, LatestName)); err == nil {
		t.Error("LATEST written after a failed sync")
	}
	if v, err := Verify(context.Background(), r.Directory); err != nil || v.ManifestSHA256 != r.ManifestSHA256 {
		t.Fatalf("installed generation: %v", err)
	}

	// LATEST cannot be replaced: the new generation is reported, the old
	// marker kept.
	os.Mkdir(filepath.Join(root, LatestName), 0o700)
	os.WriteFile(filepath.Join(root, LatestName, "keep"), nil, 0o600)
	r2, err := Prepare(context.Background(), p, root, ok)
	if err == nil || r2.Directory == "" || r2.Directory == r.Directory || !strings.Contains(err.Error(), "may still name an older generation") {
		t.Fatalf("%+v %v", r2, err)
	}
	if _, err := Verify(context.Background(), r2.Directory); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") && e.Name() != rootMarker && e.Name() != lockName {
			t.Errorf("left %s", e.Name())
		}
	}
}

// privateDir is a new folder that only its owner can write: t.TempDir
// follows the umask, often group-writable.
func privateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}
