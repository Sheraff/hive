package backup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Sheraff/hive/internal/buildinfo"
)

const (
	// rootMarker marks a folder that Hive made into an output root.
	rootMarker = ".hive-backup-root"
	lockName   = ".lock"
)

// Prepare runs the plan's export jobs, one after another, each in a new
// private folder of a new generation under the output root. A plan without
// jobs (only files or disposable data) gives a generation of metadata only:
// the plan, in a checked manifest, and an empty data folder. It checks what
// they wrote, writes the manifest, calls recheck, and only then publishes
// the generation, by renames on the same file system, and points LATEST at
// it. Nothing that exists is overwritten or deleted: on any failure only
// the unpublished generation of this run is removed.
//
// Hooks run as the calling user, which must not be root, with /bin/sh. The
// caller (the CLI) checks that this user is Hive's owner.
func Prepare(ctx context.Context, p Plan, output string, recheck func() error) (Result, error) {
	switch {
	case os.Getuid() == 0 || os.Geteuid() == 0:
		return Result{}, errors.New("backup hooks never run as root: prepare a backup as Hive's owner")
	case recheck == nil:
		return Result{}, errors.New("no way to check the plan again before publishing")
	case len(p.Problems) > 0:
		return Result{}, fmt.Errorf("the plan has %d problem(s); resolve them first", len(p.Problems))
	case !hashForm.MatchString(p.ConfigSHA256):
		return Result{}, errors.New("the plan has no configuration digest")
	}
	if err := checkJobs(p); err != nil {
		return Result{}, err
	}
	for _, j := range p.Jobs {
		switch {
		case len(j.Prepare) == 0:
			return Result{}, fmt.Errorf("%s is empty", hookName(j, "backup.sh"))
		case digest(j.Prepare) != j.PrepareSHA256 || digest(j.Verify) != j.VerifySHA256:
			return Result{}, fmt.Errorf("the scripts of %s are not the ones the plan names", jobDir(j.Zone, j.App))
		}
	}
	info, err := buildinfo.Current()
	if err != nil {
		return Result{}, fmt.Errorf("cannot identify this Hive: %w", err)
	}
	root, unlock, err := openOutput(output)
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	stage, err := os.MkdirTemp(root, ".staging-")
	if err != nil {
		return Result{}, err
	}
	m, sum, err := build(ctx, p, stage, info)
	if err == nil {
		if err = recheck(); err != nil {
			err = fmt.Errorf("the plan changed before publication, nothing was published: %w", err)
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return Result{}, discard(stage, err)
	}
	gen, err := install(root, stage)
	if gen == "" {
		return Result{}, discard(stage, err)
	}
	// From here on the generation exists: say so, with its folder.
	r := result(gen, m, sum)
	if err != nil {
		return r, fmt.Errorf("%s is complete, but %s could not be synced to disk, so %s was not moved to it: %w", gen, root, LatestName, err)
	}
	if err := pointLatest(root, filepath.Base(gen)); err != nil {
		return r, fmt.Errorf("%s is complete, but %s may still name an older generation: %w", gen, LatestName, err)
	}
	return r, nil
}

// build runs the jobs into stage and writes its manifest and the
// manifest's checksum, which it returns.
func build(ctx context.Context, p Plan, stage string, info buildinfo.Info) (Manifest, string, error) {
	m := Manifest{Schema: Schema, Created: time.Now().UTC().Truncate(time.Second), Hive: info, ConfigSHA256: p.ConfigSHA256, Plan: p, Exports: []Export{}}
	if err := os.Mkdir(filepath.Join(stage, dataDir), 0o700); err != nil {
		return m, "", err
	}
	for _, j := range p.Jobs {
		rel := jobDir(j.Zone, j.App)
		dir := filepath.Join(stage, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
			return m, "", err
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			return m, "", err
		}
		if err := runHook(ctx, j, "backup.sh", j.Prepare, dir, prepareLimit); err != nil {
			return m, "", err
		}
		// Read-only while verify.sh and later jobs run, and as published.
		if err := lockDown(stage, rel, 0o500); err != nil {
			return m, "", fmt.Errorf("%s: %w", hookName(j, "backup.sh"), err)
		}
		verified := len(j.Verify) > 0
		if verified {
			if err := runHook(ctx, j, "verify.sh", j.Verify, dir, verifyLimit); err != nil {
				return m, "", err
			}
		}
		m.Exports = append(m.Exports, Export{Zone: j.Zone, App: j.App, Directory: jobDir(j.Zone, j.App), VerifyHook: verified})
	}
	dirs, files, err := walk(ctx, stage, true)
	if err != nil {
		return m, "", err
	}
	m.Directories, m.Files = dirs, files
	for i, e := range m.Exports {
		for _, f := range files {
			if len(f.Path) > len(e.Directory) && f.Path[:len(e.Directory)+1] == e.Directory+"/" {
				m.Exports[i].Files++
				m.Exports[i].Bytes += f.Size
			}
		}
		if m.Exports[i].Bytes == 0 {
			return m, "", fmt.Errorf("%s wrote nothing to %s", hookName(p.Jobs[i], "backup.sh"), e.Directory)
		}
	}
	if err := checkManifest(m); err != nil {
		return m, "", fmt.Errorf("the prepared backup is not consistent: %w", err)
	}
	data, err := json.MarshalIndent(m, "", "\t")
	if err != nil {
		return m, "", err
	}
	data = append(data, '\n')
	sum := digest(data)
	if err := writeSynced(filepath.Join(stage, ManifestName), data, 0o400); err != nil {
		return m, "", err
	}
	if err := writeSynced(filepath.Join(stage, ChecksumName), checksumLine(sum), 0o400); err != nil {
		return m, "", err
	}
	// What is published is what Verify reads back.
	back, backSum, err := readManifest(stage)
	if err == nil && backSum != sum {
		err = errors.New("the manifest changed while it was written")
	}
	if err == nil {
		err = matches(back, dirs, files)
	}
	if err == nil {
		err = checkTop(stage)
	}
	if err == nil {
		// The owner may delete a published generation as a whole.
		err = lockDown(stage, dataDir, 0o700)
	}
	if err == nil {
		err = syncDir(stage)
	}
	return m, sum, err
}

// lockDown gives every folder below stage/rel dirMode and makes every
// file read-only for others and for its owner. It works on open files that
// cannot be swapped for links, inside stage, and refuses anything that is
// not a folder or a regular file of the caller with a single link before it
// changes it: a hard link to a file elsewhere keeps its permissions.
func lockDown(stage, rel string, dirMode fs.FileMode) error {
	root, err := os.OpenRoot(stage)
	if err != nil {
		return err
	}
	defer root.Close()
	if info, err := root.Lstat(rel); err != nil {
		return err
	} else if !info.IsDir() {
		return fmt.Errorf("%s is a %s; an export is a folder", rel, kind(info.Mode().Type()))
	}
	uid := os.Getuid()
	return fs.WalkDir(root.FS(), rel, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if t := d.Type(); t != fs.ModeDir && t != 0 {
			return fmt.Errorf("%s is a %s; an export holds only folders and regular files", name, kind(t))
		}
		f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		switch {
		case !ok || int(st.Uid) != uid:
			return fmt.Errorf("%s belongs to another user", name)
		case info.IsDir():
			return f.Chmod(dirMode)
		case !info.Mode().IsRegular():
			return fmt.Errorf("%s is a %s; an export holds only folders and regular files", name, kind(info.Mode().Type()))
		case st.Nlink != 1:
			return fmt.Errorf("%s has %d hard links; an export holds only files of its own", name, st.Nlink)
		}
		return f.Chmod(info.Mode().Perm()&0o500 | 0o400)
	})
}

// openOutput makes or accepts the output root and locks it. A folder that
// exists must be the caller's own, private, and either empty or already a
// root: Hive never writes into a folder of other files.
func openOutput(output string) (string, func(), error) {
	if output == "" {
		return "", nil, errors.New("no output folder given")
	}
	root, err := filepath.Abs(output)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Lstat(root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(root, 0o700); err != nil {
			return "", nil, fmt.Errorf("cannot make output folder %s: %w", root, err)
		}
		if err := writeSynced(filepath.Join(root, rootMarker), []byte("hive backup root\n"), 0o600); err != nil {
			return "", nil, err
		}
	case err != nil:
		return "", nil, err
	case !info.IsDir():
		return "", nil, fmt.Errorf("output %s is not a folder", root)
	default:
		st, _ := info.Sys().(*syscall.Stat_t)
		// Group-writable is refused too: a user's primary group may be shared.
		if st == nil || int(st.Uid) != os.Geteuid() || info.Mode().Perm()&0o022 != 0 {
			return "", nil, fmt.Errorf("output %s must belong to you and be writable only by you", root)
		}
		if marker, err := os.Lstat(filepath.Join(root, rootMarker)); err != nil || !marker.Mode().IsRegular() {
			entries, err := os.ReadDir(root)
			if err != nil {
				return "", nil, err
			}
			if len(entries) > 0 {
				return "", nil, fmt.Errorf("output %s already holds other files; give a new or empty folder, or a Hive backup root", root)
			}
			if err := writeSynced(filepath.Join(root, rootMarker), []byte("hive backup root\n"), 0o600); err != nil {
				return "", nil, err
			}
		}
	}
	lock, err := os.OpenFile(filepath.Join(root, lockName), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return "", nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return "", nil, fmt.Errorf("another backup is being prepared in %s", root)
	}
	return root, func() { lock.Close() }, nil
}

// install gives the staged generation its final name, which no other
// folder can have: the name is reserved before the rename replaces it. It
// returns the generation once it exists, even when syncing it fails.
func install(root, stage string) (string, error) {
	var random [4]byte
	rand.Read(random[:])
	gen := filepath.Join(root, time.Now().UTC().Format("20060102T150405Z")+"-"+hex.EncodeToString(random[:]))
	if err := os.Mkdir(gen, 0o700); err != nil {
		return "", err
	}
	// A plain rename(2) replaces the empty folder; os.Rename refuses to.
	if err := syscall.Rename(stage, gen); err != nil {
		os.Remove(gen)
		return "", err
	}
	return gen, syncRoot(root)
}

// syncRoot flushes the output root's entries. Tests make it fail.
var syncRoot = syncDir

func pointLatest(root, name string) error {
	tmp, err := os.CreateTemp(root, ".latest-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(name + "\n")
	if err == nil {
		err = tmp.Sync()
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(root, LatestName))
	}
	if err == nil {
		err = syncRoot(root)
	}
	return err
}

func writeSynced(name string, data []byte, mode fs.FileMode) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// discard removes the unpublished generation of this run, and says so in
// the error when it could not.
func discard(stage string, cause error) error {
	filepath.WalkDir(stage, func(name string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			os.Chmod(name, 0o700)
		}
		return nil
	})
	if err := os.RemoveAll(stage); err != nil {
		return fmt.Errorf("%w (the unfinished %s could not be removed: %v)", cause, stage, err)
	}
	return cause
}
