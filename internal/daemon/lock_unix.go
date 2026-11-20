//go:build unix || darwin || linux

package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/a1yamino/open-swarm/internal/protocol"
)

func acquireFileLock(lockPath string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, fmt.Errorf("create lock directory: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %q: %w", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, protocol.Errorf(protocol.ErrConflict, "another open-swarmd instance already holds lock %s", lockPath)
		}
		return nil, fmt.Errorf("flock %q: %w", lockPath, err)
	}
	return f, nil
}

func releaseFileLock(f *os.File, lockPath string) {
	if f == nil {
		return
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
	if lockPath != "" {
		_ = os.Remove(lockPath)
	}
}
