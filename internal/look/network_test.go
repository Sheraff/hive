package look

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestNetworkDisplay(t *testing.T) {
	containers, err := ParseContainers(`[{"Names":["worker"],"Networks":["systemd-zone"],"State":"running"}]`)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"jobs", "backend"}
	member := AppOf{Name: "worker", Network: config.NetworkFile, NetworkAliases: names}
	s := Build(time.Time{}, "", []ZoneOf{{Name: "apps", Apps: []AppOf{member}}}, map[string]ZoneAnswers{"apps": {State: ZoneRunning, Containers: containers}})
	l := Listing{Zones: []ListedZone{{Name: "empty"}, {Name: "apps", Apps: []ListedApp{
		{Name: "worker", Network: config.NetworkFile, NetworkAliases: names}, {Name: "plain"}, {Name: "db", Network: "none"},
	}}}}
	var b bytes.Buffer
	List(&b, l)
	testkit.Wants(t, "list", b.String(), "NETWORK", "zone.network (jobs,backend)", "none")
	b.Reset()
	Table(&b, s)
	testkit.Wants(t, "status", b.String(), "NETWORK", "zone.network (jobs,backend)")
	b.Reset()
	One(&b, s)
	testkit.Wants(t, "one", b.String(), "zone.network (jobs,backend) in the config", "named networks: systemd-zone")
	for _, v := range []any{s, l} {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		testkit.Wants(t, "JSON", string(data), `"network":"zone.network"`, `"networkAliases":["jobs","backend"]`)
		if _, status := v.(Status); status != strings.Contains(string(data), `"networks":["systemd-zone"]`) {
			t.Fatalf("unexpected live network information: %s", data)
		}
	}
}
