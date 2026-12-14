package look

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// psRow is one row of "podman ps --all --format json" with a label and the
// given Ports, written as Podman writes them.
func psRow(state, label, ports string) string {
	labels := `{"PODMAN_SYSTEMD_UNIT":"web.service"}`
	if label != "" {
		l, _ := json.Marshal(label)
		labels = `{"PODMAN_SYSTEMD_UNIT":"web.service","` + MetricsLabel + `":` + string(l) + `}`
	}
	if ports == "" {
		ports = "null"
	}
	return fmt.Sprintf(`[{"Id":"abc","Names":["web"],"Image":"localhost/web:latest","State":%q,"Status":"Up 1 minute (unhealthy)",`+
		`"Labels":%s,"Ports":%s}]`, state, labels, ports)
}

func mapping(ip string, container, host, width int, protocol string) string {
	return fmt.Sprintf(`{"host_ip":%q,"container_port":%d,"host_port":%d,"range":%d,"protocol":%q}`, ip, container, host, width, protocol)
}

const goodMapping = `{"host_ip":"127.0.0.1","container_port":3000,"host_port":20100,"range":1,"protocol":"tcp"}`

func metricsFrom(t *testing.T, text string) *Metrics {
	t.Helper()
	containers, err := ParseContainers(text)
	if err != nil || len(containers) != 1 {
		t.Fatalf("%s gave %v, %v", text, containers, err)
	}
	return containers[0].metrics(2001)
}

func TestMetrics(t *testing.T) {
	// A running container, even unhealthy, that publishes its labelled port.
	text := psRow("running", ":3000/internal/metrics", `[`+mapping("0.0.0.0", 8080, 20101, 1, "tcp")+`,`+goodMapping+`,`+mapping("127.0.0.1", 3000, 20102, 1, "udp")+`]`)
	containers, err := ParseContainers(text)
	if err != nil {
		t.Fatal(err)
	}
	s := Build(time.Unix(1796862900, 0), "/etc/hive", []ZoneOf{{Name: "alpha", UID: 2001, Apps: []AppOf{{Name: "web", Unit: "web.service"}, {Name: "api", Unit: "api.service"}}}},
		map[string]ZoneAnswers{"alpha": {State: ZoneRunning, Units: map[string]Unit{"web.service": {Load: "loaded", Active: "active", Sub: "running"}}, Containers: containers}})
	web, api := s.Zones[0].Apps[0], s.Zones[0].Apps[1]
	if web.Metrics == nil || web.Metrics.Prometheus != "http://127.0.0.1:20100/internal/metrics" || api.Metrics != nil {
		t.Fatalf("web has %+v, api %+v", web.Metrics, api.Metrics)
	}
	if web.Health != "unhealthy" || len(web.Ports) != 0 {
		t.Errorf("the metrics changed the app: %+v", web)
	}
	// Only the app-level endpoint belongs on the wire.
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"metrics":{"prometheus":"http://127.0.0.1:20100/internal/metrics"}`) ||
		strings.Count(string(data), `"metrics"`) != 1 || strings.Contains(string(data), MetricsLabel) || strings.Contains(string(data), "host_port") {
		t.Errorf("the JSON is %s", data)
	}
	var back Status
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if m := back.Zones[0].Apps[0].Metrics; m == nil || *m != *web.Metrics || back.Zones[0].Apps[1].Metrics != nil {
		t.Errorf("read back as %+v", m)
	}
}

func TestMetricsPortRange(t *testing.T) {
	ports := `[` + mapping("127.0.0.1", 3000, 20131, 3, "tcp") + `]`
	for i := range 3 {
		got := metricsFrom(t, psRow("running", fmt.Sprintf(":%d/metrics", 3000+i), ports))
		want := fmt.Sprintf("http://127.0.0.1:%d/metrics", 20131+i)
		if got == nil || got.Prometheus != want {
			t.Errorf("offset %d: got %+v, want %s", i, got, want)
		}
	}
	for _, port := range []int{2999, 3003} {
		if got := metricsFrom(t, psRow("running", fmt.Sprintf(":%d/metrics", port), ports)); got != nil {
			t.Errorf("port %d outside the range gave %+v", port, got)
		}
	}
}

func TestMetricsLeftOut(t *testing.T) {
	const label = ":3000/internal/metrics"
	for name, text := range map[string]string{
		"no label":           psRow("running", "", `[`+goodMapping+`]`),
		"off":                psRow("running", "off", `[`+goodMapping+`]`),
		"stopped":            psRow("exited", label, `[`+goodMapping+`]`),
		"created":            psRow("created", label, `[`+goodMapping+`]`),
		"no ports":           psRow("running", label, ""),
		"empty ports":        psRow("running", label, `[]`),
		"other port":         psRow("running", label, `[`+mapping("127.0.0.1", 3001, 20100, 1, "tcp")+`]`),
		"udp only":           psRow("running", label, `[`+mapping("127.0.0.1", 3000, 20100, 1, "udp")+`]`),
		"public":             psRow("running", label, `[`+mapping("0.0.0.0", 3000, 20100, 1, "tcp")+`]`),
		"any address":        psRow("running", label, `[`+mapping("", 3000, 20100, 1, "tcp")+`]`),
		"ipv6 loopback":      psRow("running", label, `[`+mapping("::1", 3000, 20100, 1, "tcp")+`]`),
		"zero range":         psRow("running", label, `[`+mapping("127.0.0.1", 3000, 20100, 0, "tcp")+`]`),
		"crosses zones":      psRow("running", label, `[`+mapping("127.0.0.1", 3000, 20199, 2, "tcp")+`]`),
		"start outside zone": psRow("running", label, `[`+mapping("127.0.0.1", 2999, 20099, 2, "tcp")+`]`),
		"wraps port range":   psRow("running", ":65535/metrics", `[`+mapping("127.0.0.1", 65535, 20100, 2, "tcp")+`]`),
		"no host port":       psRow("running", label, `[`+mapping("127.0.0.1", 3000, 0, 1, "tcp")+`]`),
		"host service":       psRow("running", label, `[`+mapping("127.0.0.1", 3000, 9090, 1, "tcp")+`]`),
		"another zone":       psRow("running", label, `[`+mapping("127.0.0.1", 3000, 20200, 1, "tcp")+`]`),
		"host port too big":  psRow("running", label, `[`+mapping("127.0.0.1", 3000, 70000, 1, "tcp")+`]`),
		"twice":              psRow("running", label, `[`+goodMapping+`,`+mapping("127.0.0.1", 3000, 20101, 1, "tcp")+`]`),
		"and public":         psRow("running", label, `[`+goodMapping+`,`+mapping("0.0.0.0", 3000, 20101, 1, "tcp")+`]`),
		"and in a range":     psRow("running", label, `[`+goodMapping+`,`+mapping("127.0.0.1", 2999, 20140, 3, "tcp")+`]`),
		"and tcp,udp":        psRow("running", label, `[`+goodMapping+`,`+mapping("127.0.0.1", 3000, 20101, 1, "tcp,udp")+`]`),
		"no protocol":        psRow("running", label, `[`+mapping("127.0.0.1", 3000, 20100, 1, "")+`]`),
		"tcp,udp":            psRow("running", label, `[`+mapping("127.0.0.1", 3000, 20100, 1, "tcp,udp")+`]`),
		"TCP":                psRow("running", label, `[`+mapping("127.0.0.1", 3000, 20100, 1, "TCP")+`]`),
		"and garbage":        psRow("running", label, `[`+goodMapping+`,`+mapping("127.0.0.1", 3000, 20101, 1, "x")+`]`),
		"and a wide range":   psRow("running", label, `[`+goodMapping+`,`+mapping("0.0.0.0", 1, 30000, 65535, "tcp")+`]`),
		"range too big":      psRow("running", label, `[`+goodMapping+`,`+mapping("0.0.0.0", 1, 30000, 1<<20, "tcp")+`]`),
		"negative port":      psRow("running", label, `[`+goodMapping+`,`+mapping("127.0.0.1", -1, 20101, 1, "tcp")+`]`),
		"ports not a list":   psRow("running", label, `"3000:20100"`),
		"host port a string": psRow("running", label, `[{"host_ip":"127.0.0.1","container_port":3000,"host_port":"20100","range":1,"protocol":"tcp"}]`),
		"bad label":          psRow("running", "3000/internal/metrics", `[`+goodMapping+`]`),
	} {
		if m := metricsFrom(t, text); m != nil {
			t.Errorf("%s: got %+v", name, m)
		}
	}
	// Bad port metadata must not change the app's health or hide the row.
	c, err := ParseContainers(psRow("running", label, `{"weird":[1,2]}`))
	if err != nil || len(c) != 1 || c[0].Name != "web" || c[0].Health != "unhealthy" || c[0].metrics(2001) != nil {
		t.Errorf("got %+v, %v", c, err)
	}
}

func TestMetricsLabel(t *testing.T) {
	for _, port := range []int{1, 65535} {
		label := fmt.Sprintf(":%d/metrics", port)
		ports := `[` + mapping("127.0.0.1", port, 20199, 1, "tcp") + `]`
		if m := metricsFrom(t, psRow("running", label, ports)); m == nil || m.Prometheus != "http://127.0.0.1:20199/metrics" {
			t.Errorf("%q gave %+v", label, m)
		}
	}
	for label, want := range map[string]string{
		":3000/internal/metrics": "http://127.0.0.1:20100/internal/metrics",
		":3000/":                 "http://127.0.0.1:20100/",
		":3000/metrics/":         "http://127.0.0.1:20100/metrics/",
		":3000/a.b_c~d-E9":       "http://127.0.0.1:20100/a.b_c~d-E9",
		":3000/...":              "http://127.0.0.1:20100/...",
		":3000/" + strings.Repeat("a", maxMetricsLabel-6): "http://127.0.0.1:20100/" + strings.Repeat("a", maxMetricsLabel-6),
	} {
		if m := metricsFrom(t, psRow("running", label, `[`+goodMapping+`]`)); m == nil || m.Prometheus != want {
			t.Errorf("%q gave %+v, want %s", label, m, want)
		}
	}
	for _, label := range []string{
		"", "off", "true", "3000/metrics", ":3000", ":/metrics", ":0/metrics", ":03000/metrics", ":65536/metrics", ":99999/metrics",
		":+3000/metrics", ":-1/metrics", ": 3000/metrics", ":3000 /metrics", ":3000/ metrics", ":3000/metrics ",
		":3000//metrics", ":3000/metrics//", ":3000/./metrics", ":3000/../metrics", ":3000/metrics/..", ":3000/.",
		":3000/metrics?x=1", ":3000/metrics#x", ":3000/m%65trics", ":3000/a\\b", ":3000/a\tb", ":3000/a\nb", ":3000/a\x00b",
		":3000/é", ":3000/a:b", ":3000/a@b", ":3000/a;b", ":3000/a=b", "http://127.0.0.1:3000/metrics",
		":user@3000/metrics", "localhost:3000/metrics", ":3000/" + strings.Repeat("a", maxMetricsLabel-5),
	} {
		if m := metricsFrom(t, psRow("running", label, `[`+goodMapping+`]`)); m != nil {
			t.Errorf("%q gave %+v", label, m)
		}
	}
	// The label names the port inside the container, not the host's.
	if m := metricsFrom(t, psRow("running", ":20100/metrics", `[`+goodMapping+`]`)); m != nil {
		t.Errorf("the host port was taken: %+v", m)
	}
}
