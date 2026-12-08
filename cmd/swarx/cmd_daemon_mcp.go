package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/daemon"
	"github.com/a1yamino/swarx/internal/mcp"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/ptyhost"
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

// cmdPTYHolder is the detached child entry point used by the daemon.
func (a *invocation) cmdPTYHolder(ctx context.Context, args []string) int {
	if len(args) != 1 || args[0] == "" {
		return a.failArg("PTY holder requires its socket path")
	}
	if err := ptyhost.ServeHolder(ctx, args[0]); err != nil {
		return a.fail(err)
	}
	return 0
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

	managedSession := a.managedSessionCandidate(globalOpts{})
	if managedSession != nil && isAGYProvider(leadAgent) {
		managedSession.HasAGYContext = true
	}
	srv, err := mcp.NewServer(cli, mcp.Config{
		Mode:                 mode,
		TaskID:               taskID,
		WorkerID:             workerID,
		WorkerToken:          token,
		DefaultWorkspacePath: workspace,
		DefaultLeadAgent:     leadAgent,
		ManagedSession:       managedSession,
		ManagedSocketPath:    os.Getenv(client.EnvSocketPath),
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
