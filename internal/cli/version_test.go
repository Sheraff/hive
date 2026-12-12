package cli

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestLocalVersion(t *testing.T) {
	b, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%x", sha256.Sum256(b))
	out, msg, code := run(t, nil, "version", "--json")
	var report versions
	if code != 0 || msg != "" || json.Unmarshal([]byte(out), &report) != nil || report.Client.SHA256 != want || report.Service != nil || report.Match != nil {
		t.Fatal(code, out, msg)
	}
	if out, _, code := run(t, nil, "--version"); code != 0 || !strings.Contains(out, want) {
		t.Fatal(code, out)
	}
	if _, _, code := run(t, nil, "version", "--service"); code != exitRefused {
		t.Fatal(code)
	}
	for _, args := range [][]string{{"version", "web"}, {"version", "--service=no"}, {"apply", "--all", "--service"}} {
		if _, _, code := run(t, nil, args...); code != exitUsage {
			t.Fatal(args, code)
		}
	}
}
