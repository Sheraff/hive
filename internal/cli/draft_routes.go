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
func privateDraftHint(caddy []byte, app config.App) string {
	literal := func(data []byte, want string) bool {
		for line := range strings.Lines(string(data)) {
			text, _, _ := strings.Cut(line, "#")
			if strings.Join(strings.Fields(text), " ") == want {
				return true
			}
		}
		return false
	}
	if !literal(app.Proxy, "import private") {
		return ""
	}
	var missing []string
	if !literal(caddy, "(private) {") {
		missing = append(missing, "the (private) snippet")
	}
	if !literal(caddy, "order abort first") {
		missing = append(missing, "order abort first")
	}
	if len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf("%s uses import private. No literal match for %s in the draft Caddyfile. Check imports and matching wildcard TLS. See hive help routes.", app.ProxyPath(), strings.Join(missing, " or "))
}

func draftRoutes(cfg *config.Config) string {
	for _, z := range cfg.Zones {
		for _, a := range z.Apps {
			if hint := privateDraftHint(cfg.Caddyfile, a); hint != "" {
				return hint
			}
		}
	}
	return ""
}
