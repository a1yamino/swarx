package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/mcp"
	"github.com/a1yamino/swarx/internal/protocol"
)

func (a *App) cmdDaemon(ctx context.Context, g *globalOpts, args []string) int {
	cfg := DaemonConfig{
		SocketPath: g.socketPath,
		ConfigDir:  defaultConfigDir(),
		StateDir:   strings.TrimSpace(os.Getenv("SWARX_STATE_DIR")),
		Foreground: true,
	}

	fs := a.newFlagSet("daemon", g)
	fs.StringVar(&cfg.DBPath, "db", "", "SQLite database path (defaults to <state-dir>/state.db)")
	fs.StringVar(&cfg.ConfigDir, "config-dir", cfg.ConfigDir, "Global configuration directory ($SWARX_CONFIG_DIR or ~/.config/swarx)")
	fs.StringVar(&cfg.StateDir, "state-dir", cfg.StateDir, "State directory ($SWARX_STATE_DIR or derived from --socket)")
	fs.BoolVar(&cfg.Foreground, "foreground", cfg.Foreground, "Run daemon in foreground")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}

	if g.socketPath != "" {
		cfg.SocketPath = g.socketPath
	}

	runner := a.DaemonRunner
	if runner == nil {
		runner = DefaultDaemonRunner
	}
	if runner == nil {
		return a.fail(*g, protocol.NewError(
			protocol.ErrDaemonUnavailable,
			"daemon runner is not registered in this build",
		))
	}

	if err := runner(ctx, cfg); err != nil {
		return a.fail(*g, err)
	}
	return 0
}

func (a *App) cmdMCP(ctx context.Context, g *globalOpts, args []string) int {
	var (
		modeStr   = string(mcp.ModeLead)
		taskID    string
		workerID  string
		token     = os.Getenv(client.EnvWorkerToken)
		workspace string
		leadAgent string
	)

	fs := a.newFlagSet("mcp", g)
	fs.StringVar(&modeStr, "mode", modeStr, "MCP server isolation mode: lead or worker")
	fs.StringVar(&taskID, "task", "", "Task ID (required in worker mode)")
	fs.StringVar(&workerID, "worker", "", "Worker ID (required in worker mode)")
	fs.StringVar(&token, "token", token, "Worker authentication token (defaults to $SWARX_WORKER_TOKEN)")
	fs.StringVar(&workspace, "workspace", "", "Default workspace root path for lead mode")
	fs.StringVar(&leadAgent, "lead-agent", "", "Default foreground lead agent identifier")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}

	mode := mcp.Mode(strings.TrimSpace(modeStr))
	if !mode.Valid() {
		return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "invalid --mode %q (want lead or worker)", modeStr))
	}
	if mode == mcp.ModeLead && workspace == "" {
		workspace = a.defaultWorkspace("")
	}

	cli := a.newClient(*g, func(opts *client.Options) {
		if mode == mcp.ModeLead && foregroundSessionSource() == "" {
			opts.LeadSource = fmt.Sprintf("mcp:%d", os.Getpid())
		}
		if mode == mcp.ModeWorker {
			opts.WorkerToken = token
			opts.WorkerID = workerID
		}
	})
	defer cli.Close()

	srv, err := mcp.NewServer(cli, mcp.Config{
		Mode:                 mode,
		TaskID:               taskID,
		WorkerID:             workerID,
		WorkerToken:          token,
		DefaultWorkspacePath: workspace,
		DefaultLeadAgent:     leadAgent,
		ServerVersion:        Version,
		Stderr:               a.Stderr,
	})
	if err != nil {
		return a.fail(*g, err)
	}

	if err := srv.Serve(ctx, a.Stdin, a.Stdout); err != nil {
		return a.fail(*g, err)
	}
	return 0
}
