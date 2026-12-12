package look

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
)

func TestTableWidths(t *testing.T) {
	rows := [][]string{
		{"ZONE", "APP", "STATE", "HEALTH", "CPU", "MEMORY", "PORT", "HOSTNAME", "NETWORK"},
		{"shared", "notes", "running", "healthy", "4.5%", "8.9 MiB", "open:2345", "notes.home.test (private)", "zone.network"},
		{"shared", "worker", "failed", "-", "-", "-", "-", "-", "zone.network"},
	}
	var plain bytes.Buffer
	if err := Columns(&plain, rows); err != nil {
		t.Fatal(err)
	}
	sgr := regexp.MustCompile("\x1b\\[[0-9;]*m")
	for _, width := range []int{12, 38, 64, 80, 160} {
		var output, noColor bytes.Buffer
		if err := Columns(Terminal{Writer: &output, Width: width, Color: true}, rows); err != nil {
			t.Fatal(err)
		}
		if err := Columns(Terminal{Writer: &noColor, Width: width}, rows); err != nil {
			t.Fatal(err)
		}
		got := noColor.String()
		if strings.Contains(got, "\x1b") || got != sgr.ReplaceAllString(output.String(), "") || !strings.Contains(output.String(), "\x1b[32mhealthy") {
			t.Fatalf("width %d affects content or alignment: %q, %q", width, got, output.String())
		}
		if width == 160 && got != plain.String() {
			t.Fatalf("wide output differs from plain: %q", got)
		}
		for _, line := range strings.Split(got, "\n") {
			if width >= 38 && len(line) > width {
				t.Fatalf("line overflows width %d: %q", width, line)
			}
		}
		for _, row := range rows {
			for _, value := range row {
				if !strings.Contains(got, value) {
					t.Fatalf("width %d lost %q in %q", width, value, got)
				}
			}
		}
	}
}
