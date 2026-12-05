// Command swarx is the single-binary CLI, MCP server, and daemon launcher
// for Swarx.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

// Version is the CLI/MCP build version string (overridable via -ldflags).
var Version = "0.1.0"

// DaemonConfig holds resolved configuration passed to DaemonRunner by
// `swarx daemon`.
type DaemonConfig struct {
	SocketPath string
	DBPath     string
	ConfigDir  string
	StateDir   string
	Foreground bool
}

// DaemonRunner executes swarxd until ctx is cancelled.
// Phase 3 integration registers DefaultDaemonRunner (e.g. from a separate
// wiring file) so `cmd/swarx` stays decoupled from `internal/daemon`
// without circular dependencies.
type DaemonRunner func(ctx context.Context, cfg DaemonConfig) error

// DefaultDaemonRunner is invoked by `swarx daemon` when App.DaemonRunner
// is nil.
var DefaultDaemonRunner DaemonRunner

// App encapsulates CLI dependencies and I/O streams for clean testing.
type App struct {
	Stdin         io.Reader
	Stdout        io.Writer
	Stderr        io.Writer
	DaemonRunner  DaemonRunner
	ClientFactory func(opts client.Options) *client.Client
	Getwd         func() (string, error)
	LookPath      func(file string) (string, error)
}

func defaultApp() *App {
	return &App{
		Stdin:        os.Stdin,
		Stdout:       os.Stdout,
		Stderr:       os.Stderr,
		DaemonRunner: DefaultDaemonRunner,
		ClientFactory: func(opts client.Options) *client.Client {
			return client.New(opts)
		},
		Getwd:    os.Getwd,
		LookPath: defaultLookPath,
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	app := defaultApp()
	os.Exit(app.Run(ctx, os.Args[1:]))
}

type globalOpts struct {
	jsonOut     bool
	socketPath  string
	noAutoStart bool
}

// Run parses arguments, dispatches the requested subcommand, writes formatted
// output (human-readable or protocol.CLIResponse JSON), and returns an exit code.
func (a *App) Run(ctx context.Context, args []string) int {
	a.initDefaults()

	var globals globalOpts
	rootFS := flag.NewFlagSet("swarx", flag.ContinueOnError)
	rootFS.SetOutput(io.Discard)
	bindGlobalFlags(rootFS, &globals)

	if err := rootFS.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			a.printRootUsage(a.Stdout)
			return 0
		}
		return a.fail(globals, protocol.WrapError(protocol.ErrInvalidArgument, "parse global flags", err))
	}

	rest := rootFS.Args()
	if len(rest) == 0 {
		a.printRootUsage(a.Stdout)
		return 0
	}

	cmd := rest[0]
	subArgs := rest[1:]

	switch cmd {
	case "help", "-h", "--help":
		a.printRootUsage(a.Stdout)
		return 0
	case "version":
		return a.succeed(globals, map[string]string{"version": Version}, func(w io.Writer) {
			fmt.Fprintf(w, "swarx %s\n", Version)
		})
	case "__pty-holder":
		return a.cmdPTYHolder(ctx, &globals, subArgs)
	case "daemon":
		return a.cmdDaemon(ctx, &globals, subArgs)
	case "mcp":
		return a.cmdMCP(ctx, &globals, subArgs)
	case "models":
		return a.cmdProfilesList(ctx, &globals, subArgs)
	case "profiles":
		return a.cmdProfiles(ctx, &globals, subArgs)
	case "policy":
		return a.cmdPolicy(ctx, &globals, subArgs)
	case "create", "create-task":
		return a.cmdCreate(ctx, &globals, subArgs)
	case "takeover":
		return a.cmdTakeover(ctx, &globals, subArgs)
	case "current-model":
		return a.cmdCurrentModel(&globals, subArgs)
	case "spawn":
		return a.cmdSpawn(ctx, &globals, subArgs)
	case "assign":
		return a.cmdAssign(ctx, &globals, subArgs)
	case "wait":
		return a.cmdWait(ctx, &globals, subArgs)
	case "inbox":
		return a.cmdInbox(ctx, &globals, subArgs)
	case "post":
		return a.cmdPost(ctx, &globals, subArgs)
	case "reply":
		return a.cmdReply(ctx, &globals, subArgs)
	case "status":
		return a.cmdStatus(ctx, &globals, subArgs)
	case "board":
		return a.cmdBoard(ctx, &globals, subArgs)
	case "diff":
		return a.cmdDiff(ctx, &globals, subArgs)
	case "approve":
		return a.cmdApprove(ctx, &globals, subArgs)
	case "approve-mode":
		return a.cmdApproveMode(ctx, &globals, subArgs)
	case "merge":
		return a.cmdMerge(ctx, &globals, subArgs)
	case "stop":
		return a.cmdStop(ctx, &globals, subArgs)
	case "retry":
		return a.cmdRetry(ctx, &globals, subArgs)
	case "switch":
		return a.cmdSwitch(ctx, &globals, subArgs)
	case "complete":
		return a.cmdComplete(ctx, &globals, subArgs)
	case "reopen":
		return a.cmdReopen(ctx, &globals, subArgs)
	case "attach":
		return a.cmdAttach(ctx, &globals, subArgs)
	case "term":
		return a.cmdTerm(ctx, &globals, subArgs)
	case "session":
		return a.cmdSession(ctx, &globals, subArgs)
	case "setup":
		return a.cmdSetup(ctx, &globals, subArgs)
	case "open":
		return a.cmdOpen(ctx, &globals, subArgs)
	case "tray":
		return a.cmdTray(ctx, &globals, subArgs)
	case "doctor":
		return a.cmdDoctor(ctx, &globals, subArgs)
	default:
		return a.fail(globals, protocol.Errorf(protocol.ErrInvalidArgument, "unknown command %q (run 'swarx --help' for usage)", cmd))
	}
}

func (a *App) initDefaults() {
	if a.Stdin == nil {
		a.Stdin = os.Stdin
	}
	if a.Stdout == nil {
		a.Stdout = os.Stdout
	}
	if a.Stderr == nil {
		a.Stderr = os.Stderr
	}
	if a.ClientFactory == nil {
		a.ClientFactory = func(opts client.Options) *client.Client {
			return client.New(opts)
		}
	}
	if a.Getwd == nil {
		a.Getwd = os.Getwd
	}
	if a.LookPath == nil {
		a.LookPath = defaultLookPath
	}
}

func bindGlobalFlags(fs *flag.FlagSet, g *globalOpts) {
	fs.BoolVar(&g.jsonOut, "json", g.jsonOut, "Emit machine-readable JSON output (protocol.CLIResponse)")
	fs.StringVar(&g.socketPath, "socket", g.socketPath, "Override swarxd Unix socket path (default $SWARX_SOCKET or ~/.local/state/swarx/swarxd.sock)")
	fs.BoolVar(&g.noAutoStart, "no-auto-start", g.noAutoStart, "Do not lazy-start swarxd if unreachable")
}

func (a *App) newFlagSet(name string, g *globalOpts) *flag.FlagSet {
	fs := flag.NewFlagSet("swarx "+name, flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	bindGlobalFlags(fs, g)
	return fs
}

func (a *App) parseFlags(fs *flag.FlagSet, args []string, g *globalOpts) (int, bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, false
		}
		return a.fail(*g, protocol.WrapError(protocol.ErrInvalidArgument, "invalid flags", err)), false
	}
	return 0, true
}

func (a *App) newClient(g globalOpts, extra ...func(*client.Options)) *client.Client {
	opts := client.Options{
		SocketPath:       g.socketPath,
		DisableAutoStart: g.noAutoStart,
		LeadSource:       currentLeadSource(),
		ManagedSession:   a.managedSessionCandidate(g),
	}
	for _, fn := range extra {
		fn(&opts)
	}
	return a.ClientFactory(opts)
}

func (a *App) defaultWorkspace(explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	if wd, err := a.Getwd(); err == nil {
		return wd
	}
	return ""
}

func (a *App) succeed(g globalOpts, data any, human func(w io.Writer)) int {
	if g.jsonOut {
		enc := json.NewEncoder(a.Stdout)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(protocol.CLIResponse{OK: true, Data: data})
		return 0
	}
	if human != nil {
		human(a.Stdout)
	} else if data != nil {
		enc := json.NewEncoder(a.Stdout)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		_ = enc.Encode(data)
	}
	return 0
}

func (a *App) fail(g globalOpts, err error) int {
	var pe *protocol.Error
	if !errors.As(err, &pe) {
		pe = protocol.NewError(protocol.CodeOf(err), err.Error())
	}
	if g.jsonOut {
		enc := json.NewEncoder(a.Stdout)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(protocol.CLIResponse{OK: false, Error: pe})
		return 1
	}
	fmt.Fprintf(a.Stderr, "error [%s]: %s\n", pe.Code, pe.Message)
	return 1
}

func (a *App) printRootUsage(w io.Writer) {
	fmt.Fprint(w, `swarx - Local multi-agent collaboration CLI, MCP server, and daemon launcher

Usage:
  swarx [--json] [--socket <path>] <command> [flags]

Commands:
  daemon         Run the swarxd local daemon
  takeover       Transfer ownership to this caller (--task <id> --from <current lead_owner>)
  mcp            Start stdio JSON-RPC 2.0 MCP server (--mode=lead|worker)
  models         List authorized runtime model choices (profiles list)
  profiles       Manage member profiles (list | set | allow | validate)
  policy         Inspect effective default approval and merge policy (show)
  create         Create a new swarm task (alias: create-task)
  current-model  Read the model ID of the active foreground turn
  spawn          Spawn a background worker on a task
  assign         Give one existing member an implementation or review assignment
  wait           Wait for the next actionable swarm event or heartbeat
  inbox          Fetch unread events, pending permissions, and waiting merges
  post           Append a message to a task's message board
  reply          Answer a worker's clarification question
  status         Show task snapshot (or list tasks when --task is omitted)
  board          Show task message board posts
  diff           Show worktree branch or workspace diffs
  approve        Approve or deny a pending permission request
  approve-mode   Toggle task approval mode (manual | lead_delegated | always_allow)
  merge          Merge a verified worktree branch into main workspace
  stop           Stop a running or waiting worker
  retry          Retry a failed, stopped, or quota-exhausted worker
  switch         Switch a worker to another allowlisted profile
  complete       Complete a task after final review
  reopen         Reopen a completed task into a new collaboration round
  attach         Attach raw terminal to a daemon-hosted foreground PTY session
  term           Start, find, attach, recover, or end hosted terminals
  session        Bind, clear, or manage hooks for external CLI sessions on a task
  setup          Connect Codex, Antigravity, or Claude Code to Swarx on demand
  open           Open the desktop workbench (optionally focused on --task)
  tray           Start the menu bar companion tray mode silently (--tray)
  doctor         Inspect local environment, CLI availability, and daemon status

Run 'swarx <command> --help' for subcommand flags.
`)
}

// stringSliceFlag collects repeatable and comma-separated string flag values.
type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(val string) error {
	for _, part := range strings.Split(val, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			*s = append(*s, part)
		}
	}
	return nil
}

// repeatStringFlag collects repeatable flag values without splitting on commas
// (used for natural-language conventions that may contain commas).
type repeatStringFlag []string

func (s *repeatStringFlag) String() string {
	return strings.Join(*s, "; ")
}

func (s *repeatStringFlag) Set(val string) error {
	val = strings.TrimSpace(val)
	if val != "" {
		*s = append(*s, val)
	}
	return nil
}

// optionalBoolFlag tracks whether a boolean flag was explicitly provided.
type optionalBoolFlag struct {
	set   bool
	value bool
}

func (b *optionalBoolFlag) String() string {
	if !b.set {
		return ""
	}
	if b.value {
		return "true"
	}
	return "false"
}

func (b *optionalBoolFlag) IsBoolFlag() bool { return true }

func (b *optionalBoolFlag) Set(s string) error {
	b.set = true
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "t", "true", "yes", "on":
		b.value = true
	case "0", "f", "false", "no", "off":
		b.value = false
	default:
		return fmt.Errorf("invalid boolean value %q", s)
	}
	return nil
}

func defaultStateDir() string {
	if v := strings.TrimSpace(os.Getenv("SWARX_STATE_DIR")); v != "" {
		return filepath.Clean(v)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "swarx")
	}
	return filepath.Join(home, ".local", "state", "swarx")
}

func defaultConfigDir() string {
	if v := strings.TrimSpace(os.Getenv("SWARX_CONFIG_DIR")); v != "" {
		return filepath.Clean(v)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "swarx-config")
	}
	return filepath.Join(home, ".config", "swarx")
}
