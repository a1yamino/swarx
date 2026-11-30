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
		// Prefer the matching library from this release. Source installs can
		// share the workbench library even when the CLI lives in GOBIN.
		if runtime.GOOS == "darwin" && os.Getenv("MYGO_GHOSTTY_VT") == "" {
			resources, inApp := executableResourceDir()
			library := ""
			if resources != "" {
				library = filepath.Join(resources, "libghostty-vt.dylib")
			}
			if !inApp && !fileExists(library) {
				library = filepath.Join(macOSAppBundlePath, "Contents", "Resources", "libghostty-vt.dylib")
			}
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
