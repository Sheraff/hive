package config

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/rights"
)

// What an app asks of hive itself is in one file of its folder in the
// config, hive.conf, shaped like the .container file beside it: sections,
// "key = value" lines, and comments that start with "#".
//
//	[folders]
//	music = /home/ada/Music
//
//	[rights]
//	may = update
//
// [updates] sets automatic or owner-only release checks.
// [folders] names the folders of the machine's owner that the app shares,
// one per line (folders.go). [rights] has one line, "may": what the app may
// ask of hive's service, an automatic update check
// (socket.go). The file is optional, and so is each section. A right is
// taken away by removing its line. [backup] classifies the app's storage
// for "hive backup" (backup.go).

const (
	hiveConfName = "hive.conf"

	sectionFolders = "folders"
	sectionUpdates = "updates"
	sectionRights  = "rights"

	// The one line of [rights].
	mayKey = "may"
)

// hiveConf is what an app's hive.conf says.
type hiveConf struct {
	Policy  recovery.Policy
	Folders []Folder
	// May holds the actions of the line "may" under [rights]. A line has
	// at least one, so an app without a right has none.
	May []rights.Action
	// Backup holds the lines under [backup], by key. It is nil without
	// the section.
	Backup map[string]string
}

// HiveConfPath is where the app's hive.conf is in the config folder.
func (a App) HiveConfPath() string {
	return fmt.Sprintf("%s/%s/%s/%s", zonesDir, a.Zone, a.Name, hiveConfName)
}

// grantable lists the actions that a hive.conf may give, for a message.
func grantable() string {
	words := make([]string, len(rights.Grantable))
	for i, a := range rights.Grantable {
		words[i] = string(a)
	}
	return strings.Join(words, ", ")
}

// parseHiveConf reads a hive.conf. It returns what it refuses, each with
// its line: a line outside the recognized sections, a section or a setting that
// hive does not have, and what each section refuses in its own lines.
func parseHiveConf(content []byte) (conf hiveConf, problems []string) {
	problem := func(n int, format string, args ...any) {
		problems = append(problems, fmt.Sprintf("line %d: ", n)+fmt.Sprintf(format, args...))
	}
	seenSection := map[string]bool{}
	seenFolder := map[string]bool{}
	seenMay := false
	// section is "" before the first one, and "?" inside one that hive
	// does not have: its lines were refused with its name.
	section := ""
	for i, raw := range strings.Split(string(content), "\n") {
		n := i + 1
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			name := strings.TrimSuffix(strings.TrimPrefix(line, "["), "]")
			switch {
			case !strings.HasSuffix(line, "]") || (name != sectionFolders && name != sectionRights && name != sectionUpdates && name != sectionBackup):
				problem(n, "there is no section %s. The sections of a %s are [%s], [%s], [%s] and [%s].", line, hiveConfName, sectionFolders, sectionRights, sectionUpdates, sectionBackup)
				section = "?"
			case seenSection[name]:
				problem(n, "the section [%s] is there twice. Write its lines in one place.", name)
				section = "?"
			default:
				seenSection[name] = true
				section = name
				if name == sectionBackup {
					conf.Backup = map[string]string{}
				}
			}
			continue
		}
		switch section {
		case "":
			problem(n, "this line is in no section. A %s has its lines under [%s], [%s], [%s] or [%s].", hiveConfName, sectionFolders, sectionRights, sectionUpdates, sectionBackup)
		case sectionFolders:
			folder, wrong := parseFolder(line, seenFolder)
			if wrong != "" {
				problem(n, "%s", wrong)
				continue
			}
			conf.Folders = append(conf.Folders, folder)
		case sectionBackup:
			// The line is recorded in conf.Backup when it is right.
			if wrong := parseBackupLine(line, conf.Backup); wrong != "" {
				problem(n, "%s", wrong)
			}
		case sectionUpdates:
			key, value, ok := strings.Cut(line, "=")
			policy := recovery.Policy(strings.TrimSpace(value))
			if conf.Policy != "" || !ok || strings.TrimSpace(key) != "policy" || !policy.Valid() {
				problem(n, "[updates] takes one line, policy = automatic or policy = manual. Omit the section for an unmanaged image.")
				continue
			}
			conf.Policy = policy
		case sectionRights:
			key, value, found := strings.Cut(line, "=")
			key, value = strings.TrimSpace(key), strings.TrimSpace(value)
			switch {
			case !found:
				problem(n, "write what the app may ask of hive as \"%s = %s\".", mayKey, rights.Update)
			case key != mayKey:
				problem(n, "there is no setting %q under [%s]. Its one setting is %q.", key, sectionRights, mayKey)
			case seenMay:
				problem(n, "%q is set twice. Write may = update once.", mayKey)
			case value == "":
				seenMay = true
				problem(n, "%q names nothing. Write what the app may ask of hive after it (\"%s = %s\"), or remove the line: an app without it has no right on hive.", mayKey, mayKey, rights.Update)
			default:
				seenMay = true
				for _, word := range strings.Fields(value) {
					action := rights.Action(word)
					switch {
					case !slices.Contains(rights.Grantable, action):
						problem(n, "%q cannot be given to an app. What an app may ask of hive is: %s.", word, grantable())
					case slices.Contains(conf.May, action):
						problem(n, "%s is there twice.", word)
					default:
						conf.May = append(conf.May, action)
					}
				}
			}
		}
	}
	if seenSection[sectionUpdates] && conf.Policy == "" && len(problems) == 0 {
		problems = append(problems, "[updates] needs policy = automatic or policy = manual. Omit the section for an unmanaged image.")
	}
	return conf, problems
}
