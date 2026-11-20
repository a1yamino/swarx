package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/a1yamino/open-swarm/internal/client"
	"github.com/a1yamino/open-swarm/internal/protocol"
)

func defaultLookPath(file string) (string, error) {
	return exec.LookPath(file)
}

// DoctorReport summarizes read-only local environment, CLI candidate, and
// daemon health checks produced by `open-swarm doctor`.
type DoctorReport struct {
	Version        string                              `json:"version"`
	SocketPath     string                              `json:"socket_path"`
	DaemonRunning  bool                                `json:"daemon_running"`
	DaemonHealth   *protocol.HealthResponse            `json:"daemon_health,omitempty"`
	DaemonError    string                              `json:"daemon_error,omitempty"`
	GitPath        string                              `json:"git_path,omitempty"`
	GitAvailable   bool                                `json:"git_available"`
	ConfigDir      string                              `json:"config_dir"`
	StateDir       string                              `json:"state_dir"`
	ProfilesConfig bool                                `json:"profiles_config_exists"`
	PolicyConfig   bool                                `json:"policy_config_exists"`
	DetectedCLIs   []protocol.DetectedCLI              `json:"detected_clis"`
	Validation     *protocol.ValidateProfilesResponse  `json:"validation,omitempty"`
}

func (a *App) cmdDoctor(ctx context.Context, g *globalOpts, args []string) int {
	var workspace string
	fs := a.newFlagSet("doctor", g)
	fs.StringVar(&workspace, "workspace", "", "Workspace root path for profile validation when daemon is running")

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

	// LookPath-only candidate discovery: NEVER execute unauthorized CLIs (pi/claude).
	report.DetectedCLIs = a.detectCLICandidates()

	if health, err := cli.Health(ctx); err == nil {
		report.DaemonRunning = true
		report.DaemonHealth = health
		if val, verr := cli.ValidateProfiles(ctx, protocol.ValidateProfilesRequest{
			WorkspacePath: a.defaultWorkspace(workspace),
		}); verr == nil {
			report.Validation = val
		}
	} else {
		report.DaemonError = err.Error()
	}

	return a.succeed(*g, report, func(w io.Writer) {
		fmt.Fprintf(w, "open-swarm doctor (version %s)\n", report.Version)
		fmt.Fprintf(w, "  Socket:   %s\n", report.SocketPath)
		if report.DaemonRunning {
			fmt.Fprintf(w, "  Daemon:   running (pid=%d)\n", report.DaemonHealth.PID)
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
		fmt.Fprintln(w, "  CLIs (PATH lookup only, never auto-executed):")
		for _, c := range report.DetectedCLIs {
			acp := "no"
			if c.ACPAvailable {
				acp = c.ACPBinary
				if c.ViaFallback {
					acp += " (via npx fallback)"
				}
			}
			fmt.Fprintf(w, "    %-8s installed=%-5v path=%-28s acp=%s\n", c.Agent, c.Installed, c.Path, acp)
		}
		if report.Validation != nil {
			fmt.Fprintf(w, "  Profiles: valid=%v (%d profile(s), %d issue(s))\n",
				report.Validation.Valid, len(report.Validation.Profiles), len(report.Validation.Issues))
		}
	})
}

func (a *App) detectCLICandidates() []protocol.DetectedCLI {
	npxPath, npxErr := a.LookPath("npx")

	detect := func(agent, bin, acpBin string, npxFallback bool) protocol.DetectedCLI {
		d := protocol.DetectedCLI{
			Agent:     agent,
			Binary:    bin,
			ACPBinary: acpBin,
		}
		if p, err := a.LookPath(bin); err == nil {
			d.Installed = true
			d.Path = p
		}
		switch {
		case acpBin == bin && d.Installed:
			d.ACPPath = d.Path
			d.ACPAvailable = true
		case acpBin != "":
			if ap, err := a.LookPath(acpBin); err == nil {
				d.ACPPath = ap
				d.ACPAvailable = true
			} else if npxFallback && npxErr == nil {
				d.ACPPath = npxPath
				d.ACPAvailable = true
				d.ViaFallback = true
			}
		}
		return d
	}

	return []protocol.DetectedCLI{
		detect(protocol.AgentAntigravity, "agy", "agy", false),
		detect(protocol.AgentCodex, "codex", "codex-acp", true),
		detect(protocol.AgentPi, "pi", "pi-acp", false),
		detect(protocol.AgentClaude, "claude", "claude-code-acp", false),
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
