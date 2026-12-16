package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Sheraff/hive/internal/look"
)

// All operands come from Podman in this same zone. Only names, destinations,
// access flags and states leave the zone. No options, host paths or contents.
// MountCount is zero even for local volumes in active containers on 5.4.2.
const storageScript = `
set -efu
ids=$(/usr/bin/podman ps --all --quiet --no-trunc)
set -- $ids
[ "$#" -le 128 ] || exit 99
if [ "$#" -gt 0 ]; then
/usr/bin/podman container inspect --format '{{$c := .}}{{range .Mounts}}{{if eq .Type "volume"}}{"name":{{json .Name}},"container":{{json $c.Name}},"state":{{json $c.State.Status}},"target":{{json .Destination}},"rw":{{.RW}}}{{println}}{{end}}{{end}}' -- "$@"
fi
/usr/bin/podman volume inspect --all --format '{"name":{{json .Name}},"anonymous":{{.Anonymous}}}'
after=$(/usr/bin/podman ps --all --quiet --no-trunc)
[ "$ids" = "$after" ]
`

// storage answers only the owner and root. A deleted app or a removed
// declaration can leave volumes in any surviving zone account.
func (s *Server) storage(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		fail(w, http.StatusBadRequest, "The live inventory takes no arguments.")
		return
	}
	if !s.storageScan.TryLock() {
		fail(w, http.StatusConflict, "Another storage inventory is running.")
		return
	}
	defer s.storageScan.Unlock()
	result, err := s.liveStorage(r.Context())
	if err != nil {
		answer(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

// storageBudget is how much Podman metadata one inventory reads in all.
const storageBudget = 4 << 20

// liveStorage is one bounded inventory of the volumes of every zone account
// and of the mounted host views, as GET /v1/storage answers it. The caller
// holds storageScan. Only an unreadable list of accounts is an error; what
// a zone cannot answer is said in its row, and the result is then not
// Complete.
func (s *Server) liveStorage(ctx context.Context) (look.LiveStorage, error) {
	users, _, err := s.accounts()
	if err != nil {
		return look.LiveStorage{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	result := look.LiveStorage{Source: "podman", Time: s.Now(), Complete: true, Zones: []look.StorageZone{}}
	result.ViewSource = "mountinfo"
	result.Views = []look.LiveView{}
	mounts, err := s.State.ViewMounts()
	if err != nil {
		result.ViewProblem = "Cannot verify host views from the mount table. Check the service mount namespace and inventory limits."
		result.Complete = false
	} else {
		for name, m := range mounts {
			access := "rw"
			if m.ReadOnly {
				access = "ro"
			}
			result.Views = append(result.Views, look.LiveView{View: name, Access: access, DeclaredAccess: "unknown"})
		}
		slices.SortFunc(result.Views, func(a, b look.LiveView) int { return strings.Compare(a.View, b.View) })
	}
	left := storageBudget
	for _, u := range users {
		name, ok := u.ZoneName()
		if !ok {
			continue
		}
		z := s.zoneStorage(ctx, name, u.UID, &left)
		result.Complete = result.Complete && z.Problem == ""
		result.Zones = append(result.Zones, z)
	}
	return result, nil
}

// zoneStorage lists the named volumes of one zone account and every
// container that references them, from the zone's own Podman, without
// waking a stopped zone. left is what remains of the inventory's budget.
func (s *Server) zoneStorage(ctx context.Context, name string, uid int, left *int) look.StorageZone {
	z := look.StorageZone{Zone: name}
	if ctx.Err() != nil || *left <= 0 {
		z.Problem = "Inventory budget exhausted."
		return z
	}
	out, _, code, err := s.askFor(ctx, 5*time.Second, uid, true, "sh", "-c", storageScript, "hive-storage")
	*left -= len(out)
	switch {
	case errors.Is(err, ErrZoneStopped):
		z.Problem = "Zone stopped. No live observations."
	case err != nil || code != 0 || *left < 0:
		z.Problem = "Cannot read bounded Podman metadata. Retry after updates settle."
	default:
		if err := z.ParseVolumes(out); err != nil {
			z.Problem = err.Error()
		}
	}
	return z
}

// A named volume may be anonymous, unused or left behind by a deleted
// app. Compare every requested name against one inventory without waking
// a stopped zone. Nothing supplied by the caller is passed to the zone.
func (s *Server) volumeAbsent(ctx context.Context, zone string, uid int, names []string) error {
	users, _, err := s.accounts()
	if err != nil {
		return fmt.Errorf("cannot verify the account for zone %s", zone)
	}
	for _, u := range users {
		if actual, ok := u.ZoneName(); !ok || actual != zone || u.UID != uid {
			continue
		}
		out, _, code, err := s.askFor(ctx, 5*time.Second, uid, true, "/usr/bin/podman", "volume", "ls", "--format", "{{.Name}}")
		if err != nil || code != 0 {
			return fmt.Errorf("cannot verify volume names in zone %s. Check hive storage --live", zone)
		}
		requested := make(map[string]bool, len(names))
		for _, name := range names {
			requested[name] = true
		}
		for row := range strings.Lines(out) {
			if name := strings.TrimSpace(row); requested[name] {
				return fmt.Errorf("volume %s already exists in zone %s and may hold data. Review hive storage --live or choose a new --volume-name", name, zone)
			}
		}
		return nil
	}
	return fmt.Errorf("no installed account for zone %s. Review the zone setup separately", zone)
}
