package service

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Sheraff/hive/internal/execute"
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
	calls := &zoneCalls{Reader: state.Real{}}
	machine := Real{calls: calls}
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
		State:        calls,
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
	logger.Print("hive's service answers on its socket")
	if err := server.Serve(ctx, listener); err != nil {
		logger.Printf("hive's service stops: %v", err)
		return 1
	}
	logger.Print("hive's service stops: systemd asked it to")
	return 0
}
