package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/a1yamino/swarx/internal/agysession"
	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/sessionhook"
)

const (
	maxHookPayloadBytes = 1 << 20
	hookReportTimeout   = 1500 * time.Millisecond
)

func (a *App) cmdSession(ctx context.Context, g *globalOpts, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		a.printSessionUsage(a.Stdout)
		return 0
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "bind":
		return a.cmdSessionBind(ctx, g, rest)
	case "clear":
		return a.cmdSessionClear(ctx, g, rest)
	case "hook":
		return a.cmdSessionHook(ctx, g, rest)
	case "hook-install":
		return a.cmdSessionHookInstall(g, rest)
	case "hook-uninstall":
		return a.cmdSessionHookUninstall(g, rest)
	case "hook-status":
		return a.cmdSessionHookStatus(g, rest)
	default:
		return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "unknown session subcommand %q (expected bind, clear, hook, hook-install, hook-uninstall, or hook-status)", sub))
	}
}

func (a *App) printSessionUsage(w io.Writer) {
	fmt.Fprint(w, `Usage:
  swarx session <subcommand> [flags]

Subcommands:
  bind            Bind an external interactive CLI session to a task (optional resume argv after '--')
  clear           Clear the external session binding recorded for a task
  hook            Ingest a CLI lifecycle hook JSON payload from stdin when running inside a Swarx terminal
  hook-install    Register Swarx's SessionStart hook for a supported CLI (codex | claude | all)
  hook-uninstall  Remove Swarx's SessionStart hook for a supported CLI (codex | claude | all)
  hook-status     Inspect local CLI hook installation status without modifying files

Examples:
  swarx session bind --provider mycli --id sess-42 --cwd /repo -- mycli resume sess-42
  swarx session clear --task task_123
  swarx session hook codex
  swarx session hook mycli -- mycli continue {id}
  swarx session hook-install codex
  swarx session hook-uninstall all
`)
}

func (a *App) cmdSessionBind(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID     string
		ptyID      string
		provider   string
		externalID string
		cwd        string
		ifManaged  bool
	)
	fs := a.newFlagSet("session bind", g)
	fs.StringVar(&taskID, "task", "", "Target task ID (default $SWARX_TASK_ID)")
	fs.StringVar(&ptyID, "pty", "", "Hosted PTY session ID (default $SWARX_PTY_SESSION_ID)")
	fs.StringVar(&provider, "provider", "", "External CLI/provider identifier (required, e.g. codex, claude, mycli)")
	fs.StringVar(&externalID, "id", "", "External session or thread ID")
	fs.StringVar(&cwd, "cwd", "", "Working directory for resuming the external session")
	fs.BoolVar(&ifManaged, "if-managed", false, "Exit 0 silently when SWARX_TASK_ID or SWARX_SOCKET is unset")
	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}

	taskID = resolveTaskIDFlag(taskID)
	if ptyID == "" {
		ptyID = strings.TrimSpace(os.Getenv("SWARX_PTY_SESSION_ID"))
	}
	provider = strings.TrimSpace(provider)
	externalID = strings.TrimSpace(externalID)
	cwd = strings.TrimSpace(cwd)

	if ifManaged && (taskID == "" || strings.TrimSpace(firstNonEmpty(g.socketPath, os.Getenv(client.EnvSocketPath))) == "") {
		return a.succeed(*g, map[string]any{"skipped": true, "reason": "not_managed"}, func(io.Writer) {})
	}
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required (or set SWARX_TASK_ID)"))
	}
	if provider == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--provider is required"))
	}

	resumeArgv := cleanArgv(fs.Args())
	cli := a.newClient(*g)
	resp, err := cli.BindTaskSession(ctx, taskID, protocol.BindSessionRequest{
		Provider:          provider,
		ExternalSessionID: externalID,
		PTYSessionID:      ptyID,
		Cwd:               cwd,
		ResumeArgv:        resumeArgv,
	})
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, resp, func(w io.Writer) {
		fmt.Fprintf(w, "Bound %s session", resp.Binding.Provider)
		if resp.Binding.ExternalSessionID != "" {
			fmt.Fprintf(w, " %s", resp.Binding.ExternalSessionID)
		}
		fmt.Fprintf(w, " to task %s\n", resp.Binding.TaskID)
	})
}

func (a *App) cmdSessionClear(ctx context.Context, g *globalOpts, args []string) int {
	var taskID string
	fs := a.newFlagSet("session clear", g)
	fs.StringVar(&taskID, "task", "", "Target task ID (default $SWARX_TASK_ID)")
	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required (or set SWARX_TASK_ID)"))
	}

	cli := a.newClient(*g)
	if err := cli.ClearTaskSessionBinding(ctx, taskID); err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, map[string]any{"cleared": true, "task_id": taskID}, func(w io.Writer) {
		fmt.Fprintf(w, "Cleared session binding for task %s\n", taskID)
	})
}

// cmdSessionHook ingests a generic CLI lifecycle hook JSON payload on stdin
// (e.g. SessionStart) and binds the session to the hosting Swarx task.
//
// When invoked outside a Swarx-managed terminal (SWARX_TASK_ID or SWARX_SOCKET
// missing), or if swarxd is unreachable, it exits 0 quietly without starting a
// daemon so it never interferes with normal CLI usage.
func (a *App) cmdSessionHook(ctx context.Context, g *globalOpts, args []string) int {
	var (
		provider string
		event    string
		taskID   string
		tabID    string
		ptyID    string
	)
	parseArgs := args
	if len(parseArgs) > 0 && !strings.HasPrefix(parseArgs[0], "-") {
		provider = strings.TrimSpace(parseArgs[0])
		parseArgs = parseArgs[1:]
	}

	fs := a.newFlagSet("session hook", g)
	fs.StringVar(&provider, "provider", provider, "External CLI/provider identifier (e.g. codex, claude, or custom name)")
	fs.StringVar(&event, "event", "", "Hook event name (e.g. SessionStart, UserPromptSubmit, PreToolUse, Notification, PermissionRequest, Stop, SessionEnd)")
	fs.StringVar(&taskID, "task", "", "Target task ID (default $SWARX_TASK_ID)")
	fs.StringVar(&tabID, "tab", "", "Target Agent tab ID (default $SWARX_TAB_ID)")
	fs.StringVar(&ptyID, "pty", "", "Hosted PTY session ID (default $SWARX_PTY_SESSION_ID)")
	if code, ok := a.parseFlags(fs, parseArgs, g); !ok {
		return code
	}
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "provider is required (usage: swarx session hook <provider> [-- <resume template...>])"))
	}

	taskID = resolveTaskIDFlag(taskID)
	if strings.TrimSpace(tabID) == "" {
		tabID = strings.TrimSpace(os.Getenv("SWARX_TAB_ID"))
	} else {
		tabID = strings.TrimSpace(tabID)
	}
	socketPath := strings.TrimSpace(firstNonEmpty(g.socketPath, os.Getenv(client.EnvSocketPath)))
	if ptyID == "" {
		ptyID = strings.TrimSpace(os.Getenv("SWARX_PTY_SESSION_ID"))
	}
	if (taskID == "" && tabID == "" && ptyID == "") || socketPath == "" {
		// Outside a Swarx-managed terminal: no-op immediately without blocking stdin or network.
		return 0
	}

	raw, _ := io.ReadAll(io.LimitReader(a.Stdin, maxHookPayloadBytes))
	ev, hasPayload := parseGenericHookPayload(raw)
	eventName := firstNonEmpty(event, ev.EventName, "SessionStart")

	reportCtx, cancel := context.WithTimeout(ctx, hookReportTimeout)
	defer cancel()

	hookGlobals := *g
	hookGlobals.socketPath = socketPath
	hookGlobals.noAutoStart = true
	cli := a.newClient(hookGlobals, func(opts *client.Options) {
		opts.DisableAutoStart = true
		opts.RequestTimeout = hookReportTimeout
	})

	if state, ok := hookEventActivityState(eventName); ok {
		if ptyID != "" {
			_, _ = cli.ReportPTYActivity(reportCtx, ptyID, protocol.ReportPTYActivityRequest{
				State:  state,
				Source: provider + ":" + eventName,
			})
		}
		return 0
	}

	if !hasPayload {
		return 0
	}
	templateArgv := cleanArgv(fs.Args())
	resumeArgv := buildHookResumeArgv(provider, ev.SessionID, ev.Cwd, templateArgv)
	if ev.SessionID == "" && len(resumeArgv) == 0 {
		return 0
	}

	if tabID != "" {
		_, _ = cli.BindAgentTabSession(reportCtx, tabID, protocol.BindTabSessionRequest{
			Provider:          provider,
			PTYSessionID:      ptyID,
			ExternalSessionID: ev.SessionID,
			Cwd:               ev.Cwd,
			ResumeArgv:        resumeArgv,
		})
	}
	if taskID != "" {
		// Best-effort non-blocking report so daemon downtime never disrupts the user's CLI.
		_, _ = cli.BindTaskSession(reportCtx, taskID, protocol.BindSessionRequest{
			Provider:            provider,
			ExternalSessionID:   ev.SessionID,
			PTYSessionID:        ptyID,
			Cwd:                 ev.Cwd,
			ResumeArgv:          resumeArgv,
			InferAGYPermissions: len(templateArgv) == 0 && isAGYProvider(provider),
		})
	}
	return 0
}

func hookEventActivityState(eventName string) (protocol.AgentTabStatus, bool) {
	switch strings.ToLower(strings.TrimSpace(eventName)) {
	case "userpromptsubmit", "pretooluse":
		return protocol.AgentTabWorking, true
	case "notification", "permissionrequest":
		return protocol.AgentTabWaiting, true
	case "stop", "sessionend":
		return protocol.AgentTabIdle, true
	default:
		return "", false
	}
}

type genericHookPayload struct {
	SessionID string
	Cwd       string
	EventName string
}

func parseGenericHookPayload(raw []byte) (genericHookPayload, bool) {
	var fields map[string]any
	if len(strings.TrimSpace(string(raw))) == 0 {
		return genericHookPayload{}, false
	}
	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) == 0 {
		return genericHookPayload{}, false
	}
	strField := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := fields[k]; ok {
				if s, ok := v.(string); ok {
					if trimmed := strings.TrimSpace(s); trimmed != "" {
						return trimmed
					}
				}
			}
		}
		return ""
	}
	return genericHookPayload{
		SessionID: strField("session_id", "sessionId", "thread_id", "threadId"),
		Cwd:       strField("cwd", "working_directory", "workingDirectory"),
		EventName: strField("hook_event_name", "hookEventName", "event"),
	}, true
}

func buildHookResumeArgv(provider, sessionID, cwd string, templateArgv []string) []string {
	if len(templateArgv) > 0 {
		out := make([]string, 0, len(templateArgv))
		for _, part := range templateArgv {
			expanded := strings.ReplaceAll(part, "{id}", sessionID)
			expanded = strings.ReplaceAll(expanded, "{cwd}", cwd)
			if strings.TrimSpace(expanded) == "" {
				// If a required placeholder expanded to empty, abort template expansion.
				if strings.Contains(part, "{id}") || strings.Contains(part, "{cwd}") {
					return nil
				}
				continue
			}
			out = append(out, expanded)
		}
		return out
	}
	if sessionID == "" {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex":
		return []string{"codex", "resume", sessionID}
	case "agy", "antigravity":
		return []string{"agy", "--conversation", sessionID}
	case "claude", "claude-code":
		return []string{"claude", "--resume", sessionID}
	default:
		return nil
	}
}

func cleanArgv(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	out := make([]string, 0, len(args))
	for _, arg := range args {
		if arg != "" {
			out = append(out, arg)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (a *App) cmdSessionHookInstall(g *globalOpts, args []string) int {
	var binaryPath string
	provider := ""
	parseArgs := args
	if len(parseArgs) > 0 && !strings.HasPrefix(parseArgs[0], "-") {
		provider = strings.TrimSpace(parseArgs[0])
		parseArgs = parseArgs[1:]
	}
	fs := a.newFlagSet("session hook-install", g)
	fs.StringVar(&provider, "provider", provider, "Target CLI provider (codex | claude | all)")
	fs.StringVar(&binaryPath, "binary", "", "Override swarx binary path written into hook config")
	if code, ok := a.parseFlags(fs, parseArgs, g); !ok {
		return code
	}
	if provider == "" && fs.NArg() > 0 {
		provider = strings.TrimSpace(fs.Arg(0))
	}
	results, err := sessionhook.Install(sessionhook.Options{
		BinaryPath: binaryPath,
		LookPath:   a.LookPath,
	}, provider)
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, map[string]any{"results": results}, func(w io.Writer) {
		for _, r := range results {
			fmt.Fprintf(w, "%s: %s (%s)\n", r.Provider, r.Action, r.ConfigPath)
		}
	})
}

func (a *App) cmdSessionHookUninstall(g *globalOpts, args []string) int {
	provider := ""
	parseArgs := args
	if len(parseArgs) > 0 && !strings.HasPrefix(parseArgs[0], "-") {
		provider = strings.TrimSpace(parseArgs[0])
		parseArgs = parseArgs[1:]
	}
	fs := a.newFlagSet("session hook-uninstall", g)
	fs.StringVar(&provider, "provider", provider, "Target CLI provider (codex | claude | all)")
	if code, ok := a.parseFlags(fs, parseArgs, g); !ok {
		return code
	}
	if provider == "" && fs.NArg() > 0 {
		provider = strings.TrimSpace(fs.Arg(0))
	}
	results, err := sessionhook.Uninstall(sessionhook.Options{
		LookPath: a.LookPath,
	}, provider)
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, map[string]any{"results": results}, func(w io.Writer) {
		for _, r := range results {
			fmt.Fprintf(w, "%s: %s (%s)\n", r.Provider, r.Action, r.ConfigPath)
		}
	})
}

func (a *App) cmdSessionHookStatus(g *globalOpts, args []string) int {
	fs := a.newFlagSet("session hook-status", g)
	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	statuses, err := sessionhook.Status(sessionhook.Options{
		LookPath: a.LookPath,
	})
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, map[string]any{"providers": statuses}, func(w io.Writer) {
		for _, st := range statuses {
			state := "not_installed"
			if st.HookInstalled {
				state = "installed"
			}
			fmt.Fprintf(w, "%s: hook=%s binary=%v config_dir=%v (%s)\n",
				st.Provider, state, st.BinaryInstalled, st.ConfigDirExists, st.ConfigPath)
		}
	})
}

// managedSessionCandidate is shared by CLI calls and the stdio MCP backend.
// The daemon checks the live PTY before using any of these hints.
func (a *App) managedSessionCandidate(g globalOpts) *protocol.ManagedSession {
	taskID := strings.TrimSpace(os.Getenv("SWARX_TASK_ID"))
	tabID := strings.TrimSpace(os.Getenv("SWARX_TAB_ID"))
	ptyID := strings.TrimSpace(os.Getenv("SWARX_PTY_SESSION_ID"))
	socketPath := strings.TrimSpace(os.Getenv(client.EnvSocketPath))
	if ptyID == "" || socketPath == "" ||
		filepath.Clean(firstNonEmpty(g.socketPath, socketPath)) != filepath.Clean(socketPath) {
		return nil
	}
	return &protocol.ManagedSession{
		TaskID:        taskID,
		TabID:         tabID,
		PTYID:         ptyID,
		AGYID:         agysession.CurrentConversationID(),
		HasAGYContext: os.Getenv("ANTIGRAVITY_CONVERSATION_ID") != "" || os.Getenv("ANTIGRAVITY_SOURCE_METADATA") != "",
		CodexID:       strings.TrimSpace(os.Getenv("CODEX_THREAD_ID")),
	}
}

func isAGYProvider(provider string) bool {
	return strings.EqualFold(provider, "agy") || strings.EqualFold(provider, "antigravity")
}
