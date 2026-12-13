package look

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestAppOverviews(t *testing.T) {
	hosts := []string{"library.home.example.org", "library.home.example.net"}
	ports := []config.Port{
		{Address: config.LocalAddress, Host: 20000},
		{Address: config.OpenAddress, Host: 20001},
		{Address: config.OpenAddress, Host: 20002},
		{Address: config.OpenAddress, Host: 20003},
	}
	hash := strings.Repeat("a", 64)
	pin := "registry.example/library@sha256:" + hash
	tag := "localhost/worker:sha256-" + hash
	list := Listing{Zones: []ListedZone{{Name: "shared", Apps: []ListedApp{
		{Zone: "shared", Name: "library", Image: pin, Hostnames: hosts, PrivateHostnames: hosts,
			Network: config.NetworkFile, Ports: ports},
		{Zone: "shared", Name: "worker", Image: tag, HasProxyFile: true},
	}}}}
	status := Status{Zones: []Zone{{Name: "shared", Apps: []App{
		{Zone: "shared", Name: "library", State: Running, Health: "unhealthy", Version: "v1.2.3",
			Hostnames: hosts, PrivateHostnames: hosts, Network: config.NetworkFile, Ports: ports},
		{Zone: "shared", Name: "worker", State: Failed},
	}}}}

	for _, tt := range []struct {
		name   string
		render func(io.Writer)
	}{
		{"list", func(w io.Writer) { List(w, list) }},
		{"status", func(w io.Writer) { Table(w, status) }},
	} {
		var plain bytes.Buffer
		tt.render(&plain)
		testkit.Wants(t, tt.name, plain.String(), hosts[0], hosts[1], config.NetworkFile, "20000 open:20001,20002,20003")
		if tt.name == "list" {
			testkit.Wants(t, tt.name, plain.String(), pin, tag)
		}
		for _, width := range []int{80, 120, 151, 320} {
			t.Run(fmt.Sprintf("%s/%d", tt.name, width), func(t *testing.T) {
				var color, mono bytes.Buffer
				tt.render(Terminal{Writer: &color, Width: width, Color: true})
				tt.render(Terminal{Writer: &mono, Width: width})
				got := mono.String()
				if got != sgr.ReplaceAllString(color.String(), "") {
					t.Fatalf("color changed the layout:\n%q\n%q", color.String(), got)
				}
				want := plain.String()
				if tt.name == "status" {
					want += "  Live app details  hive status --app APP\n"
				}
				if width == 320 && got != want {
					t.Fatalf("wide output differs from expected:\n%s\n%s", got, want)
				}
				// Neither the pinned image nor a second private name should
				// displace the next app from the row immediately below.
				lines := strings.Split(got, "\n")
				for i, prefix := range []string{"ZONE APP ", "shared library ", "shared worker "} {
					if i >= len(lines) || !strings.HasPrefix(strings.Join(strings.Fields(lines[i]), " "), prefix) || textWidth(lines[i]) > width {
						t.Fatalf("expected a single aligned row for %q:\n%s", prefix, got)
					}
				}
				testkit.Wants(t, "library", lines[1], "open:")
				if tt.name == "status" {
					testkit.Wants(t, "library", lines[1], "unhealthy")
					testkit.Wants(t, "worker", lines[2], "failed")
				} else if width == 151 {
					testkit.Wants(t, "library", lines[1], "@sha256:", "(private)", "+1")
					testkit.Wants(t, "worker", lines[2], ":sha256-", "?")
				}
			})
		}
	}

	// Even when there is too little space to display one full hostname,
	// an unreadable proxy file must still be distinguishable from no route.
	var narrow bytes.Buffer
	List(Terminal{Writer: &narrow, Width: 32}, list)
	testkit.Wants(t, "narrow list", narrow.String(), "?", "open:")

	list.App = "library"
	list.Zones[0].Apps = list.Zones[0].Apps[:1]
	var detail bytes.Buffer
	List(Terminal{Writer: &detail, Width: 80}, list)
	testkit.Wants(t, "list --app", detail.String(), pin, hosts[0], hosts[1], "(private)", config.NetworkFile, "open:20001,20002,20003")
}

func TestNarrowListKeepsExposureVisible(t *testing.T) {
	// One app has a mix of private and unmarked hostnames. The other
	// app's short name still fits even though the long names do not.
	hosts := []string{"portal.home.example.org", "portal.home.example.net", "lan"}
	list := Listing{HostnamesComplete: true, Zones: []ListedZone{{Name: "workspace", Apps: []ListedApp{
		{Zone: "workspace", Name: "customer-portal", Hostnames: hosts, PrivateHostnames: hosts[:2]},
		{Zone: "workspace", Name: "reader", Hostnames: []string{"read.example.org"}, Ports: []config.Port{
			{Address: config.LocalAddress, Host: 20000},
			{Address: config.OpenAddress, Host: 20001},
			{Address: config.OpenAddress, Host: 20003},
			{Address: config.OpenAddress, Host: 20004},
		}},
	}}}}
	var out bytes.Buffer
	List(Terminal{Writer: &out, Width: 80}, list)
	got := out.String()
	testkit.Wants(t, "mixed aliases", got, "lan", "(private)", "+1", "read.example.org")
	testkit.Wants(t, "sparse open ports", got, "20000 open:20001,", "20003", "20004")
	if strings.Contains(got, "lan (private)") || strings.Contains(got, "20002") {
		t.Fatal(got)
	}
}
