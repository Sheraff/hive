package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestLocalArgs(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "config")
	if err := os.Mkdir(config, 0700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)

	for _, args := range [][]string{
		{"storage", "--live"}, {"--live", "storage", "--app", "demo-clock"},
		{"apply", "--all"}, {"--dry-run", "apply", "--all"}, {"--config", "config", "apply", "--app", "demo-clock", "--dry-run"},
		{"--json", "status"}, {"logs", "--app", "demo-clock"}, {"restart", "--app", "demo-clock"},
		{"version"}, {"version", "--service"}, {"prune", "--zone", "shared"}, {"shell", "--app", "app", "--", "id"}, {"setup", "--change"}, {"serve"},
		{"probe"}, {"--", "probe"}, {"update", "--app", "demo-clock", "--dry-run"},
		{"release", "update", "--app", "demo-clock"}, {"release", "update", "--all", "--dry-run=false"},
		{"release", "update", "--app", "demo-clock", "--signal", "--dry-run"},
		{"release", "hold", "--app", "demo-clock", "--dry-run"}, {"release", "status", "--app", "demo-clock"},
		{"release", "update", "--app", "demo-clock", "--dry-run", "--config", outside},
		{"list", "--config", outside}, {"--config=" + outside, "validate"},
		{"new", "--config=escape"}, {"share", "--app", "app", "/home/ada/Work", "--at", "/docs", "--config=escape"}, {"list", "--config", "config", "--config=" + outside},
	} {
		if got, err := localArgs(root, args); err == nil {
			t.Errorf("%q was allowed as %q", args, got)
		}
	}
	for _, args := range [][]string{
		nil, {"help", "routes"}, {"--config", "config", "list"}, {"ports", "--config=config", "--zone", "shared", "--next"},
		{"storage", "--json"}, {"share", "--app", "reader", "/home/ada/Books", "--at", "/books"}, {"validate", "--json"}, {"new", "--app", "notes", "--zone", "shared", "--dry-run"},
		{"--dry-run", "release", "update", "--app", "demo-clock"}, {"release", "update", "--zone", "shared", "--dry-run"},
		{"release", "update", "--all", "--dry-run", "--json"},
	} {
		got, err := localArgs(root, args)
		if err != nil {
			t.Errorf("%q: %v", args, err)
			continue
		}
		if len(args) != 0 && args[0] != "help" && !slices.Contains(args, "--config") && !slices.Contains(args, "--config=config") {
			if !slices.Equal(got, append([]string{"--config", config}, args...)) {
				t.Errorf("unscoped %q", got)
			}
		}
	}
	for _, tc := range []struct{ args, want []string }{
		{[]string{"--help"}, []string{"--help"}},
		{[]string{"updates", "--help"}, []string{"--help", "updates"}},
		{[]string{"help", "updates"}, []string{"help", "updates"}},
		{[]string{"--offline", "--help"}, []string{"--offline", "--help"}},
		{[]string{"release"}, []string{"--help", "release"}},
		{[]string{"release", "--help"}, []string{"--help", "release"}},
		{[]string{"release", "update", "--signal", "--help"}, []string{"help", "rights"}},
		{[]string{"release", "rollback", "--help"}, []string{"--help", "release", "rollback"}},
		{[]string{"release", "update", "--app", "demo-clock", "--help"}, []string{"--help", "release", "update"}},
	} {
		if got, err := localArgs(root, tc.args); err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("help %q: %q, %v", tc.args, got, err)
		}
	}
	for _, args := range [][]string{{"storage", "--live", "--help"}, {"--help", "shell"}, {"apply", "--help"}, {"setup", "-h"}, {"probe", "--help"}} {
		got, err := localArgs(root, args)
		if err != nil || len(got) == 0 || got[0] != "--help" {
			t.Errorf("unsafe help %q: %q, %v", args, got, err)
		}
	}
}

func TestTrace(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, ".exercise-commands")
	log := func() {
		t.Helper()
		if err := record(root, []string{"new", "--app", "a b"}); err != nil {
			t.Fatal(err)
		}
	}
	log()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("trace must be opt-in")
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	log()
	log()
	if data, err := os.ReadFile(path); err != nil || string(data) != "[\"new\",\"--app\",\"a b\"]\n[\"new\",\"--app\",\"a b\"]\n" {
		t.Fatalf("trace %q %v", data, err)
	}
	other := t.TempDir()
	if err := os.Symlink(path, filepath.Join(other, ".exercise-commands")); err != nil {
		t.Fatal(err)
	}
	if record(other, nil) == nil {
		t.Fatal("followed trace symlink")
	}
}
