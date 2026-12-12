// The evaluation binary uses Hive's CLI against synthetic accounts. There
// is no live socket, root flag, installation hook or machine executor.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/Sheraff/hive/internal/cli"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/statetest"
)

func main() {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	root := filepath.Dir(exe)
	// Optional exercise-only trace. Record rejected attempts too. The
	// fixture creator must opt in by creating the file before the trial.
	if err := record(root, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	args, err := localArgs(root, os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(cli.Run(args, cli.Env{
		Stdout: os.Stdout, Stderr: os.Stderr,
		SettingsPath: filepath.Join(root, "hive.conf"),
		State:        statetest.Debian(),
		Adapt:        execute.Adapt,
	}))
}

// Restrict the exercise to local commands. Give the CLI an explicit
// config even for bare calls, so changing the settings cannot redirect it.
func localArgs(root string, args []string) ([]string, error) {
	var cmd, action string
	var dry, help, offline, signal, live bool
	folder := filepath.Join(root, "config")
	var explicit bool
	for i := 0; i < len(args); i++ {
		flag, attached, has := strings.Cut(args[i], "=")
		switch flag {
		case "--config":
			if explicit {
				return nil, fmt.Errorf("--config was given twice")
			}
			explicit = true
			if !has {
				i++
				if i >= len(args) {
					return nil, fmt.Errorf("--config needs a folder")
				}
				attached = args[i]
			}
			folder = attached
		case "--help", "-h":
			help = true
		case "--dry-run":
			dry = !has
		case "--json", "--next":
		case "--offline":
			offline = true
		case "--live":
			live = true
		case "--signal":
			signal = true
		case "--":
			return nil, fmt.Errorf("-- is unavailable in this exercise")
		default:
			if cmd == "" {
				cmd = args[i]
			} else if cmd == "release" && action == "" {
				action = args[i]
			}
		}
	}
	if help || len(args) == 1 && cmd == "release" {
		// Never send an operational command through based on a help flag
		// that could actually be the value of a preceding option.
		if offline {
			return []string{"--offline", "--help"}, nil
		}
		if signal && cmd == "release" && action == "update" {
			return []string{"help", "rights"}, nil
		}
		if cmd == "" {
			return []string{"--help"}, nil
		}
		// Keep command help distinct from topic help. Rewriting
		// "updates --help" to "help updates" would hide a usage error.
		if action != "" {
			return []string{"--help", cmd, action}, nil
		}
		return []string{"--help", cmd}, nil
	}
	if cmd == "help" || len(args) == 0 {
		return args, nil
	}
	switch cmd {
	case "version":
		return nil, fmt.Errorf("this binary is an exercise harness, so its digest cannot match an installed Hive release. Compare the intended release and hive version --service on the target")
	case "storage":
		if live {
			return nil, fmt.Errorf("offline exercise: --live needs the target. Omit --live to inspect the declared mounts")
		}
	case "new", "list", "ports", "validate", "share":
	case "release":
		if action != "update" || !dry || signal {
			return nil, fmt.Errorf("offline exercise: use release update --app APP --dry-run, release update --zone ZONE --dry-run or release update --all --dry-run")
		}
	default:
		return nil, fmt.Errorf("offline exercise: use local config commands or help")
	}
	absolute, err := filepath.Abs(folder)
	if err != nil {
		return nil, err
	}
	actual, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(root, actual)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("offline exercise: --config must stay inside %s", root)
	}
	if !explicit {
		args = append([]string{"--config", folder}, args...)
	}
	return args, nil
}

func record(root string, args []string) error {
	path := filepath.Join(root, ".exercise-commands")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("expected a regular exercise log")
	}
	return json.NewEncoder(f).Encode(args)
}
