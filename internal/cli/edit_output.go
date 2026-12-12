package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/Sheraff/hive/internal/look"
)

func printNewFiles(w io.Writer, folder string, files []draftFile) {
	fmt.Fprintf(w, "\nIn %s\n", folder)
	for _, f := range files {
		printAdditions(w, f.Path, nil, []byte(f.Content))
	}
}

// new and share only insert lines. Show zero-context hunks from the exact
// snapshots used by the writer. Existing lines can contain credentials.
func printAdditions(w io.Writer, path string, before, after []byte) {
	old := "a/" + path
	if before == nil {
		old = "/dev/null"
	}
	fmt.Fprintf(w, "\n%s\n%s\n", look.Heading(w, "--- "+old), look.Heading(w, "+++ b/"+path))

	// mergeShare can also terminate a missing final newline. Do not print
	// the old last line as a replacement just to illustrate that change.
	if len(before) > 0 && before[len(before)-1] != '\n' {
		fmt.Fprintln(w, "The existing final line also gets a newline. Only additions are shown.")
	}
	lines := func(data []byte) []string {
		if len(data) == 0 {
			return nil
		}
		return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	}
	a, b := lines(before), lines(after)
	var hunks strings.Builder
	i := 0
	for j := 0; j < len(b); {
		if i < len(a) && b[j] == a[i] {
			i++
			j++
			continue
		}
		start := j
		for j < len(b) && (i == len(a) || b[j] != a[i]) {
			j++
		}
		fmt.Fprintf(&hunks, "@@ -%d,0 +%d,%d @@\n", i, start+1, j-start)
		for _, line := range b[start:j] {
			fmt.Fprintln(&hunks, look.Addition(w, "+"+line))
		}
	}
	if i != len(a) {
		fmt.Fprintln(w, "This edit also changes existing lines. Review the file directly.")
		return
	}
	fmt.Fprint(w, hunks.String())
}
