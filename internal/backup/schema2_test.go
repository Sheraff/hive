package backup

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/buildinfo"
	"github.com/Sheraff/hive/internal/portable"
	"github.com/Sheraff/hive/internal/recovery"
)

// The documents below were encoded before schema 2 had types of its own.
// They are what existing backups hold: never change them to fit the code.

// storedFull has a value in every field, which no valid manifest has.
const storedFull = `{
"schema":2,
"generation":"20260102T030405Z-0a1b2c3d",
"created":"2026-01-02T03:04:05Z",
"hive":{"sha256":"hive-sum","revision":"hive-rev","modified":true},
"configSHA256":"config-sum",
"plan":{
	"scope":{"app":"scope-app","zone":"scope-zone"},
	"configSHA256":"plan-sum",
	"configRevision":"plan-rev",
	"apps":[{
		"zone":"z1","name":"a1","zoneUser":"hive-z1","zoneUid":60001,
		"image":"r.example/a:1","runningImage":"r.example/a:run","imageId":"image-id","version":"v1 \u003c\u0026\u003e é\u2028",
		"releaseDigest":"rel-digest","localImage":true,"previousImageId":"prev-id","pinnedDigest":"pin-digest",
		"containerId":"ctr","startedAt":9007199254740993,"state":"running",
		"user":"1000:1001","group":"grp","secrets":["s1","s2"],"network":"net"}],
	"mounts":[{
		"zone":"z2","app":"a2","kind":"shared","key":"m-key","name":"m-name","path":"/m/path","target":"/m/target",
		"view":"/m/view","access":"rw","chown":true,"policy":"files","store":"m-store","live":"matching",
		"sharedWith":["z3/a3"]}],
	"stores":[{
		"id":"st-id","zone":"z4","kind":"bind","name":"st-name","path":"/st/path","policy":"cold","external":true}],
	"stops":[{"zone":"z5","apps":["a5","a6"]}],
	"problems":["a problem"]},
"releases":[{
	"zone":"z7","app":"a7","uid":60007,"source":"r.example/b:1",
	"version":1,"current":"cur","currentDigest":"cur-d","previous":"prev","previousDigest":"prev-d","held":true,
	"rejected":[{"id":"rej-1","digest":"rej-d1"},{"id":"rej-2","digest":"rej-d2"}],
	"pending":"pend","attempt":"att","rollingBack":true}],
"artifacts":[{
	"id":"art-id","path":"data/art.tar","size":9007199254740995,"sha256":"art-sum",
	"tree":{"uid":11,"gid":12,"mode":1517,"entries":13,"bytes":9007199254740997,"sha256":"tree-sum"}}]}`

// storedSparse has every optional field absent, every zero that is
// still written, and null beside [] where the encoding tells them apart.
const storedSparse = `{
"schema":2,"generation":"","created":"0001-01-01T00:00:00Z","hive":{"sha256":""},"configSHA256":"",
"plan":{
	"scope":{},"configSHA256":"",
	"apps":[{"zone":"","name":""}],
	"mounts":[{"zone":"","kind":"","access":""}],
	"stores":[{"id":"","zone":"","kind":"","name":"","policy":""}],
	"stops":[{"zone":"","apps":null},{"zone":"","apps":[]}],
	"problems":[]},
"releases":[{"zone":"","app":"","uid":0,"source":"","version":0,"current":"","currentDigest":"","held":false}],
"artifacts":[
	{"id":"","path":"","size":0,"sha256":""},
	{"id":"","path":"","size":0,"sha256":"","tree":{"uid":0,"gid":0,"mode":0,"entries":0,"bytes":0,"sha256":""}}]}`

const storedNull = `{
"schema":0,"generation":"","created":"0001-01-01T00:00:00Z","hive":{"sha256":""},"configSHA256":"",
"plan":{"scope":{},"configSHA256":"","apps":null,"mounts":null,"stores":null,"stops":null,"problems":null},
"releases":null,"artifacts":null}`

const storedEmpty = `{
"schema":0,"generation":"","created":"0001-01-01T00:00:00Z","hive":{"sha256":""},"configSHA256":"",
"plan":{"scope":{},"configSHA256":"","apps":[],"mounts":[],"stores":[],"stops":[],"problems":[]},
"releases":[],"artifacts":[]}`

const storedReceipt = `{"schema":2,"generation":"gen","manifestSHA256":"sum","external":["b","a"]}`

// The types that schema2.go converts field by field. A new field stops
// this from compiling: say there whether schema 2 stores it, since it
// would otherwise be missing from every backup without an error.
var (
	_ = struct {
		Schema       int
		Generation   string
		Created      time.Time
		Hive         buildinfo.Info
		ConfigSHA256 string
		Plan         Plan
		Releases     []recovery.Record
		Artifacts    []Artifact
	}(Manifest{})
	_ = struct {
		Scope                        Scope
		ConfigSHA256, ConfigRevision string
		Apps                         []App
		Mounts                       []Mount
		Stores                       []Store
		Stops                        []Stop
		Problems                     []string
		Failure                      *Failure // never stored
	}(Plan{})
	_ = struct {
		ID, Path string
		Size     int64
		SHA256   string
		Tree     *portable.Summary
	}(Artifact{})
	_ = struct {
		recovery.Key
		Version                                          int
		Current, CurrentDigest, Previous, PreviousDigest string
		Held                                             bool
		Rejected                                         []recovery.Image
		Pending, Attempt                                 string
		RollingBack                                      bool
	}(recovery.Record{})
	_ = struct {
		Zone, App string
		UID       int
		Source    string
	}(recovery.Key{})
)

// oneLine removes the layout of a document above.
func oneLine(s string) string { return strings.NewReplacer("\n", "", "\t", "").Replace(s) }

func fullManifest() Manifest {
	return Manifest{
		Schema: 2, Generation: "20260102T030405Z-0a1b2c3d", Created: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Hive:         buildinfo.Info{SHA256: "hive-sum", Revision: "hive-rev", Modified: true},
		ConfigSHA256: "config-sum",
		Plan: Plan{
			Scope: Scope{App: "scope-app", Zone: "scope-zone"}, ConfigSHA256: "plan-sum", ConfigRevision: "plan-rev",
			Apps: []App{{
				Zone: "z1", Name: "a1", ZoneUser: "hive-z1", ZoneUID: 60001,
				Image: "r.example/a:1", RunningImage: "r.example/a:run", ImageID: "image-id", Version: "v1 <&> é\u2028",
				ReleaseDigest: "rel-digest", LocalImage: true, PreviousImageID: "prev-id", PinnedDigest: "pin-digest",
				ContainerID: "ctr", StartedAt: 1<<53 + 1, State: "running",
				User: "1000:1001", Group: "grp", Secrets: []string{"s1", "s2"}, Network: "net",
			}},
			Mounts: []Mount{{
				Zone: "z2", App: "a2", Kind: "shared", Key: "m-key", Name: "m-name", Path: "/m/path", Target: "/m/target",
				View: "/m/view", Access: "rw", Chown: true, Policy: "files", Store: "m-store", Live: "matching",
				SharedWith: []string{"z3/a3"},
			}},
			Stores:   []Store{{ID: "st-id", Zone: "z4", Kind: "bind", Name: "st-name", Path: "/st/path", Policy: "cold", External: true}},
			Stops:    []Stop{{Zone: "z5", Apps: []string{"a5", "a6"}}},
			Problems: []string{"a problem"},
		},
		Releases: []recovery.Record{{
			Key:     recovery.Key{Zone: "z7", App: "a7", UID: 60007, Source: "r.example/b:1"},
			Version: 1, Current: "cur", CurrentDigest: "cur-d", Previous: "prev", PreviousDigest: "prev-d", Held: true,
			Rejected: []recovery.Image{{ID: "rej-1", Digest: "rej-d1"}, {ID: "rej-2", Digest: "rej-d2"}},
			Pending:  "pend", Attempt: "att", RollingBack: true,
		}},
		Artifacts: []Artifact{{
			ID: "art-id", Path: "data/art.tar", Size: 1<<53 + 3, SHA256: "art-sum",
			Tree: &portable.Summary{UID: 11, GID: 12, Mode: 0o2755, Entries: 13, Bytes: 1<<53 + 5, SHA256: "tree-sum"},
		}},
	}
}

func TestSchema2Bytes(t *testing.T) {
	cases := map[string]struct {
		m    Manifest
		want string
	}{
		"full": {fullManifest(), storedFull},
		"sparse": {Manifest{
			Schema: 2,
			Plan: Plan{Apps: []App{{}}, Mounts: []Mount{{}}, Stores: []Store{{}},
				Stops: []Stop{{}, {Apps: []string{}}}, Problems: []string{}},
			Releases:  []recovery.Record{{}},
			Artifacts: []Artifact{{}, {Tree: &portable.Summary{}}},
		}, storedSparse},
		"null": {Manifest{}, storedNull},
		"empty": {Manifest{
			Plan:     Plan{Apps: []App{}, Mounts: []Mount{}, Stores: []Store{}, Stops: []Stop{}, Problems: []string{}},
			Releases: []recovery.Record{}, Artifacts: []Artifact{},
		}, storedEmpty},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			want := oneLine(c.want)
			got, err := canonical(c.m)
			if err != nil || string(got) != want+"\n" {
				t.Fatalf("canonical: %v\n got %s\nwant %s", err, got, want)
			}
			if sum, err := ManifestSum(c.m); err != nil || sum != sumOf([]byte(want+"\n")) {
				t.Fatalf("sum %s %v", sum, err)
			}
			var back Manifest
			if err := decodeStrict(got, &back); err != nil || !reflect.DeepEqual(back, c.m) {
				t.Fatalf("decoded: %v\n got %+v\nwant %+v", err, back, c.m)
			}
			// As the restore request and the recovery hold carry it.
			type nested struct {
				Manifest Manifest `json:"manifest,omitzero"`
			}
			in, err := json.Marshal(nested{c.m})
			holds := `{"manifest":` + want + `}`
			if reflect.DeepEqual(c.m, Manifest{}) {
				holds = `{}`
			}
			if err != nil || string(in) != holds {
				t.Fatalf("nested: %v\n got %s\nwant %s", err, in, holds)
			}
			var out nested
			if err := decodeStrict(in, &out); err != nil || !reflect.DeepEqual(out.Manifest, c.m) {
				t.Fatalf("nested decoded: %v\n got %+v", err, out.Manifest)
			}
		})
	}
}

func TestSchema2Time(t *testing.T) {
	for want, at := range map[string]time.Time{
		`"2026-01-02T03:04:05.00000006Z"`: time.Date(2026, 1, 2, 3, 4, 5, 60, time.UTC),
		`"2026-01-02T03:04:05+02:00"`:     time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("", 7200)),
	} {
		data, err := canonical(Manifest{Created: at})
		if err != nil || !bytes.Contains(data, []byte(`"created":`+want+`,`)) {
			t.Errorf("%s: %v %s", want, err, data)
		}
	}
	if _, err := canonical(Manifest{Created: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}); err == nil {
		t.Error("encoded a year that RFC 3339 cannot hold")
	}
}

func TestSchema2RefusesOtherFields(t *testing.T) {
	full := oneLine(storedFull)
	// The start of each object in the document.
	for _, at := range []string{
		`{"schema":`, `{"sha256":"hive-sum"`, `{"scope":`, `{"app":"scope-app"`, `{"zone":"z1"`, `{"zone":"z2"`,
		`{"id":"st-id"`, `{"zone":"z5"`, `{"zone":"z7"`, `{"id":"rej-1"`, `{"id":"art-id"`, `{"uid":11`,
	} {
		if strings.Count(full, at) != 1 {
			t.Fatalf("%s is not in the document once", at)
		}
		field, _, _ := strings.Cut(strings.TrimPrefix(at, "{"), ":")
		unknown := []byte(strings.Replace(full, at, `{"extra":null,`+at[1:], 1))
		for what, into := range map[string]any{
			"manifest": new(Manifest),
			"request":  new(RestoreRequest),
		} {
			data := unknown
			if what == "request" {
				data = []byte(`{"manifest":` + string(unknown) + `}`)
			}
			if err := decodeStrict(data, into); err == nil || !strings.Contains(err.Error(), "unknown field") {
				t.Errorf("%s with an unknown field before %s: %v", what, at, err)
			}
		}
		for what, data := range map[string]string{
			"repeated":   strings.Replace(full, at, `{`+field+`:null,`+at[1:], 1),
			"other case": strings.Replace(full, at, `{`+strings.ToUpper(field)+at[1+len(field):], 1),
		} {
			if _, err := decodeManifest([]byte(data+"\n"), "here"); err == nil || !strings.Contains(err.Error(), "canonical form") {
				t.Errorf("%s field at %s: %v", what, at, err)
			}
		}
	}
	// The unchanged document passes all of that, up to its content.
	if _, err := decodeManifest([]byte(full+"\n"), "here"); err == nil || !strings.Contains(err.Error(), "not consistent") {
		t.Error(err)
	}
}

func TestSchema2ReceiptShape(t *testing.T) {
	want := Receipt{Schema: 2, Generation: "gen", ManifestSHA256: "sum", External: []string{"b", "a"}}
	data, err := json.Marshal(want)
	if err != nil || string(data) != storedReceipt {
		t.Fatalf("%s %v", data, err)
	}
	name := filepath.Join(t.TempDir(), "receipt.json")
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadReceipt(name); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v %v", got, err)
	}

	// A request still carries a receipt as it is, for ValidateReceipt to
	// judge, and still refuses what is not part of one.
	req := RestoreRequest{DryRun: true}
	data, err = json.Marshal(req)
	if wire := `{"manifest":` + oneLine(storedNull) + `,"receipt":{"schema":0,"generation":"","manifestSHA256":"","external":null},"dryRun":true}`; err != nil || string(data) != wire {
		t.Fatalf("%s %v", data, err)
	}
	var back RestoreRequest
	if err := decodeStrict(data, &back); err != nil || !reflect.DeepEqual(back, req) {
		t.Fatalf("%+v %v", back, err)
	}
	if err := decodeStrict([]byte(`{"receipt":{"schema":2,"extra":1}}`), &back); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatal(err)
	}
}
