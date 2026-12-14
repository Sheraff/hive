package backup

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
)

var (
	pinDigest = "sha256:" + strings.Repeat("ab", 32)
	relDigest = "sha256:" + strings.Repeat("cd", 32)
	imageID   = strings.Repeat("ef", 32)
)

// clock is the planned identity of tools/clock after edit.
func clock(t *testing.T, edit func(in *inputs)) App {
	t.Helper()
	in := observe(t, host())
	if edit != nil {
		edit(in)
	}
	p := in.build(Scope{App: "clock"})
	if len(p.Apps) != 1 {
		t.Fatalf("apps %+v", p.Apps)
	}
	return p.Apps[0]
}

// declare sets the configured image and policy of clock.
func declare(in *inputs, image string, policy recovery.Policy) {
	a := &in.cfg.Zones[1].Apps[0]
	a.Image, a.Policy = image, policy
}

// managed is a settled managed release of clock from source, running from
// Hive's boot tag as the service reports it.
func managed(source string, rel look.Release) func(*inputs) {
	return func(in *inputs) {
		declare(in, source, recovery.Manual)
		s := in.statusApp("clock")
		s.Image, s.ImageID = "localhost/hive-recovery/clock:boot", imageID
		s.Release = &rel
	}
}

// pinned declares image as clock's Image= line and runs it as running.
func pinned(image, running string) func(*inputs) {
	return func(in *inputs) {
		declare(in, image, "")
		s := in.statusApp("clock")
		s.Image, s.ImageID = running, imageID
	}
}

func TestBuildImageRecovery(t *testing.T) {
	pin := "registry.example/clock@" + pinDigest
	tagged := "registry.example/clock:1@" + pinDigest
	for _, tt := range []struct {
		name    string
		edit    func(*inputs)
		pinned  string
		release string
		local   bool
		archive bool
	}{
		{"unmanaged tag", nil, "", "sha256:clock", false, true},
		{"managed registry", managed("registry.example/clock:1", look.Release{Policy: recovery.Manual, VerifiedDigest: relDigest}), "", relDigest, false, false},
		{"managed registry with port", managed("localhost:5000/clock:1", look.Release{Policy: recovery.Automatic, VerifiedDigest: relDigest}), "", relDigest, false, false},
		{"managed local build", managed("localhost/clock:dev", look.Release{Local: true, Policy: recovery.Manual, VerifiedDigest: relDigest}), "", relDigest, true, true},
		{"managed local source not flagged", managed("localhost/clock:dev", look.Release{Policy: recovery.Manual, VerifiedDigest: relDigest}), "", relDigest, false, true},
		{"managed short source", managed("clock:1", look.Release{Policy: recovery.Manual, VerifiedDigest: relDigest}), "", relDigest, false, true},
		{"managed malformed digest", managed("registry.example/clock:1", look.Release{Policy: recovery.Manual, VerifiedDigest: "sha256:clock"}), "", "sha256:clock", false, true},
		{"managed image ID as digest", managed("registry.example/clock:1", look.Release{Policy: recovery.Manual, VerifiedDigest: imageID}), "", imageID, false, true},
		{"managed without release", func(in *inputs) {
			managed("registry.example/clock:1", look.Release{})(in)
			in.statusApp("clock").Release = nil
		}, "", "", false, true},
		{"registry pin", pinned(pin, pin), pinDigest, "sha256:clock", false, false},
		{"registry pin with port", pinned("localhost:5000/clock@"+pinDigest, "localhost:5000/clock@"+pinDigest), pinDigest, "sha256:clock", false, false},
		{"pin running another image", pinned(pin, "registry.example/clock:1"), pinDigest, "sha256:clock", false, true},
		{"pin of a local release", func(in *inputs) {
			pinned(pin, pin)(in)
			in.statusApp("clock").Release.Local = true
		}, pinDigest, "sha256:clock", true, true},
		{"short-name pin", pinned("clock@"+pinDigest, "clock@"+pinDigest), "", "sha256:clock", false, true},
		{"localhost pin", pinned("localhost/clock@"+pinDigest, "localhost/clock@"+pinDigest), "", "sha256:clock", false, true},
		{"tag and digest", pinned("registry.example/clock:1@"+pinDigest, "registry.example/clock:1@"+pinDigest), pinDigest, "sha256:clock", false, false},
		// Podman runs registry/repo:tag@digest as registry/repo@digest.
		{"tag and digest as Podman runs it", pinned(tagged, "registry.example/clock@"+pinDigest), pinDigest, "sha256:clock", false, false},
		{"docker.io library image as Podman runs it", pinned(
			"docker.io/library/postgres:17-trixie@"+pinDigest, "docker.io/library/postgres@"+pinDigest), pinDigest, "sha256:clock", false, false},
		{"pin running with another tag", pinned(tagged, "registry.example/clock:2@"+pinDigest), pinDigest, "sha256:clock", false, false},
		{"tagless pin running with a tag", pinned(pin, "registry.example/clock:1@"+pinDigest), pinDigest, "sha256:clock", false, false},
		{"tag and digest with port and path", pinned("registry.example:5000/team/clock:1.2_rc-3@"+pinDigest,
			"registry.example:5000/team/clock@"+pinDigest), pinDigest, "sha256:clock", false, false},
		{"pin running from another port", pinned("registry.example:5000/clock:1@"+pinDigest, "registry.example/clock@"+pinDigest), pinDigest, "sha256:clock", false, true},
		{"pin running from another registry", pinned(tagged, "mirror.example/clock@"+pinDigest), pinDigest, "sha256:clock", false, true},
		{"pin running from another path", pinned(tagged, "registry.example/team/clock@"+pinDigest), pinDigest, "sha256:clock", false, true},
		{"pin running another digest", pinned(tagged, "registry.example/clock@"+relDigest), pinDigest, "sha256:clock", false, true},
		{"pin running its tag only", pinned(tagged, "registry.example/clock:1"), pinDigest, "sha256:clock", false, true},
		{"pin running a short name", pinned(tagged, "clock@"+pinDigest), pinDigest, "sha256:clock", false, true},
		{"pin running an image ID", pinned(tagged, imageID), pinDigest, "sha256:clock", false, true},
		{"pin running Hive's boot tag", pinned(tagged, "localhost/hive-recovery/clock:boot"), pinDigest, "sha256:clock", false, true},
		{"pin without a running image", pinned(tagged, ""), pinDigest, "sha256:clock", false, true},
		{"pin running a malformed digest", pinned(tagged, "registry.example/clock@sha256:abcd"), pinDigest, "sha256:clock", false, true},
		{"pin with an unknown image ID", func(in *inputs) {
			pinned(tagged, tagged)(in)
			in.statusApp("clock").ImageID = ""
		}, pinDigest, "sha256:clock", false, true},
		{"empty tag", pinned("registry.example/clock:@"+pinDigest, "registry.example/clock@"+pinDigest), "", "sha256:clock", false, true},
		{"tag starting with a dash", pinned("registry.example/clock:-1@"+pinDigest, "registry.example/clock@"+pinDigest), "", "sha256:clock", false, true},
		{"tag with a slash", pinned("registry.example/clock:1/2@"+pinDigest, "registry.example/clock@"+pinDigest), "", "sha256:clock", false, true},
		{"two tags", pinned("registry.example/clock:1:2@"+pinDigest, "registry.example/clock@"+pinDigest), "", "sha256:clock", false, true},
		{"tag too long", pinned("registry.example/clock:"+strings.Repeat("a", 129)+"@"+pinDigest, "registry.example/clock@"+pinDigest), "", "sha256:clock", false, true},
		{"two digests", pinned("registry.example/clock@"+pinDigest+"@"+pinDigest, "registry.example/clock@"+pinDigest), "", "sha256:clock", false, true},
		{"uppercase registry", pinned("Registry.example/clock:1@"+pinDigest, "Registry.example/clock@"+pinDigest), "", "sha256:clock", false, true},
		{"localhost tag and digest", pinned("localhost/clock:dev@"+pinDigest, "localhost/clock@"+pinDigest), "", "sha256:clock", false, true},
		{"short name with tag and digest", pinned("clock:1@"+pinDigest, "clock@"+pinDigest), "", "sha256:clock", false, true},
		{"registry without a repository", pinned("registry.example:5000@"+pinDigest, "registry.example:5000@"+pinDigest), "", "sha256:clock", false, true},
		{"uppercase digest", pinned("registry.example/clock@sha256:"+strings.ToUpper(pinDigest[7:]), "x"), "", "sha256:clock", false, true},
		{"short digest", pinned("registry.example/clock@sha256:abcd", "registry.example/clock@sha256:abcd"), "", "sha256:clock", false, true},
		{"other algorithm", pinned("registry.example/clock@sha512:"+strings.Repeat("ab", 64), "x"), "", "sha256:clock", false, true},
		{"image ID pin", pinned(imageID, imageID), "", "sha256:clock", false, true},
		{"managed digest pin", func(in *inputs) { declare(in, pin, recovery.Manual) }, "", "sha256:clock", false, true},
		{"managed tag and digest", func(in *inputs) {
			declare(in, tagged, recovery.Manual)
			in.statusApp("clock").Image = "registry.example/clock@" + pinDigest
		}, "", "sha256:clock", false, true},
		{"no container", func(in *inputs) {
			pinned(pin, pin)(in)
			in.statusApp("clock").Container = nil
		}, pinDigest, "sha256:clock", false, true},
		{"zone stopped", func(in *inputs) {
			managed("registry.example/clock:1", look.Release{Policy: recovery.Manual, VerifiedDigest: relDigest})(in)
			in.status.Zones[1].State = look.ZoneStopped
		}, "", "", false, true},
		{"unsettled release", func(in *inputs) {
			managed("registry.example/clock:1", look.Release{Policy: recovery.Manual, VerifiedDigest: relDigest, Problem: "The observed image differs from the verified release."})(in)
		}, "", relDigest, false, true},
		{"pending release", func(in *inputs) {
			managed("registry.example/clock:1", look.Release{Policy: recovery.Manual, VerifiedDigest: relDigest, Pending: true})(in)
		}, "", relDigest, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := clock(t, tt.edit)
			if a.PinnedDigest != tt.pinned || a.ReleaseDigest != tt.release || a.LocalImage != tt.local || a.ImageArchiveRequired != tt.archive {
				t.Errorf("pinned %q release %q local %v archive %v, want %q %q %v %v",
					a.PinnedDigest, a.ReleaseDigest, a.LocalImage, a.ImageArchiveRequired, tt.pinned, tt.release, tt.local, tt.archive)
			}
		})
	}
}

func TestBuildImageRecoveryJSON(t *testing.T) {
	a := clock(t, pinned("registry.example/clock@"+pinDigest, "registry.example/clock@"+pinDigest))
	data, _ := json.Marshal(a)
	for _, field := range []string{`"pinnedDigest":"` + pinDigest + `"`, `"imageArchiveRequired":false`} {
		if !strings.Contains(string(data), field) {
			t.Errorf("app JSON lacks %s: %s", field, data)
		}
	}
	data, _ = json.Marshal(clock(t, nil))
	if !strings.Contains(string(data), `"imageArchiveRequired":true`) || strings.Contains(string(data), "pinnedDigest") {
		t.Errorf("app JSON %s", data)
	}
}

func TestSameInputsImageRecovery(t *testing.T) {
	edit := managed("registry.example/clock:1", look.Release{Policy: recovery.Manual, VerifiedDigest: relDigest})
	in := observe(t, host())
	edit(in)
	p := in.build(Scope{App: "clock"})
	if !p.SameInputs(in.build(Scope{App: "clock"})) {
		t.Fatal("identical inputs differ")
	}
	in.statusApp("clock").Release.Local = true
	if p.SameInputs(in.build(Scope{App: "clock"})) {
		t.Fatal("a release that became local kept the plan")
	}
	in = observe(t, host())
	pinned("registry.example/clock@"+pinDigest, "registry.example/clock@"+pinDigest)(in)
	q := in.build(Scope{App: "clock"})
	in.statusApp("clock").Image = "registry.example/clock:1"
	if q.SameInputs(in.build(Scope{App: "clock"})) {
		t.Fatal("a pin no longer running kept the plan")
	}
	in = observe(t, host())
	pinned("registry.example/clock:1@"+pinDigest, "registry.example/clock@"+pinDigest)(in)
	q = in.build(Scope{App: "clock"})
	if q.Apps[0].ImageArchiveRequired || !q.SameInputs(in.build(Scope{App: "clock"})) {
		t.Fatalf("a tagged pin as Podman runs it: %+v", q.Apps[0])
	}
	in.statusApp("clock").Image = "registry.example/clock@" + relDigest
	if q.SameInputs(in.build(Scope{App: "clock"})) {
		t.Fatal("a tagged pin running another digest kept the plan")
	}
}

// A manifest keeps the image recovery fields; one without the flag reads
// as needing an archive, and an unknown app field is refused.
func TestManifestImageRecovery(t *testing.T) {
	plan := testPlan()
	plan.Apps = []App{
		{Zone: "shared", Name: "pinned", Image: "registry.example/pinned@" + pinDigest, PinnedDigest: pinDigest, ImageID: imageID},
		{Zone: "shared", Name: "local", Image: "localhost/local:dev", ReleaseDigest: relDigest, LocalImage: true, ImageID: imageID, ImageArchiveRequired: true},
	}
	r, err := Prepare(context.Background(), plan, privateDir(t), ok)
	if err != nil {
		t.Fatal(err)
	}
	m, _, err := readManifest(r.Directory)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Plan.Apps; len(got) != 2 || got[0].PinnedDigest != pinDigest || got[0].ImageArchiveRequired ||
		!got[1].LocalImage || !got[1].ImageArchiveRequired || got[1].ReleaseDigest != relDigest {
		t.Fatalf("apps %+v", got)
	}
	if !m.Plan.SameInputs(plan) {
		t.Error("the manifest's plan differs from the one prepared")
	}

	chmod(t, r.Directory)
	editManifest(t, r.Directory, false, func(m map[string]any) {
		delete(m["plan"].(map[string]any)["apps"].([]any)[0].(map[string]any), "imageArchiveRequired")
	})
	if m, _, err = readManifest(r.Directory); err != nil || !m.Plan.Apps[0].ImageArchiveRequired {
		t.Fatalf("missing flag: %v %+v", err, m.Plan.Apps)
	}
	editManifest(t, r.Directory, false, func(m map[string]any) {
		m["plan"].(map[string]any)["apps"].([]any)[0].(map[string]any)["registryAvailable"] = true
	})
	if _, _, err = readManifest(r.Directory); err == nil || !strings.Contains(err.Error(), "registryAvailable") {
		t.Fatalf("unknown app field: %v", err)
	}
}

func chmod(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{ManifestName, ChecksumName} {
		if err := os.Chmod(filepath.Join(dir, name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
