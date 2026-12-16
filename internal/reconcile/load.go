// Package reconcile plans and applies changes to a host. The service and
// the direct, local commands share these operations. There is no command
// line parser, HTTP client or socket selection in this package.
package reconcile

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/settings"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/zone"
)

// Exit statuses.
const (
	exitDone    = 0
	exitRefused = 1
	exitUsage   = 2
)

// Env supplies the host and the caller's output streams.
type Env struct {
	Stdout, Stderr           io.Writer
	Stdin                    io.Reader
	SettingsPath, ResolvConf string
	State                    state.Reader
	Machine                  execute.Machine
	Root                     bool
	VolumeAbsent             func(zone string, uid int, names []string) error
	Checks                   func(fresh []string, compared *diff.Result) (look.Report, error)
}

// Request describes an apply. Config is valid only for a preview.
type Request struct {
	Config, Scope                     string
	NewVolumes                        []string
	DryRun, NoDNSCheck, JSON, Refresh bool
	changes                           bool
	// Recovery checks the exact configuration Apply will use, even if
	// the owner edits a file after the release preflight.
	RecoveryConfigSHA256 string
}

// SettingsFile is the settings file as a command found it. A command reads it once
// (ReadSettings), so that everything it works out is from one content.
type SettingsFile struct {
	settings.Settings
	// problems is what is wrong with the content, and err why there is no
	// content: fs.ErrNotExist on a machine where hive is not set up. With
	// either, the settings are empty.
	Problems []string
	Err      error
}

func ReadSettings(env Env) SettingsFile {
	content, err := os.ReadFile(env.SettingsPath)
	if err != nil {
		return SettingsFile{Err: err}
	}
	s, problems := settings.Parse(env.SettingsPath, content)
	return SettingsFile{Settings: s, Problems: problems}
}

func (env Env) problem(format string, args ...any) {
	fmt.Fprintln(env.Stderr, look.Bad(env.Stderr, fmt.Sprintf(format, args...)))
}

// Broken says what is wrong with a settings file, if anything is.
func (f SettingsFile) Broken(env Env) bool {
	switch {
	case f.Err != nil:
		env.problem("%s cannot be read: %v", env.SettingsPath, f.Err)
	case len(f.Problems) > 0:
		List(env.Stderr, "The settings of hive have", "problem", f.Problems)
	default:
		return false
	}
	return true
}

// configFolder finds the config folder: the one given on the command line,
// or the one the settings file names.
func configFolder(env Env, o Request, set SettingsFile) (string, bool) {
	if o.Config != "" {
		folder, err := filepath.Abs(o.Config)
		if err != nil {
			env.problem("--config %s: %v", o.Config, err)
			return "", false
		}
		return folder, true
	}
	if errors.Is(set.Err, fs.ErrNotExist) {
		// What changes the machine takes no --config (mayChange).
		env.problem("hive does not know where the config folder is: %s is missing.", env.SettingsPath)
		if t, ok := env.Stderr.(look.Terminal); ok {
			if !o.changes {
				fmt.Fprintln(t, look.Prose(t, "Use --config DIR to name the configuration folder for this command.", 0))
			}
			look.PrintSuggestions(t, []look.Suggestion{{
				Purpose: "Review how to set up Hive and choose the installed configuration folder.",
				Command: "hive setup --help",
			}})
			return "", false
		}
		advice := "Name the folder with --config <folder>, or set hive up on this machine, which writes that file:"
		if o.changes {
			advice = "This command changes the machine, and only from the folder that file names. hive is not set up on this machine until the file is written, and \"hive setup\" writes it:"
		}
		fmt.Fprintln(env.Stderr, advice)
		fmt.Fprintln(env.Stderr, "    sudo hive setup --owner <your user name> --config <config folder>")
		return "", false
	}
	if set.Broken(env) {
		return "", false
	}
	return set.Config, true
}

// Model is what is worked out from the config and the list of users, the
// same for every command.
type Model struct {
	Folder  string
	Config  *config.Config
	IDs     map[string]int
	Created map[string]bool // the users that exist on the machine
	Desired *plan.Desired
	Extra   string // a zone that was asked about and has no folder
	// notes are things to know about the settings, for "hive apply".
	notes []string
}

// loadConfig finds the config folder and reads it. On a problem it prints it
// and returns false.
func loadConfig(env Env, o Request, set SettingsFile) (*Model, bool) {
	folder, ok := configFolder(env, o, set)
	if !ok {
		return nil, false
	}
	if info, err := os.Stat(folder); err != nil || !info.IsDir() {
		advice := "Name another with --config <folder>, or correct " + env.SettingsPath + "."
		if o.changes {
			advice = "Correct " + env.SettingsPath + "."
		}
		env.problem("The config folder %s does not exist or is not a folder.", folder)
		fmt.Fprintln(env.Stderr, advice)
		return nil, false
	}
	m := &Model{Folder: folder, Created: map[string]bool{}}
	var problems []string
	if m.Config, problems = config.Load(os.DirFS(folder)); len(problems) > 0 {
		configProblems(env, folder, problems)
		return nil, false
	}
	return m, true
}

// load reads the config folder and works out the desired state. asked, when
// not empty, is a zone to give an ID to even if it has no folder yet. dns
// names the DNS servers that zones may ask and memory is what a zone may
// take (zoneSettings); the port map does not depend on them and gives none.
// The private suffixes come from the settings, when
// there are settings. On a problem it prints it and returns false.
//
// The apps of the config may share the folders of the owner that the
// settings name. Where hive is not set up there is no owner, and a config
// that shares a folder is refused when it is compared with the machine.
func load(env Env, o Request, set SettingsFile, asked string, dns []netip.Addr, memory string) (*Model, bool) {
	m, ok := loadConfig(env, o, set)
	if !ok {
		return nil, false
	}
	users, err := env.State.Users()
	if err != nil {
		return nil, unreadable(env, err)
	}
	groups, err := env.State.Groups()
	if err != nil {
		return nil, unreadable(env, err)
	}
	for _, u := range users {
		m.Created[u.Name] = true
	}
	var problems []string
	if m.IDs, m.Desired, problems = Desired(m.Config, m.Folder, users, groups, dns, memory, set.Private, set.Owner); len(problems) > 0 {
		configProblems(env, m.Folder, problems)
		return nil, false
	}
	if asked != "" && !HasZone(m.Config, asked) {
		return m, addZone(env, m, asked, users, groups)
	}
	return m, true
}

// loadForApply is load for "hive apply" and its dry run: the firewall table
// is written from the DNS servers that the settings name, and the settings
// of each zone from the memory that they give a zone.
func loadForApply(env Env, o Request) (*Model, bool) {
	set := ReadSettings(env)
	dns, memory, notes, ok := zoneSettings(env, o, set)
	if !ok {
		return nil, false
	}
	m, ok := load(env, o, set, "", dns, memory)
	if !ok {
		return nil, false
	}
	m.notes = notes
	return m, true
}

// zoneSettings finds the DNS servers that zones may ask and the memory that
// a zone may take: the settings "dns" and "memory" of the settings file,
// which every command reads, so that a line edited by hand counts from the
// next command on. It also returns what the owner should know about those
// settings, as notes.
//
// On a machine where hive is not set up there is no settings file: a dry
// run then assumes what "hive setup" would write, the machine's own
// resolvers and the usual memory, and says so.
func zoneSettings(env Env, o Request, set SettingsFile) (dns []netip.Addr, memory string, notes []string, ok bool) {
	switch {
	case errors.Is(set.Err, fs.ErrNotExist) && o.Config == "":
		// configFolder says what is missing.
		return nil, "", nil, true
	case errors.Is(set.Err, fs.ErrNotExist):
		const assumes = "firewall: hive is not set up on this machine, so no setting names the DNS servers that zones may ask. This dry run assumes what \"hive setup\" would write, the nameservers of "
		notes = []string{fmt.Sprintf("zones: hive is not set up on this machine, so no setting says how much memory a zone may take. This dry run assumes what \"hive setup\" would write: memory = %s.", settings.DefaultMemory)}
		taken, left, none := Resolvers(env)
		if len(taken) == 0 {
			return nil, settings.DefaultMemory, append([]string{fmt.Sprintf("%s%s, and %s. dns would be empty: zones could resolve no name.", assumes, ResolvConfName(env), none)}, notes...), true
		}
		return taken, settings.DefaultMemory, append([]string{fmt.Sprintf("%s%s: dns = %s.%s", assumes, ResolvConfName(env), settings.FormatDNS(taken), left)}, notes...), true
	case set.Broken(env):
		return nil, "", nil, false
	}
	return set.DNS, set.Memory, nil, true
}

// ResolvConfName names the file of the machine's own DNS servers, for a
// message.
func ResolvConfName(env Env) string {
	if env.ResolvConf == "" {
		return settings.ResolvConf
	}
	return env.ResolvConf
}

// Resolvers reads the machine's own DNS servers, as "hive setup" takes them
// for the setting "dns": those a zone can reach. left is a sentence that
// names the others, with a space before it, or nothing. When none is taken,
// none says why, as the end of a sentence about the file.
func Resolvers(env Env) (taken []netip.Addr, left, none string) {
	var content []byte
	if env.ResolvConf != "" {
		var err error
		if content, err = os.ReadFile(env.ResolvConf); err != nil {
			return nil, "", "that file cannot be read"
		}
	}
	taken, skipped := settings.Resolvers(content)
	var others []string
	for _, s := range skipped {
		others = append(others, fmt.Sprintf("%s (%s)", s.Address, s.Why))
	}
	switch {
	case len(taken) == 0 && len(skipped) == 0:
		return nil, "", "that file names none"
	case len(taken) == 0:
		return nil, "", "none of them can be used: " + strings.Join(others, ", ")
	case len(skipped) > 0:
		left = " Left out: " + strings.Join(others, ", ") + "."
	}
	return taken, left, ""
}

// Desired works out what a config asks of a machine: the ID of each zone,
// from the users and groups that the machine has, and with the IDs the
// desired state. folder is the config folder, dns names the DNS servers
// that zones may ask, memory is the most memory that a zone may take,
// private lists the suffixes of private hostnames, and
// owner is the user whose folders apps may share, who is looked up among
// the users. The command and hive's service both work it
// out here.
func Desired(cfg *config.Config, folder string, users []state.User, groups []state.Group, dns []netip.Addr, memory string, private settings.PrivateDomains, owner string) (map[string]int, *plan.Desired, []string) {
	ids, problems := zone.AssignIDs(cfg.Wants(), accounts(users), groupAccounts(groups))
	if len(problems) > 0 {
		return nil, nil, problems
	}
	sharing := plan.Sharing{Config: folder, Owner: plan.Owner{Name: owner}}
	for _, u := range users {
		if owner != "" && u.Name == owner {
			sharing.Owner = plan.Owner{Name: owner, Found: true, UID: u.UID, GID: u.GID, Home: u.Home}
			break
		}
	}
	desired, problems := plan.Build(cfg, ids, dns, memory, sharing)
	if desired != nil {
		desired.Proxy.Private = private
	}
	return ids, desired, problems
}

// accounts and groupAccounts are the users and the groups of the machine as
// the zones' IDs are worked out from them: a name and an ID.
func accounts(users []state.User) (out []zone.Account) {
	for _, u := range users {
		out = append(out, zone.Account{Name: u.Name, ID: u.UID})
	}
	return out
}

func groupAccounts(groups []state.Group) (out []zone.Account) {
	for _, g := range groups {
		out = append(out, zone.Account{Name: g.Name, ID: g.GID})
	}
	return out
}

// addZone gives an ID to a zone that has no folder yet: the first one that
// is free, whose block of ports the zone's apps would then publish in.
//
// A zone of the config that is not created yet and publishes nothing gets
// the first free ID too, in the order of the names. A new name before it
// would take that ID; that is said.
func addZone(env Env, m *Model, name string, users []state.User, groups []state.Group) bool {
	all := append(m.Config.Wants(), zone.Want{Name: name})
	slices.SortFunc(all, func(a, b zone.Want) int { return cmp.Compare(a.Name, b.Name) })
	with, problems := zone.AssignIDs(all, accounts(users), groupAccounts(groups))
	if len(problems) > 0 {
		List(env.Stderr, "A zone "+name+" cannot be added, for", "reason", problems)
		return false
	}
	if _, _, hasPorts := zone.Ports(with[name]); !hasPorts {
		env.problem("A zone %s would get the user ID %d, which has no block of ports: the blocks end at ID %d.", name, with[name], zone.LastUIDWithPorts())
		return false
	}
	for _, other := range m.Config.ZoneNames() {
		if with[other] != m.IDs[other] && m.Created != nil {
			first, last, _ := zone.Ports(with[other])
			look.Warn(env.Stderr, fmt.Sprintf("Careful: the zone %s is not created yet and publishes no port, so its ID is the first free one, in the order of the names. With a folder zones/%s, %s would get ID %d and the ports %d-%d.",
				other, name, other, with[other], first, last))
		}
	}
	m.Extra = name
	m.IDs = with
	return true
}

func HasZone(cfg *config.Config, name string) bool {
	return slices.ContainsFunc(cfg.Zones, func(z config.Zone) bool { return z.Name == name })
}

func configProblems(env Env, folder string, problems []string) {
	List(env.Stderr, "The config in "+folder+" has", "problem", problems)
	fmt.Fprintln(env.Stderr, look.Muted(env.Stderr, "Nothing was changed."))
}

// unreadable prints why the machine could not be read. It returns false, for
// the caller to return.
func unreadable(env Env, err error) bool {
	env.problem("The machine could not be read: %v", err)
	if errors.Is(err, fs.ErrPermission) {
		fmt.Fprintln(env.Stderr, "Run it with sudo: this can be read by root only.")
	}
	return false
}

// List prints a counted list: "<intro> 2 problems:" and one line each.
func List(w io.Writer, intro, noun string, lines []string) {
	fmt.Fprintln(w, look.Bad(w, intro+" "+count(len(lines), noun)+":"))
	for _, line := range lines {
		fmt.Fprintln(w, "  "+look.Bad(w, strings.ReplaceAll(line, "\n", "\n  ")))
	}
}

func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// InspectDraft checks a folder in isolation. Port blocks imply zone IDs, but
// no host accounts reserve IDs. There is deliberately no desired machine
// state in the result. A nil Created map means host accounts are unknown.
// Never use a draft to apply or compare a host.
func InspectDraft(env Env, folder, asked string) (*Model, bool) {
	abs, err := filepath.Abs(folder)
	if err != nil {
		env.problem("--config %s: %v", folder, err)
		return nil, false
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		env.problem("Cannot open the draft config folder: %v", err)
		return nil, false
	}
	defer root.Close()
	cfg, problems := config.Load(root.FS())
	if len(problems) != 0 {
		configProblems(env, abs, problems)
		return nil, false
	}
	ids, problems := zone.AssignIDs(cfg.Wants(), nil, nil)
	if len(problems) != 0 {
		configProblems(env, abs, problems)
		return nil, false
	}
	m := &Model{Folder: abs, Config: cfg, IDs: ids}
	if asked != "" && !HasZone(cfg, asked) {
		return m, addZone(env, m, asked, nil, nil)
	}
	return m, true
}

// Inspect works out the declared state. A prospective zone can be included
// to reserve a block of ports in the returned model without changing files.
func Inspect(env Env, folder string, set SettingsFile, zone string) (*Model, bool) {
	return load(env, Request{Config: folder}, set, zone, nil, "")
}

// withNotes lists everything to know at the end of "hive apply": what the
// config folder warns about, what the settings lack, and then the notes of
// the comparison with the machine.
func (m *Model) withNotes(compared []string) []string {
	return slices.Concat(m.Config.Warnings, m.notes, compared)
}

func PrintNotes(w io.Writer, notes []string) {
	if len(notes) == 0 {
		return
	}
	if _, ok := w.(look.Terminal); ok {
		look.Section(w, "Notes", "")
		for _, note := range notes {
			look.Warn(w, note)
		}
		return
	}
	fmt.Fprintln(w, "Notes")
	for _, note := range notes {
		fmt.Fprintf(w, "  %s\n", strings.ReplaceAll(note, "\n", "\n  "))
	}
}
