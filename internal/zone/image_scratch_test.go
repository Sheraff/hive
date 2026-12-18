package zone

import (
	"strings"
	"testing"
)

// The line is what a guest was tried with, at the size chosen for Bee.
func TestImageScratchSetting(t *testing.T) {
	const want = "TemporaryFileSystem=/run/user/2000/hive-image:rw,nosuid,nodev,noexec,size=1536M,mode=0700,uid=2000,gid=2000,noswap"
	if got := ImageScratchSetting(2000); got != want {
		t.Errorf("ImageScratchSetting(2000) =\n%s\nwant\n%s", got, want)
	}
	if got := ImageScratchPath(2126); got != "/run/user/2126/hive-image" {
		t.Errorf("ImageScratchPath(2126) = %q", got)
	}
	// The size is written in MiB: nothing of the budget may be lost.
	if ImageScratchBytes%(1<<20) != 0 || ImageScratchBytes != 1536<<20 {
		t.Errorf("ImageScratchBytes = %d", ImageScratchBytes)
	}
	for _, uid := range []int{UIDFirst, 2001, UIDLast} {
		s := ImageScratchSetting(uid)
		if strings.ContainsAny(s, "\n \t") || !strings.HasPrefix(s, "TemporaryFileSystem="+ImageScratchPath(uid)+":") {
			t.Errorf("ImageScratchSetting(%d) = %q", uid, s)
		}
	}
}
