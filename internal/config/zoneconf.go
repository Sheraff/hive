package config

import (
	"fmt"
	"strings"

	hivesettings "github.com/Sheraff/hive/internal/settings"
)

const zoneConfName = "zone.conf"

// zoneConf reads the owner's optional memory override. Without a memory
// line the zone inherits the host default. Keep the original bytes for
// BackupDigest, including an empty file.
func (l *loader) zoneConf(z *Zone, path string) {
	data, ok := l.readZoneFile(path)
	if !ok {
		return
	}
	z.zoneConf = data
	seen := false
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
		case !found:
			l.problem(where, "write a setting as \"name = value\", for example memory = 8G.")
		case key != "memory":
			l.problem(where, "there is no setting %q. The only setting in zone.conf is memory.", key)
		case seen:
			l.problem(where, "\"memory\" is set twice.")
		default:
			seen = true
			if _, wrong := hivesettings.ParseMemory(value); wrong != "" {
				l.problem(where, "memory: %s", wrong)
				continue
			}
			z.Memory = value
		}
	}
}
