package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

// agy runs this command on state changes. Its stdout belongs to the user's
// title/HUD. Reporting must never launch a daemon or replace that output.
func (a *invocation) cmdAGYTitle(ctx context.Context, args []string) int {
	revision := agyObservationRevision()
	body, err := io.ReadAll(io.LimitReader(a.Stdin, maxHookPayloadBytes+1))
	if err == nil && len(body) <= maxHookPayloadBytes {
		var state struct {
			ConversationID    *string `json:"conversation_id"`
			ConversationTitle string  `json:"conversation_title"`
		}
		ptyID := strings.TrimSpace(os.Getenv("SWARX_PTY_SESSION_ID"))
		socket := strings.TrimSpace(os.Getenv(client.EnvSocketPath))
		if ptyID != "" && socket != "" && revision != 0 && json.Unmarshal(body, &state) == nil && state.ConversationID != nil {
			const timeout = 500 * time.Millisecond
			reportCtx, cancel := context.WithTimeout(ctx, timeout)
			cli := a.ClientFactory(client.Options{SocketPath: socket, DisableAutoStart: true, RequestTimeout: timeout})
			_, _ = cli.ReportAGYActivityContext(reportCtx, ptyID, protocol.AGYActivityContext{
				PID: os.Getppid(), Revision: revision, ConversationID: *state.ConversationID,
				ConversationTitle: state.ConversationTitle,
			})
			cancel()
			cli.Close()
		}
	}
	if len(args) == 1 && args[0] != "" {
		cmd := exec.CommandContext(ctx, "sh", "-c", args[0])
		cmd.Stdin = io.MultiReader(bytes.NewReader(body), a.Stdin)
		cmd.Stdout, cmd.Stderr = a.Stdout, a.Stderr
		if err := cmd.Run(); err != nil {
			if e, ok := err.(*exec.ExitError); ok {
				return e.ExitCode()
			}
			return 1
		}
	}
	return 0
}
