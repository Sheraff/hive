package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/reconcile"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zone"
)

// Host operations have no access to the command line or the client socket.
func (s *Server) host(ctx context.Context, out *stream) reconcile.Env {
	changer := s.Changer
	if real, ok := changer.(execute.Real); ok {
		changer = real.ForApply()
	}
	return reconcile.Env{
		Stdout: out.Out(), Stderr: out.Err(), Stdin: strings.NewReader(""),
		SettingsPath: s.SettingsPath,
		ResolvConf:   s.ResolvConf,
		State:        s.State,
		Machine:      whileCalled{Machine: changer, ctx: ctx},
		Root:         true,
		VolumeAbsent: func(zone string, uid int, names []string) error {
			return s.volumeAbsent(ctx, zone, uid, names)
		},
		// "hive apply" ends with the checks of "hive check".
		Checks: func(fresh []string, compared *diff.Result) (look.Report, error) {
			return s.runChecks(ctx, fresh, compared)
		},
	}
}

// The route fixes the permission and whether changes are possible.
// Handler already rejected malformed query encoding and request bodies.
func (s *Server) apply(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	for key, values := range q {
		valid := len(values) == 1 && values[0] != ""
		switch key {
		case "intent", "scope", "config":
		case "new-volume":
			// Only the fresh intent accepts any names. Older services
			// refuse repeated parameters before planning a change.
			seen := make(map[string]bool)
			valid = len(values) > 0
			for _, name := range values {
				if seen[name] || !config.ValidNewVolume(name) {
					valid = false
					break
				}
				seen[name] = true
			}
		case wire.JSON, wire.NoDNSCheck:
			valid = valid && values[0] == "1"
		default:
			valid = false
		}
		if !valid {
			fail(w, http.StatusBadRequest, "Unknown, empty or repeated apply option, or invalid flag value. Use 1 for flags.")
			return
		}
	}
	req := reconcile.Request{
		DryRun: r.URL.Path != wire.Apply, JSON: q.Has(wire.JSON), NoDNSCheck: q.Has(wire.NoDNSCheck),
		Config: q.Get("config"), Scope: q.Get("scope"), NewVolumes: q["new-volume"],
	}
	switch {
	case req.Config != "" && !req.DryRun:
		fail(w, http.StatusBadRequest, fmt.Sprintf("hive apply takes no --config: it changes this machine, from the config folder that %s names.", s.SettingsPath))
		return
	case req.Config != "" && (!filepath.IsAbs(req.Config) || strings.ContainsRune(req.Config, 0)):
		fail(w, http.StatusBadRequest, "The service needs the full path of the config folder.")
		return
	case req.DryRun && req.NoDNSCheck:
		fail(w, http.StatusBadRequest, "A preview does not accept no-dns-check.")
		return
	}
	valid := false
	switch wire.ApplyIntent(q.Get("intent")) {
	case wire.ApplyAll:
		valid = req.Scope == "" && len(req.NewVolumes) == 0
	case wire.ApplyScoped:
		valid = reconcile.ValidScope(req.Scope) && len(req.NewVolumes) == 0
	case wire.ApplyFresh:
		valid = reconcile.ValidVolumeScope(req.Scope) && len(req.NewVolumes) > 0
	case wire.ApplyRefresh:
		req.Refresh = true
		valid = zone.ValidName(req.Scope) && len(req.NewVolumes) == 0 && req.Config == "" && !req.NoDNSCheck
	}
	if !valid {
		fail(w, http.StatusBadRequest, "Expected all, scoped, fresh or refresh intent with its exact guard options.")
		return
	}
	if req.DryRun {
		out := newStream(w, r)
		out.Exit(reconcile.Apply(s.host(r.Context(), out), req))
		return
	}
	s.change(w, r, "apply", func(env reconcile.Env) int { return reconcile.Apply(env, req) })
}

// change carries out a command that changes the setup of the machine
// ("hive apply", "hive prune"), alone: one at a time, and with nothing that
// acts on an app going next to it (gate). What is going when it arrives, it
// waits for, and says so; nothing new begins meanwhile.
func (s *Server) change(w http.ResponseWriter, r *http.Request, verb string, perform func(reconcile.Env) int) {
	going, idle, ok := s.gate.change()
	if !ok {
		fail(w, http.StatusConflict, busy)
		return
	}
	// Users come and go with zones: nothing of them is kept meanwhile.
	s.known.changing()
	free := func() {
		s.known.changed()
		s.gate.changed()
	}
	out := newStream(w, r)
	if len(going) > 0 {
		progress := out.Out()
		if r.URL.Query().Has(wire.JSON) {
			progress = out.Err()
		}
		message := fmt.Sprintf("hive %s waits for %s to end, and begins then. No other update and no restart begins meanwhile.", verb, strings.Join(going, ", and for "))
		fmt.Fprintln(progress, look.Muted(progress, look.Prose(progress, message, 0)))
		select {
		case <-idle:
		case <-r.Context().Done():
			// Nobody is there to read what the change would say: it does
			// not begin, and others may again.
			free()
			s.Log.Printf("the caller of \"hive %s\" left while it waited for %s: nothing was changed", verb, strings.Join(going, ", "))
			out.Exit(1)
			return
		}
	}
	// Others may begin before the caller is told how the change ended: a
	// change that is sent right after this one is not refused.
	status := 1
	func() {
		defer free()
		status = perform(s.host(r.Context(), out))
	}()
	out.Exit(status)
}

// gone answers GET /v1/prune: the zones whose folder is gone. The command
// asks about each before it sends the names to delete.
func (s *Server) gone(w http.ResponseWriter, r *http.Request) {
	conf, err := s.settings()
	if err != nil {
		answer(w, err)
		return
	}
	m, err := s.loadFolder(conf.Config, conf)
	if err != nil {
		answer(w, err)
		return
	}
	users, err := s.State.Users()
	if err != nil {
		answer(w, err)
		return
	}
	gone, err := reconcile.GoneZones(m.cfg, users, nil)
	if err != nil {
		fail(w, http.StatusConflict, fmt.Sprintf("hive prune refuses: %v. Nothing was deleted.", err))
		return
	}
	answerJSON := wire.Gone{Config: m.folder, Zones: []wire.GoneZone{}}
	for _, u := range gone {
		answerJSON.Zones = append(answerJSON.Zones, wire.GoneZone{Name: strings.TrimPrefix(u.Name, zone.UserPrefix), User: u.Name, UID: u.UID, Home: u.Home})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(answerJSON)
}

// prune answers POST /v1/prune: it deletes the zones that are named, each
// as a "zone" of the query.
func (s *Server) prune(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	names := q["zone"]
	if len(names) == 0 || len(q) != 1 {
		fail(w, http.StatusBadRequest, "Name the zones to delete.")
		return
	}
	for _, name := range names {
		if refusal := zone.NotAName("a zone", name); refusal != "" {
			fail(w, http.StatusBadRequest, refusal)
			return
		}
	}
	s.change(w, r, "prune", func(env reconcile.Env) int { return reconcile.Prune(env, names) })
}

// whileCalled changes the machine for as long as the caller is there. When
// the caller goes away, the change that is being made is finished, and no
// other is begun: the run stops between two changes, never inside one.
type whileCalled struct {
	execute.Machine
	ctx context.Context
}

func (m whileCalled) left() error {
	if m.ctx.Err() != nil {
		return fmt.Errorf("the caller went away, so hive stopped here. Run the command again: it goes on from where the machine is")
	}
	return nil
}

func (m whileCalled) Do(c diff.Change) error {
	if err := m.left(); err != nil {
		return err
	}
	return m.Machine.Do(c)
}

func (m whileCalled) Proxy(changes []diff.Change) error {
	if err := m.left(); err != nil {
		return err
	}
	return m.Machine.Proxy(changes)
}

func (m whileCalled) WaitForUnit(z *plan.Zone, unit string) error {
	if err := m.left(); err != nil {
		return err
	}
	return m.Machine.WaitForUnit(z, unit)
}

func (m whileCalled) DeleteZone(user state.User) error {
	if err := m.left(); err != nil {
		return err
	}
	return m.Machine.DeleteZone(user)
}
