package capped

import (
	"io"
	"testing"
)

// A zone decides how much it prints, not how much hive keeps.
func TestSoMuchIsKept(t *testing.T) {
	over := 0
	kept := &Writer{Left: 10, Over: func() { over++ }}
	for i, part := range []string{"abcd", "efgh", "ijkl", "mnop"} {
		if n, err := io.WriteString(kept, part); n != len(part) || err != nil {
			t.Fatalf("writing %q: %d, %v", part, n, err)
		}
		if kept.Cut() != (i >= 2) {
			t.Errorf("after %q, cut is %v", part, kept.Cut())
		}
	}
	if kept.String() != "abcdefghij" || over != 1 {
		t.Errorf("kept %q, and said %d times that it is over", kept.String(), over)
	}
	// What fits to the last byte is not cut.
	exact := &Writer{Left: 4}
	io.WriteString(exact, "abcd")
	if exact.Cut() || exact.String() != "abcd" {
		t.Errorf("kept %q, cut %v", exact.String(), exact.Cut())
	}
}
