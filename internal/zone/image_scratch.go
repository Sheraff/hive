package zone

import "fmt"

// The scratch space for image exports: a filesystem in RAM that the zone's
// user manager mounts for itself (and so for everything the zone runs) over
// one folder of the zone's runtime directory. "podman image save" builds an
// archive there instead of on the disk. A unit that exports takes a folder of
// its own in it with RuntimeDirectory=<ImageScratchDir>/<name>, which systemd
// removes when the unit stops, whatever the outcome.
//
// The space is private to the user manager's view of the machine: the
// machine's own /run/user/<ID> holds only an empty folder where it is
// mounted. It is in RAM only, never in swap, and its pages count against the
// zone's memory cap (MemoryMax= of the drop-in) while they are used.
const (
	// ImageScratchBytes caps the data on this tmpfs. No space is reserved.
	ImageScratchBytes int64 = 1536 << 20

	// ImageScratchDir is the folder of the space, inside the zone's runtime
	// directory: what RuntimeDirectory= of a user unit starts with.
	ImageScratchDir = "hive-image"
)

// ImageScratchPath is the full path of the scratch space of the zone user
// uid, as the zone sees it.
func ImageScratchPath(uid int) string {
	return fmt.Sprintf("/run/user/%d/%s", uid, ImageScratchDir)
}

// ImageScratchSetting is the line of the zone's drop-in (DropIn) that mounts
// the scratch space, without a line break. "hive apply" writes it in the
// [Service] section, where a test of the plan checks that it stands.
//
// The folder is the zone user's alone, and nothing in it can be run.
func ImageScratchSetting(uid int) string {
	return fmt.Sprintf("TemporaryFileSystem=%s:rw,nosuid,nodev,noexec,size=%dM,mode=0700,uid=%d,gid=%d,noswap",
		ImageScratchPath(uid), ImageScratchBytes>>20, uid, uid)
}
