package look

import (
	"io"

	"github.com/Sheraff/hive/internal/config"
)

// Listing is what "hive list" shows: every zone and app of the config
// folder. Local accounts and Caddy help interpret the declarations unless
// offline. No running container, listener or unit is asked.
//
// It is also the JSON of "hive list --json". A field that Status has too
// has the same name here.
type Listing struct {
	Source            string       `json:"source"` // declared
	Offline           bool         `json:"offline,omitempty"`
	PortsProvisional  bool         `json:"portsProvisional"`  // no local account check
	HostnamesComplete bool         `json:"hostnamesComplete"` // Caddy read all sites without problems
	Config            string       `json:"config"`            // the config folder
	App               string       `json:"app,omitempty"`
	Zones             []ListedZone `json:"zones"`
	// Notes say what could not be shown, when something could not.
	Notes []string `json:"notes,omitempty"`
}

// ListedZone is one zone of the config.
type ListedZone struct {
	Name  string      `json:"name"`
	Shell string      `json:"shell,omitempty"` // declared policy
	Apps  []ListedApp `json:"apps"`
}

// ListedApp is one app of the config.
type ListedApp struct {
	Name string `json:"name"`
	Zone string `json:"zone"`
	// Image is the image that the app's .container file names, as written
	// there. "" for a file without the line.
	Image        string        `json:"image"`
	AutoUpdate   string        `json:"autoUpdate"` // declared policy, empty when unset
	Ports        []config.Port `json:"ports"`
	HasProxyFile bool          `json:"hasProxyFile"` // proxy.caddy exists even if unread by Caddy
	// Network and NetworkAliases are the declarations in the app's file.
	Network        string   `json:"network,omitempty"`
	NetworkAliases []string `json:"networkAliases,omitempty"`
	// Hostnames can be partial if Listing.HostnamesComplete is false.
	Hostnames []string `json:"hostnames"`
	// PrivateHostnames are those of them that are private, as in Status.
	PrivateHostnames []string `json:"privateHostnames,omitempty"`
}

// List prints the declared apps in the same order as Table. It reports
// whether the terminal overview shortened details that --app can show.
func List(w io.Writer, l Listing) bool {
	networks := optionalColumn{}
	var restricted []string
	rows := [][]string{{"ZONE", "APP", "IMAGE", "PORT", "HOSTNAME"}}
	for _, z := range l.Zones {
		if z.Shell == ShellRootOnly {
			restricted = append(restricted, z.Name)
		}
		if len(z.Apps) == 0 {
			rows = append(rows, []string{z.Name, "-", "-", "-", "-"})
		}
		for _, a := range z.Apps {
			image := "-"
			if a.Image != "" {
				image = a.Image
			}
			hosts := hostnameCell(a.Hostnames, a.PrivateHostnames)
			if a.HasProxyFile && !l.HostnamesComplete && len(a.Hostnames) == 0 {
				hosts = "?"
			}
			rows = append(rows, []string{a.Zone, a.Name, image, portCell(a.Ports), hosts})
			networks.add("NETWORK", networkCell(a.Network, a.NetworkAliases), len(rows)-1)
		}
	}
	if len(rows) == 1 {
		noZones(w, l.Config)
		return false
	}
	networks.appendTo(rows)
	reduced := false
	if l.App != "" {
		Columns(w, rows)
	} else {
		reduced = overview(w, rows, true)
	}
	shellAccess(w, restricted)
	under(w, l.Notes)
	return reduced
}
