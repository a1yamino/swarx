package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/acp"
	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/daemon"
	"github.com/a1yamino/swarx/internal/mcp"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
	"github.com/a1yamino/swarx/tests/fakeacp"
	"gopkg.in/yaml.v3"
)

func startSessionTestDaemon(t *testing.T, options ...func(*daemon.Config)) (string, *client.Client, string) {
	t.Helper()
	dir := testutil.ShortTempDir(t, "swarx-sess-*")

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
	ctx := context.Background()
	testutil.NoError(t, srv.Start(ctx), "srv.Start")
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	cli := client.New(client.Options{SocketPath: sock, DisableAutoStart: true, InteractiveUser: true})
	t.Cleanup(func() { _ = cli.Close() })
	return sock, cli, repo
}

type sessionTestProcess struct {
	PID  int
	Argv []string
}

func startSessionTestPTY(t *testing.T, cli *client.Client, taskID, cwd, agent string, args ...string) (string, sessionTestProcess) {
	t.Helper()
	dir := t.TempDir()
	name := filepath.Join(dir, agent)
	exe, err := os.Executable()
	testutil.NoError(t, err)
	testutil.NoError(t, os.Symlink(exe, name))
	argvFile := filepath.Join(dir, "argv.json")
	pty, err := cli.CreatePTYSession(context.Background(), protocol.CreatePTYRequest{
		TaskID: taskID, WorkspacePath: cwd, Cwd: cwd, Command: name, Args: args,
		Env: map[string]string{"SWARX_TEST_FOREGROUND_ARGV": argvFile},
	})
	testutil.NoError(t, err)
	t.Cleanup(func() { _ = cli.DeletePTYSession(context.Background(), pty.Session.ID) })
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if raw, err := os.ReadFile(argvFile); err == nil {
			var got sessionTestProcess
			if json.Unmarshal(raw, &got) == nil && got.PID > 0 {
				return pty.Session.ID, got
			}
		}
	}
	t.Fatal("foreground CLI fixture did not start")
	return "", sessionTestProcess{}
}

func reportSessionTestAGY(t *testing.T, cli *client.Client, ptyID string, process sessionTestProcess, conversationID string) {
	t.Helper()
	meta, err := cli.ReportAGYActivityContext(context.Background(), ptyID, protocol.AGYActivityContext{
		PID: process.PID, Revision: 1, ConversationID: conversationID,
	})
	testutil.NoError(t, err, "report foreground AGY context")
	if meta.Activity == nil || meta.Activity.AGYContext == nil || meta.Activity.AGYContext.ConversationID != conversationID {
		t.Fatalf("foreground context was not applied: %+v", meta.Activity)
	}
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

func TestSessionBindAndClearCLI(t *testing.T) {
	ctx := context.Background()
	sock, cli, repo := startSessionTestDaemon(t)

	created, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repo,
		Title:         "Shell",
		LeadAgent:     "shell",
	})
	testutil.NoError(t, err, "CreateTask")
	taskID := created.Task.ID

	// Missing --task and --provider fail explicitly with invalid_argument.
	t.Setenv("SWARX_TASK_ID", "")
	t.Setenv("SWARX_PTY_SESSION_ID", "")
	t.Setenv("SWARX_SOCKET", sock)
	if code, _, _ := runCLI(t, "", "--json", "--no-auto-start", "session", "bind", "--provider", "mycli"); code == 0 {
		t.Fatal("expected non-zero exit when task is missing")
	}
	if code, _, _ := runCLI(t, "", "--json", "--no-auto-start", "session", "bind", "--task", taskID); code == 0 {
		t.Fatal("expected non-zero exit when provider is missing")
	}

	// Bind using env vars SWARX_TASK_ID + SWARX_PTY_SESSION_ID and custom resume argv.
	t.Setenv("SWARX_TASK_ID", taskID)
	t.Setenv("SWARX_PTY_SESSION_ID", "pty_env_9")
	code, out, errOut := runCLI(t, "", "--json", "--no-auto-start", "session", "bind",
		"--provider", "mycli", "--id", "sess-77", "--cwd", repo, "--", "mycli", "continue", "sess-77")
	if code != 0 {
		t.Fatalf("session bind failed (code=%d): stdout=%s stderr=%s", code, out, errOut)
	}

	var envResp protocol.CLIResponse
	if err := json.Unmarshal([]byte(out), &envResp); err != nil || !envResp.OK {
		t.Fatalf("unexpected CLI JSON response: %s (%v)", out, err)
	}

	snap, err := cli.GetTask(ctx, taskID)
	if err != nil || snap.SessionBinding == nil {
		t.Fatalf("expected persisted SessionBinding, got %+v (%v)", snap, err)
	}
	b := snap.SessionBinding
	if b.Provider != "mycli" || b.ExternalSessionID != "sess-77" || b.PTYSessionID != "pty_env_9" ||
		b.Cwd != repo || strings.Join(b.ResumeArgv, " ") != "mycli continue sess-77" {
		t.Fatalf("unexpected stored binding: %+v", b)
	}

	// Clear using env SWARX_TASK_ID.
	code, out, errOut = runCLI(t, "", "--json", "--no-auto-start", "session", "clear")
	if code != 0 {
		t.Fatalf("session clear failed (code=%d): stdout=%s stderr=%s", code, out, errOut)
	}
	snap, err = cli.GetTask(ctx, taskID)
	if err != nil || snap.SessionBinding != nil {
		t.Fatalf("expected cleared SessionBinding, got %+v (%v)", snap.SessionBinding, err)
	}
}

func TestSessionHookGenericAndAdapters(t *testing.T) {
	ctx := context.Background()
	sock, cli, repo := startSessionTestDaemon(t)

	created, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repo,
		Title:         "Shell",
		LeadAgent:     "shell",
	})
	testutil.NoError(t, err, "CreateTask")
	taskID := created.Task.ID

	// 1. Outside a Swarx terminal (SWARX_TASK_ID empty), hook is a silent no-op.
	t.Setenv("SWARX_TASK_ID", "")
	t.Setenv("SWARX_SOCKET", sock)
	code, out, errOut := runCLI(t, `{"session_id":"outside-1","cwd":"`+repo+`"}`, "session", "hook", "codex")
	if code != 0 || out != "" || errOut != "" {
		t.Fatalf("outside-Swarx hook must be silent exit 0, got code=%d out=%q err=%q", code, out, errOut)
	}
	if snap, err := cli.GetTask(ctx, taskID); err != nil || snap.SessionBinding != nil {
		t.Fatalf("outside-Swarx hook must not bind task, got %+v (%v)", snap.SessionBinding, err)
	}

	// 2. Inside a Swarx terminal: Codex hook binds `codex resume <id>`.
	t.Setenv("SWARX_TASK_ID", taskID)
	t.Setenv("SWARX_PTY_SESSION_ID", "pty_live_1")
	t.Setenv("SWARX_SOCKET", sock)
	code, _, _ = runCLI(t, `{"hook_event_name":"SessionStart","session_id":"019e-codex-uuid","cwd":"`+repo+`"}`, "session", "hook", "codex")
	if code != 0 {
		t.Fatalf("codex hook returned code %d", code)
	}
	snap, err := cli.GetTask(ctx, taskID)
	if err != nil || snap.SessionBinding == nil {
		t.Fatalf("codex hook did not bind session: %+v (%v)", snap, err)
	}
	if snap.SessionBinding.Provider != "codex" ||
		snap.SessionBinding.ExternalSessionID != "019e-codex-uuid" ||
		snap.SessionBinding.PTYSessionID != "pty_live_1" ||
		strings.Join(snap.SessionBinding.ResumeArgv, " ") != "codex resume 019e-codex-uuid" {
		t.Fatalf("unexpected codex binding: %+v", snap.SessionBinding)
	}

	// 3. Switching to Claude in the same shell replaces the binding cleanly.
	code, _, _ = runCLI(t, `{"session_id":"claude-abc","cwd":"`+repo+`"}`, "session", "hook", "claude")
	if code != 0 {
		t.Fatalf("claude hook returned code %d", code)
	}
	snap, err = cli.GetTask(ctx, taskID)
	if err != nil || snap.SessionBinding == nil ||
		snap.SessionBinding.Provider != "claude" ||
		strings.Join(snap.SessionBinding.ResumeArgv, " ") != "claude --resume claude-abc" {
		t.Fatalf("unexpected claude binding: %+v (%v)", snap.SessionBinding, err)
	}

	// 4. Arbitrary unknown CLI via generic template args works with zero Swarx changes.
	code, _, _ = runCLI(t, `{"sessionId":"custom-99","workingDirectory":"`+repo+`"}`,
		"session", "hook", "mytool", "--", "mytool", "--resume-id", "{id}", "--dir", "{cwd}")
	if code != 0 {
		t.Fatalf("custom template hook returned code %d", code)
	}
	snap, err = cli.GetTask(ctx, taskID)
	if err != nil || snap.SessionBinding == nil ||
		snap.SessionBinding.Provider != "mytool" ||
		snap.SessionBinding.ExternalSessionID != "custom-99" ||
		strings.Join(snap.SessionBinding.ResumeArgv, " ") != "mytool --resume-id custom-99 --dir "+repo {
		t.Fatalf("unexpected custom template binding: %+v (%v)", snap.SessionBinding, err)
	}

	// 5. Missing provider argument fails explicitly.
	if code, _, _ := runCLI(t, `{}`, "session", "hook"); code == 0 {
		t.Fatal("expected non-zero exit when provider is omitted")
	}
}

func TestSessionHookManageAndOnUseAutoBind(t *testing.T) {
	ctx := context.Background()
	sock, cli, repo := startSessionTestDaemon(t)

	// 1. On-use auto-bind: running `swarx create` inside a managed terminal with
	// CODEX_THREAD_ID automatically binds the session even with zero hooks installed.
	shellTask, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repo,
		Title:         "Shell",
		LeadAgent:     "shell",
	})
	testutil.NoError(t, err, "CreateTask")
	t.Setenv("SWARX_SOCKET", sock)
	t.Setenv("SWARX_TASK_ID", shellTask.Task.ID)
	ptyID, _ := startSessionTestPTY(t, cli, shellTask.Task.ID, repo, "codex")
	t.Setenv("SWARX_PTY_SESSION_ID", ptyID)
	t.Setenv("CODEX_THREAD_ID", "019e-onuse-thread")

	code, out, errOut := runCLI(t, "", "--json", "--no-auto-start", "create",
		"--workspace", repo, "--title", "Upgraded", "--goal", "Fix bug", "--lead-agent", "codex")
	if code != 0 {
		t.Fatalf("create failed (code=%d): out=%s err=%s", code, out, errOut)
	}
	snap, err := cli.GetTask(ctx, shellTask.Task.ID)
	if err != nil || snap.SessionBinding == nil {
		t.Fatalf("expected on-use auto-bound session, got %+v (%v)", snap, err)
	}
	if snap.SessionBinding.Provider != "codex" ||
		snap.SessionBinding.ExternalSessionID != "019e-onuse-thread" ||
		strings.Join(snap.SessionBinding.ResumeArgv, " ") != "codex resume 019e-onuse-thread" {
		t.Fatalf("unexpected on-use binding: %+v", snap.SessionBinding)
	}

	// 2. CLI hook-install / hook-status / hook-uninstall round-trip in isolated HOME.
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	fakeBin := filepath.Join(t.TempDir(), "swarx")
	testutil.NoError(t, os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755))

	code, out, errOut = runCLI(t, "", "--json", "session", "hook-install", "codex", "--binary", fakeBin)
	if code != 0 {
		t.Fatalf("hook-install failed: out=%s err=%s", out, errOut)
	}
	code, out, errOut = runCLI(t, "", "--json", "session", "hook-status")
	if code != 0 || !strings.Contains(out, `"hook_installed":true`) {
		t.Fatalf("expected hook_installed=true in hook-status, got code=%d out=%s err=%s", code, out, errOut)
	}
	code, out, errOut = runCLI(t, "", "--json", "session", "hook-uninstall", "codex")
	if code != 0 {
		t.Fatalf("hook-uninstall failed: out=%s err=%s", out, errOut)
	}
	code, out, _ = runCLI(t, "", "--json", "session", "hook-status")
	if code != 0 || strings.Contains(out, `"hook_installed":true`) {
		t.Fatalf("expected hook uninstalled, got out=%s", out)
	}
}

func TestSetupAgyAndCodexPreservesConflicts(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("SWARX_SOCKET", filepath.Join(t.TempDir(), "unused.sock"))

	skillDir := filepath.Join(t.TempDir(), "skills", "swarx")
	testutil.NoError(t, os.MkdirAll(skillDir, 0o755))
	testutil.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# Swarx\n"), 0o644))

	// Setup agy links ~/.gemini/config/skills/swarx idempotently.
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
	if _, err := os.Stat(filepath.Join(fakeHome, ".codex", "hooks.json")); err != nil {
		t.Fatalf("expected codex hooks.json written: %v", err)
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
	binDir := t.TempDir()
	fakeSwarx := filepath.Join(binDir, "swarx")
	testutil.NoError(t, os.WriteFile(fakeSwarx, []byte("#!/bin/sh\nexit 0\n"), 0o755))

	code, out, errOut := runCLI(t, "", "--json", "setup", "claude", "--skill-dir", skillDir, "--binary", fakeSwarx)
	if code != 0 {
		t.Fatalf("setup claude failed: out=%s err=%s", out, errOut)
	}
	claudeLink := filepath.Join(fakeHome, ".claude", "skills", "swarx")
	resolved, err := filepath.EvalSymlinks(claudeLink)
	wantSkill, _ := filepath.EvalSymlinks(skillDir)
	if err != nil || resolved != wantSkill {
		t.Fatalf("expected claude skill symlink -> %s, got %s (%v)", wantSkill, resolved, err)
	}
	settingsPath := filepath.Join(fakeHome, ".claude", "settings.json")
	if _, err := os.Stat(settingsPath); err != nil {
		t.Fatalf("expected claude settings.json written: %v", err)
	}

	// Idempotent second run keeps existing link unchanged.
	code, out, errOut = runCLI(t, "", "--json", "setup", "claude", "--skill-dir", skillDir, "--binary", fakeSwarx)
	if code != 0 || !strings.Contains(out, `"skill_action":"unchanged"`) {
		t.Fatalf("expected idempotent setup claude, got code=%d out=%s err=%s", code, out, errOut)
	}

	// Conflicting existing skill must fail before touching settings.json.
	conflictHome := t.TempDir()
	t.Setenv("HOME", conflictHome)
	otherDir := filepath.Join(t.TempDir(), "other-skill")
	testutil.NoError(t, os.MkdirAll(otherDir, 0o755))
	conflictLink := filepath.Join(conflictHome, ".claude", "skills", "swarx")
	testutil.NoError(t, os.MkdirAll(filepath.Dir(conflictLink), 0o755))
	testutil.NoError(t, os.Symlink(otherDir, conflictLink))
	if code, _, _ := runCLI(t, "", "--json", "setup", "claude", "--skill-dir", skillDir, "--binary", fakeSwarx); code == 0 {
		t.Fatal("expected setup claude to fail on conflicting skill symlink")
	}
	if _, err := os.Stat(filepath.Join(conflictHome, ".claude", "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("expected settings.json untouched on skill conflict, err=%v", err)
	}
	// --no-skill still installs the hook without touching the conflicting link.
	code, out, errOut = runCLI(t, "", "--json", "setup", "claude", "--no-skill", "--binary", fakeSwarx)
	if code != 0 || !strings.Contains(out, `"skill_action":"skipped"`) {
		t.Fatalf("expected setup claude --no-skill to succeed, got code=%d out=%s err=%s", code, out, errOut)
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

func TestManagedAGYCreateBindsTheCallingConversation(t *testing.T) {
	ctx := context.Background()
	sock, cli, repo := startSessionTestDaemon(t)
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Shell", LeadAgent: "shell"})
	testutil.NoError(t, err)
	t.Setenv("SWARX_SOCKET", sock)
	t.Setenv("SWARX_TASK_ID", task.Task.ID)
	ptyID, process := startSessionTestPTY(t, cli, task.Task.ID, repo, "agy")
	t.Setenv("SWARX_PTY_SESSION_ID", ptyID)
	t.Setenv("CODEX_THREAD_ID", "unrelated-parent")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	t.Setenv("ANTIGRAVITY_SOURCE_METADATA", `{"tool":{"conversationId":"test-agy-turn"}}`)
	reportSessionTestAGY(t, cli, ptyID, process, "test-agy-turn")
	code, out, stderr := runCLI(t, "", "--json", "create", "--workspace", repo, "--title", "Task", "--goal", "test binding", "--lead-agent", "agy")
	if code != 0 {
		t.Fatalf("create: %s %s", out, stderr)
	}
	snap, err := cli.GetTask(ctx, task.Task.ID)
	testutil.NoError(t, err)
	b := snap.SessionBinding
	if b == nil || b.Provider != "agy" || strings.Join(b.ResumeArgv, " ") != "agy --conversation test-agy-turn" || b.ExternalSessionID != "test-agy-turn" {
		t.Fatalf("binding: %+v", b)
	}
}

func TestMain(m *testing.M) {
	name := filepath.Base(os.Args[0])
	argvFile := os.Getenv("SWARX_TEST_FOREGROUND_ARGV")
	if (argvFile != "" && (name == "codex" || name == "agy")) || (name == "agy" && os.Getenv("SWARX_TEST_FOREGROUND_AGY") == "1") {
		if argvFile != "" {
			raw, _ := json.Marshal(sessionTestProcess{PID: os.Getpid(), Argv: os.Args[1:]})
			if err := os.WriteFile(argvFile, raw, 0o600); err != nil {
				os.Exit(1)
			}
		}
		var b [1]byte
		_, _ = os.Stdin.Read(b[:])
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestManagedAGYContinuationRoutesStatusAndSpawn(t *testing.T) {
	ctx := context.Background()
	driver := acp.NewACPDriver(acp.NewAntigravityAdapter(acp.AntigravityOptions{}),
		acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
			return fakeacp.NewPipeTransport(fakeacp.NewServer(fakeacp.Config{Dialect: fakeacp.DialectAntigravity})), nil
		}))
	registry := acp.NewRegistry()
	testutil.NoError(t, registry.Register(driver))
	pool := acp.NewClientPool(registry)
	sock, cli, repo := startSessionTestDaemon(t, func(cfg *daemon.Config) {
		cfg.ACPPool = pool
		cfg.LookPath = func(string) (string, error) { return "/fake/agy", nil }
	})
	createTask := func(title string) string {
		t.Helper()
		resp, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
			WorkspacePath: repo, Title: title, Goal: "Continue the existing task", LeadAgent: "agy", WorktreeMode: protocol.WorktreeOff,
		})
		testutil.NoError(t, err)
		return resp.Task.ID
	}
	assertCLI := func(args ...string) {
		t.Helper()
		if code, out, stderr := runCLI(t, "", args...); code != 0 {
			t.Fatalf("%v: %s %s", args, out, stderr)
		}
	}
	assertCLIError := func(code protocol.ErrorCode, args ...string) {
		t.Helper()
		runAppErr(t, sock, code, append([]string{"--json"}, args...)...)
	}
	assertBinding := func(taskID, ptyID string, argv []string) *protocol.SessionBinding {
		t.Helper()
		snap, err := cli.GetTask(ctx, taskID)
		testutil.NoError(t, err)
		binding := snap.SessionBinding
		if argv == nil {
			if binding != nil {
				t.Fatalf("unexpected binding for %s: %+v", taskID, binding)
			}
			return nil
		}
		if binding == nil || binding.Provider != "agy" || binding.PTYSessionID != ptyID || binding.Cwd != repo ||
			binding.ExternalSessionID != argv[2] || !slices.Equal(binding.ResumeArgv, argv) {
			t.Fatalf("wrong binding for %s: %+v", taskID, binding)
		}
		return binding
	}
	taskID, unrelatedID := createTask("Continue"), createTask("Unrelated")
	ptyID, process := startSessionTestPTY(t, cli, taskID, repo, "agy", "--dangerously-skip-permissions", "--prompt-interactive", "Continue this task")
	t.Setenv("SWARX_SOCKET", sock)
	t.Setenv("SWARX_TASK_ID", taskID)
	t.Setenv("SWARX_PTY_SESSION_ID", ptyID)
	t.Setenv("CODEX_THREAD_ID", "unrelated-codex")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "session-original")
	t.Setenv("ANTIGRAVITY_SOURCE_METADATA", `{"tool":{"conversationId":"mismatched-agy"}}`)
	assertCLIError(protocol.ErrInvalidArgument, "status")
	assertBinding(taskID, "", nil)

	t.Setenv("ANTIGRAVITY_SOURCE_METADATA", `{"tool":{"conversationId":"session-original"}}`)
	assertCLI("status", "--task", unrelatedID)
	assertBinding(unrelatedID, "", nil)
	assertBinding(taskID, "", nil)
	reportSessionTestAGY(t, cli, ptyID, process, "session-original")
	t.Setenv("SWARX_TASK_ID", unrelatedID)
	routed := runAppJSON[protocol.TaskSnapshot](t, sock, "--json", "status")
	if routed.Task.ID != taskID {
		t.Fatalf("status reached stale environment task %q, want %q", routed.Task.ID, taskID)
	}
	assertBinding(unrelatedID, "", nil)
	wantArgv := []string{"agy", "--conversation", "session-original", "--dangerously-skip-permissions"}
	assertBinding(taskID, ptyID, wantArgv)
	assertCLI("spawn", "--name", "fixture", "--profile", "self", "--foreground-model", "gemini-flash", "--brief", "Exercise continuation")
	original := assertBinding(taskID, ptyID, wantArgv)

	secondPTY, secondProcess := startSessionTestPTY(t, cli, taskID, repo, "agy", "--prompt-interactive", "Take over the task")
	t.Setenv("SWARX_PTY_SESSION_ID", secondPTY)
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "session-next")
	t.Setenv("ANTIGRAVITY_SOURCE_METADATA", "")
	reportSessionTestAGY(t, cli, secondPTY, secondProcess, "session-next")
	assertBinding(taskID, ptyID, wantArgv)
	assertCLIError(protocol.ErrNotFound, "status")
	list := runAppJSON[protocol.ListTasksResponse](t, sock, "--json", "status", "--workspace", repo)
	if !slices.ContainsFunc(list.Tasks, func(task protocol.Task) bool { return task.ID == taskID }) {
		t.Fatalf("workspace status did not list the original task %q: %+v", taskID, list.Tasks)
	}
	assertCLI("takeover", "--task", taskID, "--from", "pty:"+ptyID)
	assertCLI("status", "--task", taskID)
	assertBinding(taskID, ptyID, wantArgv)
	t.Setenv("SWARX_PTY_SESSION_ID", ptyID)
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "session-from-old-owner")
	assertCLIError(protocol.ErrConflict, "status")
	assertBinding(taskID, ptyID, wantArgv)
	t.Setenv("SWARX_PTY_SESSION_ID", secondPTY)
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "session-next")
	assertCLI("session", "clear", "--task", taskID)
	assertCLI("status", "--task", taskID)
	assertBinding(taskID, "", nil)

	testutil.NoError(t, cli.DeletePTYSession(ctx, ptyID))
	_, restored := startSessionTestPTY(t, cli, taskID, original.Cwd, original.ResumeArgv[0], original.ResumeArgv[1:]...)
	if !slices.Equal(restored.Argv, wantArgv[1:]) {
		t.Fatalf("restored process received %v, want %v", restored.Argv, wantArgv[1:])
	}
}

func TestManagedMCPStatusUsesReportedAGYConversation(t *testing.T) {
	ctx := context.Background()
	sock, cli, repo := startSessionTestDaemon(t)
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Continue via MCP", LeadAgent: "agy"})
	testutil.NoError(t, err)
	ptyID, process := startSessionTestPTY(t, cli, task.Task.ID, repo, "agy", "--conversation", "agy-mcp-resume")
	t.Setenv("SWARX_SOCKET", sock)
	t.Setenv("SWARX_TASK_ID", task.Task.ID)
	t.Setenv("SWARX_PTY_SESSION_ID", ptyID)
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	t.Setenv("ANTIGRAVITY_SOURCE_METADATA", "")
	reportSessionTestAGY(t, cli, ptyID, process, "agy-mcp-resume")
	input := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"swarm_status","arguments":{},"_meta":{"antigravity.google/root_conversation_id":"agy-mcp-resume"}}}` + "\n"
	code, out, stderr := runCLI(t, input, "mcp", "--mode", "lead", "--lead-agent", "agy")
	if code != 0 {
		t.Fatalf("mcp: %s %s", out, stderr)
	}
	var response struct {
		Result mcp.CallToolResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &response); err != nil || response.Result.IsError || len(response.Result.Content) != 1 {
		t.Fatalf("mcp status: %s (%v)", out, err)
	}
	var snap protocol.TaskSnapshot
	testutil.NoError(t, json.Unmarshal([]byte(response.Result.Content[0].Text), &snap))
	if snap.SessionBinding == nil || snap.SessionBinding.PTYSessionID != ptyID || !slices.Equal(snap.SessionBinding.ResumeArgv, []string{"agy", "--conversation", "agy-mcp-resume"}) {
		t.Fatalf("mcp snapshot lost the running conversation: %+v", snap.SessionBinding)
	}

	manualArgv := []string{"custom-cli", "continue", "manual-session"}
	if _, err := cli.BindTaskSession(ctx, task.Task.ID, protocol.BindSessionRequest{
		Provider: "custom-cli", ExternalSessionID: "manual-session", ResumeArgv: manualArgv,
	}); err != nil {
		t.Fatal(err)
	}
	nextPTY, _ := startSessionTestPTY(t, cli, task.Task.ID, repo, "agy", "--conversation", "agy-next")
	next := client.New(client.Options{SocketPath: sock, LeadSource: "pty:" + nextPTY, DisableAutoStart: true})
	defer next.Close()
	if _, err := next.Takeover(ctx, task.Task.ID, ""); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SWARX_PTY_SESSION_ID", nextPTY)
	input = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"swarm_status","arguments":{"task_id":"` + task.Task.ID + `"}}}` + "\n"
	if code, out, stderr := runCLI(t, input, "mcp", "--mode", "lead"); code != 0 {
		t.Fatalf("mcp after takeover: %s %s", out, stderr)
	}
	current, err := cli.GetTask(ctx, task.Task.ID)
	if err != nil || current.SessionBinding == nil || !slices.Equal(current.SessionBinding.ResumeArgv, manualArgv) {
		t.Fatalf("takeover replaced the explicit binding: %+v (%v)", current, err)
	}
}

func TestAGYResumeRetainsExplicitPermissionFlag(t *testing.T) {
	ctx := context.Background()
	sock, cli, repo := startSessionTestDaemon(t)
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "AGY", LeadAgent: "shell"})
	testutil.NoError(t, err)
	exe, err := os.Executable()
	testutil.NoError(t, err)
	agy := filepath.Join(repo, "agy")
	testutil.NoError(t, os.Symlink(exe, agy))
	t.Setenv("SWARX_SOCKET", sock)
	t.Setenv("SWARX_TASK_ID", task.Task.ID)
	const flag = "--dangerously-skip-permissions"
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"explicit", []string{flag}, " " + flag},
		{"prompt value", []string{"--prompt-interactive", flag}, ""},
		{"explicitly disabled", []string{flag, flag + "=false"}, ""},
		{"default", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pty, err := cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{TaskID: task.Task.ID, WorkspacePath: repo, Cwd: repo, Command: agy, Args: tc.args, Env: map[string]string{"SWARX_TEST_FOREGROUND_AGY": "1"}})
			testutil.NoError(t, err)
			t.Cleanup(func() { _ = cli.DeletePTYSession(ctx, pty.Session.ID) })
			t.Setenv("SWARX_PTY_SESSION_ID", pty.Session.ID)
			code, out, stderr := runCLI(t, `{"session_id":"session-1"}`, "session", "hook", "agy")
			if code != 0 {
				t.Fatalf("hook: %s %s", out, stderr)
			}
			snap, err := cli.GetTask(ctx, task.Task.ID)
			testutil.NoError(t, err)
			if snap.SessionBinding == nil || strings.Join(snap.SessionBinding.ResumeArgv, " ") != "agy --conversation session-1"+tc.want {
				t.Fatalf("binding: %+v", snap.SessionBinding)
			}
		})
	}
}

func TestForegroundSessionSourceReadsOfficialClaudeEnvVar(t *testing.T) {
	t.Setenv("SWARX_LEAD_SOURCE", "")
	t.Setenv("SWARX_PTY_SESSION_ID", "")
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


func TestAGYTitleForwardsOriginalInputWhenDaemonOffline(t *testing.T) {
	t.Setenv("SWARX_SOCKET", filepath.Join(t.TempDir(), "absent.sock"))
	t.Setenv("SWARX_PTY_SESSION_ID", "pty-managed")
	const input = "{\"conversation_id\":\"active\",\"agent_state\":\"idle\"}\n"
	code, stdout, stderr := runCLI(t, input, "session", "agy-title", "printf 'custom title: '; cat")
	if code != 0 || stdout != "custom title: "+input || stderr != "" {
		t.Fatalf("title command returned %d, stdout=%q stderr=%q", code, stdout, stderr)
	}
}
