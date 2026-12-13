package look

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// overview consumes the rows built by list and status. Keep one line per
// app where possible, reserving the full values for --app and plain text.
// Return whether the caller should point out how to see the details.
func overview(w io.Writer, rows [][]string, list bool) bool {
	t, interactive := w.(Terminal)
	excess := func() int {
		n := 2 * (len(rows[0]) - 1)
		for _, width := range columnWidths(rows) {
			n += width
		}
		return n - t.Width
	}
	if !interactive || t.Width <= 0 || excess() <= 0 {
		Columns(w, rows)
		return false
	}

	// Each step acts on the whole column, and only if we still need space.
	reduce := func(name string, shorten func(string) string) {
		i := slices.Index(rows[0], name)
		if i < 0 || excess() <= 0 {
			return
		}
		for j, row := range rows {
			if shorten == nil {
				rows[j] = slices.Delete(row, i, i+1)
			} else if j > 0 {
				row[i] = shorten(row[i])
			}
		}
	}
	room := func(name string) int {
		return columnWidths(rows)[slices.Index(rows[0], name)] - excess()
	}
	if list {
		reduce("IMAGE", shortReference)
		reduce("HOSTNAME", shortHosts)
	} else {
		// If dropping the network alone suffices, keep all the hostnames.
		if i := slices.Index(rows[0], "NETWORK"); i >= 0 && columnWidths(rows)[i]+2 >= excess() {
			reduce("NETWORK", nil)
		}
		reduce("HOSTNAME", nil)
	}
	reduce("PORT", portRanges)
	reduce("NETWORK", nil)
	// On narrow lists keep the tag or digest and its separator intact.
	if n := room("IMAGE"); list && n >= textWidth("…@sha256:12345678…") {
		reduce("IMAGE", func(s string) string {
			runes := []rune(s)
			if len(runes) <= n {
				return s
			}
			return "…" + string(runes[len(runes)-n+1:])
		})
	} else if !list && n >= 9 {
		reduce("IMAGE", func(s string) string { return clipped(s, n) })
	}
	reduce("IMAGE", nil)
	if list {
		n := room("HOSTNAME")
		reduce("HOSTNAME", func(host string) string {
			// Keep the private label and +N suffix. On a mixed row leave
			// both names visible, even when only their prefixes fit.
			names, suffix, _ := strings.Cut(host, " ")
			if suffix != "" {
				suffix = " " + suffix
			}
			free := n - textWidth(suffix)
			if a, b, mixed := strings.Cut(names, ","); mixed {
				a = clipped(a, free-2)
				return a + "," + clipped(b, free-textWidth(a)-1) + suffix
			}
			return clipped(names, free) + suffix
		})
	} else {
		for _, name := range []string{"MEMORY", "CPU", "RESTARTS", "UPTIME"} {
			reduce(name, nil)
		}
	}
	n := room("PORT")
	reduce("PORT", func(cell string) string {
		if local, open, ok := strings.Cut(cell, "open:"); ok {
			if local != "" {
				local = clipped(strings.TrimSpace(local), n-12) + " "
			}
			return local + "open:" + clipped(open, n-5-textWidth(local))
		}
		return clipped(cell, n)
	})
	Columns(w, rows)
	return true
}

func clipped(s string, n int) string {
	n = max(1, n)
	if textWidth(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// Keep a digest pin (@sha256:) distinct from a local tag (:sha256-).
func shortReference(image string) string {
	for _, marker := range []string{"@sha256:", ":sha256-"} {
		if prefix, tail, ok := strings.Cut(image, marker); ok && len(tail) == 64 {
			return prefix + marker + clipped(tail, 9)
		}
	}
	return image
}

// Keep a representative of each kind, so a private alias never hides an
// unmarked hostname. Prefer shorter names when there are several.
func shortHosts(hosts string) string {
	names := strings.Split(hosts, ",")
	var plain, private string
	for _, name := range names {
		best := &plain
		if strings.HasSuffix(name, " (private)") {
			best = &private
		}
		if *best == "" || len(name) < len(*best) {
			*best = name
		}
	}
	visible := strings.Trim(plain+","+private, ",")
	if extra := len(names) - strings.Count(visible, ",") - 1; extra > 0 {
		return fmt.Sprintf("%s +%d", visible, extra)
	}
	return visible
}

// Only combine consecutive ports on the same side of the open: marker.
func portRanges(cell string) string {
	groups := strings.Fields(cell)
	for i, group := range groups {
		ports := strings.Split(strings.TrimPrefix(group, "open:"), ",")
		if len(ports) < 3 {
			continue
		}
		first, _ := strconv.Atoi(ports[0])
		n := 1
		for n < len(ports) && ports[n] == strconv.Itoa(first+n) {
			n++
		}
		if n == len(ports) {
			groups[i] = strings.SplitN(group, ",", 2)[0] + "-" + ports[n-1]
		}
	}
	return strings.Join(groups, " ")
}
