package config

import (
	"fmt"
	"strings"

	hivesettings "github.com/Sheraff/hive/internal/settings"
)

const zoneConfName = "zone.conf"

// zoneConf reads the optional settings for one zone.
func (l *loader) zoneConf(z *Zone, path string) {
	data, ok := l.readZoneFile(path)
	if !ok {
		return
	}
	seen := map[string]bool{}
	for i, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		where := fmt.Sprintf("%s, line %d", path, i+1)
		key, value, found := strings.Cut(line, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		switch {
		case strings.HasPrefix(line, "["):
			l.problem(where, "zone.conf has no sections. Write memory = 8G on its own line.")
			continue
		case !found:
			l.problem(where, "write a setting as \"name = value\", for example memory = 8G.")
			continue
		case seen[key]:
			l.problem(where, "%q is set twice.", key)
			continue
		}
		seen[key] = true
		switch key {
		case "memory":
			if _, wrong := hivesettings.ParseMemory(value); wrong != "" {
				l.problem(where, "memory: %s", wrong)
				continue
			}
			z.Memory = value
		case "shell":
			if value != "root-only" {
				l.problem(where, "write shell = root-only or omit the shell setting.")
				continue
			}
			z.RootOnlyShell = true
		default:
			l.problem(where, "there is no setting %q. The settings in zone.conf are memory and shell.", key)
		}
	}
}
