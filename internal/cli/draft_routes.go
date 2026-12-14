package cli

import (
	"fmt"
	"strings"

	"github.com/Sheraff/hive/internal/config"
)

// A cue for a common incomplete draft, never a Caddy check. Only look at
// literal lines in the files already loaded. Don't follow imports or infer
// a site's policy from a hostname. Even a complete set of lines proves
// nothing about the directives Caddy will run.
func routeDraftHint(caddy []byte, app config.App) string {
	literal := func(data []byte, want string) bool {
		for line := range strings.Lines(string(data)) {
			text, _, _ := strings.Cut(line, "#")
			if strings.Join(strings.Fields(text), " ") == want {
				return true
			}
		}
		return false
	}
	for _, guard := range []string{"private", "hive_internal"} {
		if !literal(app.Proxy, "import "+guard) {
			continue
		}
		var missing []string
		if !literal(caddy, "("+guard+") {") {
			missing = append(missing, "the ("+guard+") snippet")
		}
		if !literal(caddy, "order abort first") {
			missing = append(missing, "order abort first")
		}
		if len(missing) == 0 {
			continue
		}
		check := "Check imports and allowed source addresses."
		if guard == "private" {
			check = "Check imports and matching wildcard TLS."
		}
		return fmt.Sprintf("%s uses import %s. No literal match for %s in the draft Caddyfile. %s See hive help routes.", app.ProxyPath(), guard, strings.Join(missing, " or "), check)
	}
	return ""
}

func draftRoutes(cfg *config.Config) string {
	for _, z := range cfg.Zones {
		for _, a := range z.Apps {
			if hint := routeDraftHint(cfg.Caddyfile, a); hint != "" {
				return hint
			}
		}
	}
	return ""
}
