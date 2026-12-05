package main

import (
	"context"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/ptyhost"
)

// cmdPTYHolder is the detached child entry point used by the daemon.
func (a *invocation) cmdPTYHolder(ctx context.Context, args []string) int {
	if len(args) != 1 || args[0] == "" {
		return a.fail(protocol.NewError(protocol.ErrInvalidArgument, "PTY holder requires its socket path"))
	}
	if err := ptyhost.ServeHolder(ctx, args[0]); err != nil {
		return a.fail(err)
	}
	return 0
}
