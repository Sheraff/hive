package backup

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// prepared returns a fresh generation, writable so tests can damage it.
func prepared(t *testing.T) (root, gen string) {
	t.Helper()
	root = privateDir(t)
	r, err := Prepare(context.Background(), testPlan(
		job("shared", "notes", "mkdir sub; echo one > sub/a; echo two > b", ""),
		job("media", "", "echo three > c", ""),
	), root, ok)
	if err != nil {
		t.Fatal(err)
	}
	filepath.WalkDir(r.Directory, func(p string, d os.DirEntry, err error) error {
		if d.IsDir() {
			return os.Chmod(p, 0o700)
		}
		return os.Chmod(p, 0o600)
	})
	return root, r.Directory
}

// editManifest changes the manifest and, unless raw, writes its matching
// checksum, so that the checks behind the checksum are reached.
func editManifest(t *testing.T, gen string, raw bool, edit func(m map[string]any)) {
	t.Helper()
	name := filepath.Join(gen, ManifestName)
	data, _ := os.ReadFile(name)
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	edit(m)
	data, _ = json.Marshal(m)
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if !raw {
		reseal(t, gen)
	}
}

func reseal(t *testing.T, gen string) {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(gen, ManifestName))
	if err := os.WriteFile(filepath.Join(gen, ChecksumName), checksumLine(digest(data)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func files(m map[string]any) []any { return m["files"].([]any) }

func TestVerifyRefuses(t *testing.T) {
	cases := map[string]struct {
		damage func(t *testing.T, root, gen string)
		input  func(root, gen string) string
		want   string
	}{
		"changed byte": {damage: func(t *testing.T, _, gen string) {
			os.WriteFile(filepath.Join(gen, "data/media/c"), []byte("thref\n"), 0o600)
		}, want: "damaged"},
		"truncated": {damage: func(t *testing.T, _, gen string) {
			os.WriteFile(filepath.Join(gen, "data/media/c"), []byte("t"), 0o600)
		}, want: "bytes instead of"},
		"missing file": {damage: func(t *testing.T, _, gen string) {
			os.Remove(filepath.Join(gen, "data/shared/notes/b"))
		}, want: "missing"},
		"extra file": {damage: func(t *testing.T, _, gen string) {
			os.WriteFile(filepath.Join(gen, "data/media/extra"), []byte("x"), 0o600)
		}, want: "not in the manifest"},
		"extra folder": {damage: func(t *testing.T, _, gen string) {
			os.Mkdir(filepath.Join(gen, "data/media/extra"), 0o700)
		}, want: "folders differ"},
		"extra at top": {damage: func(t *testing.T, _, gen string) {
			os.WriteFile(filepath.Join(gen, "run.sh"), []byte("x"), 0o600)
		}, want: "not part of a generation"},
		"symlink": {damage: func(t *testing.T, _, gen string) {
			os.Remove(filepath.Join(gen, "data/media/c"))
			os.Symlink("/etc/passwd", filepath.Join(gen, "data/media/c"))
		}, want: "symbolic link"},
		"hard link": {damage: func(t *testing.T, _, gen string) {
			os.Link(filepath.Join(gen, "data/media/c"), filepath.Join(t.TempDir(), "c"))
		}, want: "hard links"},
		"manifest link": {damage: func(t *testing.T, _, gen string) {
			os.Rename(filepath.Join(gen, ManifestName), filepath.Join(gen, "data", "m"))
			os.Symlink("data/m", filepath.Join(gen, ManifestName))
		}, want: "symbolic link"},
		"unknown field": {damage: func(t *testing.T, _, gen string) {
			editManifest(t, gen, false, func(m map[string]any) { m["restore"] = "rm -rf /" })
		}, want: "unknown field"},
		"schema": {damage: func(t *testing.T, _, gen string) {
			editManifest(t, gen, false, func(m map[string]any) { m["schema"] = 2 })
		}, want: "schema 2"},
		"trailing data": {damage: func(t *testing.T, _, gen string) {
			f, _ := os.OpenFile(filepath.Join(gen, ManifestName), os.O_APPEND|os.O_WRONLY, 0)
			f.WriteString("{}")
			f.Close()
			reseal(t, gen)
		}, want: "after its end"},
		"not json": {damage: func(t *testing.T, _, gen string) {
			os.WriteFile(filepath.Join(gen, ManifestName), []byte("schema: 1\n"), 0o600)
			reseal(t, gen)
		}, want: "not valid"},
		"manifest edited, checksum not": {damage: func(t *testing.T, _, gen string) {
			editManifest(t, gen, true, func(m map[string]any) { m["created"] = "2001-01-01T00:00:00Z" })
		}, want: "its checksum differs from manifest.sha256"},
		"manifest byte flipped": {damage: func(t *testing.T, _, gen string) {
			name := filepath.Join(gen, ManifestName)
			data, _ := os.ReadFile(name)
			data[len(data)/2] ^= 1
			os.WriteFile(name, data, 0o600)
		}, want: "damaged"},
		"checksum missing": {damage: func(t *testing.T, _, gen string) {
			os.Remove(filepath.Join(gen, ChecksumName))
		}, want: "cannot read the manifest checksum"},
		"checksum of other file": {damage: func(t *testing.T, _, gen string) {
			line, _ := os.ReadFile(filepath.Join(gen, ChecksumName))
			os.WriteFile(filepath.Join(gen, ChecksumName), []byte(strings.Replace(string(line), ManifestName, "other.json", 1)), 0o600)
		}, want: "is not one line"},
		"checksum two lines": {damage: func(t *testing.T, _, gen string) {
			f, _ := os.OpenFile(filepath.Join(gen, ChecksumName), os.O_APPEND|os.O_WRONLY, 0)
			f.WriteString(strings.Repeat("0", 64) + "  data/media/c\n")
			f.Close()
		}, want: "is not one line"},
		"checksum upper case": {damage: func(t *testing.T, _, gen string) {
			line, _ := os.ReadFile(filepath.Join(gen, ChecksumName))
			os.WriteFile(filepath.Join(gen, ChecksumName), []byte(strings.ToUpper(string(line[:64]))+string(line[64:])), 0o600)
		}, want: "is not one line"},
		"checksum link": {damage: func(t *testing.T, _, gen string) {
			name := filepath.Join(gen, ChecksumName)
			os.Rename(name, filepath.Join(gen, "data", "s"))
			os.Symlink("data/s", name)
		}, want: "symbolic link"},
		"script data without job": {damage: func(t *testing.T, _, gen string) {
			editManifest(t, gen, false, func(m map[string]any) {
				m["plan"].(map[string]any)["mounts"] = []any{map[string]any{"zone": "shared", "app": "notes", "kind": "volume", "key": "db", "access": "rw", "policy": "script"}}
			})
		}, want: "no export job covers"},
		"export dropped": {damage: func(t *testing.T, _, gen string) {
			editManifest(t, gen, false, func(m map[string]any) { m["exports"] = m["exports"].([]any)[:1] })
		}, want: "not its plan's jobs"},
		"traversal": {damage: func(t *testing.T, _, gen string) {
			editManifest(t, gen, false, func(m map[string]any) {
				files(m)[0].(map[string]any)["path"] = "data/media/../../../../etc/passwd"
			})
		}, want: "unsafe"},
		"absolute": {damage: func(t *testing.T, _, gen string) {
			editManifest(t, gen, false, func(m map[string]any) { files(m)[0].(map[string]any)["path"] = "/etc/passwd" })
		}, want: "unsafe"},
		"duplicate": {damage: func(t *testing.T, _, gen string) {
			editManifest(t, gen, false, func(m map[string]any) { m["files"] = append(files(m), files(m)[0]) })
		}, want: "repeated"},
		"wrong totals": {damage: func(t *testing.T, _, gen string) {
			editManifest(t, gen, false, func(m map[string]any) { m["exports"].([]any)[0].(map[string]any)["bytes"] = 1 })
		}, want: "totals"},
		"export of another job": {damage: func(t *testing.T, _, gen string) {
			editManifest(t, gen, false, func(m map[string]any) { m["exports"].([]any)[0].(map[string]any)["directory"] = "data/media" })
		}, want: "is not job"},
		"plan with problems": {damage: func(t *testing.T, _, gen string) {
			editManifest(t, gen, false, func(m map[string]any) { m["plan"].(map[string]any)["problems"] = []string{"x"} })
		}, want: "problems"},
		"huge manifest": {damage: func(t *testing.T, _, gen string) {
			os.Truncate(filepath.Join(gen, ManifestName), maxManifest+1)
		}, want: "at most"},
		"latest escapes": {damage: func(t *testing.T, root, _ string) {
			os.WriteFile(filepath.Join(root, LatestName), []byte("../elsewhere\n"), 0o600)
		}, input: func(root, _ string) string { return root }, want: "does not name a generation"},
		"latest missing": {damage: func(t *testing.T, root, gen string) {
			os.WriteFile(filepath.Join(root, LatestName), []byte("20200101T000000Z-00000000\n"), 0o600)
		}, input: func(root, _ string) string { return root }, want: "not a folder"},
		"not a backup": {damage: func(*testing.T, string, string) {}, input: func(_, gen string) string { return filepath.Join(gen, "data") }, want: "neither"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			root, gen := prepared(t)
			c.damage(t, root, gen)
			in := gen
			if c.input != nil {
				in = c.input(root, gen)
			}
			_, err := Verify(context.Background(), in)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
}

func TestVerifyMetadataOnly(t *testing.T) {
	for name, c := range map[string]struct {
		damage func(t *testing.T, gen string)
		want   string
	}{
		"intact":         {func(*testing.T, string) {}, ""},
		"file added":     {func(t *testing.T, gen string) { os.WriteFile(filepath.Join(gen, "data/x"), []byte("x"), 0o600) }, "not in the manifest"},
		"folder added":   {func(t *testing.T, gen string) { os.Mkdir(filepath.Join(gen, "data/x"), 0o700) }, "folders differ"},
		"no data folder": {func(t *testing.T, gen string) { os.Remove(filepath.Join(gen, "data")) }, "no data folder"},
		"job added": {func(t *testing.T, gen string) {
			editManifest(t, gen, false, func(m map[string]any) {
				m["plan"].(map[string]any)["jobs"] = []any{map[string]any{"zone": "shared", "app": "notes", "apps": []any{"notes"}, "keys": []any{}, "prepareSHA256": strings.Repeat("0", 64)}}
			})
		}, "not its plan's jobs"},
	} {
		t.Run(name, func(t *testing.T) {
			root := privateDir(t)
			r, err := Prepare(context.Background(), testPlan(), root, ok)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{ManifestName, ChecksumName} {
				os.Chmod(filepath.Join(r.Directory, name), 0o600)
			}
			c.damage(t, r.Directory)
			_, err = Verify(context.Background(), r.Directory)
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
}

func TestVerifyCancelled(t *testing.T) {
	_, gen := prepared(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Verify(ctx, gen); err == nil {
		t.Fatal("cancelled verify passed")
	}
}

func TestValidRel(t *testing.T) {
	for p, want := range map[string]bool{
		"data": true, "data/z/a/f": true, "data/z/a/with space": true,
		"": false, "/data": false, "data/../x": false, "data/./x": false, "data//x": false,
		"data/x/": false, "other": false, "data/\nx": false, "data/\xff": false,
	} {
		if validRel(p) != want {
			t.Errorf("validRel(%q) = %v", p, !want)
		}
	}
}
