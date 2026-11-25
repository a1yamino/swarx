package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/daemon"
	"github.com/a1yamino/swarx/internal/protocol"
)

func startSessionTestDaemon(t *testing.T) (string, *client.Client, string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "swarx-sess-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sock := filepath.Join(dir, "d.sock")
	repo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	srv, err := daemon.NewServer(daemon.Config{
		SocketPath:          sock,
		StateDir:            dir,
		DisableGlobalConfig: true,
		MonitorInterval:     -1,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ctx := context.Background()
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	cli := client.New(client.Options{SocketPath: sock, DisableAutoStart: true})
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

func TestSessionBindAndClearCLI(t *testing.T) {
	ctx := context.Background()
	sock, cli, repo := startSessionTestDaemon(t)

	created, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repo,
		Title:         "Shell",
		LeadAgent:     "shell",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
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
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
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
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	t.Setenv("SWARX_SOCKET", sock)
	t.Setenv("SWARX_TASK_ID", shellTask.Task.ID)
	t.Setenv("SWARX_PTY_SESSION_ID", "pty_onuse_1")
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
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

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
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# Swarx\n"), 0o644); err != nil {
		t.Fatal(err)
	}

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
	if err := os.WriteFile(fakeSwarx, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(fakeCodex, []byte(codexScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	code, out, errOut = runCLI(t, "", "--json", "setup", "codex", "--skill-dir", skillDir, "--binary", fakeSwarx)
	if code != 0 {
		t.Fatalf("setup codex failed: out=%s err=%s", out, errOut)
	}
	if _, err := os.Stat(filepath.Join(fakeHome, ".codex", "hooks.json")); err != nil {
		t.Fatalf("expected codex hooks.json written: %v", err)
	}

	// Conflicting existing MCP server (disabled) must be rejected and preserved.
	if err := os.WriteFile(stateFile, []byte(`{"enabled":false,"transport":{"type":"stdio","command":"`+fakeSwarx+`","args":["mcp","--mode=lead","--lead-agent","codex"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runCLI(t, "", "--json", "setup", "codex", "--skill-dir", skillDir, "--binary", fakeSwarx); code == 0 {
		t.Fatal("expected setup codex to fail on conflicting disabled swarx MCP server")
	}
}

func TestManagedAGYCreateBindsTheCallingConversation(t *testing.T) {
	ctx := context.Background()
	sock, cli, repo := startSessionTestDaemon(t)
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Shell", LeadAgent: "shell"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SWARX_SOCKET", sock)
	t.Setenv("SWARX_TASK_ID", task.Task.ID)
	t.Setenv("SWARX_PTY_SESSION_ID", "pty-test")
	t.Setenv("CODEX_THREAD_ID", "unrelated-parent")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	t.Setenv("ANTIGRAVITY_SOURCE_METADATA", `{"tool":{"conversationId":"test-agy-turn"}}`)
	code, out, stderr := runCLI(t, "", "--json", "create", "--workspace", repo, "--title", "Task", "--goal", "test binding", "--lead-agent", "agy")
	if code != 0 {
		t.Fatalf("create: %s %s", out, stderr)
	}
	snap, err := cli.GetTask(ctx, task.Task.ID)
	if err != nil {
		t.Fatal(err)
	}
	b := snap.SessionBinding
	if b == nil || b.Provider != "agy" || strings.Join(b.ResumeArgv, " ") != "agy --conversation test-agy-turn" || b.ExternalSessionID != "test-agy-turn" {
		t.Fatalf("binding: %+v", b)
	}
}

func TestMain(m *testing.M) {
	if os.Getenv("SWARX_TEST_FOREGROUND_AGY") == "1" && filepath.Base(os.Args[0]) == "agy" {
		var b [1]byte
		_, _ = os.Stdin.Read(b[:])
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestAGYResumeRetainsExplicitPermissionFlag(t *testing.T) {
	ctx := context.Background()
	sock, cli, repo := startSessionTestDaemon(t)
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "AGY", LeadAgent: "shell"})
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	agy := filepath.Join(repo, "agy")
	if err := os.Symlink(exe, agy); err != nil {
		t.Fatal(err)
	}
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
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cli.DeletePTYSession(ctx, pty.Session.ID) })
			t.Setenv("SWARX_PTY_SESSION_ID", pty.Session.ID)
			code, out, stderr := runCLI(t, `{"session_id":"session-1"}`, "session", "hook", "agy")
			if code != 0 {
				t.Fatalf("hook: %s %s", out, stderr)
			}
			snap, err := cli.GetTask(ctx, task.Task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if snap.SessionBinding == nil || strings.Join(snap.SessionBinding.ResumeArgv, " ") != "agy --conversation session-1"+tc.want {
				t.Fatalf("binding: %+v", snap.SessionBinding)
			}
		})
	}
}
