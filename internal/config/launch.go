package config

import (
	"fmt"
	"strings"
)

// OfflineImage returns the reference an installed Quadlet will start and
// refuses settings that can replace an image even when it is present.
// A recovery host may have network access. Checking the image after it
// has started would be too late to protect the restored data.
func OfflineImage(content []byte) (string, error) {
	var image, pull string
	for _, s := range settings(content) {
		if s.Section != "[Container]" {
			continue
		}
		switch s.Key {
		case "Image":
			image = s.Value
		case "Pull":
			pull = s.Value
		case "PodmanArgs", "GlobalArgs":
			if option(s.Value, "--pull") != "" || strings.HasSuffix(s.Value, "\\") {
				return "", fmt.Errorf("cannot verify the pull policy in %s=. Set Pull=missing or Pull=never directly and keep the arguments on one line", s.Key)
			}
		}
	}
	switch pull {
	case "", "missing", "never", "false":
		return image, nil
	default:
		return "", fmt.Errorf("Pull=%s cannot guarantee a restart on the archived image. Use Pull=missing or Pull=never", pull)
	}
}
