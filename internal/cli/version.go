package cli

import (
	"context"
	"fmt"
	"time"

	"github.com/Sheraff/hive/internal/buildinfo"
	"github.com/Sheraff/hive/internal/wire"
)

type versions struct {
	Client  buildinfo.Info  `json:"client"`
	Service *buildinfo.Info `json:"service,omitempty"`
	Match   *bool           `json:"match,omitempty"`
}

func version(env Env, o options, rest []string) int {
	if len(rest) != 0 {
		return usage(env, "hive version takes no arguments. Use --service to compare the running service.")
	}
	info, err := buildinfo.Current()
	if err != nil {
		return failed(env, err)
	}
	result := versions{Client: info}
	if o.compareService {
		c, ok := asked(env, "version --service")
		if !ok {
			return exitRefused
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var remote buildinfo.Info
		if err := c.JSON(ctx, "GET", wire.Version, nil, &remote); err != nil {
			return failed(env, fmt.Errorf("cannot compare Hive builds (older services lack this check): %w", err))
		}
		same := info.SHA256 == remote.SHA256
		result.Service, result.Match = &remote, &same
	}
	if o.json {
		if document(env, result) != exitDone {
			return exitRefused
		}
	} else {
		show := func(label string, b buildinfo.Info) {
			fmt.Fprintf(env.Stdout, "%s SHA-256 %s\n", label, b.SHA256)
			if b.Revision != "" {
				suffix := ""
				if b.Modified {
					suffix = " (modified checkout)"
				}
				fmt.Fprintf(env.Stdout, "  Git %s%s\n", b.Revision, suffix)
			}
		}
		show("Client", info)
		if result.Service != nil {
			show("Service", *result.Service)
			if *result.Match {
				fmt.Fprintln(env.Stdout, "Client and service binaries match.")
			}
		}
	}
	if result.Match != nil && !*result.Match {
		return failed(env, fmt.Errorf("Hive binaries differ. Verify the intended build and service before making changes."))
	}
	return exitDone
}
