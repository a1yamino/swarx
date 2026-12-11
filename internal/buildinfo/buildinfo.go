package buildinfo

import (
	"runtime/debug"
	"strings"
)

// BuildID may be overridden at link time via:
// -ldflags "-X github.com/stillpluto/swarx/internal/buildinfo.BuildID=..."
var BuildID = ""

// Current returns the binary build fingerprint from BuildID or Go's embedded
// VCS metadata. Returns "" when neither is available.
func Current() string {
	if id := strings.TrimSpace(BuildID); id != "" {
		return id
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	var rev string
	var dirty bool
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = strings.TrimSpace(s.Value)
		case "vcs.modified":
			dirty = strings.EqualFold(strings.TrimSpace(s.Value), "true")
		}
	}
	if rev == "" {
		return ""
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if dirty {
		rev += "-dirty"
	}
	return rev
}
