package execute

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/proxy"
)

// The web proxy is Caddy. hive never starts, stops, restarts or enables it:
// it gives it files, and tells it to read them again when it runs.
//
// Caddy is asked three things here, each time as a program that ends:
// "caddy adapt" (how do you read these files?), "caddy validate" (would you
// run them?) and "caddy reload" (run them now). The first two work on a copy
// in a folder of their own and touch nothing of the machine's Caddy.

// writeSet writes a set as Caddy reads it installed: a Caddyfile, and next
// to it the folder sites/ with one file per app.
func writeSet(dir string, set proxy.Set) error {
	if err := os.MkdirAll(filepath.Join(dir, "sites"), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "Caddyfile"), set.Caddyfile, 0o600); err != nil {
		return err
	}
	for _, site := range set.Sites {
		if err := os.WriteFile(filepath.Join(dir, "sites", site.App+".caddy"), site.Content, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// askCaddy runs "caddy <verb>" on a copy of a set and returns what it
// printed. A set that Caddy does not accept is a *proxy.Refused.
//
// Caddy is given a home of its own, inside the copy's folder: to validate a
// site with a certificate of its own authority it creates that authority,
// which must not land in root's home, nor be the machine's.
func askCaddy(verb string, set proxy.Set) ([]byte, error) {
	dir, err := os.MkdirTemp("", "hive-caddy-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	files := filepath.Join(dir, "caddy")
	if err := writeSet(files, set); err != nil {
		return nil, err
	}
	home := filepath.Join(dir, "home")
	out, err := command{env: []string{"HOME=" + home, "XDG_DATA_HOME=" + home, "XDG_CONFIG_HOME=" + home}}.
		run(plan.Caddy, verb, "--config", filepath.Join(files, "Caddyfile"), "--adapter", "caddyfile")
	if err == nil {
		return []byte(out), nil
	}
	var f *failure
	if !errors.As(err, &f) {
		return nil, err
	}
	return nil, &proxy.Refused{Message: caddySaid(f.output, files+"/", set)}
}

// Adapt gives Caddy's own reading of a set, as JSON ("caddy adapt"). It
// changes nothing: hive's service uses it too, to show which app answers
// which hostname.
func Adapt(set proxy.Set) ([]byte, error) {
	return askCaddy("adapt", set)
}

// validateProxy lets Caddy load a set without running it ("caddy validate"):
// it finds more than "adapt" does, a certificate file that is missing for
// one.
func validateProxy(set proxy.Set) error {
	_, err := askCaddy("validate", set)
	return err
}

// caddySaid finds Caddy's own sentence in what it printed: one line of JSON
// per message, the last error among them. The folder of the copy is taken
// out of it, and an app's file is named as it is in the config folder.
func caddySaid(output, dir string, set proxy.Set) string {
	said := ""
	for line := range strings.Lines(output) {
		var entry struct {
			Level string `json:"level"`
			Msg   string `json:"msg"`
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Msg != "" {
			if entry.Level == "error" || entry.Level == "fatal" {
				said = entry.Msg
			}
		} else if rest, found := strings.CutPrefix(line, "Error: "); found {
			said = rest
		}
	}
	if said == "" {
		said = strings.TrimSpace(output)
	}
	// What the running Caddy answered to a reload is JSON inside the sentence.
	if _, answer, found := strings.Cut(said, "caddy responded with error: "); found {
		if i := strings.Index(answer, "{"); i >= 0 {
			var body struct {
				Error string `json:"error"`
			}
			if json.Unmarshal([]byte(strings.TrimSpace(answer[i:])), &body) == nil && body.Error != "" {
				said = body.Error
			}
		}
	}
	if dir != "" {
		said = strings.ReplaceAll(said, dir, "")
	}
	for _, site := range set.Sites {
		if site.Source != "" {
			said = strings.ReplaceAll(said, "sites/"+site.App+".caddy", site.Source)
		}
	}
	return strings.TrimSpace(said)
}

// reloadProxy tells the running Caddy to read its installed files again. It
// is what caddy.service does for "systemctl reload", run by hive itself so
// that Caddy's answer comes back with it. A reload keeps open pages and event
// streams; Caddy is never restarted.
func reloadProxy() error {
	home := "/nonexistent"
	_, err := command{env: []string{"HOME=" + home, "XDG_DATA_HOME=" + home, "XDG_CONFIG_HOME=" + home}}.
		run(plan.Caddy, "reload", "--config", plan.CaddyDir+"/Caddyfile", "--adapter", "caddyfile", "--force")
	if f, ok := errors.AsType[*failure](err); ok {
		return errors.New(caddySaid(f.output, "", proxy.Set{}))
	}
	return err
}

// installedSet reads the proxy's files as they are installed in dir. A
// machine that has none yet has an empty set.
func installedSet(dir string) (proxy.Set, error) {
	var set proxy.Set
	content, err := os.ReadFile(filepath.Join(dir, "Caddyfile"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return set, err
	}
	set.Caddyfile = content
	entries, err := os.ReadDir(filepath.Join(dir, "sites"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return set, err
	}
	for _, entry := range entries {
		app, isSite := strings.CutSuffix(entry.Name(), ".caddy")
		if !isSite || !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(dir, "sites", entry.Name())
		content, err := os.ReadFile(path)
		if err != nil {
			return set, err
		}
		set.Sites = append(set.Sites, proxy.File{App: app, Source: path, Content: content})
	}
	return set, nil
}

// checkProxy lets Caddy read the proxy's files of the plan before any is
// installed, and asks the DNS about the hostnames that are new. sites is
// Caddy's reading of the plan's files.
func checkProxy(d *plan.Desired, o Options, sites func(proxy.Set) (*proxy.Picture, error), resolve func(string) ([]string, error)) (Verdict, error) {
	var v Verdict
	if info, err := os.Stat(plan.Caddy); err != nil || info.Mode()&0o111 == 0 {
		v.Refusals = append(v.Refusals, fmt.Sprintf("This machine has no Caddy (%s): the proxy's files cannot be checked, and nothing would serve the sites. Install it from Caddy's own package repository first: https://caddyserver.com/docs/install", plan.Caddy))
		return v, nil
	}
	set := d.Proxy.Set()
	want, err := sites(set)
	if err != nil {
		return v, err
	}
	if len(want.Problems) > 0 {
		v.Refusals = append(v.Refusals, want.Problems...)
		return v, nil
	}
	if err := validateProxy(set); err != nil {
		var refused *proxy.Refused
		if !errors.As(err, &refused) {
			return v, err
		}
		v.Refusals = append(v.Refusals, "Caddy would not run the proxy's files: "+refused.Message)
		return v, nil
	}

	if o.Preview {
		return v, nil
	}

	// What is installed now says which hostnames are new. Files that Caddy
	// cannot read serve nothing.
	installed, err := installedSet(plan.CaddyDir)
	if err != nil {
		return v, err
	}
	have, err := proxy.Served(installed, Adapt)
	if err != nil {
		return v, err
	}
	problems, fresh := proxy.Hostnames(want, have, resolve)
	v.NewHostnames = fresh
	hostnameVerdict(&v, problems, o)
	return v, nil
}

// hostnameVerdict says what becomes of the hostnames whose DNS is not as it
// must be: reasons to refuse, or, when the owner said to go ahead, notes.
func hostnameVerdict(v *Verdict, problems []string, o Options) {
	for _, p := range problems {
		if o.NoDNSCheck {
			v.Notes = append(v.Notes, "proxy: given to Caddy all the same, as asked (--no-dns-check): "+p)
			continue
		}
		v.Refusals = append(v.Refusals, p+" Verify DNS separately before using --no-dns-check. Keep the same apply target.")
	}
}

// proxyFiles carries out a group of changes to the proxy's files as one.
// Real fills it with the machine's own; a test gives it a folder and stands
// in for Caddy.
type proxyFiles struct {
	// dir is where Caddy reads its files, and of where the changes say.
	dir, of, pending string
	// write puts a file in place in one step, with its owner and mode.
	write func(path string, content []byte, mode fs.FileMode, uid, gid int) error
	// own sets the owner of a folder.
	own func(path string, uid, gid int) error
	// validate asks Caddy whether it would run a set, and reload tells the
	// running Caddy to read the installed files.
	validate func(proxy.Set) error
	reload   func() error
}

// saved is one file as it was before the changes.
type saved struct {
	content  []byte
	mode     fs.FileMode
	uid, gid int
}

// at is where a path of a change is in the folder that is worked on.
func (p proxyFiles) at(path string) (string, error) {
	rest, inside := strings.CutPrefix(filepath.Clean(path), p.of)
	if !inside || (rest != "" && !strings.HasPrefix(rest, "/")) {
		return "", fmt.Errorf("%s is not one of the proxy's files", path)
	}
	return p.dir + rest, nil
}

// snapshot reads every file that Caddy reads, by its path in dir.
func (p proxyFiles) snapshot() (map[string]saved, error) {
	before := map[string]saved{}
	keep := func(path string) error {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		s := saved{content: content, mode: info.Mode().Perm()}
		if sys, ok := info.Sys().(*syscall.Stat_t); ok {
			s.uid, s.gid = int(sys.Uid), int(sys.Gid)
		}
		before[path] = s
		return nil
	}
	if err := keep(filepath.Join(p.dir, "Caddyfile")); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(p.dir, "sites"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return nil, err
	}
	for _, entry := range entries {
		if err := keep(filepath.Join(p.dir, "sites", entry.Name())); err != nil {
			return nil, err
		}
	}
	return before, nil
}

// set is the files of a snapshot as Caddy reads them.
func (p proxyFiles) set(files map[string]saved) proxy.Set {
	var set proxy.Set
	for path, file := range files {
		switch app, isSite := strings.CutSuffix(filepath.Base(path), ".caddy"); {
		case path == filepath.Join(p.dir, "Caddyfile"):
			set.Caddyfile = file.content
		case isSite:
			set.Sites = append(set.Sites, proxy.File{App: app, Source: p.of + "/sites/" + filepath.Base(path), Content: file.content})
		}
	}
	slices.SortFunc(set.Sites, func(a, b proxy.File) int { return cmp.Compare(a.App, b.App) })
	return set
}

// restore puts the files back as the snapshot has them: what was added is
// removed, what was changed or removed is written again.
func (p proxyFiles) restore(before map[string]saved) error {
	now, err := p.snapshot()
	if err != nil {
		return err
	}
	for path := range now {
		if _, was := before[path]; !was {
			if err := os.Remove(path); err != nil {
				return err
			}
		}
	}
	for path, file := range before {
		if is, there := now[path]; there && bytes.Equal(is.content, file.content) {
			continue
		}
		if err := p.write(path, file.content, file.mode, file.uid, file.gid); err != nil {
			return err
		}
	}
	return nil
}

// run carries the changes out.
//
// The files as they will be are first given to Caddy in a folder of their
// own: a set it would not run is not installed. Then the files are installed
// and, when the changes say so, the running Caddy is told to read them. A
// set can pass validation but fail at reload (a port is taken, for
// example). Restore the old files on error. If a reply was lost, Hive
// cannot tell which set is live, so keep the marker for a retry.
func (p proxyFiles) run(changes []diff.Change) error {
	before, err := p.snapshot()
	if err != nil {
		return err
	}
	after := map[string]saved{}
	maps.Copy(after, before)
	reload := false
	phase := ""
	for _, c := range changes {
		switch c.Kind {
		case diff.InstallFile:
			if phase == "" {
				phase = plan.CaddyInstalling
			}
			path, err := p.at(c.File.Path)
			if err != nil {
				return err
			}
			after[path] = saved{content: c.File.Content}
		case diff.Remove:
			// A batch may also install sites. Removals still have to
			// finish before the next apply can stop a container.
			phase = plan.CaddyRemoving
			path, err := p.at(c.Path)
			if err != nil {
				return err
			}
			delete(after, path)
		case diff.CreateDir, diff.SetOwnerMode:
		case diff.ReloadUnit:
			reload = true
		default:
			return fmt.Errorf("hive has no way to carry out a change of the kind %q for the proxy", c.Kind)
		}
	}
	if err := p.validate(p.set(after)); err != nil {
		if refused, ok := errors.AsType[*proxy.Refused](err); ok {
			return fmt.Errorf("Caddy would not run the proxy's files as this step leaves them: %s\nNothing was installed", refused.Message)
		}
		return err
	}

	// Mark the operation before any file can land. A reload-only retry
	// already has its marker. No restart, timestamp or admin API query can
	// prove which of two versions of an existing route Caddy accepted.
	if reload && phase != "" {
		if err := p.write(p.pending, []byte(phase), 0600, 0, 0); err != nil {
			return fmt.Errorf("cannot record a pending Caddy reload: %w", err)
		}
		dir, err := os.Open(filepath.Dir(p.pending))
		if err != nil {
			return err
		}
		err = dir.Sync()
		dir.Close()
		if err != nil {
			return err
		}
	}

	failed := func(err error, what string) error {
		if back := p.restore(before); back != nil {
			return fmt.Errorf("%s: %v\nAND THE PREVIOUS FILES COULD NOT BE PUT BACK: %v\n%s now holds files that Caddy does not run. Do not restart Caddy before they are corrected", what, err, back, p.of)
		}
		return fmt.Errorf("%s: %v\nThe previous files are back in %s. Verify the live routes and check the pending reload.", what, err, p.of)
	}
	for _, c := range changes {
		if err := p.do(c); err != nil {
			return failed(err, "the proxy's files could not be installed")
		}
	}
	if reload {
		if err := p.reload(); err != nil {
			return failed(err, "Caddy did not confirm the reload")
		}
		if err := os.Remove(p.pending); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("Caddy reloaded but could not clear %s: %w", p.pending, err)
		}
	}
	return nil
}

// do makes one change to the files.
func (p proxyFiles) do(c diff.Change) error {
	switch c.Kind {
	case diff.InstallFile:
		path, err := p.at(c.File.Path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return p.write(path, c.File.Content, c.File.Mode, c.File.UID, c.File.GID)
	case diff.CreateDir, diff.SetOwnerMode:
		path, err := p.at(c.Dir.Path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(path, 0o755); err != nil {
			return err
		}
		if err := p.own(path, c.Dir.UID, c.Dir.GID); err != nil {
			return err
		}
		return os.Chmod(path, c.Dir.Mode)
	case diff.Remove:
		path, err := p.at(c.Path)
		if err != nil {
			return err
		}
		// hive owns the folder of the apps' files, and nothing else there.
		if !strings.HasPrefix(path, filepath.Join(p.dir, "sites")+"/") {
			return fmt.Errorf("%s is not in a folder that hive owns, so it is not removed", c.Path)
		}
		return os.RemoveAll(path)
	}
	return nil
}

// Proxy carries out changes of the web proxy as one (see proxyFiles.run).
func (r Real) Proxy(changes []diff.Change) error {
	validate := validateProxy
	for _, ch := range changes {
		if pending := ch.PendingProxy; pending != nil {
			// A previous apply may have stopped part-way through a set.
			// In particular, re-check private routes on the intermediate
			// set used by a removal, even if the final set is valid.
			validate = func(set proxy.Set) error {
				set.Private = pending.Private
				got, err := proxy.Look(set, Adapt)
				if err != nil {
					return err
				}
				if len(got.Problems) > 0 {
					return &proxy.Refused{Message: strings.Join(got.Problems, "\n")}
				}
				return validateProxy(set)
			}
			break
		}
	}
	return proxyFiles{
		dir: plan.CaddyDir, of: plan.CaddyDir, pending: plan.CaddyPending,
		write:    writeFile,
		own:      os.Lchown,
		validate: validate,
		reload:   reloadProxy,
	}.run(changes)
}
