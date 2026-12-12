// Package buildinfo identifies the Hive binary that is actually executing.
package buildinfo

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"runtime/debug"
	"sync"
)

type Info struct {
	SHA256   string `json:"sha256"`
	Revision string `json:"revision,omitempty"`
	Modified bool   `json:"modified,omitempty"`
}

// Read the executing inode, even if an upgrade has replaced its pathname.
// Hash it only when requested, once for the lifetime of the service.
var Current = sync.OnceValues(func() (Info, error) {
	file, err := os.Open("/proc/self/exe")
	if err != nil {
		return Info{}, err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return Info{}, err
	}
	info := Info{SHA256: hex.EncodeToString(hash.Sum(nil))}
	if build, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range build.Settings {
			switch setting.Key {
			case "vcs.revision":
				info.Revision = setting.Value
			case "vcs.modified":
				info.Modified = setting.Value == "true"
			}
		}
	}
	return info, nil
})
