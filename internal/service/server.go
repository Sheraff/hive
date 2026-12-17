// Package service is hive's service: the part that runs as root, listens on
// a local socket, and does for the hive command everything that touches the
// machine. The owner and agents then never type sudo.
//
// It is started by systemd, which owns the socket (hive.socket), so the
// socket and its folder outlive every restart of the service.
//
// Who a caller is, is read once per connection: the user ID that the kernel
// gives for the other end. What that caller may ask is decided for every
// request (package rights). Capture and restore are reserved for the
// owner. A zone may ask only what the installed table gives it,
// which is read again each time. What a caller asked for is
// stopped when its connection closes: the context of every request ends
// then, and whatever was started in a zone is stopped with it.
//
// A caller is given limits (callers.go): a time for its request to arrive,
// and a number of connections. They are made for a zone that is given a
// right on hive, which is a container that the internet reaches.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sheraff/hive/internal/buildinfo"
	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/reconcile"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/rights"
	"github.com/Sheraff/hive/internal/settings"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zone"
)

// Server is the service.
type Server struct {
	// SettingsPath is the program's settings file: where the config folder
	// is, who the owner is, and which DNS servers zones may ask. It is read
	// again for every request, so a line edited by hand counts at once.
	SettingsPath string
	// RightsPath is the table of what each zone may ask, as the last "hive
	// apply" installed it (plan.RightsFile). It is read again for every
	// request of a zone: a right that an apply took away is gone from the
	// next request on, on a connection that was open before too, whatever
	// the rest of that apply restarts. Empty, or a file that is not there:
	// no zone may ask anything.
	RightsPath string
	// ResolvConf is the file that names the machine's own DNS servers, for
	// a dry run that finds no settings file.
	ResolvConf string
	// State reads the machine, Machine runs commands in its zones, and
	// Changer changes it for "hive apply" and "hive prune".
	State       state.Reader
	Machine     Machine
	Changer     execute.Machine
	Hold        execute.RecoveryHold
	Releases    recovery.Store
	LocalImages func(context.Context, *plan.Zone) recovery.LocalStore
	// PeerUID gives the user ID at the other end of a connection.
	PeerUID func(net.Conn) (int, error)
	// Log is where the service says who asked for what.
	Log         *log.Logger
	Now         func() time.Time
	ReadHistory func(pattern string, limit int) (string, error)
	// UsersFor is how long the machine's lists of users and groups are
	// kept between requests (accounts). Zero: they are read every time.
	UsersFor time.Duration

	// gate keeps what changes the setup (apply, prune) apart from what
	// acts on one app (a restart, a run of an update).
	gate gate
	// base ends when the service stops.
	base context.Context
	// One worker retries an interrupted backup's pending restart.
	restartPending atomic.Bool
	// updates makes the updates of one zone run one at a time.
	updates updates
	// callers counts the connections of each caller, and known keeps the
	// machine's users and groups for a short time.
	callers callers
	known   accounts

	// proxy is Caddy's reading of the proxy's files, kept between looks.
	proxy       sitesCache
	storageScan sync.Mutex
	// How long a new hostname gets to answer, when it is not a minute.
	newSiteWait, newSiteStep time.Duration
	// How long an app that is starting gets to finish, when it is not a
	// minute and a half.
	startWait, startStep time.Duration
	// The time between the two looks at an app that counts as running
	// without a wait for its health check, when it is not stayWait.
	stayWait time.Duration
}

type peerKey struct{}

// peerOf is the caller of a request's connection.
func peerOf(r *http.Request) *peer {
	if p, ok := r.Context().Value(peerKey{}).(*peer); ok {
		return p
	}
	// Nobody: an ID that is no user's and has no rights.
	return &peer{uid: -1, id: -1}
}

// Serve answers on the listener until ctx ends, then stops what callers
// had asked for and returns.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	s.base = ctx
	var requests sync.WaitGroup
	var captures atomic.Int32
	handler := s.Handler()
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			defer requests.Done()
			if r.URL.Path == wire.BackupCapture {
				captures.Add(1)
				defer captures.Add(-1)
			}
			handler.ServeHTTP(w, r)
		}),
		BaseContext: func(net.Listener) context.Context { return ctx },
		// The caller is the connection's: its user ID was read when the
		// connection was accepted (counted), and is never read again.
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if c, ok := c.(*connection); ok {
				return context.WithValue(ctx, peerKey{}, c.peer)
			}
			return ctx
		},
		// No time for the whole request: it would also end the commands
		// that take long, at that time.
		ReadHeaderTimeout: headTime,
		IdleTimeout:       idleTime,
		ErrorLog:          s.Log,
	}
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(counted{l, s}) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	// Every request has seen ctx end, and stops what it started, but a
	// run of an update that has begun: Podman is not cut off between
	// replacing a container and going back to the previous image. The run
	// goes to its end, or to its time limit, and no other begins.
	server.Close()
	if s.updates.any() {
		s.Log.Print("an update of a zone is going: hive's service stops when it has ended")
	}
	s.updates.wait()
	grace := 20 * time.Second
	if captures.Load() > 0 {
		// Copying stops with the connection. The request keeps running
		// while systemd brings the interrupted apps back, even if this
		// service is itself being replaced. Stay inside TimeoutStopSec.
		s.Log.Print("waiting for an interrupted backup to bring its apps back")
		grace = 20 * time.Minute
	}
	finished := make(chan struct{})
	go func() { requests.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(grace):
		if captures.Load() > 0 {
			return errors.New("an interrupted backup did not finish its restart before shutdown")
		}
		s.Log.Printf("some requests did not end within %s of the stop", grace)
	}
	return nil
}

// caller works out who a user ID is to hive: root, the owner that the
// settings name, a zone, or anybody else.
func (s *Server) caller(uid int) rights.Caller {
	if uid < 0 {
		return rights.Caller{Kind: rights.Other, UID: -1}
	}
	owner := ""
	if conf, err := s.settings(); err == nil {
		owner = conf.Owner
	}
	var users []rights.User
	list, _, err := s.accounts()
	if err != nil {
		s.Log.Printf("the users of the machine could not be read: %v", err)
	}
	for _, u := range list {
		users = append(users, rights.User{Name: u.Name, UID: u.UID})
	}
	return rights.Who(uid, owner, users)
}

// accounts returns the users and groups of the machine, which are kept for
// a short time (accounts).
func (s *Server) accounts() ([]state.User, []state.Group, error) {
	return s.known.read(s.State, s.UsersFor)
}

// zoneRights reads what each zone may ask, as "hive apply" installed it.
// It is what the machine has, not what the config folder says: a line that
// was edited there counts from the next apply on. A table that cannot be
// read gives no zone anything.
func (s *Server) zoneRights() rights.Table {
	if s.RightsPath == "" {
		return nil
	}
	content, err := os.ReadFile(s.RightsPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil // a machine where no apply has installed one
	}
	if err != nil {
		s.Log.Printf("the rights of the zones cannot be read, so no zone has any: %v", err)
		return nil
	}
	table, problems := rights.ParseTable(content)
	if len(problems) > 0 {
		s.Log.Printf("the rights of the zones in %s cannot be read, so no zone has any: %s \"hive apply\" writes the file again.", s.RightsPath, strings.Join(problems, " "))
		return nil
	}
	return table
}

func (s *Server) settings() (settings.Settings, error) {
	content, err := os.ReadFile(s.SettingsPath)
	if err != nil {
		return settings.Settings{}, fmt.Errorf("hive's settings cannot be read: %w", err)
	}
	conf, problems := settings.Parse(s.SettingsPath, content)
	if len(problems) > 0 {
		return settings.Settings{}, errors.New("hive's settings have problems: " + strings.Join(problems, " "))
	}
	return conf, nil
}

// Handler is the service as an HTTP handler.
//
// The path selects the action. Requests with bodies are refused.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	route := func(method, path string, action rights.Action, handle func(http.ResponseWriter, *http.Request)) {
		mux.HandleFunc(method+" "+path, func(w http.ResponseWriter, r *http.Request) {
			caller := peerOf(r).who(s)
			// A shell command can include private arguments. Record the
			// operation and app for allowed and denied calls, never the argv.
			uri := r.URL.RequestURI()
			if path == wire.Shell {
				uri = path
				if app := r.URL.Query().Get("app"); zone.ValidName(app) {
					uri += "?app=" + app
				}
			}
			asked := short(r.Method+" "+uri, 200)
			var zones rights.Table
			if caller.Kind == rights.Zone {
				zones = s.zoneRights()
			}
			if ok, why := rights.May(caller, action, zones); !ok {
				s.Log.Printf("REFUSED %s: %s", caller, asked)
				fail(w, http.StatusForbidden, why)
				return
			}
			s.Log.Printf("%s: %s", caller, asked)
			if r.ContentLength != 0 {
				fail(w, http.StatusBadRequest, "This request of hive's service has no body.")
				return
			}
			// A stray group selector on an update must never mean "all".
			q, err := url.ParseQuery(r.URL.RawQuery)
			if err != nil {
				fail(w, http.StatusBadRequest, "Invalid request options.")
				return
			}
			if path != wire.Apply && path != wire.PreviewApply && q.Has("scope") {
				fail(w, http.StatusBadRequest, "Only a scoped apply accepts scope.")
				return
			}
			if q.Has("group") {
				fail(w, http.StatusBadRequest, "Unsupported query parameter: group.")
				return
			}
			// A new mutation is denied even when the owner has reconnected
			// or systemd restarted us during an import. Read-only inspection
			// and recovery itself stay available.
			if method == http.MethodPost && path != wire.PreviewApply &&
				path != wire.BackupRestore && path != wire.RecoveryRelease && s.Hold.Active() {
				fail(w, http.StatusConflict, "Recovery is held. Use hive backup restore and hive recovery release.")
				return
			}
			handle(w, r)
		})
	}
	route("GET", wire.Status, rights.Status, s.status)
	route("GET", wire.Version, rights.Hello, func(w http.ResponseWriter, _ *http.Request) {
		info, err := buildinfo.Current()
		if err != nil {
			answer(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(info)
	})
	route("GET", wire.Storage, rights.Storage, s.storage)
	route("GET", wire.Recovery, rights.Recovery, s.recovery)
	route("POST", wire.Recovery, rights.Recovery, s.recovery)
	route("POST", wire.UpdateOnly, rights.Recovery, s.recovery)
	route("GET", wire.History, rights.History, s.history)
	route("GET", wire.HistoryZone, rights.History, s.history)
	route("GET", wire.Logs, rights.Logs, s.logs)
	route("GET", wire.LogsZone, rights.Logs, s.logs)
	route("GET", wire.Check, rights.Check, s.check)
	route("POST", wire.Restart, rights.Restart, s.restart)
	route("POST", wire.Signal, rights.Update, s.update)
	route("POST", wire.SignalResult, rights.Update, s.update)
	route("POST", wire.UpdateAll, rights.Recovery, s.update)
	route("POST", wire.UpdateAllResult, rights.Recovery, s.update)
	route("POST", wire.UpdateZone, rights.Recovery, s.update)
	route("POST", wire.UpdateZoneResult, rights.Recovery, s.update)
	route("POST", wire.RestartResult, rights.Restart, s.restart)
	route("POST", wire.Shell, rights.Shell, s.shell)
	route("POST", wire.PreviewApply, rights.DryRun, s.apply)
	route("POST", wire.Apply, rights.Apply, s.apply)
	route("GET", wire.Prune, rights.Prune, s.gone)
	route("POST", wire.Prune, rights.Prune, s.prune)
	route("POST", wire.BackupCapture, rights.Backup, s.backupCapture)
	route("POST", wire.BackupRestore, rights.Backup, s.backupRestore)
	route("GET", wire.RecoveryRelease, rights.Backup, s.recoveryPreview)
	route("POST", wire.RecoveryRelease, rights.Backup, s.recoveryRelease)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A body that is announced is read by nobody, and its connection
		// is closed after the answer. The HTTP server would first wait for
		// what is left of the body, for as long as the caller likes: the
		// time for that is over at once.
		if r.ContentLength != 0 {
			w.Header().Set("Connection", "close")
			http.NewResponseController(w).SetReadDeadline(time.Now())
		}
		mux.ServeHTTP(w, r)
	})
}

// short cuts a text that a caller chose to n bytes at most, for the log.
func short(text string, n int) string {
	if len(text) <= n {
		return text
	}
	return fmt.Sprintf("%s... (%d bytes, cut)", strings.ToValidUTF8(text[:n], ""), len(text))
}

// fail answers with a sentence for the person who asked.
func fail(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(wire.Error{Error: message})
}

// machine is the config folder and what follows from it on this machine.
type machine struct {
	folder  string
	cfg     *config.Config
	desired *plan.Desired
	// created says which zones have their user.
	created map[string]bool
}

// problem is an error to show the caller as it is, with an HTTP status.
type problem struct {
	status  int
	message string
}

func (p *problem) Error() string { return p.message }

// answer sends an error to the caller: a problem as it is, anything else
// as a failure of the service.
func answer(w http.ResponseWriter, err error) {
	if p, ok := errors.AsType[*problem](err); ok {
		fail(w, p.status, p.message)
		return
	}
	fail(w, http.StatusInternalServerError, err.Error())
}

// load reads the config folder that the settings name and works out the
// zones of this machine.
func (s *Server) load() (*machine, error) {
	conf, err := s.settings()
	if err != nil {
		return nil, &problem{http.StatusInternalServerError, err.Error() + " Set hive up again: sudo hive setup"}
	}
	return s.loadFolder(conf.Config, conf)
}

// loadFolder reads a config folder. conf is the machine's settings: the DNS
// servers that zones may ask, which the firewall table of the plan is
// written from, the memory that a zone may take, and the owner, whose
// folders apps may share.
func (s *Server) loadFolder(folder string, conf settings.Settings) (*machine, error) {
	if info, err := os.Stat(folder); err != nil || !info.IsDir() {
		return nil, &problem{http.StatusInternalServerError, fmt.Sprintf("The config folder %s does not exist or is not a folder.", folder)}
	}
	m := &machine{folder: folder, created: map[string]bool{}}
	bad := func(problems []string) error {
		return &problem{http.StatusConflict, fmt.Sprintf("The config in %s has problems:\n  %s\nSee: hive apply --all --dry-run", folder, strings.Join(problems, "\n  "))}
	}
	var problems []string
	if m.cfg, problems = config.Load(os.DirFS(folder)); len(problems) > 0 {
		return nil, bad(problems)
	}
	users, groups, err := s.accounts()
	if err != nil {
		return nil, err
	}
	if _, m.desired, problems = reconcile.Desired(m.cfg, folder, users, groups, conf.DNS, conf.Memory, conf.Private, conf.Owner); len(problems) > 0 {
		return nil, bad(problems)
	}
	for _, z := range m.desired.Zones {
		m.created[z.Name] = slices.ContainsFunc(users, func(u state.User) bool { return u.Name == z.User })
	}
	return m, nil
}

// app finds an app of the config by its name.
func (m *machine) app(name string) (*plan.Zone, *plan.App, error) {
	if refusal := zone.NotAName("an app", name); refusal != "" {
		return nil, nil, &problem{http.StatusBadRequest, refusal}
	}
	var names []string
	for i := range m.desired.Zones {
		z := &m.desired.Zones[i]
		for j := range z.Apps {
			if z.Apps[j].Name == name {
				return z, &z.Apps[j], nil
			}
			names = append(names, z.Apps[j].Name)
		}
	}
	list := "The config has no app."
	if len(names) > 0 {
		list = "The apps are: " + strings.Join(names, ", ") + "."
	}
	return nil, nil, &problem{http.StatusNotFound, fmt.Sprintf("There is no app %s in %s. %s", name, m.folder, list)}
}

// ready finds an app and checks that its zone can be asked: the zone's user
// exists. A zone that is stopped is found out by asking it.
func (s *Server) ready(name string) (*machine, *plan.Zone, *plan.App, error) {
	m, err := s.load()
	if err != nil {
		return nil, nil, nil, err
	}
	z, app, err := m.app(name)
	if err != nil {
		return nil, nil, nil, err
	}
	if !m.created[z.Name] {
		return nil, nil, nil, &problem{http.StatusConflict, fmt.Sprintf("The zone %s of the app %s is not created. User %s is missing. %s", z.Name, name, z.User, look.MissingZoneAdvice(z.Name).Inline())}
	}
	return m, z, app, nil
}

// stopped says that a zone does not run, for the caller.
func stopped(z *plan.Zone) error {
	return &problem{http.StatusConflict, fmt.Sprintf("The zone %s is stopped: its user manager, %s, does not run. \"hive apply\" starts it.", z.Name, z.Manager)}
}
