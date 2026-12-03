package protocol

import (
	"path/filepath"
	"strings"
)

// NativeResumeID identifies exact, supported native resume commands. Arbitrary
// shell text and user-defined resume templates remain manual operations.
func NativeResumeID(argv []string) string {
	if len(argv) < 3 {
		return ""
	}
	id := argv[2]
	if id == "" || len(id) > 128 || strings.HasPrefix(id, "-") || id == "." || id == ".." ||
		strings.Trim(id, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_.-") != "" {
		return ""
	}
	name := filepath.Base(argv[0])
	if name != argv[0] && !filepath.IsAbs(argv[0]) {
		return ""
	}
	switch name {
	case "codex":
		if len(argv) == 3 && argv[1] == "resume" {
			return id
		}
	case "agy", "antigravity":
		if argv[1] == "--conversation" && (len(argv) == 3 || (len(argv) == 4 && argv[3] == "--dangerously-skip-permissions")) {
			return id
		}
	case "claude":
		if len(argv) == 3 && argv[1] == "--resume" {
			return id
		}
	}
	return ""
}
