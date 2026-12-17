package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Only one package of hive can change the machine's setup: internal/execute,
// which carries out the changes that "hive apply" lists and installs hive
// itself ("hive setup"). The test below keeps it so. No other file of the
// program may call something that writes. So a dry run, the port map, the
// status and the checks cannot change the machine by accident: what they
// are made of cannot write.
//
// With the service (part 3), a few more files may do what the rest may not.
// Each is named here, on purpose, with the reason:
//
//   - internal/service/real.go starts programs: it is how the service runs
//     a command in a zone. It starts systemd-run, and nothing else
//     (TestTheServiceStartsOnlyTheZoneRunner).
//     What it has systemd run in a zone is pinned in the service's own tests.
//   - internal/service/pty.go opens a terminal for "hive shell", which is
//     opening a file for writing. It opens /dev/ptmx and /dev/pts/<n> only.
//   - The service, its client and the isolation probe talk: on hive's local
//     socket, and, for the probe, to the addresses a zone must not reach.
//     Nothing else of the program may open a connection.
//   - syscall is needed for the caller's user ID (listen.go), signals, and
//     killing what a caller left in a zone (real.go).
//   - Terminals are handled with the Go team's two packages for system
//     calls: golang.org/x/sys/unix in pty.go, for the terminal it opens,
//     and golang.org/x/term in the client's terminal.go, for the caller's
//     own terminal. The archive scanner also uses unix.Flistxattr to
//     check an open file for attributes. The backup owner can take over
//     an inherited socket and lock its own anonymous memory for streaming.
//     No file of the program has
//     "unsafe" (TestNothingIsUnsafe).
//
// With the web proxy (part 4), two more things are named:
//
//   - The service asks Caddy how it reads the proxy's files, to show which
//     hostname is which app's ("hive status") and to check them ("hive
//     check"). That is execute.Adapt, a function of the package that may
//     write: Caddy reads a copy of the files in a temporary folder, which is
//     removed, and prints. It is the only thing of the executor that the
//     service uses besides carrying out "hive apply" and "hive prune"
//     (TestTheServiceUsesTheExecutorForLittle). "hive list" shows the same
//     hostnames without the service, and asks Caddy through the same
//     function: main.go hands it to the command.
//   - internal/probe/site.go makes TLS connections, to ask the proxy for a
//     hostname as a browser would. Only package probe may (crypto/tls).
//
// A program that is run to its end is started in one place, package
// internal/program, which gives it a time limit, an environment of its own
// and "/" as its folder. That package starts whatever it is told to, so who
// may use it is limited as os/exec was before it: the executor, and the
// state reader (internal/state/real.go), whose every command is on the list
// of TestTheReaderOnlyAsks.
//
// Backup generations are published by the owner's command. The service
// reuses the data model and its pure checks. It cannot publish a generation
// or extract one to a caller's path. The only other writers are the owner
// restoring a shared folder and the fixed volume helper in a zone's user
// namespace. A plan or an offline check cannot start programs, run scripts,
// or extract an archive.

// writers are the functions of package os that change the machine.
var writers = map[string]bool{
	"Chmod": true, "Chown": true, "Chtimes": true, "Create": true, "CreateTemp": true,
	"Lchown": true, "Link": true, "Mkdir": true, "MkdirAll": true, "MkdirTemp": true,
	"OpenFile": true, "Remove": true, "RemoveAll": true, "Rename": true, "Symlink": true,
	"Truncate": true, "WriteFile": true, "StartProcess": true,
}

// mayWrite is the package that changes the machine.
const mayWrite = "internal/execute/"

// mayRun is the one file outside the executor that may start programs to
// read the machine. They only report.
const mayRun = "internal/state/real.go"

// runner is how the executor and mayRun start a program and wait for it:
// with a time limit, an environment of its own and "/" as its folder. No
// other file may use it.
const (
	runner     = "github.com/Sheraff/hive/internal/program"
	runnerFile = "internal/program/program.go"
)

// mayRunInZones is the file of the service that starts programs.
const mayRunInZones = "internal/service/real.go"

// mayOpenTerminal is the one file of the service that may call os.OpenFile
// for writing, for a terminal.
const mayOpenTerminal = "internal/service/pty.go"

// callersTerminal is the one file that changes the terminal of whoever runs
// "hive shell": raw mode while the shell lasts, and its size.
const callersTerminal = "internal/client/terminal.go"

// The backup files that do more than read.
const (
	backupPackage  = "github.com/Sheraff/hive/internal/backup"
	backupCommand  = "internal/cli/backup.go"
	backupReport   = "internal/cli/backup_report.go"
	backupRunner   = "internal/backup/runner.go"
	backupRestore  = "internal/backup/restore.go"
	cliRestore     = "internal/cli/backup_restore.go"
	portableImport = "internal/portable/import.go"
	portableScan   = "internal/portable/scan.go"
	backupManifest = "internal/backup/manifest.go"
	backupStreamFD = "internal/backup/stream_fd.go"
)

// The streaming owner may only inspect and set flags on an inherited
// descriptor, inspect its limit and reserve or release its memory.
var streamCalls = []string{
	"GetsockoptInt", "SOL_SOCKET", "SO_TYPE", "SOCK_STREAM", "Getpeername", "SockaddrUnix",
	"CloseOnExec", "SetNonblock", "Rlimit", "Getrlimit", "RLIMIT_MEMLOCK",
	"Mmap", "PROT_READ", "PROT_WRITE", "MAP_PRIVATE", "MAP_ANON", "Mlock", "Munmap",
}

// mayAlsoWrite names, outside the executor, each file that writes and the
// functions of package os that it may call for that.
var mayAlsoWrite = map[string][]string{
	mayOpenTerminal: {"OpenFile"},
	backupRunner:    {"CreateTemp", "Mkdir", "MkdirTemp", "OpenFile", "Remove", "RemoveAll", "Rename"},
	backupRestore:   {"Mkdir"},
}

// readOnlyFlags are the flags of every other OpenFile, of package os or of
// an os.Root: read only, no link followed, no wait on a pipe.
var readOnlyFlags = map[string]bool{"O_RDONLY": true, "O_NOFOLLOW": true, "O_NONBLOCK": true}

// allowed lists, for each import that most of the program may not have, the
// files and folders that may.
var allowed = map[string][]string{
	"os/exec": {runnerFile, mayRunInZones},
	runner:    {mayRun},
	"syscall": {
		mayRun, mayRunInZones,
		"internal/service/listen.go", "internal/service/run.go",
		"internal/client/shell.go",
		"internal/probe/probe.go",
		backupCommand, backupRunner, backupRestore, backupManifest, portableScan,
	},
	"golang.org/x/sys/unix": {mayOpenTerminal, portableScan, backupStreamFD},
	"golang.org/x/term":     {callersTerminal},
	"net":                   {"internal/service/", "internal/client/", "internal/probe/", "internal/wire/backup.go"},
	"crypto/tls":            {"internal/probe/"},
	"net/http":              {"internal/service/", "internal/client/"},
	backupPackage: {
		"internal/backup/", backupCommand, backupReport, cliRestore, "internal/client/backup.go",
		"internal/service/backup_transport.go", "internal/service/backup_capture.go", "internal/service/backup_capture_live.go",
		"internal/service/backup_restore.go", "internal/service/backup_image.go",
	},
}

func may(path string, list []string) bool {
	for _, entry := range list {
		if path == entry || (strings.HasSuffix(entry, "/") && strings.HasPrefix(path, entry)) {
			return true
		}
	}
	return false
}

// Import paths may be quoted with either double quotes or backticks.
func importPath(imp *ast.ImportSpec) string {
	path, _ := strconv.Unquote(imp.Path.Value) // already checked by the parser
	return path
}

func TestOnlyTheExecutorWrites(t *testing.T) {
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		// Test support: it changes fake machines only, and writes the
		// tests' own files. The end-to-end tests are tests, whatever their
		// file names.
		if strings.HasPrefix(path, "internal/statetest/") || strings.HasPrefix(path, "internal/testkit/") || strings.HasPrefix(path, "test/") {
			return nil
		}
		if strings.HasPrefix(path, mayWrite) {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		for _, imp := range file.Imports {
			name := importPath(imp)
			if list, limited := allowed[name]; limited && !may(path, list) {
				t.Errorf("%s imports %s: only %s may", path, name, strings.Join(list, ", "))
			}
			if (path == portableScan || path == backupStreamFD) && name == "golang.org/x/sys/unix" && imp.Name != nil {
				t.Errorf("%s must use the name unix for the system call check", path)
			}
		}
		used := map[string]bool{}
		ast.Inspect(file, func(n ast.Node) bool {
			// OpenFile, of os or of an os.Root, only reads unless the file
			// is one that writes.
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "OpenFile" && len(call.Args) == 3 {
					// The importer can create a new file under its os.Root, never
					// open an existing file for writing or truncate one.
					if path == portableImport {
						root, ok := sel.X.(*ast.SelectorExpr)
						if !ok || root.Sel.Name != "root" || !exactFlags(call.Args[1], map[string]bool{"O_WRONLY": true, "O_CREATE": true, "O_EXCL": true}) {
							t.Errorf("%s may only create files exclusively under its root", path)
						}
						return true
					}
					if !slices.Contains(mayAlsoWrite[path], "OpenFile") && !readOnly(call.Args[1]) {
						t.Errorf("%s opens a file with flags other than %v", path, slices.Sorted(maps.Keys(readOnlyFlags)))
					}
				}
				return true
			}
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			if path == portableScan && pkg.Name == "unix" && sel.Sel.Name != "Flistxattr" {
				t.Errorf("%s uses unix.%s: only Flistxattr may be used", path, sel.Sel.Name)
			}
			if path == backupStreamFD && pkg.Name == "unix" && !slices.Contains(streamCalls, sel.Sel.Name) {
				t.Errorf("%s uses unix.%s outside the stream socket and memory operations", path, sel.Sel.Name)
			}
			if pkg.Name == "os" && writers[sel.Sel.Name] {
				if slices.Contains(mayAlsoWrite[path], sel.Sel.Name) {
					used[sel.Sel.Name] = true
					return true
				}
				if sel.Sel.Name == "OpenFile" {
					return true // checked above
				}
				t.Errorf("%s calls os.%s: only %s may write", path, sel.Sel.Name, mayWrite)
			}
			return true
		})
		for _, name := range mayAlsoWrite[path] {
			if !used[name] {
				t.Errorf("%s no longer calls os.%s: take it off mayAlsoWrite", path, name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// readOnly says whether flags are exactly readOnlyFlags, joined with |.
func readOnly(flags ast.Expr) bool {
	return exactFlags(flags, readOnlyFlags)
}

func exactFlags(flags ast.Expr, want map[string]bool) bool {
	seen := map[string]bool{}
	var walk func(ast.Expr) bool
	walk = func(e ast.Expr) bool {
		switch e := e.(type) {
		case *ast.BinaryExpr:
			return e.Op == token.OR && walk(e.X) && walk(e.Y)
		case *ast.SelectorExpr:
			pkg, ok := e.X.(*ast.Ident)
			if !ok || pkg.Name != "os" && pkg.Name != "syscall" && pkg.Name != "unix" || !want[e.Sel.Name] {
				return false
			}
			seen[e.Sel.Name] = true
			return true
		}
		return false
	}
	return walk(flags) && maps.Equal(seen, want)
}

// backupCommandSyscalls are the names of package syscall that the backup
// command may use: signals, flags to open Git's files read-only, and the
// two errors that say an output's file system is full or over quota.
var backupCommandSyscalls = map[string]bool{
	"SIGTERM": true, "SIGHUP": true,
	"O_NOFOLLOW": true, "O_NONBLOCK": true,
	"ENOSPC": true, "EDQUOT": true,
}

// backupSyscalls lists the names of package syscall that a file uses and
// the backup command may not.
func backupSyscalls(file *ast.File) []string {
	var bad []string
	ast.Inspect(file, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "syscall" && !backupCommandSyscalls[sel.Sel.Name] {
				bad = append(bad, sel.Sel.Name)
			}
		}
		return true
	})
	return bad
}

// The check of the backup command's system calls accepts the two errors
// of a full disk, wrapped or not, and still refuses every other name of
// package syscall: other errors, flags and calls.
func TestTheBackupCommandsSyscallsStayFew(t *testing.T) {
	const src = `package cli
import ("errors"; "fmt"; "syscall")
func full(err error) bool {
	err = fmt.Errorf("writing: %w", err)
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
func other() {
	_ = syscall.EIO
	_ = syscall.EACCES
	_ = syscall.EROFS
	_ = syscall.O_RDWR
	_ = syscall.SIGKILL
	_ = syscall.Kill(1, syscall.SIGTERM)
	_, _ = syscall.Open("x", syscall.O_NOFOLLOW, 0)
}
`
	file, err := parser.ParseFile(token.NewFileSet(), "probe.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := backupSyscalls(file)
	want := []string{"EIO", "EACCES", "EROFS", "O_RDWR", "SIGKILL", "Kill", "Open"}
	if !slices.Equal(got, want) {
		t.Fatalf("refused %v, want %v", got, want)
	}
}

// The data model is shared with the service, but the code that creates a
// generation or restores to an owner-selected folder must stay on the
// client. Check references, including functions assigned to variables.
func TestOnlyTheOwnersCommandBacksUp(t *testing.T) {
	const portable = "github.com/Sheraff/hive/internal/portable"
	allowedUses := map[string]map[string][]string{
		backupPackage: {"Prepare": {backupCommand}, "Restore": {backupCommand}},
		portable: {
			"Import": {backupRestore, "internal/execute/backup_volume.go"},
			"Export": {backupRunner, "internal/execute/backup_volume.go"},
		},
	}
	err := filepath.WalkDir("internal", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		imports := map[string]string{}
		for _, imp := range file.Imports {
			pkg := importPath(imp)
			if _, checked := allowedUses[pkg]; !checked {
				continue
			}
			name := filepath.Base(pkg)
			if imp.Name != nil {
				name = imp.Name.Name
				if name == "." {
					t.Errorf("%s dot-imports %s", path, pkg)
				}
			}
			imports[name] = pkg
		}
		if path == backupCommand {
			for _, name := range backupSyscalls(file) {
				t.Errorf("%s uses syscall.%s: it may use only %v", path, name, slices.Sorted(maps.Keys(backupCommandSyscalls)))
			}
		}
		passive := (strings.HasPrefix(path, "internal/backup/") || strings.HasPrefix(path, "internal/portable/") ||
			strings.HasPrefix(path, "internal/imagearchive/") || path == backupCommand || path == backupReport || path == cliRestore) &&
			path != backupRunner && path != backupRestore && path != portableImport
		ast.Inspect(file, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && passive {
				if fn, ok := call.Fun.(*ast.SelectorExpr); ok && writers[fn.Sel.Name] && fn.Sel.Name != "OpenFile" {
					t.Errorf("%s calls %s through a file or an os.Root: planning and verifying must be read-only", path, fn.Sel.Name)
				}
			}
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, _ := sel.X.(*ast.Ident)
			if pkg != nil && pkg.Obj == nil {
				if only, ok := allowedUses[imports[pkg.Name]][sel.Sel.Name]; ok && !may(path, only) {
					t.Errorf("%s uses %s.%s: only %v may", path, pkg.Name, sel.Sel.Name, only)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// No file of the program imports "unsafe", the executor and the tests'
// support included: what needs it is left to the Go team's packages.
func TestNothingIsUnsafe(t *testing.T) {
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range file.Imports {
			if importPath(imp) == "unsafe" {
				t.Errorf("%s imports unsafe", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The service starts one program, and no other: systemd-run, with the
// command line that package inzone makes. Everything else it does for a
// caller runs inside a zone, as the zone's user. (Whether a zone's user
// manager runs is asked by the state reader, for the service too.)
func TestTheServiceStartsOnlyTheZoneRunner(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), mayRunInZones, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{`inzone.Program`: true}
	seen := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		fn, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if pkg, ok := fn.X.(*ast.Ident); !ok || pkg.Name != "exec" || !strings.HasPrefix(fn.Sel.Name, "Command") {
			return true
		}
		args := call.Args
		if fn.Sel.Name == "CommandContext" {
			args = args[1:] // the context
		}
		var words []string
		for _, arg := range args {
			switch a := arg.(type) {
			case *ast.Ident:
				if len(words) == 0 {
					words = append(words, a.Name)
				}
			case *ast.SelectorExpr:
				if pkg, ok := a.X.(*ast.Ident); ok && len(words) == 0 {
					words = append(words, pkg.Name+"."+a.Sel.Name)
				}
			case *ast.BasicLit:
				words = append(words, a.Value)
			}
		}
		command := strings.Join(words, " ")
		if !want[command] {
			t.Errorf("%s starts %q, which is not the program it may start", mayRunInZones, command)
		}
		seen[command] = true
		return true
	})
	for command := range want {
		if !seen[command] {
			t.Errorf("%s no longer starts %q: take it off the list", mayRunInZones, command)
		}
	}
}

// The programs that the state reader starts are these, with arguments that
// only ask. Three things are asked inside a zone, with a command line from
// package inzone: which of its units run ("is-active"), which transient
// scopes run the DNS helper ("list-units"), and what the zone's
// secret store holds, by a script that state/real.go has as a constant (it
// lists names and labels, and Podman never prints a secret's content for
// that).
func TestTheReaderOnlyAsks(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), mayRun, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	asks := map[string]bool{
		`run journalctl "--no-pager" "--quiet" "--reverse" "--output=cat" "--case-sensitive=yes" "--lines" "_SYSTEMD_UNIT=hive.service" "_UID=0"`: true,
		`run getent "passwd"`:                                 true,
		`run getent "group"`:                                  true,
		`run systemctl "is-enabled" "--quiet"`:                true,
		`run systemctl "is-active" "--quiet"`:                 true,
		`run nft "list" "chain" "inet" "hive_zones" "output"`: true,
		// In a zone: the words that follow the zone's user ID and drop-in.
		`inzone.Command "systemctl" "--user" "is-active" "--"`:                                                             true,
		`inzone.Command "systemctl" "--user" "list-units" "--plain" "--no-legend" "--full" "--no-pager" "run-p*-i*.scope"`: true,
		`inzone.Command "sh" "-c" "hive-secrets"`:                                                                          true,
		`run inzone.Program`: true,
	}
	seen := map[string]int{}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		var words []string
		switch fn := call.Fun.(type) {
		case *ast.Ident:
			if fn.Name != "run" {
				return true
			}
			words = append(words, "run")
		case *ast.SelectorExpr:
			if pkg, ok := fn.X.(*ast.Ident); !ok || pkg.Name != "inzone" {
				return true
			}
			words = append(words, "inzone."+fn.Sel.Name)
		default:
			return true
		}
		// The program, then every argument that is written out in the call.
		for i, arg := range call.Args {
			switch a := arg.(type) {
			case *ast.Ident:
				if i == 0 && words[0] == "run" {
					words = append(words, a.Name)
				}
			case *ast.SelectorExpr:
				if pkg, ok := a.X.(*ast.Ident); ok && i == 0 && words[0] == "run" {
					words = append(words, pkg.Name+"."+a.Sel.Name)
				}
			case *ast.BasicLit:
				words = append(words, a.Value)
			case *ast.CallExpr:
				// append([]string{"a", "b"}, more...): the words that are
				// written out, before those that are the caller's (the
				// names of the units that are asked about).
				fn, ok := a.Fun.(*ast.Ident)
				if !ok || fn.Name != "append" || len(a.Args) == 0 {
					continue
				}
				if list, ok := a.Args[0].(*ast.CompositeLit); ok {
					for _, e := range list.Elts {
						if lit, ok := e.(*ast.BasicLit); ok {
							words = append(words, lit.Value)
						}
					}
				}
			}
		}
		command := strings.Join(words, " ")
		if !asks[command] {
			t.Errorf("%s runs %q, which is not on the list of commands that only ask", mayRun, command)
		}
		seen[command]++
		return true
	})
	for command := range asks {
		if seen[command] == 0 {
			t.Errorf("%s no longer runs %q: take it off the list", mayRun, command)
		}
	}
	// "systemctl is-active" is asked twice: of a unit of the machine, and
	// of a zone's user manager before anything is asked inside the zone.
	if seen[`run systemctl "is-active" "--quiet"`] != 2 {
		t.Errorf("the commands found in %s are %v", mayRun, seen)
	}
	// The script that is run in a zone does not change it: it tests for a
	// file and runs two commands of Podman that list.
	content, err := os.ReadFile(mayRun)
	if err != nil {
		t.Fatal(err)
	}
	_, script, found := strings.Cut(string(content), "const secretsScript = `")
	script, _, closed := strings.Cut(script, "`")
	if !found || !closed {
		t.Fatalf("%s has no secretsScript", mayRun)
	}
	for line := range strings.SplitSeq(script, "\n") {
		for _, part := range strings.Split(line, "podman ")[1:] {
			if !strings.HasPrefix(part, "secret ls --quiet") && !strings.HasPrefix(part, "secret inspect -- ") {
				t.Errorf("the script that lists a zone's secrets runs \"podman %s\"", part)
			}
		}
	}
	if strings.ContainsAny(script, ">") || strings.Contains(script, "showsecret") {
		t.Errorf("the script that lists a zone's secrets writes, or shows a secret:\n%s", script)
	}
}

// Outside "hive apply" and "hive prune", which it hands to the executor as a
// whole (execute.Machine, execute.Real), the service may ask Caddy to read
// a copy of the proxy's files and access the fixed release and recovery
// records. Only the restore operation may prepare zones while held.
func TestTheServiceUsesTheExecutorForLittle(t *testing.T) {
	want := map[string]bool{"Machine": true, "Real": true, "Adapt": true, "ReleaseStore": true, "RecoveryHold": true}
	only := map[string]string{
		"RunHeld":        "internal/service/backup_restore.go",
		"Options":        "internal/service/backup_restore.go",
		"CaptureJournal": "internal/service/backup_capture.go",
		"CaptureStop":    "internal/service/backup_capture.go",
		"CaptureApp":     "internal/service/backup_capture.go",
	}
	seen := map[string]bool{}
	files, err := filepath.Glob("internal/service/*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "execute" {
				if !want[sel.Sel.Name] && only[sel.Sel.Name] != path {
					t.Errorf("%s uses execute.%s: allowed operations are %v", path, sel.Sel.Name, slices.Sorted(maps.Keys(want)))
				}
				seen[sel.Sel.Name] = true
			}
			return true
		})
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("the service no longer uses execute.%s: take it off the list", name)
		}
	}
	for name := range only {
		if !seen[name] {
			t.Errorf("the service no longer uses execute.%s: take it off the list", name)
		}
	}
}
