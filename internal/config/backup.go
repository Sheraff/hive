package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strconv"
	"strings"

	"github.com/Sheraff/hive/internal/zone"
)

// Backup policy is declarative, and an ordinary app needs none: every
// named volume of an app is backed up cold by default. An app's hive.conf
// may classify its storage under [backup], one line per mount:
//
//	[backup]
//	media = files                 # a named volume, by its exact name
//	folder:vault = cold           # a shared folder of [folders]
//	bind:/srv/cache = disposable  # a plain bind mount, by its target
//
// "cold" copies the data while every app of the zone is stopped. "files"
// archives a named volume while its app runs, and leaves a shared folder or
// bind mount to the owner's external backup system, which captures the
// original path: never use it for a live database. "disposable" leaves the
// data out on purpose: a restore starts it empty. A shared folder needs a
// line; a bind mount is files or disposable.
//
// A zone may hold backup.conf, which acknowledges named volumes that no app
// of the zone mounts any more but that the zone keeps on purpose:
//
//	[retained]
//	old-data = cold
//
// Hive runs no backup scripts: a backup.sh or verify.sh is refused.
//
// Load checks what can be said from the files alone. Whether every mount is
// classified and whether a key matches a mount are questions for the backup
// plan, so an app with a stale policy stays deployable.

const (
	sectionBackup   = "backup"
	sectionRetained = "retained"

	backupConfName = "backup.conf"
	// The former export scripts, which Hive refuses now.
	backupScriptName = "backup.sh"
	verifyScriptName = "verify.sh"

	// The most bytes hive reads of a backup.conf: far more than it needs,
	// and little enough to hold in memory.
	maxBackupFile = 1 << 20
)

// The classes of a [backup] or [retained] line.
const (
	BackupCold       = "cold"
	BackupFiles      = "files"
	BackupDisposable = "disposable"
)

// The prefixes of the [backup] keys that are not a named volume's name.
const (
	BackupFolderPrefix = "folder:"
	BackupBindPrefix   = "bind:"
)

// BackupConfPath is where the zone's backup.conf is in the config folder.
func (z Zone) BackupConfPath() string {
	return zonesDir + "/" + z.Name + "/" + backupConfName
}

// noScripts is what Load says of a leftover backup.sh or verify.sh.
const noScripts = "Hive runs no backup scripts: named volumes are copied cold by default, and [backup] in an app's hive.conf classifies the rest. Remove this file."

// parseBackupLine reads one line under [backup], "key = class", into
// policy, which holds the lines before it. It returns what it refuses, or
// "".
func parseBackupLine(line string, policy map[string]string) string {
	key, class, found := strings.Cut(line, "=")
	key, class = strings.TrimSpace(key), strings.TrimSpace(class)
	switch {
	case !found || key == "" || class == "":
		return fmt.Sprintf("write a backup policy as \"name = %s\", \"%sname = %s\" or \"%s/path/in/the/container = %s\", one per line.",
			BackupFiles, BackupFolderPrefix, BackupCold, BackupBindPrefix, BackupDisposable)
	case class == "script":
		return fmt.Sprintf("%q: Hive runs no backup scripts. Write %s (copied while the zone is stopped, the default of a named volume), %s or %s.",
			class, BackupCold, BackupFiles, BackupDisposable)
	case class != BackupCold && class != BackupFiles && class != BackupDisposable:
		return fmt.Sprintf("%q is no backup policy. Write %s (copied while the zone is stopped), %s (archived while the app runs, or for a host path captured by the external backup) or %s (left out on purpose).",
			class, BackupCold, BackupFiles, BackupDisposable)
	case class == BackupCold && strings.HasPrefix(key, BackupBindPrefix):
		return fmt.Sprintf("%s = %s: Hive does not copy a bind mount itself. Write %s (the external backup captures the host path) or %s, or use a named volume.",
			key, class, BackupFiles, BackupDisposable)
	}
	if wrong := backupKeyProblem(key); wrong != "" {
		return wrong
	}
	if _, twice := policy[key]; twice {
		return fmt.Sprintf("%s is there twice. Give each mount one policy.", key)
	}
	policy[key] = class
	return ""
}

// backupKeyProblem returns what hive refuses in the key of a [backup] line,
// or "".
func backupKeyProblem(key string) string {
	switch {
	case strings.HasPrefix(key, BackupFolderPrefix):
		if name := strings.TrimPrefix(key, BackupFolderPrefix); !zone.ValidName(name) {
			return fmt.Sprintf("%q: write a shared folder as %sNAME, with the name it has under [%s].", key, BackupFolderPrefix, sectionFolders)
		}
	case strings.HasPrefix(key, BackupBindPrefix):
		target := strings.TrimPrefix(key, BackupBindPrefix)
		if !cleanAbsolute(target) {
			return fmt.Sprintf("%q: write a bind mount as %s/path/in/the/container: its full target, as the Volume= line writes it, without \"..\", \".\", \"//\" or a final \"/\".", key, BackupBindPrefix)
		}
	case !volumeNameForm.MatchString(key):
		return fmt.Sprintf("%q: a named volume is written by its exact name, a shared folder as %sNAME and a bind mount as %s/path/in/the/container.", key, BackupFolderPrefix, BackupBindPrefix)
	}
	return ""
}

// cleanAbsolute reports whether p is a full path written in one way only.
func cleanAbsolute(p string) bool {
	for _, r := range p {
		if r < 0x20 || r == 0x7f || r == '\\' || r == ':' {
			return false
		}
	}
	return strings.HasPrefix(p, "/") && p != "/" && path.Clean(p) == p
}

// parseBackupConf reads a zone's backup.conf: one section, [retained], of
// "volume = cold" or "volume = disposable" lines.
func parseBackupConf(content []byte) (retained map[string]string, problems []string) {
	problem := func(n int, format string, args ...any) {
		problems = append(problems, fmt.Sprintf("line %d: ", n)+fmt.Sprintf(format, args...))
	}
	section := ""
	for i, raw := range strings.Split(string(content), "\n") {
		n := i + 1
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			switch {
			case line != "["+sectionRetained+"]":
				problem(n, "there is no section %s. The one section of a %s is [%s].", line, backupConfName, sectionRetained)
				section = "?"
			case retained != nil:
				problem(n, "the section [%s] is there twice. Write its lines in one place.", sectionRetained)
				section = "?"
			default:
				retained = map[string]string{}
				section = sectionRetained
			}
			continue
		}
		switch section {
		case "":
			problem(n, "this line is in no section. A %s has its lines under [%s].", backupConfName, sectionRetained)
		case sectionRetained:
			name, class, found := strings.Cut(line, "=")
			name, class = strings.TrimSpace(name), strings.TrimSpace(class)
			switch {
			case !found || name == "" || class == "":
				problem(n, "write a retained volume as \"name = %s\" or \"name = %s\", one per line.", BackupCold, BackupDisposable)
			case !volumeNameForm.MatchString(name):
				problem(n, "%q cannot be a named volume's name. Write the volume's exact name.", name)
			case class != BackupCold && class != BackupDisposable:
				problem(n, "%q: a retained volume is %s (kept: Hive copies it, no app uses it) or %s (left out on purpose).", class, BackupCold, BackupDisposable)
			case retained[name] != "":
				problem(n, "%s is there twice. Give each volume one line.", name)
			default:
				retained[name] = class
			}
		}
	}
	return retained, problems
}

// backupConf reads a zone's backup.conf into z.
func (l *loader) backupConf(z *Zone, path string) {
	data, ok := l.readBounded(path)
	if !ok {
		return
	}
	z.backupConf = append([]byte{}, data...)
	retained, problems := parseBackupConf(data)
	for _, p := range problems {
		l.problems = append(l.problems, path+", "+p)
	}
	z.Retained = retained
}

// readBounded is readPlain for backup.conf: a plain file of at most
// maxBackupFile bytes that not every user may change.
func (l *loader) readBounded(path string) ([]byte, bool) {
	info, err := fs.Lstat(l.fsys, path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		l.problem(path, "this file is missing.")
		return nil, false
	case err != nil:
		l.problem(path, "cannot be read: %v", err)
		return nil, false
	case !info.Mode().IsRegular():
		l.problem(path, "this must be a plain file, not a folder or a link.")
		return nil, false
	case info.Mode().Perm()&0o002 != 0:
		// It decides what the owner's backups keep: not everyone may
		// change it.
		l.problem(path, "every user of the machine may write to this file. Run chmod o-w on it.")
		return nil, false
	case info.Size() > maxBackupFile:
		l.problem(path, "this file is larger than %d bytes. Keep it short: hive reads it whole.", maxBackupFile)
		return nil, false
	}
	f, err := l.fsys.Open(path)
	if err != nil {
		l.problem(path, "cannot be read: %v", err)
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBackupFile+1))
	switch {
	case err != nil:
		l.problem(path, "cannot be read: %v", err)
		return nil, false
	case len(data) > maxBackupFile:
		l.problem(path, "this file is larger than %d bytes. Keep it short: hive reads it whole.", maxBackupFile)
		return nil, false
	}
	return data, true
}

// BackupDigest is the lowercase hex SHA-256 of every file of the config
// folder that hive reads, with its path: the Caddyfile, and each zone's and
// app's files. Two configs with the same
// digest have the same files byte for byte. Secret files are not in the
// config folder and are not part of it.
func (c *Config) BackupDigest() string {
	h := sha256.New()
	io.WriteString(h, "hive config digest v1\x00")
	add := func(path string, data []byte) {
		// A file that is absent adds nothing; an empty one adds its path.
		if data == nil {
			return
		}
		io.WriteString(h, path+"\x00"+strconv.Itoa(len(data))+"\x00")
		h.Write(data)
	}
	add(caddyfileName, c.Caddyfile)
	for _, z := range c.Zones {
		dir := zonesDir + "/" + z.Name + "/"
		add(dir+NetworkFile, z.Network)
		add(dir+backupConfName, z.backupConf)
		for _, a := range z.Apps {
			add(a.ContainerPath(), a.Container)
			add(a.ProxyPath(), a.Proxy)
			add(a.HiveConfPath(), a.hiveConf)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ContainerUser returns the User= and Group= of the app's [Container]
// section as written, for a restore checklist. ok is false when a
// PodmanArgs= option or a continued line could set them otherwise: then
// nothing is known, and callers must not guess one.
func (a App) ContainerUser() (user, group string, ok bool) {
	if strings.Contains(string(a.Container), "\\\n") || strings.Contains(string(a.Container), "\\\r\n") {
		return "", "", false
	}
	for _, s := range settings(a.Container) {
		if s.Section != "[Container]" {
			continue
		}
		switch s.Key {
		case "User":
			user = s.Value
		case "Group":
			group = s.Value
		case "PodmanArgs":
			if option(s.Value, "--user", "-u", "--group-entry", "--passwd-entry") != "" {
				return "", "", false
			}
		}
	}
	return user, group, true
}
