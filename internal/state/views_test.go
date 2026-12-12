package state

import (
	"fmt"
	"strings"
	"testing"
)

func TestViewMounts(t *testing.T) {
	const root = "20 1 8:1 / / rw - ext4 /dev/sda1 rw\n"
	const view = "99 20 8:1 /home/ada/Private\\040Folder /var/lib/hive/folders/app/a-view ro,nosuid,nodev,noexec,idmapped - ext4 /dev/sda1 rw\n"
	const unrelated = "100 20 8:1 /home/ada/Other\u00a0Folder /elsewhere rw - ext4 /dev/sda1 rw\n"
	input := root + view + unrelated + strings.Replace(view, "a-view", "a-view/nested", 1) + strings.Replace(view, "a-view", "not-valid!", 1)
	got, err := readViews(strings.NewReader(input))
	if err != nil || len(got) != 1 || got["app/a-view"] != (Mount{Mounted: true, ReadOnly: true, NoSuid: true, NoDev: true, NoExec: true, IDMapped: true}) {
		t.Fatal(got, err)
	}
	if got, err := readViews(strings.NewReader(root)); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	var many strings.Builder
	for i := range 1025 {
		many.WriteString(strings.Replace(view, "a-view", fmt.Sprintf("a-%d", i), 1))
	}
	for _, bad := range []string{"", view, root + "malformed\n", root + view + view, root + strings.TrimSpace(view), root + strings.Replace(view, "ro,", "bad,", 1), root + strings.Repeat("x", 4<<20) + "\n", root + many.String()} {
		if got, err := readViews(strings.NewReader(bad)); err == nil || got != nil || strings.Contains(err.Error(), "Private") {
			t.Fatalf("accepted partial table or leaked path: %v %v", got, err)
		}
	}
}
