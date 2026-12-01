package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/a1yamino/swarx/internal/buildinfo"
	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/profile"
	"github.com/a1yamino/swarx/internal/protocol"
)

var doctorBuildID = buildinfo.Current

func defaultLookPath(file string) (string, error) {
	return exec.LookPath(file)
}

// DoctorReport summarizes read-only local environment, CLI candidate, and
// daemon health checks produced by `swarx doctor`.
type DoctorReport struct {
	Version        string                             `json:"version"`
	BuildID        string                             `json:"build_id,omitempty"`
	SocketPath     string                             `json:"socket_path"`
	ProfileError   string                             `json:"profile_error,omitempty"`
	DaemonRunning  bool                               `json:"daemon_running"`
	DaemonStale    bool                               `json:"daemon_stale,omitempty"`
	DaemonHealth   *protocol.HealthResponse           `json:"daemon_health,omitempty"`
	DaemonError    string                             `json:"daemon_error,omitempty"`
	GitPath        string                             `json:"git_path,omitempty"`
	GitAvailable   bool                               `json:"git_available"`
	ConfigDir      string                             `json:"config_dir"`
	StateDir       string                             `json:"state_dir"`
	ProfilesConfig bool                               `json:"profiles_config_exists"`
	PolicyConfig   bool                               `json:"policy_config_exists"`
	DetectedCLIs   []protocol.DetectedCLI             `json:"detected_clis"`
	Validation     *protocol.ValidateProfilesResponse `json:"validation,omitempty"`
}

func (a *App) cmdDoctor(ctx context.Context, g *globalOpts, args []string) int {
	var workspace, taskID, leadAgent string
	fs := a.newFlagSet("doctor", g)
	fs.StringVar(&workspace, "workspace", "", "Workspace root path for profile validation when daemon is running")

	fs.StringVar(&taskID, "task", "", "Task context for profile authorization (defaults to $SWARX_TASK_ID)")
	fs.StringVar(&leadAgent, "lead-agent", "", "Foreground client identifier, as for profiles list")
	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}

	// Never lazy-start the daemon during read-only diagnostics.
	cli := a.newClient(*g, func(opts *client.Options) {
		opts.DisableAutoStart = true
	})
	defer cli.Close()

	cfgDir := defaultConfigDir()
	stateDir := defaultStateDir()

	report := DoctorReport{
		Version:        Version,
		BuildID:        doctorBuildID(),
		SocketPath:     cli.SocketPath(),
		ConfigDir:      cfgDir,
		StateDir:       stateDir,
		ProfilesConfig: fileExists(filepath.Join(cfgDir, "profiles.yaml")),
		PolicyConfig:   fileExists(filepath.Join(cfgDir, "policy.yaml")),
	}

	if gitPath, err := a.LookPath("git"); err == nil {
		report.GitAvailable = true
		report.GitPath = gitPath
	}

	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		workspace = a.defaultWorkspace(workspace)
	}
	if health, err := cli.Health(ctx); err == nil {
		report.DaemonRunning = true
		report.DaemonHealth = health
		if report.BuildID != "" && health.BuildID != report.BuildID {
			report.DaemonStale = true
		}
		profiles, err := cli.ListProfiles(ctx, protocol.ListProfilesRequest{WorkspacePath: workspace, TaskID: taskID, LeadAgent: leadAgent, IncludeDetect: true})
		if err != nil {
			report.ProfileError = err.Error()
		} else {
			report.DetectedCLIs = profiles.Candidates
		}
		if val, verr := cli.ValidateProfiles(ctx, protocol.ValidateProfilesRequest{WorkspacePath: workspace, LeadAgent: leadAgent}); verr == nil {
			report.Validation = val
		}
	} else {
		report.DaemonError = err.Error()
		if taskID != "" {
			report.ProfileError = "task authorization is unavailable while the daemon is offline"
		} else {
			resolved, resolveErr := profile.Resolve(profile.ResolveOptions{GlobalPath: filepath.Join(cfgDir, "profiles.yaml"), RepoRoot: workspace, LeadAgent: leadAgent, LookPath: a.LookPath})
			if resolveErr != nil {
				report.ProfileError = resolveErr.Error()
			} else {
				report.DetectedCLIs = resolved.Candidates
			}
		}
	}
	return a.succeed(*g, report, func(w io.Writer) {
		fmt.Fprintf(w, "swarx doctor (version %s)\n", report.Version)
		fmt.Fprintf(w, "  Socket:   %s\n", report.SocketPath)
		if report.DaemonRunning {
			if report.DaemonStale {
				fmt.Fprintf(w, "  Daemon:   running (pid=%d, STALE build=%q, expected=%q; restart swarxd when idle)\n",
					report.DaemonHealth.PID, report.DaemonHealth.BuildID, report.BuildID)
			} else {
				fmt.Fprintf(w, "  Daemon:   running (pid=%d)\n", report.DaemonHealth.PID)
			}
		} else {
			fmt.Fprintf(w, "  Daemon:   stopped (%s)\n", report.DaemonError)
		}
		if report.GitAvailable {
			fmt.Fprintf(w, "  Git:      ok (%s)\n", report.GitPath)
		} else {
			fmt.Fprintln(w, "  Git:      MISSING")
		}
		fmt.Fprintf(w, "  Config:   %s (profiles.yaml=%v, policy.yaml=%v)\n",
			report.ConfigDir, report.ProfilesConfig, report.PolicyConfig)
		if report.ProfileError != "" {
			fmt.Fprintf(w, "  Profile authorization: %s\n", report.ProfileError)
		}
		fmt.Fprintln(w, "  CLIs (PATH lookup only, never auto-executed):")
		for _, c := range report.DetectedCLIs {
			fmt.Fprintf(w, "    %-8s installed=%-5v path=%-28s driver=%s authorized=%v\n", c.Agent, c.Installed, c.Path, detectedDriverLabel(c), c.Authorized)
		}
		if report.Validation != nil {
			fmt.Fprintf(w, "  Profiles: valid=%v (%d profile(s), %d issue(s))\n",
				report.Validation.Valid, len(report.Validation.Profiles), len(report.Validation.Issues))
		}
	})
}

func detectedDriverLabel(c protocol.DetectedCLI) string {
	if !c.ACPAvailable {
		return "unavailable"
	}
	if c.ViaFallback {
		return c.ACPBinary + " (via npx fallback)"
	}
	return c.ACPBinary
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
