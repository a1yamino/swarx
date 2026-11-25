package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/a1yamino/swarx/internal/agysession"
	"github.com/a1yamino/swarx/internal/protocol"
)

func foregroundSessionSource() string {
	if id := strings.TrimSpace(os.Getenv("SWARX_PTY_SESSION_ID")); id != "" {
		return "pty:" + id
	}
	if id := strings.TrimSpace(os.Getenv("SWARX_LEAD_SOURCE")); id != "" {
		return "external:" + id
	}
	if id := agysession.CurrentConversationID(); id != "" {
		return "agy:" + id
	}
	if id := strings.TrimSpace(os.Getenv("CODEX_THREAD_ID")); id != "" {
		return "codex:" + id
	}
	return ""
}

func currentLeadSource() string {
	if source := foregroundSessionSource(); source != "" {
		return source
	}
	// A plain CLI invocation inherits its shell's session across commands.
	return terminalLeadSource()
}

func (a *App) cmdTakeover(ctx context.Context, g *globalOpts, args []string) int {
	fs := a.newFlagSet("takeover", g)
	task := fs.String("task", "", "Task ID (default $SWARX_TASK_ID)")
	from := fs.String("from", "", "Current lead_owner shown by status (required)")
	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	if strings.TrimSpace(*from) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--from requires the current lead_owner shown by status"))
	}
	cli := a.newClient(*g)
	defer cli.Close()
	result, err := cli.Takeover(ctx, resolveTaskIDFlag(*task), *from)
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, result, func(w io.Writer) { fmt.Fprintf(w, "Task %s lead owner: %s\n", result.ID, result.LeadOwner) })
}
