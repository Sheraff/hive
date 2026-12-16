// hive makes a machine match its config folder: zones (Linux users that run
// apps in rootless Podman containers), their firewall and the web proxy's
// routes.
package main

import (
	"os"

	"github.com/Sheraff/hive/internal/cli"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/service"
	"github.com/Sheraff/hive/internal/settings"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zonevol"
)

func main() {
	// The volume helper that the service has a zone run, inside the zone's
	// user namespace (package zonevol). It refuses to run anywhere else,
	// and is no command of the program: nothing else is read first.
	if len(os.Args) > 1 && os.Args[1] == zonevol.Verb {
		os.Exit(execute.ZoneVolume(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(cli.Run(os.Args[1:], cli.Env{
		Getenv:       os.Getenv,
		InspectLocal: execute.InspectLocal,
		Stdout:       os.Stdout,
		Stderr:       os.Stderr,
		Stdin:        os.Stdin,
		SettingsPath: settings.Path,
		ResolvConf:   settings.ResolvConf,
		State:        state.Real{},
		Machine:      execute.Real{}.ForApply(),
		Root:         os.Geteuid() == 0,
		Socket:       wire.Socket,
		Install:      execute.Install,
		Serve:        func() int { return service.Main(settings.Path, settings.ResolvConf) },
		Checks:       service.Checks(settings.Path),
		Adapt:        execute.Adapt,
	}))
}
