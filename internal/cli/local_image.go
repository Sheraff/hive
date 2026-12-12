package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
)

type localBuild struct {
	id    string
	ports []int
}

func (env Env) localBuild(desired *plan.Desired, source string) (localBuild, error) {
	if desired == nil || env.InspectLocal == nil {
		return localBuild{}, errors.New("The owner's image store was not checked.")
	}
	out, err := env.InspectLocal(desired.Sharing.Owner, source)
	if err != nil {
		return localBuild{}, err
	}
	id, raw, _ := strings.Cut(strings.TrimSpace(out), " ")
	var exposed map[string]struct{}
	if !recovery.ValidImageID(id) || json.Unmarshal([]byte(raw), &exposed) != nil {
		return localBuild{}, errors.New("Could not read the local image ID and exposed ports.")
	}
	build := localBuild{id: id}
	for key := range exposed {
		number, tcp := strings.CutSuffix(key, "/tcp")
		port, err := strconv.ParseUint(number, 10, 16)
		if tcp && err == nil && port > 0 && strconv.FormatUint(port, 10) == number {
			build.ports = append(build.ports, int(port))
		}
	}
	slices.Sort(build.ports)
	return build, nil
}

func (build localBuild) httpPort() (string, error) {
	switch len(build.ports) {
	case 0:
		return "", errors.New("The image declares no TCP port. Specify the HTTP port with --port.")
	case 1:
		return strconv.Itoa(build.ports[0]), nil
	}
	choices := make([]string, len(build.ports))
	for i, port := range build.ports {
		choices[i] = strconv.Itoa(port)
	}
	return "", fmt.Errorf("The image declares several TCP ports (%s). Choose the HTTP port with --port.", strings.Join(choices, ", "))
}
