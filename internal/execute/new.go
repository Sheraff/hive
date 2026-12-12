package execute

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/program"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/zone"
	"golang.org/x/sys/unix"
)

// InspectLocal runs only as the configured owner, in the same default store
// used by the service at import. Never pass through connection overrides or
// return the image environment, labels or arbitrary Podman diagnostics.
func InspectLocal(owner plan.Owner, source string) (string, error) {
	if !owner.Found || !validLocalOwner(owner.UID) || os.Geteuid() != owner.UID || !recovery.ValidLocalSource(source) {
		return "", errors.New("Run Hive as the configured owner to inspect a local build.")
	}
	how := program.How{Limit: 10 * time.Second, Env: []string{
		"HOME=" + owner.Home, "USER=" + owner.Name, "XDG_RUNTIME_DIR=/run/user/" + strconv.Itoa(owner.UID),
	}}
	out, err := program.Run(how, podman, "--remote=false", "image", "inspect",
		"--format", "{{.Id}} {{json .Config.ExposedPorts}}", source)
	if err != nil || out.Status != 0 {
		return "", fmt.Errorf("Could not inspect %s in the owner's local Podman store. Check the build and tag.", source)
	}
	return out.Stdout, nil
}

// LockApps serializes cooperating editors from before the app and port
// lookup to publication. Closing the returned descriptor releases the lock.
// Locking the zones directory leaves no lock file in the user's Git tree.
func LockApps(folder string) (*os.File, error) {
	path := filepath.Join(folder, "zones")
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return f, nil
}

const NewNetwork = "[Network]\n"

// AppSettings renders the same settings for preview and publication.
func AppSettings(app config.App) string {
	if app.Policy.Valid() {
		return "[updates]\npolicy = " + string(app.Policy) + "\n"
	}
	return ""
}

// WriteApp stages the complete app, including its zone if new. For the
// first bridge in an existing zone the marker must be published separately.
// Publish it first so an interruption leaves no app with a missing network.
// Readers seeing a marker with no members reject the incomplete config.
func WriteApp(folder string, app config.App, createNetwork bool) error {
	if !zone.ValidName(app.Zone) || !zone.ValidName(app.Name) {
		return fmt.Errorf("invalid zone or app name")
	}
	parent := filepath.Join(folder, "zones", app.Zone)
	target := filepath.Join(parent, app.Name)
	info, err := os.Lstat(parent)
	newZone := os.IsNotExist(err)
	switch {
	case newZone:
		target = parent
		parent = filepath.Dir(parent)
	case err != nil:
		return err
	case !info.IsDir():
		return fmt.Errorf("%s must be a directory, not a link", parent)
	}
	tmp, err := os.MkdirTemp(parent, ".new-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	dir := filepath.Join(tmp, app.Name)
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, app.Name+".container"), app.Container, 0644); err != nil {
		return err
	}
	if len(app.Proxy) > 0 {
		if err := os.WriteFile(filepath.Join(dir, "proxy.caddy"), app.Proxy, 0644); err != nil {
			return err
		}
	}
	if settings := AppSettings(app); settings != "" {
		if err := os.WriteFile(filepath.Join(dir, "hive.conf"), []byte(settings), 0644); err != nil {
			return err
		}
	}
	marker := filepath.Join(tmp, config.NetworkFile)
	if createNetwork {
		if err := os.WriteFile(marker, []byte(NewNetwork), 0644); err != nil {
			return err
		}
	}
	source := dir
	published := filepath.Join(parent, config.NetworkFile)
	if newZone {
		source = tmp
	} else if createNetwork {
		// Link a complete file without replacing an existing file or link.
		if err := os.Link(marker, published); err != nil {
			return err
		}
	}
	if err := unix.Renameat2(unix.AT_FDCWD, source, unix.AT_FDCWD, target, unix.RENAME_NOREPLACE); err != nil {
		if createNetwork && !newZone {
			if !removeNewMarker(marker, published) {
				return fmt.Errorf("create %s: %w. Check %s before retrying", target, err, published)
			}
		}
		return fmt.Errorf("create %s: %w", target, err)
	}
	return nil
}

// LockApps serializes Hive writers. Leave another editor's changes alone.
func removeNewMarker(staged, published string) bool {
	a, err := os.Lstat(staged)
	if err != nil {
		return false
	}
	b, err := os.Lstat(published)
	if err != nil || !os.SameFile(a, b) || b.Size() != int64(len(NewNetwork)) {
		return false
	}
	body, err := os.ReadFile(staged)
	return err == nil && string(body) == NewNetwork && os.Remove(published) == nil
}
