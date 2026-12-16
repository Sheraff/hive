package service

import (
	"context"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
)

// Main is "hive serve": the service on the real machine, from the socket
// that systemd hands over, until systemd stops it. It returns the exit
// status.
func Main(settingsPath, resolvConf string) int {
	// systemd's journal adds the time to every line.
	logger := log.New(os.Stderr, "", 0)
	listener, err := Listener()
	if err != nil {
		logger.Print(err)
		return 1
	}
	machine := Real{}
	// What a service that was killed left running in the zones.
	if found := machine.Sweep(); found > 0 {
		logger.Printf("stopped what an earlier run of the service had left running for its callers (units: %d)", found)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	server := &Server{
		SettingsPath: settingsPath,
		RightsPath:   plan.RightsFile,
		ResolvConf:   resolvConf,
		State:        state.Real{},
		Machine:      machine,
		Releases:     execute.ReleaseStore{},
		LocalImages:  execute.Real{}.LocalImages,
		PeerUID:      PeerUID,
		Log:          logger,
		ReadHistory:  state.ReadHistory,
		Now:          time.Now,
		// A zone that "hive apply" makes is known at once all the same.
		UsersFor: 5 * time.Second,
	}
	server.Changer = execute.Real{Sites: server.Sites, Installing: server.updates.installing}
	// A crash can strand a stopped zone even when the client has gone.
	// Finish the pending restart before admitting any new requests. A
	// disaster restore is different: nothing may start until release.
	if server.Hold.Active() {
		logger.Print("recovery is held, ordinary changes are blocked")
	} else if err := server.resumeCapture(ctx); err != nil {
		logger.Printf("could not bring every app back after an interrupted backup: %v", err)
		server.retryCapture(ctx)
	}
	logger.Print("hive's service answers on its socket")
	if err := server.Serve(ctx, listener); err != nil {
		logger.Printf("hive's service stops: %v", err)
		return 1
	}
	logger.Print("hive's service stops: systemd asked it to")
	return 0
}

// Checks is "hive check" for a command that acts on the machine itself,
// without the service: "sudo hive apply" on a machine where the service is
// not set up yet. It needs root.
func Checks(settingsPath string) func(fresh []string, compared *diff.Result) (look.Report, error) {
	return func(fresh []string, compared *diff.Result) (look.Report, error) {
		server := &Server{
			SettingsPath: settingsPath,
			State:        state.Real{},
			Machine:      Real{},
			Log:          log.New(io.Discard, "", 0),
			Now:          time.Now,
		}
		return server.runChecks(context.Background(), fresh, compared)
	}
}
