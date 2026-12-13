package cli

import (
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestApplyNeverFallsBack(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "hive.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	old := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "POST" || !strings.HasPrefix(r.URL.Path, "/v2/") {
			t.Errorf("unexpected fallback %v", r.URL)
		}
		http.NotFound(w, r)
	})}
	go old.Serve(ln)
	defer old.Close()
	for _, args := range [][]string{
		{"apply", "--all"}, {"apply", "--all", "--dry-run"}, {"apply", "--all", "--json"},
		{"apply", "--app", "notes", "--dry-run", "--json"},
		{"apply", "--zone", "notes", "--dry-run", "--json"},
		{"apply", "--zone", "notes"},
		{"apply", "--app", "notes", "--require-new-volume", "notes-data"},
		{"apply", "--app", "notes", "--refresh"},
	} {
		before := calls.Load()
		out, diag, code := runEnv(t, Env{Socket: socket}, args...)
		if calls.Load() != before+1 || code != exitRefused || !strings.Contains(out+diag, "hive version --service") {
			t.Fatal(args, out, diag, code)
		}
		if slices.Contains(args, "--json") && (!json.Valid([]byte(out)) || !strings.Contains(out, `"status": 404`)) {
			t.Fatal(args, out, diag)
		}
	}
}
