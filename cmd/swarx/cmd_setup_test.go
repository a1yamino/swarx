package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/daemon"
	"github.com/stillpluto/swarx/internal/testutil"
	"gopkg.in/yaml.v3"
)

func startSessionTestDaemon(t *testing.T, options ...func(*daemon.Config)) (string, *client.Client, string) {
	t.Helper()
	dir := testutil.ShortTempDir(t, "swarx-cli-*")
	sock := filepath.Join(dir, "d.sock")
	repo := filepath.Join(dir, "repo")
	testutil.NoError(t, os.MkdirAll(repo, 0o755))
	cfg := daemon.Config{
		SocketPath:          sock,
		StateDir:            dir,
		DisableGlobalConfig: true,
		MonitorInterval:     -1,
	}
	for _, configure := range options {
		configure(&cfg)
	}
	srv, err := daemon.NewServer(cfg)
	testutil.NoError(t, err, "NewServer")
	testutil.NoError(t, srv.Start(context.Background()), "srv.Start")
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	cli := client.New(client.Options{SocketPath: sock, DisableAutoStart: true, LeadSource: currentLeadSource()})
	t.Cleanup(func() { _ = cli.Close() })
	return sock, cli, repo
}

func runCLI(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	app := &App{
		Stdin:  strings.NewReader(stdin),
		Stdout: &stdout,
		Stderr: &stderr,
	}
	code := app.Run(context.Background(), args)
	return code, stdout.String(), stderr.String()
}

func TestSetupAgyAndCodexPreservesConflicts(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("SWARX_SOCKET", filepath.Join(t.TempDir(), "unused.sock"))

	skillDir := filepath.Join(t.TempDir(), "skills", "swarx")
	testutil.NoError(t, os.MkdirAll(skillDir, 0o755))
	testutil.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# Swarx\n"), 0o644))

	// Setup agy links ~/.gemini/config/skills/swarx idempotently without writing hooks.
	code, out, errOut := runCLI(t, "", "--json", "setup", "agy", "--skill-dir", skillDir)
	if code != 0 {
		t.Fatalf("setup agy failed: out=%s err=%s", out, errOut)
	}
	agyLink := filepath.Join(fakeHome, ".gemini", "config", "skills", "swarx")
	resolved, err := filepath.EvalSymlinks(agyLink)
	wantSkill, _ := filepath.EvalSymlinks(skillDir)
	if err != nil || resolved != wantSkill {
		t.Fatalf("expected agy skill symlink -> %s, got %s (%v)", wantSkill, resolved, err)
	}

	// Setup codex with a fake codex binary verifying conflict preservation (C06).
	binDir := t.TempDir()
	fakeSwarx := filepath.Join(binDir, "swarx")
	testutil.NoError(t, os.WriteFile(fakeSwarx, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	stateFile := filepath.Join(t.TempDir(), "codex-mcp.json")
	fakeCodex := filepath.Join(binDir, "codex")
	codexScript := `#!/bin/sh
if [ "$1" = "mcp" ] && [ "$2" = "list" ]; then
  if [ -f "` + stateFile + `" ]; then
    echo '[{"name":"swarx"}]'
  else
    echo '[]'
  fi
  exit 0
fi
if [ "$1" = "mcp" ] && [ "$2" = "add" ]; then
  cat > "` + stateFile + `" <<'EOF'
{"enabled":true,"transport":{"type":"stdio","command":"` + fakeSwarx + `","args":["mcp","--mode=lead","--lead-agent","codex"]}}
EOF
  exit 0
fi
if [ "$1" = "mcp" ] && [ "$2" = "get" ]; then
  cat "` + stateFile + `"
  exit 0
fi
exit 1
`
	testutil.NoError(t, os.WriteFile(fakeCodex, []byte(codexScript), 0o755))
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	code, out, errOut = runCLI(t, "", "--json", "setup", "codex", "--skill-dir", skillDir, "--binary", fakeSwarx)
	if code != 0 {
		t.Fatalf("setup codex failed: out=%s err=%s", out, errOut)
	}
	if _, err := os.Stat(filepath.Join(fakeHome, ".codex", "hooks.json")); !os.IsNotExist(err) {
		t.Fatalf("expected setup codex not to create hooks.json, err=%v", err)
	}

	// Conflicting existing MCP server (disabled) must be rejected and preserved.
	testutil.NoError(t, os.WriteFile(stateFile, []byte(`{"enabled":false,"transport":{"type":"stdio","command":"`+fakeSwarx+`","args":["mcp","--mode=lead","--lead-agent","codex"]}}`), 0o644))
	if code, _, _ := runCLI(t, "", "--json", "setup", "codex", "--skill-dir", skillDir, "--binary", fakeSwarx); code == 0 {
		t.Fatal("expected setup codex to fail on conflicting disabled swarx MCP server")
	}
	spec := `{"enabled":true,"disabled_tools":["swarm_assign"],"transport":{"type":"stdio","command":"` + fakeSwarx + `","args":["mcp","--mode=lead","--lead-agent","codex"]}}`
	testutil.NoError(t, os.WriteFile(stateFile, []byte(spec), 0o644))
	code, out, errOut = runCLI(t, "", "--json", "setup", "codex", "--skill-dir", skillDir, "--binary", fakeSwarx)
	if code == 0 || !strings.Contains(out, "missing lead tools: swarm_assign") {
		t.Fatalf("setup codex missed the disabled lead tool: out=%s err=%s", out, errOut)
	}
}

func TestSetupClaudeLinksSkillAndPreservesConflicts(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("SWARX_SOCKET", filepath.Join(t.TempDir(), "unused.sock"))

	skillDir := filepath.Join(t.TempDir(), "skills", "swarx")
	testutil.NoError(t, os.MkdirAll(skillDir, 0o755))
	testutil.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# Swarx\n"), 0o644))

	code, out, errOut := runCLI(t, "", "--json", "setup", "claude", "--skill-dir", skillDir)
	if code != 0 {
		t.Fatalf("setup claude failed: out=%s err=%s", out, errOut)
	}
	claudeLink := filepath.Join(fakeHome, ".claude", "skills", "swarx")
	resolved, err := filepath.EvalSymlinks(claudeLink)
	wantSkill, _ := filepath.EvalSymlinks(skillDir)
	if err != nil || resolved != wantSkill {
		t.Fatalf("expected claude skill symlink -> %s, got %s (%v)", wantSkill, resolved, err)
	}
	if _, err := os.Stat(filepath.Join(fakeHome, ".claude", "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("expected setup claude not to write settings.json hooks, err=%v", err)
	}

	// Idempotent second run keeps existing link unchanged.
	code, out, errOut = runCLI(t, "", "--json", "setup", "claude", "--skill-dir", skillDir)
	if code != 0 || !strings.Contains(out, `"skill_action":"unchanged"`) {
		t.Fatalf("expected idempotent setup claude, got code=%d out=%s err=%s", code, out, errOut)
	}

	// Conflicting existing skill must fail and preserve it.
	conflictHome := t.TempDir()
	t.Setenv("HOME", conflictHome)
	otherDir := filepath.Join(t.TempDir(), "other-skill")
	testutil.NoError(t, os.MkdirAll(otherDir, 0o755))
	conflictLink := filepath.Join(conflictHome, ".claude", "skills", "swarx")
	testutil.NoError(t, os.MkdirAll(filepath.Dir(conflictLink), 0o755))
	testutil.NoError(t, os.Symlink(otherDir, conflictLink))
	if code, _, _ := runCLI(t, "", "--json", "setup", "claude", "--skill-dir", skillDir); code == 0 {
		t.Fatal("expected setup claude to fail on conflicting skill symlink")
	}
}

func TestSwarxSkillExplicitInvocationConfig(t *testing.T) {
	skillPath := filepath.Join("..", "..", "skills", "swarx", "SKILL.md")
	rawSkill, err := os.ReadFile(skillPath)
	testutil.NoError(t, err, "read SKILL.md")
	text := string(rawSkill)
	if !strings.HasPrefix(text, "---\n") {
		t.Fatalf("SKILL.md must start with YAML frontmatter")
	}
	rest := strings.TrimPrefix(text, "---\n")
	frontmatterRaw, _, ok := strings.Cut(rest, "\n---\n")
	if !ok {
		t.Fatalf("SKILL.md frontmatter closing delimiter not found")
	}
	var fm struct {
		Name                   string `yaml:"name"`
		Description            string `yaml:"description"`
		DisableModelInvocation bool   `yaml:"disable-model-invocation"`
	}
	testutil.NoError(t, yaml.Unmarshal([]byte(frontmatterRaw), &fm), "parse SKILL.md frontmatter")
	if fm.Name != "swarx" {
		t.Fatalf("frontmatter name = %q, want swarx", fm.Name)
	}
	if !fm.DisableModelInvocation {
		t.Fatalf("SKILL.md must set disable-model-invocation: true")
	}
	if strings.TrimSpace(fm.Description) == "" {
		t.Fatalf("SKILL.md description must be non-empty")
	}
	for _, broad := range []string{"或要求后台并行工作", "分工或独立复核"} {
		if strings.Contains(fm.Description, broad) {
			t.Fatalf("SKILL.md description must not contain broad implicit trigger %q: %s", broad, fm.Description)
		}
	}

	openAIPath := filepath.Join("..", "..", "skills", "swarx", "agents", "openai.yaml")
	rawOpenAI, err := os.ReadFile(openAIPath)
	testutil.NoError(t, err, "read agents/openai.yaml")
	var oa struct {
		Interface struct {
			DisplayName      string `yaml:"display_name"`
			ShortDescription string `yaml:"short_description"`
			DefaultPrompt    string `yaml:"default_prompt"`
		} `yaml:"interface"`
		Policy struct {
			AllowImplicitInvocation *bool `yaml:"allow_implicit_invocation"`
		} `yaml:"policy"`
	}
	testutil.NoError(t, yaml.Unmarshal(rawOpenAI, &oa), "parse agents/openai.yaml")
	if oa.Policy.AllowImplicitInvocation == nil || *oa.Policy.AllowImplicitInvocation {
		t.Fatalf("agents/openai.yaml must explicitly set policy.allow_implicit_invocation: false")
	}
	if strings.TrimSpace(oa.Interface.DisplayName) == "" || strings.TrimSpace(oa.Interface.ShortDescription) == "" {
		t.Fatalf("agents/openai.yaml interface fields must be populated: %+v", oa.Interface)
	}
}

func TestForegroundSessionSourceReadsOfficialClaudeEnvVar(t *testing.T) {
	t.Setenv("SWARX_LEAD_SOURCE", "")
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	t.Setenv("ANTIGRAVITY_SOURCE_METADATA", "")
	t.Setenv("AGY_CONVERSATION_ID", "")
	t.Setenv("CLAUDE_SESSION_ID", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "claude-official-42")

	if got := foregroundSessionSource(); got != "claude:claude-official-42" {
		t.Fatalf("foregroundSessionSource() = %q, want %q", got, "claude:claude-official-42")
	}

	// Official CLAUDE_CODE_SESSION_ID takes precedence over legacy CLAUDE_SESSION_ID.
	t.Setenv("CLAUDE_SESSION_ID", "claude-legacy-1")
	if got := foregroundSessionSource(); got != "claude:claude-official-42" {
		t.Fatalf("precedence foregroundSessionSource() = %q, want %q", got, "claude:claude-official-42")
	}
}
