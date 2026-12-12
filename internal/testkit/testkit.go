// Package testkit is what the tests of several packages do in the same way:
// compare with a golden file, compare two lists of lines, look for parts of
// an output, and write a config folder.
package testkit

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Update is the flag of "go test -update", which writes the golden files
// again from what the tests got.
var Update = flag.Bool("update", false, "rewrite the golden files")

// Golden compares got with the golden file testdata/<name>.golden of the
// package under test.
func Golden(t *testing.T, name, got string) {
	t.Helper()
	GoldenFile(t, filepath.Join("testdata", name+".golden"), got)
}

// GoldenFile is Golden for a file with a path of its own.
func GoldenFile(t *testing.T, path, got string) {
	t.Helper()
	if *Update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (go test -update writes it)", err)
	}
	if got != string(want) {
		t.Errorf("%s differs (go test -update writes it again). Got:\n%s\nWant:\n%s", path, got, want)
	}
}

// Lines compares two lists of lines.
func Lines(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("%s:\n got:\n    %s\nwant:\n    %s", what, strings.Join(got, "\n    "), strings.Join(want, "\n    "))
	}
}

// Wants checks that got has every one of parts.
func Wants(t *testing.T, what, got string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(got, part) {
			t.Errorf("%s does not say %q:\n%s", what, part, got)
		}
	}
}

// Config writes a config folder of the test's own, from the content of each
// file by its path in the folder, and returns where it is.
func Config(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
