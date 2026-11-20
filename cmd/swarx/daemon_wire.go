package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"

	"github.com/a1yamino/swarx/internal/daemon"
)

func init() {
	DefaultDaemonRunner = func(ctx context.Context, cfg DaemonConfig) error {
		// A CLI-started daemon can later serve the desktop in a fresh account
		// without a Ghostty download. The packaged daemon uses its own bundle.
		if runtime.GOOS == "darwin" && os.Getenv("MYGO_GHOSTTY_VT") == "" {
			contents := "/Applications/Swarx.app/Contents"
			if exe, err := os.Executable(); err == nil && filepath.Base(filepath.Dir(exe)) == "MacOS" {
				contents = filepath.Dir(filepath.Dir(exe))
			}
			library := filepath.Join(contents, "Resources", "libghostty-vt.dylib")
			if info, err := os.Stat(library); err == nil && info.Mode().IsRegular() {
				if err := os.Setenv("MYGO_GHOSTTY_VT", library); err != nil {
					return err
				}
			}
		}
		return daemon.Run(ctx, daemon.Config{
			SocketPath: cfg.SocketPath,
			DBPath:     cfg.DBPath,
			StateDir:   cfg.StateDir,
			ConfigDir:  cfg.ConfigDir,
			Version:    Version,
		})
	}
}
