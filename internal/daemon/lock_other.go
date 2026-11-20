//go:build !unix && !darwin && !linux

package daemon

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/a1yamino/open-swarm/internal/protocol"
)

func acquireFileLock(lockPath string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, fmt.Errorf("create lock directory: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return nil, protocol.Errorf(protocol.ErrConflict, "another open-swarmd instance already holds lock %s", lockPath)
		}
		return nil, fmt.Errorf("open lock file %q: %w", lockPath, err)
	}
	return f, nil
}

func releaseFileLock(f *os.File, lockPath string) {
	if f != nil {
		_ = f.Close()
	}
	if lockPath != "" {
		_ = os.Remove(lockPath)
	}
}
