package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/zone"
)

// liveCapture is the machine of a capture: the service's own config,
// zones, Podman and release records.
type liveCapture struct{ s *Server }

var _ captureMachine = liveCapture{}

func (m liveCapture) plan(ctx context.Context, scope backup.Scope) (backup.Plan, error) {
	return m.s.backupPlan(ctx, scope)
}

// backupPlan builds a backup plan from the same inputs as the owner's
// client (cli gatherPlan): the installed configuration, the live storage
// inventory and the unmeasured status of the whole host, each as the
// client receives it in JSON. Equal machines give equal plans.
func (s *Server) backupPlan(ctx context.Context, scope backup.Scope) (backup.Plan, error) {
	m, err := s.load()
	if err != nil {
		return backup.Plan{}, err
	}
	status, err := (&looker{s: s, diagnose: true, unmeasured: true}).look(ctx, "")
	if err != nil {
		return backup.Plan{}, err
	}
	// Another inventory ends within its own time limit.
	s.storageScan.Lock()
	live, err := s.liveStorage(ctx)
	s.storageScan.Unlock()
	if err != nil {
		return backup.Plan{}, err
	}
	if err := asReceived(&status); err != nil {
		return backup.Plan{}, err
	}
	if err := asReceived(&live); err != nil {
		return backup.Plan{}, err
	}
	switch {
	case status.Config != m.folder:
		return backup.Plan{}, errors.New("the configuration folder changed while it was read")
	case status.ConfigError != "":
		return backup.Plan{}, errors.New("the configuration cannot be read")
	}
	declared, ok := look.InspectStorage(m.folder, m.desired, "", "")
	if !ok {
		return backup.Plan{}, errors.New("cannot list the declared storage")
	}
	live.Compare(declared)
	live.CompareViews(m.desired)
	return backup.Build(m.cfg, declared, live, status, scope), nil
}

// asReceived replaces v with what a client decodes of its JSON.
func asReceived[T any](v *T) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var fresh T
	if err := json.Unmarshal(data, &fresh); err != nil {
		return err
	}
	*v = fresh
	return nil
}

func (m liveCapture) zone(name string) (captureZone, error) {
	mm, err := m.s.load()
	if err != nil {
		return captureZone{}, err
	}
	for i := range mm.desired.Zones {
		z := &mm.desired.Zones[i]
		if z.Name != name {
			continue
		}
		if !mm.created[z.Name] {
			return captureZone{}, fmt.Errorf("zone %s is not created", name)
		}
		cz := captureZone{Name: z.Name, UID: z.UID, desired: z}
		for _, a := range z.Apps {
			if a.Unit != a.Name+".service" {
				return captureZone{}, fmt.Errorf("unexpected unit for app %s", a.Name)
			}
			cz.Apps = append(cz.Apps, captureApp{Name: a.Name, Unit: a.Unit})
		}
		return cz, nil
	}
	return captureZone{}, fmt.Errorf("no zone %s in the configuration", name)
}

func (m liveCapture) checkStarts(ctx context.Context, z captureZone, apps []backup.App) error {
	return m.s.checkStarts(ctx, z.desired, apps)
}

func (m liveCapture) account(name string) (int, bool, error) {
	users, _, err := m.s.accounts()
	if err != nil {
		return 0, false, err
	}
	for _, u := range users {
		if actual, ok := u.ZoneName(); ok && actual == name {
			return u.UID, true, nil
		}
	}
	return 0, false, nil
}

// look reads the units and containers of a zone in one question, as
// "hive status" does, without measuring.
func (m liveCapture) look(ctx context.Context, z captureZone) (look.Zone, error) {
	pz := z.desired
	if pz == nil {
		pz = &plan.Zone{Name: z.Name, UID: z.UID}
		for _, a := range z.Apps {
			pz.Apps = append(pz.Apps, plan.App{Name: a.Name, Unit: a.Unit})
		}
	}
	answers := (&looker{s: m.s, unmeasured: true}).zone(ctx, pz)
	if answers.State != look.ZoneRunning {
		return look.Zone{}, fmt.Errorf("zone %s is %s: %s", z.Name, answers.State, answers.Note)
	}
	of := look.ZoneOf{Name: pz.Name, User: pz.User, UID: pz.UID}
	for _, a := range pz.Apps {
		of.Apps = append(of.Apps, look.AppOf{Name: a.Name, Unit: a.Unit, Ports: a.Ports, Start: a.Start})
	}
	picture := look.Build(m.s.Now(), "", []look.ZoneOf{of}, map[string]look.ZoneAnswers{pz.Name: answers})
	return picture.Zones[0], nil
}

func (m liveCapture) volumes(ctx context.Context, z captureZone) (look.StorageZone, error) {
	left := storageBudget
	sz := m.s.zoneStorage(ctx, z.Name, z.UID, &left)
	if sz.Problem != "" {
		return sz, errors.New(sz.Problem)
	}
	return sz, nil
}

// systemctl stops or starts the given app units of a zone in one job
// transaction. The units are names that the service derived itself.
func (m liveCapture) systemctl(ctx context.Context, uid int, verb string, units []string) error {
	if verb != "stop" && verb != "start" || len(units) == 0 {
		return fmt.Errorf("unexpected systemctl %s", verb)
	}
	for _, u := range units {
		if name, ok := strings.CutSuffix(u, ".service"); !ok || !zone.ValidName(name) {
			return fmt.Errorf("unexpected unit %q", u)
		}
	}
	command := append([]string{"systemctl", "--user", verb, "--"}, units...)
	// ctx bounds it; askFor's own limit is not the one.
	_, said, status, err := m.s.askFor(ctx, 24*time.Hour, uid, false, command...)
	if err != nil {
		return err
	}
	if status != 0 {
		m.s.Log.Printf("systemctl %s in the zone of user %d: status %d: %s", verb, uid, status, short(strings.TrimSpace(said), 500))
		return &systemctlFailed{status: status}
	}
	return nil
}

func (m liveCapture) release(k recovery.Key) (recovery.Record, error) {
	if m.s.Releases == nil {
		return recovery.Record{}, errors.New("the release store is unavailable")
	}
	return m.s.Releases.Read(k)
}

func (m liveCapture) volumeBytes(ctx context.Context, uid int, name string) (int64, error) {
	return m.s.volumeBytes(ctx, uid, name)
}

// imageBytes estimates a separate archive for this exact image. Layers
// shared with another image are written again in that image's archive.
// As for volumes, leave room for headers and metadata. Streaming still
// enforces the byte budget even when Podman underestimates the size.
func (m liveCapture) imageBytes(ctx context.Context, uid int, id string) (int64, error) {
	if !zone.IsUID(uid) || !recovery.ValidImageID(id) {
		return 0, errors.New("invalid image or zone")
	}
	out, _, code, err := m.s.askFor(ctx, imageStep, uid, true,
		"podman", "image", "inspect", "--format", "{{.Id}} {{.Size}}", id)
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(out)
	if code != 0 || len(fields) != 2 || fields[0] != id {
		return 0, errors.New("cannot confirm the image to measure")
	}
	size, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || size < 0 || size > math.MaxInt64-size/8-(1<<20) {
		return 0, errors.New("invalid image size")
	}
	return size + size/8 + (1 << 20), nil
}

func (m liveCapture) saveVolume(ctx context.Context, uid int, name string, cold bool, dst io.Writer) error {
	return m.s.saveVolume(ctx, uid, name, cold, dst)
}

func (m liveCapture) saveImage(ctx context.Context, uid int, id string, dst io.Writer) (string, error) {
	return m.s.saveImage(ctx, uid, id, dst)
}
