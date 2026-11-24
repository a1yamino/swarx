package worktree

import (
	"fmt"
	"os"
	"path/filepath"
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
