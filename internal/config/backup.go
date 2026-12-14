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

// Backup policy is opt-in and declarative. An app's hive.conf may classify
// its storage under [backup], one line per mount:
//
//	[backup]
//	web-data = files              # a named volume, by its exact name
//	folder:music = files          # a shared folder of [folders]
//	bind:/srv/cache = disposable  # a plain bind, by its target in the container
//	db-data = script              # exported by backup.sh
//
// "files" leaves the data to the owner's external backup system, which
// captures the original path. "script" says that an export made by
// backup.sh covers it. "disposable" omits it on purpose.
//
// A zone may hold backup.conf, which acknowledges named volumes that no app
// of the zone mounts any more but that the zone keeps on purpose:
//
//	[retained]
//	old-data = files
//
// backup.sh and verify.sh, next to an app's files or a zone's, are the
// export and its optional check. Hive only reads them as bytes: it never
// installs them in a zone, and neither Load nor the service runs them.
//
// Load checks what can be said from the files alone. Whether every mount is
// classified, whether a key matches a mount, and whether the scripts agree
// are questions for the backup plan, so an app without a policy, or with a
// stale one, stays deployable.

const (
	sectionBackup   = "backup"
	sectionRetained = "retained"

	backupConfName = "backup.conf"
	// The export, run by the owner's "hive backup prepare", never by hive's
	// service.
	backupScriptName = "backup.sh"
	// The optional check of an export, run right after backup.sh.
	verifyScriptName = "verify.sh"

	// The most bytes hive reads of a backup.conf or a script: far more
	// than either needs, and little enough to hold in memory.
	maxBackupFile = 1 << 20
)

// The classes of a [backup] or [retained] line.
const (
	BackupFiles      = "files"
	BackupScript     = "script"
	BackupDisposable = "disposable"
)

// The prefixes of the [backup] keys that are not a named volume's name.
const (
	BackupFolderPrefix = "folder:"
	BackupBindPrefix   = "bind:"
)

// BackupHooks are a folder's backup.sh and verify.sh, byte for byte. Each
// is nil when the file is absent. They are never written out as JSON: a
// plan records their hashes instead.
type BackupHooks struct {
	Prepare []byte `json:"-"`
	Verify  []byte `json:"-"`
}

// BackupConfPath is where the zone's backup.conf is in the config folder.
func (z Zone) BackupConfPath() string {
	return zonesDir + "/" + z.Name + "/" + backupConfName
}

// BackupScriptPath and VerifyScriptPath are where a zone's hooks are.
func (z Zone) BackupScriptPath() string { return zonesDir + "/" + z.Name + "/" + backupScriptName }
func (z Zone) VerifyScriptPath() string { return zonesDir + "/" + z.Name + "/" + verifyScriptName }

// BackupScriptPath and VerifyScriptPath are where an app's hooks are.
func (a App) BackupScriptPath() string {
	return fmt.Sprintf("%s/%s/%s/%s", zonesDir, a.Zone, a.Name, backupScriptName)
}
func (a App) VerifyScriptPath() string {
	return fmt.Sprintf("%s/%s/%s/%s", zonesDir, a.Zone, a.Name, verifyScriptName)
}

// parseBackupLine reads one line under [backup], "key = class", into
// policy, which holds the lines before it. It returns what it refuses, or
// "".
func parseBackupLine(line string, policy map[string]string) string {
	key, class, found := strings.Cut(line, "=")
	key, class = strings.TrimSpace(key), strings.TrimSpace(class)
	switch {
	case !found || key == "" || class == "":
		return fmt.Sprintf("write a backup policy as \"name = %s\", \"%sname = %s\" or \"%s/path/in/the/container = %s\", one per line.",
			BackupFiles, BackupFolderPrefix, BackupScript, BackupBindPrefix, BackupDisposable)
	case class != BackupFiles && class != BackupScript && class != BackupDisposable:
		return fmt.Sprintf("%q is no backup policy. Write %s (the external backup captures the original path), %s (%s exports it) or %s (left out on purpose).",
			class, BackupFiles, BackupScript, backupScriptName, BackupDisposable)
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
// "volume = files" or "volume = disposable" lines.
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
				problem(n, "write a retained volume as \"name = %s\" or \"name = %s\", one per line.", BackupFiles, BackupDisposable)
			case !volumeNameForm.MatchString(name):
				problem(n, "%q cannot be a named volume's name. Write the volume's exact name.", name)
			case class != BackupFiles && class != BackupDisposable:
				problem(n, "%q: a retained volume is %s (the external backup captures it) or %s (left out on purpose). No app exports it.", class, BackupFiles, BackupDisposable)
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

// hook reads a backup.sh or a verify.sh as bytes. It is not run.
func (l *loader) hook(path string) []byte {
	data, ok := l.readBounded(path)
	if !ok {
		return nil
	}
	return append([]byte{}, data...)
}

// readBounded is readPlain for the backup files: a plain file of at most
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
		// The owner runs the scripts: not everyone may change them.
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
// app's files, the backup scripts included. Two configs with the same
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
		add(dir+backupScriptName, z.Hooks.Prepare)
		add(dir+verifyScriptName, z.Hooks.Verify)
		for _, a := range z.Apps {
			add(a.ContainerPath(), a.Container)
			add(a.ProxyPath(), a.Proxy)
			add(a.HiveConfPath(), a.hiveConf)
			add(a.BackupScriptPath(), a.Hooks.Prepare)
			add(a.VerifyScriptPath(), a.Hooks.Verify)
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
