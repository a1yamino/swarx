package worktree

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// NewVerificationOutput creates a private directory for temporary verifier scripts
// and results. Keeping it under the workspace permits local dependency resolution
// and sandboxed writes. Only this freshly created directory ignores its contents.
func NewVerificationOutput(workspace string) (string, error) {
	dir, err := os.MkdirTemp(workspace, ".swarx-verify-")
	if err != nil {
		return "", fmt.Errorf("create verification output: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*\n"), 0o600); err != nil {
		_ = os.Remove(dir)
		return "", fmt.Errorf("initialize verification output: %w", err)
	}
	return dir, nil
}

// CleanupVerificationOutput removes a temporary .swarx-verify-* directory only
// when it resides directly under workspace, keeping other paths untouched.
func CleanupVerificationOutput(workspace, dir string) error {
	cleanDir := filepath.Clean(strings.TrimSpace(dir))
	cleanWS := filepath.Clean(strings.TrimSpace(workspace))
	if cleanDir == "" || cleanDir == "." || cleanWS == "" || cleanWS == "." {
		return nil
	}
	base := filepath.Base(cleanDir)
	if !strings.HasPrefix(base, ".swarx-verify-") {
		return nil
	}
	parent := filepath.Dir(cleanDir)
	if evalParent, err := filepath.EvalSymlinks(parent); err == nil {
		parent = filepath.Clean(evalParent)
	}
	if evalWS, err := filepath.EvalSymlinks(cleanWS); err == nil {
		cleanWS = filepath.Clean(evalWS)
	}
	if parent != cleanWS {
		return nil
	}
	return os.RemoveAll(cleanDir)
}
