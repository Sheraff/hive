package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
)

// Quadlet creates its bridge with --ignore. A pre-existing network with
// the right name need not be a bridge or have DNS. Ask Podman for both
// the network and the live attachments. Only request the fields needed
// from container inspect, which otherwise includes the environment.
const bridgeScript = `podman network inspect "$1" || exit 1
shift
podman container inspect --format '{{json .Name}} {{json .NetworkSettings.Networks}}' -- "$@"`

func (s *Server) checkBridge(ctx context.Context, z *plan.Zone) []look.Check {
	command := []string{"sh", "-c", bridgeScript, "hive-network", plan.NetworkName}
	for _, app := range z.Apps {
		if app.Network == config.NetworkFile {
			command = append(command, app.Name)
		}
	}
	out, stderr, status, err := s.ask(ctx, z.UID, true, command...)
	var problem string
	switch {
	case err != nil:
		problem = err.Error()
	case status != 0:
		problem = fmt.Sprintf("Podman could not inspect the network or its members (status %d): %s", status, strings.TrimSpace(stderr))
	default:
		problem = bridgeProblem(z, out)
	}
	return []look.Check{{Part: z.Name, What: "zone.network is a bridge with DNS and the declared members and aliases", OK: problem == "", Problem: problem}}
}

func bridgeProblem(z *plan.Zone, out string) string {
	dec := json.NewDecoder(strings.NewReader(out))
	var networks []struct {
		Name, Driver string
		DNS          bool `json:"dns_enabled"`
		Internal     bool
		Containers   map[string]struct{ Name string }
	}
	if err := dec.Decode(&networks); err != nil {
		return "Cannot read Podman's network: " + err.Error()
	}
	if len(networks) != 1 || networks[0].Name != plan.NetworkName || networks[0].Driver != "bridge" || !networks[0].DNS || networks[0].Internal {
		return "Expected " + plan.NetworkName + " to be a bridge with DNS enabled and Internal=false."
	}
	var attached []string
	for _, c := range networks[0].Containers {
		attached = append(attached, c.Name)
	}
	var wanted []string
	for _, app := range z.Apps {
		if app.Network == config.NetworkFile {
			wanted = append(wanted, app.Name)
		}
	}
	slices.Sort(attached)
	if !slices.Equal(attached, wanted) {
		return fmt.Sprintf("Podman reports members %q, expected %q.", attached, wanted)
	}

	for _, app := range z.Apps {
		if app.Network != config.NetworkFile {
			continue
		}
		var name string
		var connections map[string]struct{ Aliases []string }
		if err := dec.Decode(&name); err != nil || name != app.Name {
			return "Missing Podman network details for " + app.Name + "."
		}
		if err := dec.Decode(&connections); err != nil {
			return "Cannot read the networks of " + app.Name + ": " + err.Error()
		}
		connection, ok := connections[plan.NetworkName]
		if !ok || len(connections) != 1 {
			return app.Name + " should be attached only to " + plan.NetworkName + "."
		}
		// Podman also adds its own aliases, including the short container ID.
		for _, alias := range app.NetworkAliases {
			if !slices.Contains(connection.Aliases, alias) {
				return fmt.Sprintf("Missing alias %q on %s.", alias, app.Name)
			}
		}
	}
	return ""
}
