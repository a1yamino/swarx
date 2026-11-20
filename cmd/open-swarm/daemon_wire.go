package main

import (
	"context"

	"github.com/a1yamino/open-swarm/internal/daemon"
)

func init() {
	DefaultDaemonRunner = func(ctx context.Context, cfg DaemonConfig) error {
		return daemon.Run(ctx, daemon.Config{
			SocketPath: cfg.SocketPath,
			DBPath:     cfg.DBPath,
			StateDir:   cfg.StateDir,
			ConfigDir:  cfg.ConfigDir,
			Version:    Version,
		})
	}
}
