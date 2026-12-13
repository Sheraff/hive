package config

import (
	"fmt"
	"strings"
)

// DraftVolume pairs a named volume with its mount point in the container.
type DraftVolume struct {
	Name   string `json:"name"`
	Target string `json:"target"`
}

// DraftContainer renders the standard Quadlet for hive new.
type DraftContainer struct {
	Name, Image    string
	Publish, Check string
	Volumes        []DraftVolume
	Environment    []string
	After          string
	Network        bool
}

func (d DraftContainer) Render() string {
	var order, network string
	if d.After != "" {
		order = fmt.Sprintf("Wants=%[1]s.service\nAfter=%[1]s.service\n", d.After)
	}
	if d.Network {
		network = "Network=" + NetworkFile + "\n"
	}
	var options strings.Builder
	for _, v := range d.Volumes {
		fmt.Fprintf(&options, "Volume=%s:%s\n", v.Name, v.Target)
	}
	for _, assignment := range d.Environment {
		fmt.Fprintf(&options, "Environment=%s\n", assignment)
	}
	return fmt.Sprintf(containerTemplate, d.Name, d.Image, d.Publish, d.Check, options.String(), order, network)
}

const containerTemplate = `[Unit]
Description=%[1]s
%[6]s
[Container]
ContainerName=%[1]s
Image=%[2]s
%[3]s%[5]s%[7]sUser=1000:1000
ReadOnly=true
DropCapability=ALL
NoNewPrivileges=true
RunInit=true
HealthCmd=%[4]s
HealthInterval=30s
HealthTimeout=5s
HealthStartupCmd=%[4]s
HealthStartupInterval=2s
HealthStartupTimeout=5s

[Service]
Restart=on-failure
TimeoutStartSec=120
ExecStartPost=/usr/bin/podman wait --condition=healthy %%N
ExecStartPost=/usr/bin/sleep 5

[Install]
WantedBy=default.target
`
