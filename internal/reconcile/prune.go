package reconcile

import (
	"bufio"
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/zone"
)

// Prune deletes only zones whose config folders have been removed.
// With no names, the local owner must confirm each zone.
func Prune(env Env, names []string) int {
	var o Request
	if status, ok := mayChange(env, &o, "prune"); !ok {
		return status
	}
	// Only the folders count here. The zones' IDs are not worked out: a
	// zone to delete may be the very thing that stands in their way.
	m, ok := loadConfig(env, o, ReadSettings(env))
	if !ok {
		return exitRefused
	}
	users, err := env.State.Users()
	if err != nil {
		unreadable(env, err)
		return exitRefused
	}
	candidates, err := GoneZones(m.Config, users, names)
	if err != nil {
		fmt.Fprintln(env.Stderr, look.Bad(env.Stderr, fmt.Sprintf("hive prune refuses: %v. Nothing was deleted.", err)))
		return exitRefused
	}
	gone := map[string]state.User{} // by zone name
	var order []string
	for _, u := range candidates {
		name := strings.TrimPrefix(u.Name, zone.UserPrefix)
		gone[name] = u
		order = append(order, name)
	}

	out := env.Stdout
	if len(names) > 0 {
		var problems []string
		for _, name := range names {
			switch _, isGone := gone[name]; {
			case HasZone(m.Config, name):
				problems = append(problems, fmt.Sprintf("The zone %s has its folder, %s/zones/%s. Only removed zones can be pruned. Review hive storage --live and backups before removing a zone.", name, m.Folder, name))
			case !isGone:
				problems = append(problems, fmt.Sprintf("There is no zone %s: no user %s with an ID from %d to %d.", name, zone.User(name), zone.UIDFirst, zone.UIDLast))
			}
		}
		if len(problems) > 0 {
			List(env.Stderr, "hive prune refuses, for", "reason", problems)
			fmt.Fprintln(env.Stderr, look.Bold(env.Stderr, "Nothing was deleted."))
			return exitRefused
		}
	} else {
		if len(order) == 0 {
			NothingToPrune(out, m.Folder)
			return exitDone
		}
		var candidates []GoneZone
		for _, name := range order {
			candidates = append(candidates, GoneZone{name, gone[name].Name, gone[name].UID, gone[name].Home})
		}
		names = AskWhich(env, candidates, "sudo hive prune")
	}

	failed := 0
	for _, name := range names {
		u, isGone := gone[name]
		if !isGone {
			continue // named twice
		}
		delete(gone, name)
		if err := env.Machine.DeleteZone(u); err != nil {
			failed++
			if w, ok := env.Stderr.(look.Terminal); ok {
				look.Headline(w, "FAILED", name, "The zone may be partially deleted.")
				fmt.Fprintln(w, err)
				look.PrintSuggestions(w, []look.Suggestion{{
					Purpose: "Only after checking what remains of " + u.Name + " and reviewing backups, retry permanent deletion without a prompt.",
					Command: "hive prune --zone " + name,
				}})
			} else {
				fmt.Fprintf(env.Stderr, "FAILED: the zone %s was not deleted, or not all of it: %v\nLook at what is left of %s, then run \"hive prune --zone %s\" again.\n", name, err, u.Name, name)
			}
			continue
		}
		if _, ok := out.(look.Terminal); ok {
			look.Headline(out, "DELETED", name, "Removed the account, containers, settings and home.")
			pruneFields(out, u.Name, u.UID, u.Home)
		} else {
			fmt.Fprintf(out, "Deleted the zone %s: the user %s (ID %d), its containers, its settings and %s.\n", name, u.Name, u.UID, u.Home)
		}
	}
	if failed > 0 {
		return exitRefused
	}
	return exitDone
}

// NothingToPrune is shared by the local and service-backed commands.
func NothingToPrune(w io.Writer, folder string) {
	fmt.Fprintf(w, "Nothing to delete: every zone on this machine has its folder in %s.\n", look.Bold(w, folder+"/zones"))
}

func pruneFields(w io.Writer, user string, uid int, home string) {
	look.Fields(w, [][2]string{
		{"Account", fmt.Sprintf("%s (ID %d)", user, uid)},
		{"Home", home},
	})
}

// GoneZones checks a whole requested batch before offering or deleting
// any of it. With no names, review every candidate for the prompt.
func GoneZones(cfg *config.Config, users []state.User, names []string) ([]state.User, error) {
	sorted := append([]state.User{}, users...)
	// Stable: two user names can have one ID.
	slices.SortStableFunc(sorted, func(a, b state.User) int { return cmp.Compare(a.UID, b.UID) })
	var gone []state.User
	for _, u := range sorted {
		name, isZone := strings.CutPrefix(u.Name, zone.UserPrefix)
		if !isZone || !zone.IsUID(u.UID) || HasZone(cfg, name) || len(names) > 0 && !slices.Contains(names, name) {
			continue
		}
		if err := u.CheckPrune(users); err != nil {
			return nil, err
		}
		gone = append(gone, u)
	}
	return gone, nil
}

// GoneZone is a zone that "hive prune" asks about.
type GoneZone struct {
	Name, User string
	UID        int
	Home       string
}

// AskWhich asks about each zone whose folder is gone, and returns the names
// of those to delete: the ones whose name was typed. command is how prune
// is run on this machine, for the advice.
func AskWhich(env Env, candidates []GoneZone, command string) []string {
	out := env.Stdout
	var names []string
	answers := bufio.NewReader(env.Stdin)
	for _, z := range candidates {
		if _, ok := out.(look.Terminal); ok {
			look.Headline(out, "PRUNE", z.Name, "The folder zones/"+z.Name+" is gone.")
			pruneFields(out, z.User, z.UID, z.Home)
			look.Warn(out, "This removes the zone's containers, images, volumes and home.\nThis cannot be undone.")
			fmt.Fprint(out, look.Bold(out, look.Prose(out, "Type the zone's name to delete it, or nothing to keep it: ", 0)))
		} else {
			fmt.Fprintf(out, "%s (ID %d) has no folder zones/%s any more.\nDeleting it deletes its containers, images and volumes, and its home, %s. This cannot be undone.\nType the zone's name to delete it, or nothing to keep it: ", z.User, z.UID, z.Name, z.Home)
		}
		answer, err := answers.ReadString('\n')
		switch {
		case strings.TrimSpace(answer) == z.Name:
			names = append(names, z.Name)
		case err != nil && strings.TrimSpace(answer) == "":
			fmt.Fprintf(out, "\nNo answer: %s was kept. Review backups before running %s again.\n", look.Bold(out, z.Name), look.Command(out, command))
		default:
			fmt.Fprintf(out, "%s was kept.\n", look.Bold(out, z.Name))
		}
	}
	return names
}
