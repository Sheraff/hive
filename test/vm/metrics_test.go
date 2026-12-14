//go:build vm

package vm

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/testkit"
)

// Have a host-side collector read the endpoints discovered by Hive.
func TestPrometheusLabel(t *testing.T) {
	chain(t, step{"normal installation", installed}, step{"metrics endpoints from labels", prometheusLabels})
}

const prometheusLabel = "dev.sheraff.hive.prometheus"

// Both images serve a health check on 3000 and metrics on both ports.
func metered(name, image string, lines ...string) string {
	return fmt.Sprintf(`[Container]
ContainerName=%s
Image=%s
Pull=never
%s
HealthCmd=wget -q -O /dev/null http://127.0.0.1:3000/ready
HealthStartupCmd=wget -q -O /dev/null http://127.0.0.1:3000/ready
HealthStartupInterval=2s

[Service]
TimeoutStartSec=60
ExecStartPost=/usr/bin/podman wait --condition=healthy %%N

[Install]
WantedBy=default.target
`, name, image, strings.Join(lines, "\n"))
}

func prometheusLabels(t *testing.T, m *machine) {
	// Build both images from the zone's own busybox: no registry, no pull.
	build := func(tag, label string) string {
		t.Helper()
		m.must(t, `in-zone beta podman build --pull=never -q -t `+tag+` - <<'FILE' >/dev/null
FROM quay.io/prometheus/busybox:latest
`+label+`
CMD mkdir -p /tmp/web/internal /tmp/other && \
    echo ready >/tmp/web/ready && \
    echo 'example_up 1' >/tmp/web/internal/metrics && \
    cp /tmp/web/internal/metrics /tmp/web/added && \
    cp /tmp/web/internal/metrics /tmp/other/other-path && \
    httpd -p 3001 -h /tmp/other && exec httpd -f -p 3000 -h /tmp/web
FILE`)
		return m.must(t, "in-zone beta podman image inspect --format '{{.Id}}' "+tag)
	}
	labelled := build("localhost/metered:labelled", `LABEL `+prometheusLabel+`=":3000/internal/metrics"`)
	plain := build("localhost/metered:plain", "")
	override := func(value string) string { return "Label=" + prometheusLabel + "=" + value }

	apps := []struct {
		name, image, want string
		lines             []string
	}{
		{"labelled", labelled, "http://127.0.0.1:20130/internal/metrics",
			[]string{"PublishPort=127.0.0.1:20130:3000"}},
		// Two adjacent mappings, which Podman reports as one range.
		{"override", labelled, "http://127.0.0.1:20132/other-path",
			[]string{"PublishPort=127.0.0.1:20131:3000", "PublishPort=127.0.0.1:20132:3001", override(":3001/other-path")}},
		{"added", plain, "http://127.0.0.1:20133/added",
			[]string{"PublishPort=127.0.0.1:20133:3000", override(":3000/added")}},
		{"off", labelled, "",
			[]string{"PublishPort=127.0.0.1:20134:3000", override("off")}},
		// Only the other port reaches the host.
		{"unpublished", labelled, "",
			[]string{"PublishPort=127.0.0.1:20136:3001"}},
		{"malformed", plain, "",
			[]string{"PublishPort=127.0.0.1:20137:3000", override("not-a-port/metrics")}},
	}
	for _, a := range apps {
		m.put(t, "zones/beta/"+a.name+"/"+a.name+".container", metered(a.name, a.image, a.lines...))
	}
	m.sendConfig(t)
	m.applyOK(t)
	m.healthy(t, "beta", "added", "labelled", "malformed", "off", "override", "site", "unpublished")
	// This container inherits its label from the image.
	if got := m.must(t, `in-zone beta podman container inspect --format '{{index .Config.Labels "`+prometheusLabel+`"}}' labelled`); got != ":3000/internal/metrics" {
		t.Fatalf("the labelled container has %q", got)
	}

	raw := m.must(t, asOwner+"owner hive status --json")
	var status look.Status
	if err := json.Unmarshal([]byte(raw), &status); err != nil {
		t.Fatalf("hive status --json: %v\n%s", err, raw)
	}
	want := map[string]string{}
	for _, a := range apps {
		want["beta/"+a.name] = a.want
	}
	for _, z := range status.Zones {
		for _, app := range z.Apps {
			key := z.Name + "/" + app.Name
			target, added := want[key]
			delete(want, key)
			if added && (app.State != look.Running || app.Health != "healthy") {
				t.Errorf("%s is %s and %q, want running and healthy", key, app.State, app.Health)
			}
			if target == "" {
				if app.Metrics != nil {
					t.Errorf("%s advertised unexpected metrics %+v", key, app.Metrics)
				}
				continue
			}
			if app.Metrics == nil || app.Metrics.Prometheus != target {
				t.Errorf("%s reports %+v, want %q", key, app.Metrics, target)
				continue
			}
			// The collector makes the request only after checking the URL.
			if got := m.must(t, "curl -fsS --noproxy '*' --max-time 5 "+target); got != "example_up 1" {
				t.Errorf("%s returned %q", target, got)
			}
		}
	}
	if len(want) != 0 {
		t.Fatalf("hive status --json is missing %v:\n%s", want, raw)
	}
	if t.Failed() {
		t.Log("Podman's ports:\n" + m.must(t, `in-zone beta podman ps --format '{{.Names}} {{.Ports}}'`))
	}
	// The raw label and the values that never resolve stay out of the JSON.
	wantsNot(t, "hive status --json", raw, prometheusLabel, "not-a-port", ":3001/other-path")

	// The overviews stay as they were: the address is a detail of status.
	table := m.must(t, asOwner+"owner hive status")
	testkit.Wants(t, "hive status", table, "labelled", "malformed", "unpublished")
	listed := m.must(t, asOwner+"owner hive list --json")
	testkit.Wants(t, "hive list --json", listed, `"labelled"`, `"override"`)
	for what, out := range map[string]string{"hive status": table, "hive list --json": listed} {
		wantsNot(t, what, out, "metrics", "other-path", "/added", prometheusLabel, "127.0.0.1:20130/")
	}
	testkit.Wants(t, "hive check", m.must(t, asOwner+"owner hive check"), "checks, all hold")
}
