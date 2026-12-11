package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/daemon"
	"github.com/stillpluto/swarx/internal/mcp"
	"github.com/stillpluto/swarx/internal/protocol"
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

func (a *invocation) cmdDaemon(ctx context.Context, args []string) int {
	cfg := DaemonConfig{
		SocketPath: a.socketPath,
		ConfigDir:  defaultConfigDir(),
		StateDir:   strings.TrimSpace(os.Getenv("SWARX_STATE_DIR")),
		Foreground: true,
	}

	fs := a.newFlagSet("daemon")
	fs.StringVar(&cfg.DBPath, "db", "", "SQLite database path (defaults to <state-dir>/state.db)")
	fs.StringVar(&cfg.ConfigDir, "config-dir", cfg.ConfigDir, "Global configuration directory ($SWARX_CONFIG_DIR or ~/.config/swarx)")
	fs.StringVar(&cfg.StateDir, "state-dir", cfg.StateDir, "State directory ($SWARX_STATE_DIR or derived from --socket)")
	fs.BoolVar(&cfg.Foreground, "foreground", cfg.Foreground, "Run daemon in foreground")

	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}

	if a.socketPath != "" {
		cfg.SocketPath = a.socketPath
	}

	runner := a.DaemonRunner
	if runner == nil {
		runner = DefaultDaemonRunner
	}
	if runner == nil {
		return a.fail(protocol.NewError(
			protocol.ErrDaemonUnavailable,
			"daemon runner is not registered in this build",
		))
	}

	if err := runner(ctx, cfg); err != nil {
		return a.fail(err)
	}
	return 0
}

func (a *invocation) cmdMCP(ctx context.Context, args []string) int {
	var (
		modeStr   = string(mcp.ModeLead)
		taskID    string
		workerID  string
		token     = os.Getenv(client.EnvWorkerToken)
		workspace string
		leadAgent string
	)

	fs := a.newFlagSet("mcp")
	fs.StringVar(&modeStr, "mode", modeStr, "MCP server isolation mode: lead or worker")
	fs.StringVar(&taskID, "task", "", "Task ID (required in worker mode)")
	fs.StringVar(&workerID, "worker", "", "Worker ID (required in worker mode)")
	fs.StringVar(&token, "token", token, "Worker authentication token (defaults to $SWARX_WORKER_TOKEN)")
	fs.StringVar(&workspace, "workspace", "", "Default workspace root path for lead mode")
	fs.StringVar(&leadAgent, "lead-agent", "", "Default foreground lead agent identifier")

	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}

	mode := mcp.Mode(strings.TrimSpace(modeStr))
	if !mode.Valid() {
		return a.failArg("invalid --mode %q (want lead or worker)", modeStr)
	}
	if mode == mcp.ModeLead && workspace == "" {
		workspace = a.defaultWorkspace("")
	}

	cli := a.openClient(a.globalOpts, func(opts *client.Options) {
		if mode == mcp.ModeLead && foregroundSessionSource() == "" {
			opts.LeadSource = fmt.Sprintf("mcp:%d", os.Getpid())
		}
		if mode == mcp.ModeWorker {
			opts.WorkerToken = token
			opts.WorkerID = workerID
		}
	})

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
		return a.fail(err)
	}

	if err := srv.Serve(ctx, a.Stdin, a.Stdout); err != nil {
		return a.fail(err)
	}
	return 0
}
