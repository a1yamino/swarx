package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/sessionhook"
)

var (
	codexMCPLeadTools = []string{
		"swarm_list_profiles", "swarm_create_task", "swarm_spawn",
		"swarm_wait", "swarm_inbox", "swarm_post", "swarm_reply",
		"swarm_approve", "swarm_set_approval_mode", "swarm_merge",
		"swarm_switch_profile", "swarm_complete",
	}
	swarxContextEnvKeys = map[string]bool{
		"HOME":             true,
		"SWARX_SOCKET":     true,
		"SWARX_STATE_DIR":  true,
		"SWARX_CONFIG_DIR": true,
		"SWARX_TASK_ID":    true,
	}
)

func (a *App) cmdSetup(ctx context.Context, g *globalOpts, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		a.printSetupUsage(a.Stdout)
		return 0
	}
	target := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch target {
	case "codex":
		return a.cmdSetupCodex(ctx, g, rest)
	case "agy", "antigravity":
		return a.cmdSetupAgy(g, rest)
	case "claude", "claude-code":
		return a.cmdSetupClaude(g, rest)
	case "tray":
		return a.cmdSetupTray(g, rest)
	default:
		return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "unknown setup target %q (supported: codex, agy, claude, tray)", target))
	}
}

func (a *App) printSetupUsage(w io.Writer) {
	fmt.Fprint(w, `Usage:
  swarx setup <codex|agy|claude|tray> [flags]

Connect an external CLI or launch companion to Swarx on demand (idempotent, preserves existing user configs):
  codex   Link Swarx skill (~/.agents/skills/swarx), register global Codex MCP server, and install SessionStart hook
  agy     Link Swarx skill (~/.gemini/config/skills/swarx)
  claude  Link Swarx skill (~/.claude/skills/swarx) and install Claude Code SessionStart hook
  tray    Install or manage user LaunchAgent (~/Library/LaunchAgents/io.swarx.tray.plist) with --enable|--disable|--status

Flags:
  --skill-dir <path>   Override the Swarx skill source directory (default: packaged skill, repo ./skills/swarx, then ~/.local/share/swarx/skills/swarx)
  --no-hook            Skip installing the SessionStart hook (codex/claude)
  --no-skill           Skip linking the Swarx skill (claude)
  --enable|--disable|--status   Manage menu bar tray LaunchAgent (tray)
`)
}

const trayLaunchAgentLabel = "io.swarx.tray"

func (a *App) cmdSetupTray(g *globalOpts, args []string) int {
	var (
		enable   bool
		disable  bool
		status   bool
		plistDir string
		guiBin   string
	)
	fs := a.newFlagSet("setup tray", g)
	fs.BoolVar(&enable, "enable", false, "Install and enable the user-level LaunchAgent for swarx tray")
	fs.BoolVar(&disable, "disable", false, "Remove the user-level LaunchAgent for swarx tray")
	fs.BoolVar(&status, "status", false, "Inspect LaunchAgent installation status")
	fs.StringVar(&plistDir, "plist-dir", "", "Override LaunchAgents directory (defaults to ~/Library/LaunchAgents)")
	fs.StringVar(&guiBin, "gui-bin", "", "Override swarx-gui executable path written into the LaunchAgent plist")
	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	if enable && disable {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--enable and --disable cannot be used together"))
	}

	customDir := false
	dir := strings.TrimSpace(plistDir)
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv("SWARX_LAUNCH_AGENTS_DIR"))
	}
	if dir != "" {
		customDir = true
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			return a.fail(*g, err)
		}
		dir = filepath.Join(home, "Library", "LaunchAgents")
	}
	plistPath := filepath.Join(dir, trayLaunchAgentLabel+".plist")

	if !enable && !disable {
		status = true
	}

	if enable {
		targetBin := strings.TrimSpace(guiBin)
		if targetBin == "" {
			exe, _ := os.Executable()
			targetBin = resolveTrayBinaryForPlist(runtime.GOOS, exe, a.LookPath)
		}
		if targetBin == "" {
			return a.fail(*g, protocol.NewError(protocol.ErrNotFound, "could not locate swarx-gui binary or /Applications/Swarx.app"))
		}
		var escaped bytes.Buffer
		_ = xml.EscapeText(&escaped, []byte(targetBin))
		plistBody := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>--tray</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<false/>
</dict>
</plist>
`, trayLaunchAgentLabel, escaped.String())
		if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
			return a.fail(*g, err)
		}
		if err := os.WriteFile(plistPath, []byte(plistBody), 0o644); err != nil {
			return a.fail(*g, err)
		}
		if runtime.GOOS == "darwin" && !customDir {
			domain := fmt.Sprintf("gui/%d", os.Getuid())
			_ = exec.Command("launchctl", "bootout", domain, plistPath).Run()
			_ = exec.Command("launchctl", "bootstrap", domain, plistPath).Run()
		}
		return a.succeed(*g, map[string]any{
			"target":     "tray",
			"enabled":    true,
			"plist_path": plistPath,
			"gui_bin":    targetBin,
		}, func(w io.Writer) {
			fmt.Fprintf(w, "Enabled Swarx tray LaunchAgent: %s (%s --tray)\n", plistPath, targetBin)
		})
	}

	if disable {
		if runtime.GOOS == "darwin" && !customDir {
			domain := fmt.Sprintf("gui/%d", os.Getuid())
			_ = exec.Command("launchctl", "bootout", domain, plistPath).Run()
		}
		existed := false
		if err := os.Remove(plistPath); err == nil {
			existed = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return a.fail(*g, err)
		}
		return a.succeed(*g, map[string]any{
			"target":     "tray",
			"enabled":    false,
			"removed":    existed,
			"plist_path": plistPath,
		}, func(w io.Writer) {
			if existed {
				fmt.Fprintf(w, "Disabled Swarx tray LaunchAgent: removed %s\n", plistPath)
			} else {
				fmt.Fprintf(w, "Swarx tray LaunchAgent already disabled (%s not present)\n", plistPath)
			}
		})
	}

	_ = status
	_, err := os.Stat(plistPath)
	enabled := err == nil
	return a.succeed(*g, map[string]any{
		"target":     "tray",
		"enabled":    enabled,
		"plist_path": plistPath,
	}, func(w io.Writer) {
		state := "disabled"
		if enabled {
			state = "enabled"
		}
		fmt.Fprintf(w, "Swarx tray LaunchAgent is %s (%s)\n", state, plistPath)
	})
}

func resolveTrayBinaryForPlist(goos, exePath string, lookPath func(string) (string, error)) string {
	if goos == "darwin" {
		if tray := packagedTrayExecutable(exePath, os.Stat); tray != "" {
			return tray
		}
	}
	appBin := filepath.Join(macOSAppBundlePath, "Contents", "MacOS", "swarx-gui")
	if info, err := os.Stat(appBin); err == nil && !info.IsDir() {
		return appBin
	}
	if exePath != "" {
		cand := filepath.Join(filepath.Dir(exePath), "swarx-gui")
		if info, statErr := os.Stat(cand); statErr == nil && !info.IsDir() {
			return cand
		}
	}
	if lookPath != nil {
		if p, err := lookPath("swarx-gui"); err == nil && strings.TrimSpace(p) != "" {
			return p
		}
	}
	return ""
}

func (a *App) resolveSkillSourceDir(explicit string) (string, error) {
	candidates := make([]string, 0, 3)
	explicit = strings.TrimSpace(explicit)
	if explicit != "" {
		candidates = append(candidates, explicit)
	} else {
		if dir, _ := executableResourceDir(); dir != "" {
			candidates = append(candidates, filepath.Join(dir, "skills", "swarx"))
		}
		if wd, err := a.Getwd(); err == nil && wd != "" {
			candidates = append(candidates, filepath.Join(wd, "skills", "swarx"))
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			candidates = append(candidates, filepath.Join(home, ".local", "share", "swarx", "skills", "swarx"))
		}
	}
	for _, cand := range candidates {
		abs, err := filepath.Abs(cand)
		if err != nil {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			abs = resolved
		}
		if info, err := os.Stat(filepath.Join(abs, "SKILL.md")); err == nil && !info.IsDir() {
			return abs, nil
		}
	}
	if explicit != "" {
		return "", protocol.Errorf(protocol.ErrNotFound, "could not read SKILL.md in --skill-dir %q", explicit)
	}
	return "", protocol.NewError(protocol.ErrNotFound, "could not locate skills/swarx (keep the complete release package or pass --skill-dir)")
}

func ensureSkillSymlink(linkPath, skillDir string) (string, error) {
	if _, err := os.Lstat(linkPath); err == nil {
		resolved, rerr := filepath.EvalSymlinks(linkPath)
		if rerr != nil || resolved != skillDir {
			return "", protocol.Errorf(protocol.ErrConflict, "existing skill at %s points elsewhere; preserved", linkPath)
		}
		return "unchanged", nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		return "", err
	}
	if err := os.Symlink(skillDir, linkPath); err != nil {
		return "", err
	}
	return "linked", nil
}

func (a *App) cmdSetupAgy(g *globalOpts, args []string) int {
	var skillDirFlag string
	fs := a.newFlagSet("setup agy", g)
	fs.StringVar(&skillDirFlag, "skill-dir", "", "Override Swarx skill source directory")
	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	skillDir, err := a.resolveSkillSourceDir(skillDirFlag)
	if err != nil {
		return a.fail(*g, err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return a.fail(*g, err)
	}
	linkPath := filepath.Join(home, ".gemini", "config", "skills", "swarx")
	action, err := ensureSkillSymlink(linkPath, skillDir)
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, map[string]any{
		"target":     "agy",
		"skill_link": linkPath,
		"action":     action,
	}, func(w io.Writer) {
		fmt.Fprintf(w, "Antigravity CLI skill %s: %s\n", action, linkPath)
	})
}

func (a *App) cmdSetupClaude(g *globalOpts, args []string) int {
	var (
		skillDirFlag string
		noHook       bool
		noSkill      bool
		binaryPath   string
	)
	fs := a.newFlagSet("setup claude", g)
	fs.StringVar(&skillDirFlag, "skill-dir", "", "Override Swarx skill source directory")
	fs.BoolVar(&noHook, "no-hook", false, "Skip installing the SessionStart hook")
	fs.BoolVar(&noSkill, "no-skill", false, "Skip linking the Swarx skill into ~/.claude/skills/swarx")
	fs.StringVar(&binaryPath, "binary", "", "Override swarx binary path written into hook config")
	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	if noHook && noSkill {
		return a.succeed(*g, map[string]any{"target": "claude", "hook": "skipped", "skill_action": "skipped"}, func(w io.Writer) {
			fmt.Fprintln(w, "Claude Code setup skipped (--no-hook --no-skill).")
		})
	}

	var (
		skillDir  string
		skillLink string
		err       error
	)
	if !noSkill {
		skillDir, err = a.resolveSkillSourceDir(skillDirFlag)
		if err != nil {
			return a.fail(*g, err)
		}
		home, herr := os.UserHomeDir()
		if herr != nil {
			return a.fail(*g, herr)
		}
		skillLink = filepath.Join(home, ".claude", "skills", "swarx")
		if _, statErr := os.Lstat(skillLink); statErr == nil {
			if resolved, rerr := filepath.EvalSymlinks(skillLink); rerr != nil || resolved != skillDir {
				return a.fail(*g, protocol.Errorf(protocol.ErrConflict, "existing skill at %s points elsewhere; preserved", skillLink))
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return a.fail(*g, statErr)
		}
	}

	var results []sessionhook.Result
	if !noHook {
		results, err = sessionhook.Install(sessionhook.Options{
			BinaryPath: binaryPath,
			LookPath:   a.LookPath,
		}, "claude")
		if err != nil {
			return a.fail(*g, err)
		}
	}

	skillAction := "skipped"
	if !noSkill {
		skillAction, err = ensureSkillSymlink(skillLink, skillDir)
		if err != nil {
			return a.fail(*g, err)
		}
	}

	payload := map[string]any{
		"target":       "claude",
		"skill_action": skillAction,
	}
	if skillLink != "" {
		payload["skill_link"] = skillLink
	}
	if !noHook {
		payload["hooks"] = results
	} else {
		payload["hook"] = "skipped"
	}
	return a.succeed(*g, payload, func(w io.Writer) {
		if skillLink != "" {
			fmt.Fprintf(w, "Claude Code skill %s: %s\n", skillAction, skillLink)
		}
		for _, r := range results {
			fmt.Fprintf(w, "Claude Code SessionStart hook %s: %s\n", r.Action, r.ConfigPath)
		}
	})
}

func (a *App) cmdSetupCodex(ctx context.Context, g *globalOpts, args []string) int {
	var (
		skillDirFlag string
		noHook       bool
		binaryPath   string
	)
	fs := a.newFlagSet("setup codex", g)
	fs.StringVar(&skillDirFlag, "skill-dir", "", "Override Swarx skill source directory")
	fs.BoolVar(&noHook, "no-hook", false, "Skip installing the SessionStart hook")
	fs.StringVar(&binaryPath, "binary", "", "Override swarx binary path")
	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}

	codexBin, err := a.LookPath("codex")
	if err != nil {
		return a.fail(*g, protocol.NewError(protocol.ErrDriverUnavailable, "codex CLI not found in PATH"))
	}
	skillDir, err := a.resolveSkillSourceDir(skillDirFlag)
	if err != nil {
		return a.fail(*g, err)
	}

	exePath := strings.TrimSpace(binaryPath)
	if exePath == "" {
		exePath, err = os.Executable()
		if err != nil {
			return a.fail(*g, err)
		}
	}
	exePath, err = filepath.Abs(exePath)
	if err != nil {
		return a.fail(*g, err)
	}
	if resolved, rerr := filepath.EvalSymlinks(exePath); rerr == nil {
		exePath = resolved
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return a.fail(*g, err)
	}
	skillLink := filepath.Join(home, ".agents", "skills", "swarx")
	if _, err := os.Lstat(skillLink); err == nil {
		if resolved, rerr := filepath.EvalSymlinks(skillLink); rerr != nil || resolved != skillDir {
			return a.fail(*g, protocol.Errorf(protocol.ErrConflict, "existing skill at %s points elsewhere; preserved", skillLink))
		}
	}

	// Check running daemon compatibility before registering MCP (C06).
	cli := a.newClient(*g)
	defer cli.Close()
	if health, herr := cli.Health(ctx); herr == nil && health != nil && !health.WorkerMCPOverridesGlobal {
		return a.fail(*g, protocol.NewError(protocol.ErrConflict, "running swarxd is outdated; restart swarxd after active tasks finish before running swarx setup codex"))
	}

	// Always query/register global Codex MCP from a temp dir outside any project (L4/C06).
	tmpDir, err := os.MkdirTemp("", "swarx-setup-codex-")
	if err != nil {
		return a.fail(*g, err)
	}
	defer os.RemoveAll(tmpDir)

	listOut, err := runCommandInDir(ctx, tmpDir, codexBin, "mcp", "list", "--json")
	if err != nil {
		return a.fail(*g, protocol.WrapError(protocol.ErrInternal, "list Codex MCP servers", err))
	}
	var servers []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(listOut, &servers); err != nil {
		return a.fail(*g, protocol.WrapError(protocol.ErrInternal, "parse Codex MCP list", err))
	}
	registered := false
	for _, s := range servers {
		if s.Name == "swarx" {
			registered = true
			break
		}
	}

	mcpAction := "reused"
	if registered {
		getOut, err := runCommandInDir(ctx, tmpDir, codexBin, "mcp", "get", "swarx", "--json")
		if err != nil {
			return a.fail(*g, protocol.WrapError(protocol.ErrInternal, "inspect existing Codex MCP server swarx", err))
		}
		if err := verifyCodexMCPServer(getOut, exePath, a.LookPath); err != nil {
			return a.fail(*g, err)
		}
	} else {
		if _, err := runCommandInDir(ctx, tmpDir, codexBin, "mcp", "add", "swarx", "--", exePath, "mcp", "--mode=lead", "--lead-agent", "codex"); err != nil {
			return a.fail(*g, protocol.WrapError(protocol.ErrInternal, "register Codex MCP server swarx", err))
		}
		getOut, err := runCommandInDir(ctx, tmpDir, codexBin, "mcp", "get", "swarx", "--json")
		if err != nil {
			return a.fail(*g, protocol.WrapError(protocol.ErrInternal, "verify Codex MCP server swarx", err))
		}
		if err := verifyCodexMCPServer(getOut, exePath, a.LookPath); err != nil {
			return a.fail(*g, err)
		}
		mcpAction = "registered"
	}

	skillAction, err := ensureSkillSymlink(skillLink, skillDir)
	if err != nil {
		return a.fail(*g, err)
	}

	var hookResults []sessionhook.Result
	if !noHook {
		hookResults, err = sessionhook.Install(sessionhook.Options{
			BinaryPath: exePath,
			LookPath:   a.LookPath,
		}, "codex")
		if err != nil {
			return a.fail(*g, err)
		}
	}

	return a.succeed(*g, map[string]any{
		"target":       "codex",
		"mcp_action":   mcpAction,
		"skill_link":   skillLink,
		"skill_action": skillAction,
		"hooks":        hookResults,
	}, func(w io.Writer) {
		fmt.Fprintf(w, "Codex setup complete (mcp=%s, skill=%s", mcpAction, skillAction)
		if len(hookResults) > 0 {
			fmt.Fprintf(w, ", hook=%s", hookResults[0].Action)
		}
		fmt.Fprintln(w, ").")
	})
}

func runCommandInDir(ctx context.Context, dir, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w (%s)", bin, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

type codexMCPServerSpec struct {
	Enabled       bool     `json:"enabled"`
	DisabledTools []string `json:"disabled_tools"`
	EnabledTools  []string `json:"enabled_tools"`
	Transport     struct {
		Type    string            `json:"type"`
		Command string            `json:"command"`
		Args    []string          `json:"args"`
		Cwd     *string           `json:"cwd"`
		Env     map[string]string `json:"env"`
	} `json:"transport"`
}

func verifyCodexMCPServer(raw []byte, binary string, lookPath func(string) (string, error)) error {
	var spec codexMCPServerSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return protocol.WrapError(protocol.ErrInternal, "parse Codex MCP server spec", err)
	}
	var conflict string
	resolvedCmd, _ := lookPath(spec.Transport.Command)
	sameBin := false
	if resolvedCmd != "" {
		fi1, e1 := os.Stat(resolvedCmd)
		fi2, e2 := os.Stat(binary)
		if e1 == nil && e2 == nil && os.SameFile(fi1, fi2) {
			sameBin = true
		}
	}
	switch {
	case !spec.Enabled:
		conflict = "server is disabled"
	case spec.Transport.Type != "stdio" || !sameBin || !matchesCodexLeadArgs(spec.Transport.Args):
		conflict = "command or arguments differ"
	case spec.Transport.Cwd != nil:
		conflict = "fixed cwd overrides default workspace"
	case hasSwarxContextEnv(spec.Transport.Env):
		conflict = "env overrides Swarx socket or task context"
	default:
		missing := missingLeadTools(spec.EnabledTools, spec.DisabledTools)
		if len(missing) > 0 {
			conflict = "missing lead tools: " + strings.Join(missing, ", ")
		}
	}
	if conflict != "" {
		return protocol.Errorf(protocol.ErrConflict, "existing Codex MCP server swarx has conflict (%s); preserved — inspect with 'codex mcp get swarx'", conflict)
	}
	return nil
}

func matchesCodexLeadArgs(args []string) bool {
	if len(args) == 0 || args[0] != "mcp" {
		return false
	}
	opts := map[string]string{"mode": "lead"}
	for i := 1; i < len(args); i++ {
		arg := args[i]
		flagName, val, hasEq := strings.Cut(arg, "=")
		switch flagName {
		case "--mode", "-mode", "--lead-agent", "-lead-agent":
			if !hasEq {
				if i+1 >= len(args) {
					return false
				}
				i++
				val = args[i]
			}
			opts[strings.TrimLeft(flagName, "-")] = val
		default:
			return false
		}
	}
	return opts["mode"] == "lead" && opts["lead-agent"] == "codex"
}

func hasSwarxContextEnv(env map[string]string) bool {
	for k := range env {
		if swarxContextEnvKeys[k] {
			return true
		}
	}
	return false
}

func missingLeadTools(enabledTools, disabledTools []string) []string {
	var missing []string
	for _, tool := range codexMCPLeadTools {
		if slices.Contains(disabledTools, tool) {
			missing = append(missing, tool)
			continue
		}
		if enabledTools != nil && !slices.Contains(enabledTools, tool) {
			missing = append(missing, tool)
		}
	}
	return missing
}
