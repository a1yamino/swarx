package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/daemon"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/sessionhook"
)

func TestHostedLeadReceivesExistingTask(t *testing.T) {
	d := startTestDaemonServer(t)
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	// Record the official CLI's argument boundary and environment as seen
	// from a real hosted process, without opening a model session.
	script := "#!/bin/sh\nprintf '%s\\0' \"$PWD\" \"$SWARX_TASK_ID\" \"$SWARX_SOCKET\" \"$@\" > \"$SWARX_TASK_ID.call\"\nexec /bin/cat\n"
	for _, agent := range []string{protocol.AgentCodex, protocol.AgentAntigravity} {
		if err := os.WriteFile(filepath.Join(binDir, agent), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	w := NewWorkbench(newDaemonClient(d.sockPath), "", "")
	defer w.DetachPTY()
	for _, tc := range []struct{ taskID, agent string }{{"task_csv", protocol.AgentAntigravity}, {"task_bench", protocol.AgentCodex}} {
		t.Run(tc.agent, func(t *testing.T) {
			d.mu.Lock()
			snap := d.snapshots[tc.taskID]
			snap.Task.LeadAgent = tc.agent
			d.snapshots[tc.taskID] = snap
			d.mu.Unlock()
			if err := w.openCreatedTask(context.Background(), snap.Task); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(snap.Workspace.RootPath, tc.taskID+".call")
			deadline := time.Now().Add(3 * time.Second)
			var raw []byte
			for time.Now().Before(deadline) {
				raw, _ = os.ReadFile(out)
				if len(raw) != 0 && raw[len(raw)-1] == 0 {
					break
				}
				time.Sleep(time.Millisecond * 10)
			}
			record := strings.Split(string(bytes.TrimSuffix(raw, []byte{0})), "\x00")
			// macOS exposes /var through /private/var. Both identify the same cwd.
			wantDir, err := filepath.EvalSymlinks(snap.Workspace.RootPath)
			if err != nil {
				t.Fatal(err)
			}
			gotDir, err := filepath.EvalSymlinks(record[0])
			if err != nil || len(record) < 4 || gotDir != wantDir || record[1] != tc.taskID || record[2] != d.sockPath {
				t.Fatalf("wrong project, task or socket in new lead: %q", record)
			}
			args := record[3:]
			if tc.agent == protocol.AgentAntigravity {
				if len(args) != 2 || args[0] != "--prompt-interactive" {
					t.Fatalf("Antigravity requires an interactive first prompt, got %q", args)
				}
				args = args[1:]
			}
			if len(args) != 1 || !strings.Contains(args[0], tc.taskID) || !strings.Contains(args[0], snap.Task.Goal) {
				t.Fatalf("lead must receive the existing task and its goal in one prompt: %q", args)
			}
		})
	}
}

func TestQuickLaunchEmptyGoalStartsCleanInteractiveCLI(t *testing.T) {
	d := startTestDaemonServer(t)
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	script := "#!/bin/sh\nprintf '%s\\0' \"$PWD\" \"$SWARX_TASK_ID\" \"$SWARX_SOCKET\" \"$@\" > \"$SWARX_TASK_ID.clean\"\nexec /bin/cat\n"
	for _, agent := range []string{protocol.AgentCodex, protocol.AgentAntigravity} {
		if err := os.WriteFile(filepath.Join(binDir, agent), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}

	w := NewWorkbench(newDaemonClient(d.sockPath), "", "")
	defer w.DetachPTY()

	for _, tc := range []struct{ taskID, agent string }{{"task_csv", protocol.AgentAntigravity}, {"task_bench", protocol.AgentCodex}} {
		t.Run(tc.agent, func(t *testing.T) {
			d.mu.Lock()
			snap := d.snapshots[tc.taskID]
			snap.Task.LeadAgent = tc.agent
			snap.Task.Goal = ""
			d.snapshots[tc.taskID] = snap
			d.mu.Unlock()

			if err := w.openCreatedTask(context.Background(), snap.Task); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(snap.Workspace.RootPath, tc.taskID+".clean")
			deadline := time.Now().Add(3 * time.Second)
			var raw []byte
			for time.Now().Before(deadline) {
				raw, _ = os.ReadFile(out)
				if len(raw) != 0 && raw[len(raw)-1] == 0 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			record := strings.Split(string(bytes.TrimSuffix(raw, []byte{0})), "\x00")
			wantDir, err := filepath.EvalSymlinks(snap.Workspace.RootPath)
			if err != nil {
				t.Fatal(err)
			}
			gotDir, err := filepath.EvalSymlinks(record[0])
			if err != nil || len(record) != 3 || gotDir != wantDir || record[1] != tc.taskID || record[2] != d.sockPath {
				t.Fatalf("clean quick-launch must pass zero argv prompts and keep cwd/env, got %q", record)
			}
		})
	}
}

func TestExtensibleLeadTerminalSupportsShellAndCustomCommands(t *testing.T) {
	binDir := t.TempDir()
	t.Setenv("PATH", binDir+":/bin:/usr/bin")
	customBin := filepath.Join(binDir, "myagent")
	if err := os.WriteFile(customBin, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	shellBin := filepath.Join(binDir, "myzsh")
	if err := os.WriteFile(shellBin, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shellBin)

	wsDir := t.TempDir()
	w := NewWorkbench(newDaemonClient("/tmp/unused.sock"), wsDir, "")

	shellReq, err := w.leadTerminalRequest(protocol.TaskSnapshot{
		Task:      protocol.Task{ID: "t_sh", LeadAgent: "shell"},
		Workspace: protocol.Workspace{RootPath: wsDir},
	}, startTerminal)
	if err != nil {
		t.Fatalf("shell leadTerminalRequest failed: %v", err)
	}
	if shellReq.Command != shellBin || len(shellReq.Args) != 1 || shellReq.Args[0] != "-l" {
		t.Fatalf("unexpected shell request: cmd=%q args=%q", shellReq.Command, shellReq.Args)
	}

	customCleanReq, err := w.leadTerminalRequest(protocol.TaskSnapshot{
		Task:      protocol.Task{ID: "t_custom", LeadAgent: "myagent --model foo"},
		Workspace: protocol.Workspace{RootPath: wsDir},
	}, startTerminal)
	if err != nil {
		t.Fatalf("custom leadTerminalRequest failed: %v", err)
	}
	if customCleanReq.Command != customBin || len(customCleanReq.Args) != 2 ||
		customCleanReq.Args[0] != "--model" || customCleanReq.Args[1] != "foo" {
		t.Fatalf("unexpected custom clean request: cmd=%q args=%q", customCleanReq.Command, customCleanReq.Args)
	}

	customGoalReq, err := w.leadTerminalRequest(protocol.TaskSnapshot{
		Task:      protocol.Task{ID: "t_custom_goal", LeadAgent: "myagent --fast", Goal: "Inspect bug"},
		Workspace: protocol.Workspace{RootPath: wsDir},
	}, startTerminal)
	if err != nil {
		t.Fatalf("custom with goal leadTerminalRequest failed: %v", err)
	}
	if customGoalReq.Command != customBin || len(customGoalReq.Args) != 2 ||
		customGoalReq.Args[0] != "--fast" || !strings.Contains(customGoalReq.Args[1], "Inspect bug") {
		t.Fatalf("unexpected custom goal request: cmd=%q args=%q", customGoalReq.Command, customGoalReq.Args)
	}
}

func TestResumeLeadTerminalUsesGenericSessionBindingAndOpenShell(t *testing.T) {
	binDir := t.TempDir()
	t.Setenv("PATH", binDir+":/bin:/usr/bin")
	customBin := filepath.Join(binDir, "myagent")
	shellBin := filepath.Join(binDir, "myzsh")
	for _, b := range []string{customBin, shellBin} {
		if err := os.WriteFile(b, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("SHELL", shellBin)

	wsDir := t.TempDir()
	subDir := filepath.Join(wsDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	w := NewWorkbench(newDaemonClient("/tmp/unused.sock"), wsDir, "")

	boundSnap := protocol.TaskSnapshot{
		Task:      protocol.Task{ID: "task_shell_1", LeadAgent: "shell"},
		Workspace: protocol.Workspace{RootPath: "/tmp/deleted-nonexistent-dir"},
		SessionBinding: &protocol.SessionBinding{
			TaskID:            "task_shell_1",
			Provider:          "myagent",
			ExternalSessionID: "sess-42",
			Cwd:               subDir,
			ResumeArgv:        []string{"myagent", "--continue-id", "sess-42"},
		},
	}

	// Resume uses the generic SessionBinding ResumeArgv and falls back to binding Cwd.
	resumeReq, err := w.leadTerminalRequest(boundSnap, resumeTerminal)
	if err != nil {
		t.Fatalf("resumeTerminal failed: %v", err)
	}
	if resumeReq.Command != customBin || len(resumeReq.Args) != 2 ||
		resumeReq.Args[0] != "--continue-id" || resumeReq.Args[1] != "sess-42" {
		t.Fatalf("expected generic resume command, got cmd=%q args=%q", resumeReq.Command, resumeReq.Args)
	}
	if resumeReq.Cwd != subDir {
		t.Fatalf("expected binding cwd %q, got %q", subDir, resumeReq.Cwd)
	}

	// Explicit openShellTerminal always opens a clean login shell even when a binding exists.
	openShellSnap := boundSnap
	openShellSnap.Workspace.RootPath = wsDir
	shellReq, err := w.leadTerminalRequest(openShellSnap, openShellTerminal)
	if err != nil {
		t.Fatalf("openShellTerminal failed: %v", err)
	}
	if shellReq.Command != shellBin || len(shellReq.Args) != 1 || shellReq.Args[0] != "-l" {
		t.Fatalf("expected clean login shell, got cmd=%q args=%q", shellReq.Command, shellReq.Args)
	}
	if shellReq.Cwd != wsDir {
		t.Fatalf("expected workspace cwd %q, got %q", wsDir, shellReq.Cwd)
	}

	// Without a binding, resumeTerminal falls back cleanly to opening the empty shell.
	unboundReq, err := w.leadTerminalRequest(protocol.TaskSnapshot{
		Task:      protocol.Task{ID: "task_shell_2", LeadAgent: "shell"},
		Workspace: protocol.Workspace{RootPath: wsDir},
	}, resumeTerminal)
	if err != nil {
		t.Fatalf("unbound resumeTerminal failed: %v", err)
	}
	if unboundReq.Command != shellBin || len(unboundReq.Args) != 1 || unboundReq.Args[0] != "-l" {
		t.Fatalf("expected unbound shell fallback, got cmd=%q args=%q", unboundReq.Command, unboundReq.Args)
	}
}

func TestShellSessionBindingResumeAndClearUI(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stateDir, err := os.MkdirTemp("/tmp", "swarx-gui-bind-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })

	binDir := t.TempDir()
	t.Setenv("PATH", binDir+":/bin:/usr/bin")
	outFile := filepath.Join(stateDir, "resumed.call")
	fakeAgent := filepath.Join(binDir, "myagent")
	script := "#!/bin/sh\nprintf '%s\\0%s\\0%s\\0' \"$PWD\" \"$SWARX_TASK_ID\" \"$SWARX_PTY_SESSION_ID\" > " + outFile + "\nprintf '%s\\0' \"$@\" >> " + outFile + "\nexec /bin/cat\n"
	if err := os.WriteFile(fakeAgent, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	sock := filepath.Join(stateDir, "d.sock")
	srv, err := daemon.NewServer(daemon.Config{
		SocketPath:          sock,
		StateDir:            stateDir,
		DisableGlobalConfig: true,
		MonitorInterval:     -1,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	cli := newDaemonClient(sock)
	wsDir := t.TempDir()
	created, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: wsDir,
		Title:         "Shell",
		LeadAgent:     "shell",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.ID

	wb := NewWorkbench(cli, wsDir, "")
	defer wb.DetachPTY()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	go wb.RunEventLoop(ctx)

	tt := ui.NewTester(wb.View, 1380, 800)
	waitUI(t, tt, "disconnected shell shows 打开终端 without resume button", func() bool {
		return wb.uiSnap != nil && tt.HasText("打开终端") && !tt.HasText("恢复 myagent 会话")
	})

	// Bind a non-Codex external CLI session on the daemon; SSE must update the live GUI.
	if _, err := cli.BindTaskSession(ctx, taskID, protocol.BindSessionRequest{
		Provider:          "myagent",
		ExternalSessionID: "sess-900",
		Cwd:               wsDir,
		ResumeArgv:        []string{"myagent", "--resume", "sess-900"},
	}); err != nil {
		t.Fatalf("BindTaskSession: %v", err)
	}
	waitUI(t, tt, "live GUI shows bound provider header and resume/shell buttons", func() bool {
		return tt.HasText("Shell · myagent") && tt.HasText("恢复 myagent 会话") && tt.HasText("打开空 Shell")
	})

	// Clicking Resume runs the generic ResumeArgv with real PTY env vars.
	if err := tt.Click("恢复 myagent 会话"); err != nil {
		t.Fatalf("click 恢复 myagent 会话: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	var raw []byte
	for time.Now().Before(deadline) {
		raw, _ = os.ReadFile(outFile)
		if len(raw) > 0 && bytes.Count(raw, []byte{0}) >= 5 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	parts := strings.Split(string(bytes.TrimSuffix(raw, []byte{0})), "\x00")
	if len(parts) < 5 {
		t.Fatalf("resumed command did not write expected record: %q", parts)
	}
	wantDir, _ := filepath.EvalSymlinks(wsDir)
	gotDir, _ := filepath.EvalSymlinks(parts[0])
	if gotDir != wantDir || parts[1] != taskID || !strings.HasPrefix(parts[2], "pty_") || parts[3] != "--resume" || parts[4] != "sess-900" {
		t.Fatalf("unexpected resumed process context/argv: %q", parts)
	}

	// Clear binding via daemon API and verify live UI removes the resume action after disconnect.
	wb.DetachPTY()
	if err := cli.ClearTaskSessionBinding(ctx, taskID); err != nil {
		t.Fatalf("ClearTaskSessionBinding: %v", err)
	}
	waitUI(t, tt, "clearing session binding restores plain 打开终端", func() bool {
		return wb.uiSnap != nil && wb.uiSnap.SessionBinding == nil && !tt.HasText("恢复 myagent 会话") && tt.HasText("打开终端")
	})
}

func TestWorkbenchAutoSessionHooksRegisterOnceOnFirstShellOpen(t *testing.T) {
	fakeHome := t.TempDir()
	codexDir := filepath.Join(fakeHome, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeSwarx := filepath.Join(t.TempDir(), "swarx")
	if err := os.WriteFile(fakeSwarx, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	d := startTestDaemonServer(t)
	w := NewWorkbench(newDaemonClient(d.sockPath), "", "/bin/sh")
	defer w.DetachPTY()
	w.EnableAutoSessionHooks(fakeSwarx)
	w.autoHooksOpts = &sessionhook.Options{
		BinaryPath: fakeSwarx,
		HomeDir:    fakeHome,
		Getenv:     func(string) string { return "" },
		LookPath: func(name string) (string, error) {
			if name == "codex" {
				return "/opt/homebrew/bin/codex", nil
			}
			return "", os.ErrNotExist
		},
	}

	// Hook file must not exist until a terminal is actually opened.
	hooksPath := filepath.Join(codexDir, "hooks.json")
	if _, err := os.Stat(hooksPath); !os.IsNotExist(err) {
		t.Fatalf("hooks.json must not exist before first shell open")
	}

	if err := w.RefreshAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := w.StartAndAttachPTY(context.Background(), "task_csv"); err != nil {
		t.Fatalf("StartAndAttachPTY: %v", err)
	}
	raw, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatalf("expected hooks.json created lazily on first shell open: %v", err)
	}
	if !strings.Contains(string(raw), sessionhook.Marker) || !strings.Contains(string(raw), fakeSwarx) {
		t.Fatalf("unexpected auto-registered hook contents:\n%s", string(raw))
	}
}
