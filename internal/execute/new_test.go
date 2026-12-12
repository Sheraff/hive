package execute

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Sheraff/hive/internal/config"
)

func TestNewBridgeRollback(t *testing.T) {
	dir := t.TempDir()
	z := filepath.Join(dir, "zones", "apps")
	path := filepath.Join(z, config.NetworkFile)
	if err := os.MkdirAll(filepath.Join(z, "feed"), 0700); err != nil {
		t.Fatal(err)
	}
	app := config.App{Zone: "apps", Name: "feed", Policy: "automatic", Container: []byte("[Container]\nNetwork=zone.network\n")}
	if err := WriteApp(dir, app, true); err == nil {
		t.Fatal("overwrote app")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("failed write left a bridge", err)
	}
	if err := os.WriteFile(path, []byte("# existing\n[Network]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	app.Name = "indexer"
	if err := WriteApp(dir, app, true); err == nil {
		t.Fatal("overwrote existing bridge")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "# existing\n[Network]\n" {
		t.Fatal("lost existing bridge", err)
	}
	if _, err := os.Stat(filepath.Join(z, "indexer")); !os.IsNotExist(err) {
		t.Fatal("app was published", err)
	}
	if entries, err := os.ReadDir(z); err != nil || len(entries) != 2 {
		t.Fatal("unexpected staging files", entries, err)
	}
}
