package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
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
		return a.fail(protocol.Errorf(protocol.ErrInvalidArgument, "unknown profiles subcommand %q (want list, set, allow, validate)", sub))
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
	fs.StringVar(&taskID, "task", "", "Task ID (defaults to $SWARX_TASK_ID)")
	fs.StringVar(&leadAgent, "lead-agent", "", "Foreground client identifier for the self profile (defaults to the task's lead)")
	fs.Var(&allowlist, "allow", "Task-level allowlist profile IDs (repeatable or comma-separated)")
	fs.BoolVar(&refresh, "refresh", false, "Force authorized drivers to refresh their model choices")
	fs.BoolVar(&includeDetect, "detect", false, "Include locally installed unauthorized CLI candidates")

	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}

	taskID = resolveTaskIDFlag(taskID)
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
				avail := "available"
				if !p.Available {
					avail = "unavailable"
				}
				model := p.Model
				if model == "" {
					model = "(default)"
				}
				thinking := p.Thinking
				if thinking == "" {
					thinking = "(default)"
				}
				fmt.Fprintf(w, "  %-16s agent=%-8s model=%-16s thinking=%-10s [%s]", p.ID, p.Agent, model, thinking, avail)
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
				suffix := ""
				if m.ID == cat.DefaultModel {
					suffix = " (default)"
				}
				fmt.Fprintf(w, "  %s  %s%s\n", m.ID, m.Name, suffix)
			}
			if len(cat.Thinking) > 0 {
				levels := make([]string, 0, len(cat.Thinking))
				for _, level := range cat.Thinking {
					id := level.ID
					if id == cat.DefaultThinking {
						id += " (default)"
					}
					levels = append(levels, id)
				}
				fmt.Fprintf(w, "  Thinking: %s\n", strings.Join(levels, ", "))
			}
		}
		if len(resp.Candidates) > 0 {
			fmt.Fprintln(w, "\nDetected CLI candidates (not automatically authorized):")
			for _, c := range resp.Candidates {
				status := "not installed"
				if c.Installed {
					status = "installed"
				}
				fmt.Fprintf(w, "  %-10s binary=%-8s status=%-13s driver=%s authorized=%v\n", c.Agent, c.Binary, status, detectedDriverLabel(c), c.Authorized)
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

	if strings.TrimSpace(req.ID) == "" {
		return a.fail(protocol.NewError(protocol.ErrInvalidArgument, "--id is required"))
	}
	if strings.TrimSpace(req.Agent) == "" {
		return a.fail(protocol.NewError(protocol.ErrInvalidArgument, "--agent is required"))
	}
	if req.Scope != "global" && req.Scope != "repo" {
		return a.fail(protocol.Errorf(protocol.ErrInvalidArgument, "invalid --scope %q (want global or repo)", req.Scope))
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
		return a.fail(protocol.NewError(protocol.ErrInvalidArgument, "at least one profile ID is required"))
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
