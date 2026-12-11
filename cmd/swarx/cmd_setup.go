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
	"path/filepath"
	"slices"
	"strings"

	"github.com/stillpluto/swarx/internal/mcp"
	"github.com/stillpluto/swarx/internal/protocol"
)

var swarxContextEnvKeys = map[string]bool{
	"HOME":             true,
	"SWARX_SOCKET":     true,
	"SWARX_STATE_DIR":  true,
	"SWARX_CONFIG_DIR": true,
	"SWARX_TASK_ID":    true,
}

func (a *invocation) cmdSetup(ctx context.Context, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		a.printSetupUsage(a.Stdout)
		return 0
	}
	target := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch target {
	case "codex":
		return a.cmdSetupCodex(ctx, rest)
	case "agy", "antigravity":
		return a.cmdSetupAgy(rest)
	case "claude", "claude-code":
		return a.cmdSetupClaude(rest)
	default:
		return a.failArg("unknown setup target %q (supported: codex, agy, claude)", target)
	}
}

func (a *App) printSetupUsage(w io.Writer) {
	fmt.Fprint(w, `Usage:
  swarx setup <codex|agy|claude> [flags]

Connect an external CLI to Swarx on demand (idempotent, preserves existing user configs):
  codex   Link Swarx skill (~/.agents/skills/swarx) and register global Codex MCP server
  agy     Link Swarx skill (~/.gemini/config/skills/swarx)
  claude  Link Swarx skill (~/.claude/skills/swarx)

Flags:
  --skill-dir <path>   Override the Swarx skill source directory (default: packaged skill, repo ./skills/swarx, then ~/.local/share/swarx/skills/swarx)
  --binary <path>      Override swarx binary path registered in Codex MCP (codex)
`)
}

// executableResourceDir returns the directory containing the swarx binary after
// following PATH symlinks (used to locate packaged skills/swarx).
func executableResourceDir() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return ""
	}
	return filepath.Dir(exe)
}

func (a *App) resolveSkillSourceDir(explicit string) (string, error) {
	candidates := make([]string, 0, 3)
	explicit = strings.TrimSpace(explicit)
	if explicit != "" {
		candidates = append(candidates, explicit)
	} else {
		if dir := executableResourceDir(); dir != "" {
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

func checkSkillSymlink(linkPath, skillDir string) (bool, error) {
	if _, err := os.Lstat(linkPath); err == nil {
		resolved, rerr := filepath.EvalSymlinks(linkPath)
		if rerr != nil || resolved != skillDir {
			return false, protocol.Errorf(protocol.ErrConflict, "existing skill at %s points elsewhere; preserved", linkPath)
		}
		return true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return false, nil
}

func ensureSkillSymlink(linkPath, skillDir string) (string, error) {
	exists, err := checkSkillSymlink(linkPath, skillDir)
	if err != nil {
		return "", err
	}
	if exists {
		return "unchanged", nil
	}
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		return "", err
	}
	if err := os.Symlink(skillDir, linkPath); err != nil {
		return "", err
	}
	return "linked", nil
}

func (a *App) prepareSkillLink(explicitDir string, relParts ...string) (string, string, error) {
	skillDir, err := a.resolveSkillSourceDir(explicitDir)
	if err != nil {
		return "", "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", err
	}
	linkPath := filepath.Join(append([]string{home}, relParts...)...)
	if _, err := checkSkillSymlink(linkPath, skillDir); err != nil {
		return "", "", err
	}
	return skillDir, linkPath, nil
}

func (a *invocation) cmdSetupAgy(args []string) int {
	var skillDirFlag string
	fs := a.newFlagSet("setup agy")
	fs.StringVar(&skillDirFlag, "skill-dir", "", "Override Swarx skill source directory")
	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}
	skillDir, linkPath, err := a.prepareSkillLink(skillDirFlag, ".gemini", "config", "skills", "swarx")
	if err != nil {
		return a.fail(err)
	}
	action, err := ensureSkillSymlink(linkPath, skillDir)
	if err != nil {
		return a.fail(err)
	}
	return a.succeed(map[string]any{
		"target":     "agy",
		"skill_link": linkPath,
		"action":     action,
	}, func(w io.Writer) {
		fmt.Fprintf(w, "Antigravity CLI skill %s: %s\n", action, linkPath)
	})
}

func (a *invocation) cmdSetupClaude(args []string) int {
	var skillDirFlag string
	fs := a.newFlagSet("setup claude")
	fs.StringVar(&skillDirFlag, "skill-dir", "", "Override Swarx skill source directory")
	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}
	skillDir, skillLink, err := a.prepareSkillLink(skillDirFlag, ".claude", "skills", "swarx")
	if err != nil {
		return a.fail(err)
	}
	skillAction, err := ensureSkillSymlink(skillLink, skillDir)
	if err != nil {
		return a.fail(err)
	}
	return a.succeed(map[string]any{
		"target":       "claude",
		"skill_link":   skillLink,
		"skill_action": skillAction,
	}, func(w io.Writer) {
		fmt.Fprintf(w, "Claude Code skill %s: %s\n", skillAction, skillLink)
	})
}

func (a *invocation) cmdSetupCodex(ctx context.Context, args []string) int {
	var (
		skillDirFlag string
		binaryPath   string
	)
	fs := a.newFlagSet("setup codex")
	fs.StringVar(&skillDirFlag, "skill-dir", "", "Override Swarx skill source directory")
	fs.StringVar(&binaryPath, "binary", "", "Override swarx binary path")
	if code, ok := a.parseFlags(fs, args); !ok {
		return code
	}

	codexBin, err := a.LookPath("codex")
	if err != nil {
		return a.fail(protocol.NewError(protocol.ErrDriverUnavailable, "codex CLI not found in PATH"))
	}
	skillDir, skillLink, err := a.prepareSkillLink(skillDirFlag, ".agents", "skills", "swarx")
	if err != nil {
		return a.fail(err)
	}

	exePath := strings.TrimSpace(binaryPath)
	if exePath == "" {
		if exePath, err = os.Executable(); err != nil {
			return a.fail(err)
		}
	}
	if exePath, err = filepath.Abs(exePath); err != nil {
		return a.fail(err)
	}
	if resolved, rerr := filepath.EvalSymlinks(exePath); rerr == nil {
		exePath = resolved
	}

	// Check running daemon compatibility before registering MCP (C06).
	if health, herr := a.client().Health(ctx); herr == nil && health != nil && !health.WorkerMCPOverridesGlobal {
		return a.fail(protocol.NewError(protocol.ErrConflict, "running swarxd is outdated; restart swarxd after active tasks finish before running swarx setup codex"))
	}

	// Always query/register global Codex MCP from a temp dir outside any project (L4/C06).
	tmpDir, err := os.MkdirTemp("", "swarx-setup-codex-")
	if err != nil {
		return a.fail(err)
	}
	defer os.RemoveAll(tmpDir)

	listOut, err := runCommandInDir(ctx, tmpDir, codexBin, "mcp", "list", "--json")
	if err != nil {
		return a.fail(protocol.WrapError(protocol.ErrInternal, "list Codex MCP servers", err))
	}
	var servers []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(listOut, &servers); err != nil {
		return a.fail(protocol.WrapError(protocol.ErrInternal, "parse Codex MCP list", err))
	}
	registered := false
	for _, s := range servers {
		if s.Name == "swarx" {
			registered = true
			break
		}
	}

	mcpAction := "reused"
	inspect := "inspect existing Codex MCP server swarx"
	if !registered {
		if _, err := runCommandInDir(ctx, tmpDir, codexBin, "mcp", "add", "swarx", "--", exePath, "mcp", "--mode=lead", "--lead-agent", "codex"); err != nil {
			return a.fail(protocol.WrapError(protocol.ErrInternal, "register Codex MCP server swarx", err))
		}
		mcpAction = "registered"
		inspect = "verify Codex MCP server swarx"
	}
	getOut, err := runCommandInDir(ctx, tmpDir, codexBin, "mcp", "get", "swarx", "--json")
	if err != nil {
		return a.fail(protocol.WrapError(protocol.ErrInternal, inspect, err))
	}
	if err := verifyCodexMCPServer(getOut, exePath, a.LookPath); err != nil {
		return a.fail(err)
	}

	skillAction, err := ensureSkillSymlink(skillLink, skillDir)
	if err != nil {
		return a.fail(err)
	}

	return a.succeed(map[string]any{
		"target":       "codex",
		"mcp_action":   mcpAction,
		"skill_link":   skillLink,
		"skill_action": skillAction,
	}, func(w io.Writer) {
		fmt.Fprintf(w, "Codex setup complete (mcp=%s, skill=%s).\n", mcpAction, skillAction)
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
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	mode := fs.String("mode", "lead", "")
	leadAgent := fs.String("lead-agent", "", "")
	if fs.Parse(args[1:]) != nil || fs.NArg() != 0 {
		return false
	}
	return *mode == "lead" && *leadAgent == "codex"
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
	for _, tool := range mcp.LeadToolNames() {
		if slices.Contains(disabledTools, tool) || (enabledTools != nil && !slices.Contains(enabledTools, tool)) {
			missing = append(missing, tool)
		}
	}
	return missing
}
