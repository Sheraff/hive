package execute

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Sheraff/hive/internal/inzone"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/program"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/rights"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/zone"
)

// LocalImages connects the configured owner's rootless store to exactly
// one zone. The service accepts neither an archive nor an image path.
func (Real) LocalImages(ctx context.Context, z *plan.Zone) recovery.LocalStore {
	return localImages{ctx: ctx, owner: z.LocalOwnerUID, uid: z.UID}
}

type localImages struct {
	ctx        context.Context
	owner, uid int
	initial    string
}

// Leave no unbounded Podman process if the service dies. The outer
// systemd-run drops to the owner before contacting their user manager.
func ownerPodman(uid int, args ...string) []string {
	return append([]string{
		"--quiet", "--collect", "--wait", "--pipe", "--expand-environment=no", fmt.Sprintf("--uid=%d", uid),
		fmt.Sprintf("--setenv=XDG_RUNTIME_DIR=/run/user/%d", uid), "--",
		"systemd-run", "--user", "--quiet", "--collect", "--wait", "--pipe", "--expand-environment=no",
		"--property=RuntimeMaxSec=20min", "--", podman, "--remote=false",
	}, args...)
}

// Owner commands run outside the zone sandbox. Never use a zone or
// container identity here, even if a local account has that numeric ID.
func validLocalOwner(uid int) bool {
	_, _, belongsToZone := rights.ZoneOf(uid)
	return uid > 0 && !belongsToZone
}

func (l localImages) valid() bool {
	return validLocalOwner(l.owner) && zone.IsUID(l.uid)
}

func (l localImages) Resolve(tag string) (string, error) {
	if !l.valid() || !recovery.ValidLocalSource(tag) {
		return "", errors.New("invalid local image source or owner")
	}
	if l.initial != "" {
		return l.initial, nil
	}
	args := ownerPodman(l.owner, "image", "inspect", "--format", "{{.Id}}", tag)
	out, err := command{}.run(inzone.Program, args...)
	image := strings.TrimSpace(out)
	if err != nil || !recovery.ValidImageID(image) {
		return "", errors.New("owner store unavailable or invalid local image ID")
	}
	return image, nil
}

// Saving by full ID produces an unnamed OCI image, even when the owner
// has multiple names for it. Loading a named tag could overwrite another
// app's boot tag before the controller had a chance to verify the image.
func (l localImages) Transfer(id string) error {
	if !l.valid() || !recovery.ValidImageID(id) {
		return errors.New("invalid local image transfer")
	}
	dropIn, runs, err := state.ZoneRuns(l.uid)
	if err != nil || !runs {
		return errNotRunning
	}
	save := ownerPodman(l.owner, "save", "--quiet", "--format", "oci-archive", id)
	load, err := inzone.Command(l.uid, dropIn, "/usr/bin/timeout", "--kill-after=5", "20m", podman, "--remote=false", "load", "--quiet")
	if err != nil {
		return err
	}
	return program.Pipe(l.ctx, long, inzone.Program, save, load)
}
