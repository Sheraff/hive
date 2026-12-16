package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/recovery"
)

// prepared returns a fresh generation, writable so tests can damage it.
func prepared(t *testing.T) (*fixture, Result) {
	t.Helper()
	f := newFixture(t)
	r, err := prepare(t, f, privateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	filepath.WalkDir(r.Directory, func(p string, d os.DirEntry, err error) error {
		if d.IsDir() {
			return os.Chmod(p, 0o700)
		}
		return os.Chmod(p, 0o600)
	})
	return f, r
}

func readGen(t *testing.T, gen string) Manifest {
	t.Helper()
	var m Manifest
	data, err := os.ReadFile(filepath.Join(gen, ManifestName))
	if err == nil {
		err = decodeStrict(data, &m)
	}
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// writeManifest writes data as the manifest with its matching checksum,
// so that the checks behind the checksum are reached.
func writeManifest(t *testing.T, gen string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(gen, ManifestName), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gen, ChecksumName), checksumLine(sumOf(data)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func editManifest(t *testing.T, gen string, edit func(m *Manifest)) {
	t.Helper()
	m := readGen(t, gen)
	edit(&m)
	data, err := canonical(m)
	if err != nil {
		t.Fatal(err)
	}
	writeManifest(t, gen, data)
}

func artifactFile(r Result, id string) string {
	for _, a := range r.Artifacts {
		if a.ID == id {
			return filepath.Join(r.Directory, a.Path)
		}
	}
	panic(id)
}

func TestVerifyRefusesDamage(t *testing.T) {
	cases := map[string]struct {
		damage func(t *testing.T, f *fixture, r Result)
		want   string
	}{
		"flipped byte": {func(t *testing.T, _ *fixture, r Result) {
			name := artifactFile(r, "tunes/volume/pg")
			data, _ := os.ReadFile(name)
			data[len(data)/2] ^= 1
			os.WriteFile(name, data, 0o600)
		}, "tunes/volume/pg is damaged"},
		"truncated image": {func(t *testing.T, _ *fixture, r Result) {
			os.Truncate(artifactFile(r, ImageKey(imgB)), 3)
		}, ImageKey(imgB) + " is damaged"},
		"missing artifact": {func(t *testing.T, _ *fixture, r Result) {
			os.Remove(artifactFile(r, "notes/shared/vault"))
		}, "is missing"},
		"extra artifact": {func(t *testing.T, _ *fixture, r Result) {
			os.WriteFile(filepath.Join(r.Directory, artifactPath("tunes/volume/sock")), []byte("x"), 0o600)
		}, "not one of its artifacts"},
		"extra top file": {func(t *testing.T, _ *fixture, r Result) {
			os.WriteFile(filepath.Join(r.Directory, "README"), nil, 0o600)
		}, "not part of a generation"},
		"artifact is a link": {func(t *testing.T, _ *fixture, r Result) {
			name := artifactFile(r, "tunes/volume/pg")
			data, _ := os.ReadFile(name)
			elsewhere := filepath.Join(t.TempDir(), "pg.tar")
			os.WriteFile(elsewhere, data, 0o600)
			os.Remove(name)
			os.Symlink(elsewhere, name)
		}, "not one of its artifacts"},
		"artifact is hard linked": {func(t *testing.T, _ *fixture, r Result) {
			os.Link(artifactFile(r, "tunes/volume/pg"), filepath.Join(r.Directory, "..", "pg-link"))
		}, "hard links"},
		"checksum differs": {func(t *testing.T, _ *fixture, r Result) {
			os.WriteFile(filepath.Join(r.Directory, ChecksumName), checksumLine(strings.Repeat("0", 64)), 0o600)
		}, "checksum differs"},
		"indented manifest": {func(t *testing.T, _ *fixture, r Result) {
			m := readGen(t, r.Directory)
			data, _ := json.MarshalIndent(m, "", "\t")
			writeManifest(t, r.Directory, append(data, '\n'))
		}, "canonical"},
		"duplicate key": {func(t *testing.T, _ *fixture, r Result) {
			data, _ := os.ReadFile(filepath.Join(r.Directory, ManifestName))
			data = bytes.Replace(data, []byte(`{"schema":2,`), []byte(`{"schema":2,"schema":2,`), 1)
			writeManifest(t, r.Directory, data)
		}, "canonical"},
		"unknown field": {func(t *testing.T, _ *fixture, r Result) {
			data, _ := os.ReadFile(filepath.Join(r.Directory, ManifestName))
			data = bytes.Replace(data, []byte(`{"schema":2,`), []byte(`{"schema":2,"scripts":[],`), 1)
			writeManifest(t, r.Directory, data)
		}, "not valid"},
		"schema 1": {func(t *testing.T, _ *fixture, r Result) {
			writeManifest(t, r.Directory, []byte(`{"schema":1,"created":"2026-01-01T00:00:00Z","exports":[]}`+"\n"))
		}, "only schema 2"},
		"renamed generation": {func(t *testing.T, _ *fixture, r Result) {
			editManifest(t, r.Directory, func(m *Manifest) { m.Generation = "20260101T000000Z-00000000" })
		}, "keeps its name"},
		"tree summary differs": {func(t *testing.T, _ *fixture, r Result) {
			editManifest(t, r.Directory, func(m *Manifest) {
				for i := range m.Artifacts {
					if m.Artifacts[i].Tree != nil {
						m.Artifacts[i].Tree.UID++
					}
				}
			})
		}, "differ from the manifest's summary"},
		"other path": {func(t *testing.T, _ *fixture, r Result) {
			editManifest(t, r.Directory, func(m *Manifest) { m.Artifacts[0].Path = "data/../manifest.json" })
		}, "not at its path"},
		"dropped artifact": {func(t *testing.T, _ *fixture, r Result) {
			editManifest(t, r.Directory, func(m *Manifest) { m.Artifacts = m.Artifacts[1:] })
		}, "no artifact for " + ImageKey(imgA)},
		"dropped release": {func(t *testing.T, _ *fixture, r Result) {
			editManifest(t, r.Directory, func(m *Manifest) { m.Releases = nil })
		}, "has no release record"},
		"dropped store": {func(t *testing.T, _ *fixture, r Result) {
			editManifest(t, r.Directory, func(m *Manifest) {
				m.Plan.Stores = m.Plan.Stores[:4]
				m.Plan.Mounts = m.Plan.Mounts[:3]
			})
		}, "not valid"},
		"store made external": {func(t *testing.T, _ *fixture, r Result) {
			editManifest(t, r.Directory, func(m *Manifest) { m.Plan.Stores[1].External = true })
		}, "not valid"},
		"other config": {func(t *testing.T, _ *fixture, r Result) {
			editManifest(t, r.Directory, func(m *Manifest) { m.ConfigSHA256 = strings.Repeat("cd", 32) })
		}, "configuration digest"},
		"not whole seconds": {func(t *testing.T, _ *fixture, r Result) {
			editManifest(t, r.Directory, func(m *Manifest) { m.Created = m.Created.Add(time.Millisecond) })
		}, "creation time"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f, r := prepared(t)
			c.damage(t, f, r)
			_, err := Verify(context.Background(), r.Directory)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
}

func TestVerifyFollowsLatestOnly(t *testing.T) {
	_, r := prepared(t)
	root := filepath.Dir(r.Directory)
	got, err := Verify(context.Background(), root)
	if err != nil || got.Directory != r.Directory {
		t.Fatalf("%+v %v", got, err)
	}
	os.WriteFile(filepath.Join(root, LatestName), []byte("../elsewhere\n"), 0o600)
	if _, err := Verify(context.Background(), root); err == nil || !strings.Contains(err.Error(), "does not name a generation") {
		t.Fatal(err)
	}
	if _, err := Verify(context.Background(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "neither") {
		t.Fatal(err)
	}
}

func TestManifestSumIsTheFile(t *testing.T) {
	_, r := prepared(t)
	m := readGen(t, r.Directory)
	sum, err := ManifestSum(m)
	data, _ := os.ReadFile(filepath.Join(r.Directory, ManifestName))
	if err != nil || sum != r.ManifestSHA256 || sumOf(data) != sum || data[len(data)-1] != '\n' || bytes.Count(data, []byte("\n")) != 1 {
		t.Fatalf("%s %v", sum, err)
	}
	if err := ValidateManifest(m); err != nil {
		t.Fatal(err)
	}
}

func TestSavedReleaseDuringOptOut(t *testing.T) {
	f := newFixture(t)
	a := &f.plan.Apps[3]
	for _, source := range []string{f.release.Source, "localhost/web:stable"} {
		r := f.release
		r.Source = source
		a.LocalImage = recovery.ValidLocalSource(source)
		if a.LocalImage {
			r.CurrentDigest = "sha256:" + r.Current
			r.PreviousDigest = "sha256:" + r.Previous
		}
		a.Image, a.ReleaseDigest = r.Pin(), r.CurrentDigest
		if err := ValidateReleases(f.plan, []recovery.Record{r}); err != nil {
			t.Errorf("pin %s of %s: %v", a.Image, source, err)
		}
		a.Image = strings.Repeat("3", 64)
		if err := ValidateReleases(f.plan, []recovery.Record{r}); err == nil {
			t.Errorf("accepted a different pin for %s", source)
		}
	}
	a.ReleaseDigest = ""
	if err := ValidateReleases(f.plan, nil); err == nil {
		t.Fatal("rollback image without a release record")
	}
}

func TestValidateReceipt(t *testing.T) {
	_, r := prepared(t)
	m := readGen(t, r.Directory)
	good := Receipt{Schema: 2, Generation: m.Generation, ManifestSHA256: r.ManifestSHA256, External: []string{"tunes/shared/music", "logs/bind/site/srv/logs"}}
	if err := ValidateReceipt(m, r.ManifestSHA256, good); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		edit func(*Receipt, *string)
		want string
	}{
		"schema 1":         {func(r *Receipt, _ *string) { r.Schema = 1 }, "schema 1"},
		"other generation": {func(r *Receipt, _ *string) { r.Generation = "20260101T000000Z-00000000" }, "is for generation"},
		"other manifest":   {func(r *Receipt, _ *string) { r.ManifestSHA256 = strings.Repeat("0", 64) }, "another manifest"},
		"other sum":        {func(_ *Receipt, s *string) { *s = strings.Repeat("0", 64) }, "not the manifest's"},
		"missing input":    {func(r *Receipt, _ *string) { r.External = r.External[:1] }, `"logs/bind/site/srv/logs" was restored`},
		"extra input":      {func(r *Receipt, _ *string) { r.External = append(r.External, "tunes/volume/pg") }, "not an external input"},
		"repeated input":   {func(r *Receipt, _ *string) { r.External = append(r.External, "tunes/shared/music") }, "twice"},
		"none":             {func(r *Receipt, _ *string) { r.External = nil }, "does not confirm"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			rec, sum := good, r.ManifestSHA256
			rec.External = append([]string(nil), good.External...)
			c.edit(&rec, &sum)
			if err := ValidateReceipt(m, sum, rec); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
}
