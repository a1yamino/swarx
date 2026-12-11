package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/stillpluto/swarx/internal/protocol"
)

func (a *invocation) cmdProfiles(ctx context.Context, args []string) int {
	fs := a.newFlagSet("profiles")
	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}
	rest := fs.Args()
	if len(rest) == 0 {
		a.printProfilesUsage(a.Stdout)
		return 0
	}

	sub := rest[0]
	subArgs := rest[1:]

	switch sub {
	case "help", "-h", "--help":
		a.printProfilesUsage(a.Stdout)
		return 0
	case "list":
		return a.cmdProfilesList(ctx, subArgs)
	case "set":
		return a.cmdProfilesSet(ctx, subArgs)
	case "allow":
		return a.cmdProfilesAllow(ctx, subArgs)
	case "validate":
		return a.cmdProfilesValidate(ctx, subArgs)
	default:
		return a.failArg("unknown profiles subcommand %q (want list, set, allow, validate)", sub)
	}
}

func (a *App) printProfilesUsage(w io.Writer) {
	fmt.Fprint(w, `Usage:
  swarx profiles <list|set|allow|validate> [flags]

Subcommands:
  list      List authorized profiles for a workspace/task (and optional CLI candidates)
  set       Add or update a profile in global or repo profiles.yaml
  allow     Narrow repo-level allow_profiles allowlist
  validate  Validate profiles.yaml schema, driver availability, and thinking support
`)
}

func (a *invocation) cmdProfilesList(ctx context.Context, args []string) int {
	var (
		workspace     string
		taskID        string
		leadAgent     string
		allowlist     stringSliceFlag
		includeDetect bool
		refresh       bool
	)
	fs := a.newFlagSet("profiles list")
	fs.StringVar(&workspace, "workspace", "", "Workspace root path (defaults to the task workspace, or cwd without a task)")
	fs.StringVar(&taskID, "task", "", "Task ID (defaults to the current task context)")
	fs.StringVar(&leadAgent, "lead-agent", "", "Foreground client identifier for the self profile (defaults to the task's lead)")
	fs.Var(&allowlist, "allow", "Task-level allowlist profile IDs (repeatable or comma-separated)")
	fs.BoolVar(&refresh, "refresh", false, "Force authorized drivers to refresh their model choices")
	fs.BoolVar(&includeDetect, "detect", false, "Include locally installed unauthorized CLI candidates")

	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}

	taskID, err := a.resolveTaskIDFlag(ctx, taskID)
	if err != nil {
		return a.fail(err)
	}
	if taskID == "" {
		workspace = a.defaultWorkspace(workspace)
	}
	resp, err := a.client().ListProfiles(ctx, protocol.ListProfilesRequest{
		WorkspacePath: workspace,
		TaskID:        taskID,
		LeadAgent:     leadAgent,
		TaskAllowlist: allowlist,
		IncludeDetect: includeDetect,
		IncludeModels: true,
		Refresh:       refresh,
	})
	return a.result(resp, err, func(w io.Writer) {
		if len(resp.Profiles) == 0 {
			fmt.Fprintln(w, "No authorized profiles found.")
		} else {
			fmt.Fprintln(w, "Authorized profiles:")
			for _, p := range resp.Profiles {
				fmt.Fprintf(w, "  %-16s agent=%-8s model=%-16s thinking=%-10s [%s]",
					p.ID, p.Agent, fallback(p.Model, "(default)"), fallback(p.Thinking, "(default)"), labelIf(p.Available, "available", "unavailable"))
				if p.BestFor != "" {
					fmt.Fprintf(w, "  %s", p.BestFor)
				}
				fmt.Fprintln(w)
			}
		}
		for _, cat := range resp.Catalogs {
			fmt.Fprintf(w, "Models for %s", cat.Agent)
			if cat.ProfileID != "" {
				fmt.Fprintf(w, " (profile %s)", cat.ProfileID)
			}
			fmt.Fprintln(w, ":")
			if cat.Error != "" {
				fmt.Fprintln(w, "  "+cat.Error)
				continue
			}
			if len(cat.Models) == 0 {
				fmt.Fprintln(w, "  Driver returned no selectable models.")
			}
			for _, m := range cat.Models {
				fmt.Fprintf(w, "  %s  %s%s\n", m.ID, m.Name, labelIf(m.ID == cat.DefaultModel, " (default)", ""))
			}
			if len(cat.Thinking) > 0 {
				levels := make([]string, 0, len(cat.Thinking))
				for _, level := range cat.Thinking {
					levels = append(levels, level.ID+labelIf(level.ID == cat.DefaultThinking, " (default)", ""))
				}
				fmt.Fprintf(w, "  Thinking: %s\n", strings.Join(levels, ", "))
			}
		}
		if len(resp.Candidates) > 0 {
			fmt.Fprintln(w, "\nDetected CLI candidates (not automatically authorized):")
			for _, c := range resp.Candidates {
				fmt.Fprintf(w, "  %-10s binary=%-8s status=%-13s driver=%s authorized=%v\n",
					c.Agent, c.Binary, labelIf(c.Installed, "installed", "not installed"), detectedDriverLabel(c), c.Authorized)
			}
		}
	})
}

func (a *invocation) cmdProfilesSet(ctx context.Context, args []string) int {
	var req protocol.SetProfileRequest
	fs := a.newFlagSet("profiles set")
	fs.StringVar(&req.ID, "id", "", "Profile ID (required)")
	fs.StringVar(&req.Agent, "agent", "", "Official agent CLI identifier, e.g. agy or codex (required)")
	fs.StringVar(&req.Model, "model", "", "Optional model override (leave empty to inherit official CLI default)")
	fs.StringVar(&req.Thinking, "thinking", "", "Optional thinking level (leave empty to inherit official CLI default)")
	fs.StringVar(&req.BestFor, "best-for", "", "Natural-language description of what this profile excels at")
	fs.StringVar(&req.Fallback, "fallback", "", "Optional fallback profile ID on quota exhaustion or failure")
	fs.StringVar(&req.Scope, "scope", "global", "Target config scope: global or repo")
	fs.StringVar(&req.WorkspacePath, "workspace", "", "Workspace root path (used when --scope=repo)")

	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}

	if code, ok := a.requireNonEmpty("id", req.ID, "agent", req.Agent); !ok {
		return code
	}
	if req.Scope != "global" && req.Scope != "repo" {
		return a.failArg("invalid --scope %q (want global or repo)", req.Scope)
	}
	if req.Scope == "repo" {
		req.WorkspacePath = a.defaultWorkspace(req.WorkspacePath)
	}

	pv, err := a.client().SetProfile(ctx, req)
	return a.result(pv, err, func(w io.Writer) {
		fmt.Fprintf(w, "Saved profile %q (agent=%s, scope=%s)\n", pv.ID, pv.Agent, req.Scope)
	})
}

func (a *invocation) cmdProfilesAllow(ctx context.Context, args []string) int {
	var (
		workspace string
		profiles  stringSliceFlag
	)
	fs := a.newFlagSet("profiles allow")
	fs.StringVar(&workspace, "workspace", "", "Workspace root path (defaults to cwd)")
	fs.Var(&profiles, "profiles", "Allowed profile IDs (repeatable or comma-separated)")
	fs.Var(&profiles, "profile", "Alias for --profiles")

	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}
	for _, pos := range fs.Args() {
		_ = profiles.Set(pos)
	}
	if len(profiles) == 0 {
		return a.failArg("at least one profile ID is required")
	}

	resp, err := a.client().AllowProfiles(ctx, protocol.AllowProfilesRequest{
		WorkspacePath: a.defaultWorkspace(workspace),
		AllowProfiles: profiles,
	})
	return a.result(resp, err, func(w io.Writer) {
		ids := make([]string, 0, len(resp.Profiles))
		for _, p := range resp.Profiles {
			ids = append(ids, p.ID)
		}
		fmt.Fprintf(w, "Updated repo allow_profiles: %s\n", strings.Join(ids, ", "))
	})
}

func (a *invocation) cmdProfilesValidate(ctx context.Context, args []string) int {
	var (
		workspace string
		leadAgent string
		allowlist stringSliceFlag
	)
	fs := a.newFlagSet("profiles validate")
	fs.StringVar(&workspace, "workspace", "", "Workspace root path (defaults to cwd)")
	fs.StringVar(&leadAgent, "lead-agent", "", "Foreground lead agent identifier")
	fs.Var(&allowlist, "allow", "Optional task-level allowlist")

	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}

	resp, err := a.client().ValidateProfiles(ctx, protocol.ValidateProfilesRequest{
		WorkspacePath: a.defaultWorkspace(workspace),
		LeadAgent:     leadAgent,
		TaskAllowlist: allowlist,
	})
	if err != nil {
		return a.fail(err)
	}

	code := a.succeed(resp, func(w io.Writer) {
		if resp.Valid {
			fmt.Fprintf(w, "Profiles valid (%d active profile(s)).\n", len(resp.Profiles))
		} else {
			fmt.Fprintln(w, "Profiles validation FAILED:")
		}
		for _, iss := range resp.Issues {
			fmt.Fprintf(w, "  [%s] %s (%s): %s\n", strings.ToUpper(iss.Severity), iss.ProfileID, iss.Code, iss.Message)
		}
	})
	if !a.jsonOut && !resp.Valid {
		return 1
	}
	return code
}

func (a *invocation) cmdPolicy(ctx context.Context, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(a.Stdout, `Usage:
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
		return 0
	}
	if args[0] != "show" {
		return a.failArg("unknown policy subcommand %q (expected show)", args[0])
	}
	var workspace string
	fs := a.newFlagSet("policy show")
	fs.StringVar(&workspace, "workspace", "", "Workspace root path (defaults to cwd)")
	if code, ok := a.parseFlags(fs, args[1:]); !ok {
		return code
	}
	resp, err := a.client().GetPolicyDefaults(ctx, a.defaultWorkspace(workspace))
	return a.result(resp, err, func(w io.Writer) {
		fmt.Fprintf(w, "Workspace: %s\n", resp.WorkspacePath)
		fmt.Fprintf(w, "Default approval mode: %s (source=%s)\n", resp.ApprovalMode, resp.ApprovalModeSource)
		fmt.Fprintf(w, "Default allow_lead_merge: %v (source=%s)\n", resp.AllowLeadMerge, resp.AllowLeadMergeSource)
	})
}
