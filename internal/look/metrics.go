package look

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/zone"
)

// MetricsLabel is the container label by which an app says where it serves
// Prometheus metrics: ":3000/internal/metrics", a port inside the container
// and a path.
const MetricsLabel = "dev.sheraff.hive.prometheus"

// Metrics holds advertised endpoints as seen from the Hive host.
type Metrics struct {
	// Prometheus is the address of its Prometheus endpoint, on 127.0.0.1
	// and the host port that Podman publishes the labelled port on.
	Prometheus string `json:"prometheus"`
}

const maxMetricsLabel = 256

// Allow only a decimal container port and an absolute path of unreserved
// ASCII characters. A label cannot supply the host, scheme or query.
var metricsLabelForm = regexp.MustCompile(`^:([1-9][0-9]{0,4})(/[A-Za-z0-9._~/-]*)$`)

func parseMetricsLabel(label string) (port int, path string, ok bool) {
	if len(label) > maxMetricsLabel {
		return 0, "", false
	}
	m := metricsLabelForm.FindStringSubmatch(label)
	if m == nil || strings.Contains(m[2], "//") {
		return 0, "", false
	}
	for segment := range strings.SplitSeq(m[2], "/") {
		if segment == "." || segment == ".." {
			return 0, "", false
		}
	}
	n, err := strconv.ParseUint(m[1], 10, 16)
	return int(n), m[2], err == nil
}

// portMapping is one entry of "Ports" in "podman ps --format json". Ports
// out of 0..65535 do not decode.
type portMapping struct {
	HostIP        string `json:"host_ip"`
	ContainerPort uint16 `json:"container_port"`
	HostPort      uint16 `json:"host_port"`
	Range         uint16 `json:"range"`
	Protocol      string `json:"protocol"`
}

// Podman can merge adjacent PublishPort lines into a range. Resolve the
// offset within that range and reject overlapping TCP publications.
func publishedPort(raw json.RawMessage, container, uid int) (int, bool) {
	// The zone supplies the Podman snapshot. Accept host ports only
	// within the block assigned to this zone by Hive.
	first, last, ok := zone.Ports(uid)
	var mappings []portMapping
	if !ok || len(raw) == 0 || json.Unmarshal(raw, &mappings) != nil {
		return 0, false
	}
	var host int
	for _, m := range mappings {
		if m.Protocol == "udp" || m.Protocol == "sctp" {
			continue
		}
		start, width := int(m.ContainerPort), int(m.Range)
		if start == 0 || width == 0 || start+width-1 > 65535 {
			return 0, false
		}
		offset := container - start
		if offset < 0 || offset >= width {
			continue
		}
		base := int(m.HostPort)
		if host != 0 || m.Protocol != "tcp" || m.HostIP != config.LocalAddress || base < first || base+width-1 > last {
			return 0, false
		}
		host = base + offset
	}
	return host, host != 0
}

func (c Container) metrics(uid int) *Metrics {
	label := c.Labels[MetricsLabel]
	if c.State != "running" || label == "" || label == "off" {
		return nil
	}
	container, path, ok := parseMetricsLabel(label)
	if !ok {
		return nil
	}
	host, ok := publishedPort(c.published, container, uid)
	if !ok {
		return nil
	}
	return &Metrics{Prometheus: "http://" + config.LocalAddress + ":" + strconv.Itoa(host) + path}
}
