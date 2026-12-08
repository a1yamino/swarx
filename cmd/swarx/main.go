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
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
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

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var app App
	os.Exit(app.Run(ctx, os.Args[1:]))
}

type globalOpts struct {
	jsonOut     bool
	socketPath  string
	noAutoStart bool
}

// An invocation owns the options and daemon connection for one call to Run.
type invocation struct {
	*App
	globalOpts
	name       string
	connection *client.Client
}

// Run parses arguments, dispatches the requested subcommand, writes formatted
// output (human-readable or protocol.CLIResponse JSON), and returns an exit code.
func (a *App) Run(ctx context.Context, args []string) int {
	a.initDefaults()

	call := &invocation{App: a}
	defer func() {
		if call.connection != nil {
			call.connection.Close()
		}
	}()
	rootFS := flag.NewFlagSet("swarx", flag.ContinueOnError)
	rootFS.SetOutput(io.Discard)
	bindGlobalFlags(rootFS, &call.globalOpts)

	if err := rootFS.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			a.printRootUsage(a.Stdout)
			return 0
		}
		return call.fail(protocol.WrapError(protocol.ErrInvalidArgument, "parse global flags", err))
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
		return call.succeed(map[string]string{"version": Version}, func(w io.Writer) {
			fmt.Fprintf(w, "swarx %s\n", Version)
		})
	case "__pty-holder":
		return call.cmdPTYHolder(ctx, subArgs)
	case "create-task":
		cmd = "create"
	}
	for _, entry := range commands {
		if entry.name == cmd {
			call.name = entry.name
			return entry.run(call, ctx, subArgs)
		}
	}
	return call.failArg("unknown command %q (run 'swarx --help' for usage)", cmd)
}

var commands = []struct {
	name, description string
	run               func(*invocation, context.Context, []string) int
}{
	{"daemon", "Run the swarxd local daemon", (*invocation).cmdDaemon},
	{"takeover", "Transfer ownership to this caller (--task <id> --from <current lead_owner>)", (*invocation).cmdTakeover},
	{"mcp", "Start stdio JSON-RPC 2.0 MCP server (--mode=lead|worker)", (*invocation).cmdMCP},
	{"models", "List authorized runtime model choices (profiles list)", (*invocation).cmdProfilesList},
	{"profiles", "Manage member profiles (list | set | allow | validate)", (*invocation).cmdProfiles},
	{"policy", "Inspect effective default approval and merge policy (show)", (*invocation).cmdPolicy},
	{"create", "Create a new swarm task (alias: create-task)", (*invocation).cmdCreate},
	{"current-model", "Read the model ID of the active foreground turn", (*invocation).cmdCurrentModel},
	{"spawn", "Spawn a background worker on a task", (*invocation).cmdSpawn},
	{"assign", "Give one existing member an implementation or review assignment", (*invocation).cmdAssign},
	{"wait", "Wait for the next actionable swarm event or heartbeat", (*invocation).cmdWait},
	{"inbox", "Fetch unread events, pending permissions, and waiting merges", (*invocation).cmdInbox},
	{"post", "Append a message to a task's message board", (*invocation).cmdPost},
	{"reply", "Answer a worker's clarification question", (*invocation).cmdReply},
	{"status", "Show task snapshot (or list tasks when --task is omitted)", (*invocation).cmdStatus},
	{"board", "Show task message board posts", (*invocation).cmdBoard},
	{"diff", "Show worktree branch or workspace diffs", (*invocation).cmdDiff},
	{"approve", "Approve or deny a pending permission request", (*invocation).cmdApprove},
	{"approve-mode", "Toggle task approval mode (manual | lead_delegated | always_allow)", (*invocation).cmdApproveMode},
	{"merge", "Merge a verified worktree branch into main workspace", (*invocation).cmdMerge},
	{"stop", "Stop a running or waiting worker", (*invocation).cmdWorker},
	{"retry", "Retry a failed, stopped, or quota-exhausted worker", (*invocation).cmdWorker},
	{"switch", "Switch a worker to another allowlisted profile", (*invocation).cmdWorker},
	{"complete", "Complete a task after final review", (*invocation).cmdComplete},
	{"reopen", "Reopen a completed task into a new collaboration round", (*invocation).cmdReopen},
	{"attach", "Attach raw terminal to a daemon-hosted foreground PTY session", (*invocation).cmdAttach},
	{"term", "Start, find, attach, recover, or end hosted terminals", (*invocation).cmdTerm},
	{"session", "Bind, clear, or manage hooks for external CLI sessions on a task", (*invocation).cmdSession},
	{"setup", "Connect Codex, Antigravity, or Claude Code to Swarx on demand", (*invocation).cmdSetup},
	{"open", "Open the desktop workbench (optionally focused on --task)", (*invocation).cmdGUI},
	{"tray", "Start the menu bar companion tray mode silently (--tray)", (*invocation).cmdGUI},
	{"doctor", "Inspect local environment, CLI availability, and daemon status", (*invocation).cmdDoctor},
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
		a.ClientFactory = client.New
	}
	if a.Getwd == nil {
		a.Getwd = os.Getwd
	}
	if a.LookPath == nil {
		a.LookPath = exec.LookPath
	}
}

func bindGlobalFlags(fs *flag.FlagSet, g *globalOpts) {
	fs.BoolVar(&g.jsonOut, "json", g.jsonOut, "Emit machine-readable JSON output (protocol.CLIResponse)")
	fs.StringVar(&g.socketPath, "socket", g.socketPath, "Override swarxd Unix socket path (default $SWARX_SOCKET or ~/.local/state/swarx/swarxd.sock)")
	fs.BoolVar(&g.noAutoStart, "no-auto-start", g.noAutoStart, "Do not lazy-start swarxd if unreachable")
}

func (a *invocation) newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("swarx "+name, flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	bindGlobalFlags(fs, &a.globalOpts)
	return fs
}

func (a *invocation) parseFlags(fs *flag.FlagSet, args []string) (int, bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, false
		}
		return a.fail(protocol.WrapError(protocol.ErrInvalidArgument, "invalid flags", err)), false
	}
	return 0, true
}

func (a *invocation) client() *client.Client {
	if a.connection == nil {
		return a.openClient(a.globalOpts)
	}
	return a.connection
}

func (a *invocation) openClient(g globalOpts, extra ...func(*client.Options)) *client.Client {
	evidence := a.managedSessionCandidate(g)
	if evidence != nil && evidence.HasAGYContext {
		evidence.TaskID = ""
	}
	opts := client.Options{
		SocketPath:       g.socketPath,
		DisableAutoStart: g.noAutoStart,
		LeadSource:       currentLeadSource(),
		ManagedSession:   evidence,
	}
	for _, fn := range extra {
		fn(&opts)
	}
	a.connection = a.ClientFactory(opts)
	return a.connection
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

// result formats a daemon response only after the request succeeds.
func (a *invocation) result(data any, err error, human func(io.Writer)) int {
	if err != nil {
		return a.fail(err)
	}
	return a.succeed(data, human)
}

func writeJSON(w io.Writer, v any, indent bool) {
	enc := json.NewEncoder(w)
	if indent {
		enc.SetIndent("", "  ")
	}
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func (a *invocation) succeed(data any, human func(w io.Writer)) int {
	if a.jsonOut {
		writeJSON(a.Stdout, protocol.CLIResponse{OK: true, Data: data}, false)
		return 0
	}
	if human != nil {
		human(a.Stdout)
	} else if data != nil {
		writeJSON(a.Stdout, data, true)
	}
	return 0
}

func (a *invocation) failArg(format string, args ...any) int {
	if len(args) == 0 {
		return a.fail(protocol.NewError(protocol.ErrInvalidArgument, format))
	}
	return a.fail(protocol.Errorf(protocol.ErrInvalidArgument, format, args...))
}

func (a *invocation) requireNonEmpty(pairs ...string) (int, bool) {
	for i := 0; i+1 < len(pairs); i += 2 {
		if strings.TrimSpace(pairs[i+1]) == "" {
			return a.failArg("--%s is required", pairs[i]), false
		}
	}
	return 0, true
}

func resolveBodyArg(fs *flag.FlagSet, body string) string {
	if body == "" && fs.NArg() > 0 {
		return strings.Join(fs.Args(), " ")
	}
	return body
}

func fallback(val, def string) string {
	if val == "" {
		return def
	}
	return val
}

func labelIf(cond bool, t, f string) string {
	if cond {
		return t
	}
	return f
}

func (a *invocation) fail(err error) int {
	var pe *protocol.Error
	if !errors.As(err, &pe) {
		pe = protocol.NewError(protocol.CodeOf(err), err.Error())
	}
	if a.jsonOut {
		writeJSON(a.Stdout, protocol.CLIResponse{OK: false, Error: pe}, false)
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
`)
	for _, cmd := range commands {
		fmt.Fprintf(w, "  %-15s%s\n", cmd.name, cmd.description)
	}
	fmt.Fprint(w, `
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
	return strconv.FormatBool(b.value)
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
