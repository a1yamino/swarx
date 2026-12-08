package client

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

type managedSessionKey struct{}

type managedSessionRequest struct {
	protocol.ManagedSession
	socketPath string
}

func (r managedSessionRequest) matchesSocket(socketPath string) bool {
	return r.socketPath == "" || filepath.Clean(r.socketPath) == filepath.Clean(socketPath)
}

// WithManagedSession sets the terminal evidence for a single tool call.
func WithManagedSession(ctx context.Context, session protocol.ManagedSession, socketPath string) context.Context {
	return context.WithValue(ctx, managedSessionKey{}, managedSessionRequest{session, strings.TrimSpace(socketPath)})
}

// TaskContext describes what an omitted task ID refers to.
type TaskContext struct {
	ID        string
	HostedAGY bool
}

// ResolveImplicitTask resolves an omitted task ID against the caller's live
// AGY conversation. The daemon returns the task and conversation in one PTY
// snapshot. Other callers retain the legacy environment default.
func (c *Client) ResolveImplicitTask(ctx context.Context, legacy string) (TaskContext, error) {
	caller, managed := ctx.Value(managedSessionKey{}).(managedSessionRequest)
	fallback := TaskContext{ID: strings.TrimSpace(legacy)}
	if !managed {
		return fallback, nil
	}
	if !caller.matchesSocket(c.socketPath) {
		if caller.HasAGYContext {
			return TaskContext{}, protocol.NewError(protocol.ErrConflict, "the current Antigravity terminal belongs to another daemon. Supply an explicit task ID.")
		}
		return fallback, nil
	}

	const convergenceWindow = 500 * time.Millisecond
	deadline := time.Now().Add(convergenceWindow)
	for {
		pty, err := c.GetPTYSession(ctx, caller.PTYID)
		if err != nil {
			// A manually configured session binding can name a PTY outside
			// the host. Genuine hosted PTYs also receive a tab ID.
			if caller.TabID == "" && !caller.HasAGYContext && protocol.IsCode(err, protocol.ErrNotFound) {
				return fallback, nil
			}
			return TaskContext{}, err
		}
		act := pty.Activity
		foregroundAGY := act != nil && act.ForegroundProvider == protocol.AgentAntigravity
		if !foregroundAGY && !caller.HasAGYContext {
			return fallback, nil
		}
		if pty.ID != caller.PTYID || pty.Status != protocol.PTYRunning ||
			(caller.TabID != "" && pty.TabID != caller.TabID) {
			return TaskContext{}, protocol.NewError(protocol.ErrConflict, "the calling Antigravity terminal is no longer current")
		}
		if caller.AGYID == "" {
			return TaskContext{}, protocol.NewError(protocol.ErrInvalidArgument, "the current tool call is missing valid Antigravity conversation metadata. Supply an explicit task ID.")
		}
		if foregroundAGY && act.AGYContext != nil && act.AGYContext.ConversationID == caller.AGYID {
			return TaskContext{ID: pty.TaskID, HostedAGY: true}, nil
		}

		// A new turn can reach a tool before the terminal's title report.
		if time.Now().After(deadline) {
			return TaskContext{}, protocol.NewError(protocol.ErrConflict, "the calling Antigravity conversation does not match the current terminal. Supply an explicit task ID.")
		}
		select {
		case <-ctx.Done():
			return TaskContext{}, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
