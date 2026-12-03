package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func (a *App) cmdTerm(ctx context.Context, g *globalOpts, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(a.Stdout, `Usage:
  swarx term run [--detach] [--keep] [--] [program args...]
  swarx term ls
  swarx term attach <id>
  swarx term keep <id> [--off]
  swarx term end <id>

Run starts in the current directory and defaults to the user's shell.
Use Ctrl-] to detach and leave the terminal running.
Use --json with run --detach, ls, keep, or end for structured output.
`)
		return 0
	}
	switch sub := args[0]; sub {
	case "run":
		return a.cmdTermRun(ctx, g, args[1:])
	case "ls":
		return a.cmdTermList(ctx, g, args[1:])
	case "attach", "keep", "end":
		return a.cmdTermByID(ctx, g, sub, args[1:])
	default:
		return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "unknown term subcommand %q (run 'swarx term --help' for usage)", sub))
	}
}

func (a *App) cmdTermRun(ctx context.Context, g *globalOpts, args []string) int {
	fs := a.newFlagSet("term run", g)
	detach := fs.Bool("detach", false, "Print the terminal ID and leave the process running")
	keep := fs.Bool("keep", false, "Start a new shell or restore a bound session if the terminal host is lost")
	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	if g.jsonOut && !*detach {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "term run --json requires --detach"))
	}
	cwd, err := a.Getwd()
	if err != nil {
		return a.fail(*g, protocol.WrapError(protocol.ErrInvalidArgument, "read current directory", err))
	}
	argv := fs.Args()
	title := "Terminal"
	if len(argv) == 0 {
		shell := os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/sh"
		}
		argv = []string{shell, "-l"}
	} else {
		title = filepath.Base(argv[0])
	}
	executable, err := a.LookPath(argv[0])
	if err != nil {
		return a.fail(*g, protocol.WrapError(protocol.ErrNotFound, fmt.Sprintf("find executable %q", argv[0]), err))
	}
	if !filepath.IsAbs(executable) {
		executable = filepath.Join(cwd, executable)
	}

	cli := a.newClient(*g)
	defer cli.Close()
	if err := requireTerminalRetention(ctx, cli); err != nil {
		return a.fail(*g, err)
	}
	tab, err := cli.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{
		WorkspacePath: cwd,
		Cwd:           cwd,
		Title:         title,
		Provider:      "shell",
		KeepAfterLoss: *keep,
	})
	if err != nil {
		return a.fail(*g, err)
	}
	cols, rows := a.attachSize(0, 0)
	created, err := cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{
		TabID:         tab.ID,
		WorkspacePath: cwd,
		Cwd:           cwd,
		Command:       executable,
		Args:          argv[1:],
		Argv:          argv,
		Cols:          cols,
		Rows:          rows,
		Env: map[string]string{
			"PATH":         os.Getenv("PATH"),
			"SWARX_SOCKET": cli.SocketPath(),
		},
	})
	if err != nil {
		// For a lost reply, the terminal may already have started. Keep its ID
		// so the caller can find it when the daemon is reachable again.
		switch protocol.CodeOf(err) {
		case protocol.ErrTimeout, protocol.ErrDaemonUnavailable:
			return a.fail(*g, protocol.Errorf(protocol.CodeOf(err), "start result for terminal %s is unknown: %v", tab.ID, err))
		}
		if cleanupErr := cli.DeleteAgentTab(context.WithoutCancel(ctx), tab.ID); cleanupErr != nil {
			return a.fail(*g, protocol.Errorf(protocol.CodeOf(err), "start terminal %s: %v. Remove its unused record: %v", tab.ID, err, cleanupErr))
		}
		return a.fail(*g, err)
	}
	if *detach {
		tab.PTYSessionID = created.Session.ID
		tab.TerminalStatus = created.Session.Status
		if created.Session.Activity != nil {
			tab.ExitCode = created.Session.Activity.ExitCode
		}
		return a.succeed(*g, tab, func(w io.Writer) { fmt.Fprintln(w, tab.ID) })
	}
	return a.attachPTY(ctx, *g, cli, created.Session.ID, cols, rows, 0x1d, true, true)
}

func (a *App) cmdTermList(ctx context.Context, g *globalOpts, args []string) int {
	fs := a.newFlagSet("term ls", g)
	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	if fs.NArg() != 0 {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "term ls does not take positional arguments"))
	}
	cli := a.newClient(*g)
	defer cli.Close()
	list, err := cli.ListAgentTabs(ctx, "", false)
	if err != nil {
		return a.fail(*g, err)
	}
	// Older daemons report instance state only from the PTY listing.
	if slices.ContainsFunc(list.Tabs, func(tab protocol.AgentTab) bool {
		return tab.PTYSessionID != "" && tab.TerminalStatus == ""
	}) {
		sessions, err := cli.ListPTYSessions(ctx, client.ListPTYFilter{})
		if err != nil {
			return a.fail(*g, err)
		}
		byID := make(map[string]protocol.PTYSession, len(sessions.Sessions))
		for _, session := range sessions.Sessions {
			byID[session.ID] = session
		}
		for i := range list.Tabs {
			tab := &list.Tabs[i]
			if session, found := byID[tab.PTYSessionID]; found && tab.TerminalStatus == "" {
				tab.TerminalStatus = session.Status
				if session.Activity != nil {
					tab.ExitCode = session.Activity.ExitCode
				}
			}
		}
	}
	return a.succeed(*g, list, func(w io.Writer) {
		table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(table, "ID\tSTATUS\tKEEP\tDIRECTORY\tTITLE")
		for _, tab := range list.Tabs {
			status := string(tab.TerminalStatus)
			if status == "" {
				status = "-"
			}
			if tab.ExitCode != nil {
				status = fmt.Sprintf("%s (%d)", status, *tab.ExitCode)
			}
			keep := "off"
			if tab.KeepAfterLoss {
				keep = "on"
			}
			fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", tab.ID, status, keep, tab.Cwd, tab.Title)
			if tab.RecoveryError != "" {
				fmt.Fprintf(table, "\t\t\t%s\n", tab.RecoveryError)
			}
		}
		_ = table.Flush()
	})
}

func (a *App) cmdTermByID(ctx context.Context, g *globalOpts, sub string, args []string) int {
	fs := a.newFlagSet("term "+sub, g)
	var off bool
	if sub == "keep" {
		fs.BoolVar(&off, "off", false, "Disable recovery after terminal host loss")
	}
	// Permit the documented `term keep ID --off` order alongside Go's
	// usual flag-first order. This parser never sees a program's argv.
	if len(args) > 1 && !strings.HasPrefix(args[0], "-") {
		args = append(append([]string(nil), args[1:]...), args[0])
	}
	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	if fs.NArg() != 1 {
		return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "term %s requires a terminal ID", sub))
	}
	if sub == "attach" && g.jsonOut {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "term attach streams terminal bytes and does not accept --json"))
	}
	cli := a.newClient(*g)
	defer cli.Close()
	terminalID := fs.Arg(0)
	if sub != "attach" {
		if err := requireTerminalRetention(ctx, cli); err != nil {
			return a.fail(*g, err)
		}
	}
	var tab *protocol.AgentTab
	var err error
	switch sub {
	case "attach":
		tab, err = cli.GetAgentTab(ctx, terminalID)
		if err != nil {
			return a.fail(*g, err)
		}
		if tab.PTYSessionID == "" || tab.TerminalStatus == protocol.PTYExited || tab.TerminalStatus == protocol.PTYLost {
			return a.fail(*g, protocol.Errorf(protocol.ErrConflict, "terminal %s has no running process", terminalID))
		}
		return a.attachPTY(ctx, *g, cli, tab.PTYSessionID, 0, 0, 0x1d, true, true)
	case "keep":
		keep := !off
		tab, err = cli.UpdateAgentTab(ctx, terminalID, protocol.UpdateAgentTabRequest{KeepAfterLoss: &keep})
	case "end":
		tab, err = cli.EndAgentTab(ctx, terminalID)
	}
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, tab, func(w io.Writer) {
		if sub == "keep" {
			fmt.Fprintf(w, "%s\tkeep=%t\n", tab.ID, tab.KeepAfterLoss)
			return
		}
		fmt.Fprintf(w, "%s\t%s\n", tab.ID, tab.TerminalStatus)
	})
}

func requireTerminalRetention(ctx context.Context, cli *client.Client) error {
	info, err := cli.Health(ctx)
	if protocol.IsCode(err, protocol.ErrDaemonUnavailable) {
		if startErr := cli.EnsureDaemon(ctx); startErr != nil {
			return startErr
		}
		info, err = cli.Health(ctx)
	}
	if err != nil {
		return err
	}
	if !info.TerminalRetentionSupported {
		return protocol.NewError(protocol.ErrDriverUnavailable, "the running swarxd does not support terminal retention. Finish its active work and restart it with the updated Swarx binary")
	}
	return nil
}
