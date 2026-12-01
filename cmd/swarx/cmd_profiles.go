package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

func (a *App) cmdProfiles(ctx context.Context, g *globalOpts, args []string) int {
	fs := a.newFlagSet("profiles", g)
	if code, ok := a.parseFlags(fs, args, g); !ok {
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
		return a.cmdProfilesList(ctx, g, subArgs)
	case "set":
		return a.cmdProfilesSet(ctx, g, subArgs)
	case "allow":
		return a.cmdProfilesAllow(ctx, g, subArgs)
	case "validate":
		return a.cmdProfilesValidate(ctx, g, subArgs)
	default:
		return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "unknown profiles subcommand %q (want list, set, allow, validate)", sub))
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

func (a *App) cmdProfilesList(ctx context.Context, g *globalOpts, args []string) int {
	var (
		workspace     string
		taskID        string
		leadAgent     string
		allowlist     stringSliceFlag
		includeDetect bool
		refresh       bool
	)
	fs := a.newFlagSet("profiles list", g)
	fs.StringVar(&workspace, "workspace", "", "Workspace root path (defaults to the task workspace, or cwd without a task)")
	fs.StringVar(&taskID, "task", "", "Task ID (defaults to $SWARX_TASK_ID)")
	fs.StringVar(&leadAgent, "lead-agent", "", "Foreground client identifier for the self profile (defaults to the task's lead)")
	fs.Var(&allowlist, "allow", "Task-level allowlist profile IDs (repeatable or comma-separated)")
	fs.BoolVar(&refresh, "refresh", false, "Force authorized drivers to refresh their model choices")
	fs.BoolVar(&includeDetect, "detect", false, "Include locally installed unauthorized CLI candidates")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}

	cli := a.newClient(*g)
	defer cli.Close()

	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		workspace = a.defaultWorkspace(workspace)
	}
	resp, err := cli.ListProfiles(ctx, protocol.ListProfilesRequest{
		WorkspacePath: workspace,
		TaskID:        taskID,
		LeadAgent:     leadAgent,
		TaskAllowlist: allowlist,
		IncludeDetect: includeDetect,
		IncludeModels: true,
		Refresh:       refresh,
	})
	if err != nil {
		return a.fail(*g, err)
	}

	return a.succeed(*g, resp, func(w io.Writer) {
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

func (a *App) cmdProfilesSet(ctx context.Context, g *globalOpts, args []string) int {
	var (
		id        string
		agent     string
		model     string
		thinking  string
		bestFor   string
		fallback  string
		scope     = "global"
		workspace string
	)
	fs := a.newFlagSet("profiles set", g)
	fs.StringVar(&id, "id", "", "Profile ID (required)")
	fs.StringVar(&agent, "agent", "", "Official agent CLI identifier, e.g. agy or codex (required)")
	fs.StringVar(&model, "model", "", "Optional model override (leave empty to inherit official CLI default)")
	fs.StringVar(&thinking, "thinking", "", "Optional thinking level (leave empty to inherit official CLI default)")
	fs.StringVar(&bestFor, "best-for", "", "Natural-language description of what this profile excels at")
	fs.StringVar(&fallback, "fallback", "", "Optional fallback profile ID on quota exhaustion or failure")
	fs.StringVar(&scope, "scope", scope, "Target config scope: global or repo")
	fs.StringVar(&workspace, "workspace", "", "Workspace root path (used when --scope=repo)")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}

	if strings.TrimSpace(id) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--id is required"))
	}
	if strings.TrimSpace(agent) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--agent is required"))
	}
	if scope != "global" && scope != "repo" {
		return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "invalid --scope %q (want global or repo)", scope))
	}
	if scope == "repo" {
		workspace = a.defaultWorkspace(workspace)
	}

	cli := a.newClient(*g)
	defer cli.Close()

	pv, err := cli.SetProfile(ctx, protocol.SetProfileRequest{
		Scope:         scope,
		WorkspacePath: workspace,
		ID:            id,
		Agent:         agent,
		Model:         model,
		Thinking:      thinking,
		BestFor:       bestFor,
		Fallback:      fallback,
	})
	if err != nil {
		return a.fail(*g, err)
	}

	return a.succeed(*g, pv, func(w io.Writer) {
		fmt.Fprintf(w, "Saved profile %q (agent=%s, scope=%s)\n", pv.ID, pv.Agent, scope)
	})
}

func (a *App) cmdProfilesAllow(ctx context.Context, g *globalOpts, args []string) int {
	var (
		workspace string
		profiles  stringSliceFlag
	)
	fs := a.newFlagSet("profiles allow", g)
	fs.StringVar(&workspace, "workspace", "", "Workspace root path (defaults to cwd)")
	fs.Var(&profiles, "profiles", "Allowed profile IDs (repeatable or comma-separated)")
	fs.Var(&profiles, "profile", "Alias for --profiles")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	for _, pos := range fs.Args() {
		_ = profiles.Set(pos)
	}
	if len(profiles) == 0 {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "at least one profile ID is required"))
	}

	cli := a.newClient(*g)
	defer cli.Close()

	resp, err := cli.AllowProfiles(ctx, protocol.AllowProfilesRequest{
		WorkspacePath: a.defaultWorkspace(workspace),
		AllowProfiles: profiles,
	})
	if err != nil {
		return a.fail(*g, err)
	}

	return a.succeed(*g, resp, func(w io.Writer) {
		ids := make([]string, 0, len(resp.Profiles))
		for _, p := range resp.Profiles {
			ids = append(ids, p.ID)
		}
		fmt.Fprintf(w, "Updated repo allow_profiles: %s\n", strings.Join(ids, ", "))
	})
}

func (a *App) cmdProfilesValidate(ctx context.Context, g *globalOpts, args []string) int {
	var (
		workspace string
		leadAgent string
		allowlist stringSliceFlag
	)
	fs := a.newFlagSet("profiles validate", g)
	fs.StringVar(&workspace, "workspace", "", "Workspace root path (defaults to cwd)")
	fs.StringVar(&leadAgent, "lead-agent", "", "Foreground lead agent identifier")
	fs.Var(&allowlist, "allow", "Optional task-level allowlist")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}

	cli := a.newClient(*g)
	defer cli.Close()

	resp, err := cli.ValidateProfiles(ctx, protocol.ValidateProfilesRequest{
		WorkspacePath: a.defaultWorkspace(workspace),
		LeadAgent:     leadAgent,
		TaskAllowlist: allowlist,
	})
	if err != nil {
		return a.fail(*g, err)
	}

	code := a.succeed(*g, resp, func(w io.Writer) {
		if resp.Valid {
			fmt.Fprintf(w, "Profiles valid (%d active profile(s)).\n", len(resp.Profiles))
		} else {
			fmt.Fprintln(w, "Profiles validation FAILED:")
		}
		for _, iss := range resp.Issues {
			fmt.Fprintf(w, "  [%s] %s (%s): %s\n", strings.ToUpper(iss.Severity), iss.ProfileID, iss.Code, iss.Message)
		}
	})
	if !g.jsonOut && !resp.Valid {
		return 1
	}
	return code
}
