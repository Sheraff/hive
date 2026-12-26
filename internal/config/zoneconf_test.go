package config

import (
	"strings"
	"testing"
	"testing/fstest"
)

func TestZoneConf(t *testing.T) {
	for _, tt := range []struct{ name, content, want string }{
		{"absent", "", ""},
		{"empty", "", ""},
		{"comments and blank lines", "# inherit for now\n\n   \n\t# memory = 8G\n", ""},
		{"a memory line", "memory = 8G\n", "8G"},
		{"comments and whitespace around it", "# big zone\n\n\t memory=512M  \r\n# end", "512M"},
	} {
		f := valid()
		if tt.name != "absent" {
			f["zones/shared/zone.conf"] = file(tt.content)
		}
		cfg, problems := Load(f)
		if len(problems) > 0 {
			t.Errorf("%s: %q", tt.name, problems)
			continue
		}
		if got := cfg.Zones[0].Memory; got != tt.want || len(cfg.Warnings) > 0 {
			t.Errorf("%s: memory %q, warnings %q; want %q", tt.name, got, cfg.Warnings, tt.want)
		}
	}
}

// A zone.conf sets its own zone and no other.
func TestZoneConfScope(t *testing.T) {
	f := valid()
	f["zones/big/zone.conf"] = file("memory = 1T\nshell = root-only\n")
	f["zones/inherit/zone.conf"] = file("# no memory line\nshell=root-only\n")
	f["zones/plain/.gitkeep"] = file("")
	cfg, problems := Load(f)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	got := map[string]string{}
	for _, z := range cfg.Zones {
		got[z.Name] = z.Memory
		if z.RootOnlyShell != (z.Name == "big" || z.Name == "inherit") {
			t.Errorf("zone %s: root-only shell %v", z.Name, z.RootOnlyShell)
		}
	}
	want := map[string]string{"big": "1T", "inherit": "", "plain": "", "shared": ""}
	for name, memory := range want {
		if m, ok := got[name]; !ok || m != memory {
			t.Errorf("zone %s: memory %q, want %q (all: %v)", name, m, memory, got)
		}
	}
}

func TestZoneConfRefuses(t *testing.T) {
	const path = "zones/shared/zone.conf"
	for _, tt := range []struct {
		name string
		file *fstest.MapFile
		want []string
	}{
		{"an unknown setting", file("cpu = 2\n"), []string{path + `, line 1: there is no setting "cpu".`}},
		{"a key without a value", file("# x\nmemory\n"), []string{path + `, line 2: write a setting as "name = value"`}},
		{"an empty value", file("memory =\n"), []string{path + `, line 1: memory: "" is not an amount of memory.`}},
		{"a malformed value", file("memory = 8GB\n"), []string{path + `, line 1: memory: "8GB" is not an amount of memory.`}},
		{"a lowercase unit", file("memory = 8g\n"), []string{path + `, line 1: memory: "8g"`}},
		{"no unit", file("memory = 8589934592\n"), []string{path + `, line 1: memory: "8589934592"`}},
		{"a zero", file("memory = 0G\n"), []string{path + `, line 1: memory: "0G"`}},
		{"a duplicate", file("memory = 8G\nmemory = 8G\n"), []string{path + `, line 2: "memory" is set twice.`}},
		{"duplicate shell", file("shell = root-only\nmemory = 8G\nshell = root-only\n"), []string{path + `, line 3: "shell" is set twice.`}},
		{"unknown shell rule", file("shell = root\n"), []string{path + ", line 1: write shell = root-only"}},
		{"empty shell rule", file("shell =\n"), []string{path + ", line 1: write shell = root-only"}},
		{"a section", file("[zone]\nmemory = 8G\n"), []string{path + ", line 1: zone.conf has no sections."}},
		{"a broken header", file("[zone\n"), []string{path + ", line 1: zone.conf has no sections."}},
		{"every problem, each with its line", file("memory = 8G\ncpu = 2\nmemory = 4G\n"), []string{
			path + `, line 2: there is no setting "cpu".`,
			path + `, line 3: "memory" is set twice.`,
		}},
		{"writable by every user", &fstest.MapFile{Data: []byte("memory = 8G\n"), Mode: 0o666}, []string{path + ": every user of the machine may write to this file."}},
		{"too large", file(strings.Repeat("#", maxZoneFile+1)), []string{path + ": this file is larger than"}},
	} {
		f := valid()
		f[path] = tt.file
		cfg, problems := Load(f)
		if cfg != nil || len(problems) != len(tt.want) {
			t.Errorf("%s: got %q, want %d problems", tt.name, problems, len(tt.want))
			continue
		}
		for i, want := range tt.want {
			if !strings.HasPrefix(problems[i], want) {
				t.Errorf("%s: problem %d is %q, want it to start with %q", tt.name, i, problems[i], want)
			}
		}
	}

	f := valid()
	f[path+"/memory"] = file("8G\n")
	if _, problems := Load(f); len(problems) != 1 || problems[0] != path+": this must be a plain file, not a folder or a link." {
		t.Errorf("a folder named zone.conf: got %q", problems)
	}
}
