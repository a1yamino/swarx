package main

import (
	"context"
	"fmt"
	"io"

	"github.com/a1yamino/swarx/internal/protocol"
)

func (a *invocation) cmdPolicy(ctx context.Context, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		a.printPolicyUsage(a.Stdout)
		return 0
	}
	switch args[0] {
	case "show":
		return a.cmdPolicyShow(ctx, args[1:])
	default:
		return a.fail(protocol.Errorf(protocol.ErrInvalidArgument, "unknown policy subcommand %q (expected show)", args[0]))
	}
}

func (a *App) printPolicyUsage(w io.Writer) {
	fmt.Fprint(w, `Usage:
  swarx policy <subcommand> [flags]

Subcommands:
  show    Show effective default approval and merge policy for a workspace (repo > global > baseline)

Config files (precedence: repo > global > baseline):
  Global: ~/.config/swarx/policy.yaml (or $SWARX_CONFIG_DIR/policy.yaml)
  Repo:   <repo>/.swarx/policy.yaml

Keys:
  default_approval_mode:    manual | lead_delegated | always_allow
  default_allow_lead_merge: true | false
  rules:                    custom allow / ask / deny rules (see docs/policy.md)
`)
}

func (a *invocation) cmdPolicyShow(ctx context.Context, args []string) int {
	var workspace string
	fs := a.newFlagSet("policy show")
	fs.StringVar(&workspace, "workspace", "", "Workspace root path (defaults to cwd)")
	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}

	resp, err := a.client().GetPolicyDefaults(ctx, a.defaultWorkspace(workspace))
	return a.result(resp, err, func(w io.Writer) {
		fmt.Fprintf(w, "Workspace: %s\n", resp.WorkspacePath)
		fmt.Fprintf(w, "Default approval mode: %s (source=%s)\n", resp.ApprovalMode, resp.ApprovalModeSource)
		fmt.Fprintf(w, "Default allow_lead_merge: %v (source=%s)\n", resp.AllowLeadMerge, resp.AllowLeadMergeSource)
	})
}
