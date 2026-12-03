package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/daemon"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/sessionhook"
	"github.com/a1yamino/swarx/internal/swarm"
)

// disabledWorkerRuntime prevents background ACP catalog warm-up probes from
// executing test PATH binaries (such as fake `agy`) during foreground PTY tests.
type disabledWorkerRuntime struct{}

func (disabledWorkerRuntime) OpenSession(_ context.Context, cfg swarm.SessionConfig) (swarm.WorkerSession, error) {
	return nil, protocol.Errorf(protocol.ErrDriverUnavailable, "worker runtime disabled in terminal test (%s)", cfg.Profile.Agent)
}

func startLeadTestDaemon(t *testing.T) *client.Client {
	t.Helper()
	stateDir, err := os.MkdirTemp("/tmp", "swarx-gui-lead-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	sock := filepath.Join(stateDir, "d.sock")
	srv, err := daemon.NewServer(daemon.Config{
		SocketPath: sock, StateDir: stateDir, Runtime: disabledWorkerRuntime{}, DisableGlobalConfig: true, MonitorInterval: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	cli := newDaemonClient(sock)
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

func TestExplicitHostedLeadQueriesCurrentTaskPolicy(t *testing.T) {
	cli := startLeadTestDaemon(t)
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
	w := NewWorkbench(cli, "", "")
	defer w.DetachPTY()
	ctx := context.Background()
	tt := ui.NewTester(w.View, 1380, 800)
	workspace := t.TempDir()
	for _, tc := range []struct {
		agent string
		mode  protocol.ApprovalMode
	}{{protocol.AgentAntigravity, protocol.ApprovalManual}, {protocol.AgentCodex, protocol.ApprovalAlwaysAllow}} {
		t.Run(tc.agent, func(t *testing.T) {
			const goal = "读取现有进度并检查导出"
			created, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
				WorkspacePath: workspace, Title: tc.agent, Goal: goal, LeadAgent: tc.agent,
				LeadApprovalMode: tc.mode, AllowLeadMerge: tc.mode == protocol.ApprovalAlwaysAllow,
			})
			if err != nil {
				t.Fatal(err)
			}
			taskID := created.Task.ID
			w.selectTask(taskID)
			if err := w.RefreshTask(ctx, taskID); err != nil {
				t.Fatal(err)
			}
			waitUI(t, tt, "the explicit lead launch is available", func() bool {
				return w.uiTaskID == taskID && tt.HasText("启动自动接续")
			})
			if err := tt.Click("启动自动接续"); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(workspace, taskID+".call")
			deadline := time.Now().Add(10 * time.Second)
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
			wantDir, err := filepath.EvalSymlinks(workspace)
			if err != nil {
				t.Fatal(err)
			}
			gotDir, err := filepath.EvalSymlinks(record[0])
			if err != nil || len(record) < 4 || gotDir != wantDir || record[1] != taskID || record[2] != cli.SocketPath() {
				t.Fatalf("wrong project, task or socket in new lead: %q (notice=%q)", record, w.uiNotice)
			}
			args := record[3:]
			wantPrefix := "$swarx "
			if tc.agent == protocol.AgentAntigravity {
				wantPrefix = "/swarx "
				if len(args) != 2 || args[0] != "--prompt-interactive" {
					t.Fatalf("Antigravity requires an interactive first prompt, got %q", args)
				}
				args = args[1:]
			}
			if len(args) != 1 || !strings.HasPrefix(args[0], wantPrefix) ||
				!strings.Contains(args[0], "swarx --json status --task "+taskID) ||
				!strings.Contains(args[0], "lead_approval_mode") || !strings.Contains(args[0], "allow_lead_merge") ||
				strings.Contains(args[0], goal) || strings.Contains(args[0], string(tc.mode)) ||
				strings.Contains(args[0], "已授权") || strings.Contains(args[0], "未授权") {
				t.Fatalf("the running lead should explicitly invoke swarx with live-query instructions without goal or policy snapshots: %q", args)
			}
			waitUI(t, tt, "explicitly started lead is attached", func() bool {
				return w.uiTerm != nil && w.uiTaskID == taskID && w.uiSnap.Task.LeadOwner == "pty:"+w.uiSessionID
			})
			for _, mode := range []protocol.ApprovalMode{protocol.ApprovalAlwaysAllow, protocol.ApprovalManual} {
				allowMerge := mode == protocol.ApprovalAlwaysAllow
				if _, err := cli.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{Mode: mode, UpdatedBy: protocol.MemberUser}); err != nil {
					t.Fatal(err)
				}
				if _, err := cli.SetLeadMergeAuthorization(ctx, taskID, allowMerge); err != nil {
					t.Fatal(err)
				}
				live, err := cli.GetTask(ctx, taskID)
				if err != nil || live.Task.LeadApprovalMode != mode || live.Task.AllowLeadMerge != allowMerge {
					t.Fatalf("status should return live policy %s/%t: %+v, %v", mode, allowMerge, live, err)
				}
			}
		})
	}
}

func TestOrdinaryTerminalDoesNotTakeOverExternalLead(t *testing.T) {
	ctx := context.Background()
	cli := startLeadTestDaemon(t)

	binDir := t.TempDir()
	t.Setenv("PATH", binDir+":/bin:/usr/bin")
	t.Setenv("SHELL", "/bin/sh")
	if err := os.WriteFile(filepath.Join(binDir, "agy"), []byte("#!/bin/sh\nprintf '%s\\n' \"$SWARX_PTY_SESSION_ID\" > lead-started\nexec /bin/cat\n"), 0755); err != nil {
		t.Fatal(err)
	}
	const owner = "external:desktop-test"
	external := client.New(client.Options{SocketPath: cli.SocketPath(), DisableAutoStart: true, LeadSource: owner})
	defer external.Close()
	workspace := t.TempDir()
	created, err := external.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: workspace, Title: "从外部运行的任务", Goal: "继续处理导出", LeadAgent: protocol.AgentAntigravity,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := created.Task.ID
	if created.Task.LeadOwner != owner {
		t.Fatalf("expected external create to own the task, got %q", created.Task.LeadOwner)
	}
	w := NewWorkbench(cli, workspace, "")
	defer w.DetachPTY()
	if err := w.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(w.View, 1380, 800)
	click := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatalf("click %q: %v", label, err)
		}
	}
	sessions := func(want int) []protocol.PTYSession {
		t.Helper()
		got, err := cli.ListPTYSessions(ctx, client.ListPTYFilter{TaskID: taskID})
		if err != nil || len(got.Sessions) != want {
			t.Fatalf("expected %d PTY sessions, got %+v: %v", want, got, err)
		}
		return got.Sessions
	}
	if err := w.EnsurePTYAttached(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	sessions(0)
	click("打开终端")
	waitUI(t, tt, "ordinary shell opens", func() bool { return w.uiTerm != nil })
	shell := sessions(1)[0]
	if !strings.HasPrefix(shell.Command, "/bin/sh") || shell.ID != w.uiSessionID {
		t.Fatalf("ordinary open must use an attached shell, got %+v", shell)
	}
	if live, err := cli.GetTask(ctx, taskID); err != nil || live.Task.LeadOwner != owner {
		t.Fatalf("opening a shell must preserve external ownership: %+v, %v", live, err)
	}
	click("终端操作")
	click("接管并自动接续")
	waitUI(t, tt, "takeover requires confirmation", func() bool { return tt.HasText("接管任务负责人？") })
	sessions(1)
	click("取消")
	sessions(1)

	click("终端操作")
	click("接管并自动接续")
	confirmed := owner
	competing, err := cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{
		TaskID: taskID, WorkspacePath: workspace, Command: "/bin/cat", ExpectedLeadOwner: &confirmed,
	})
	if err != nil {
		t.Fatal(err)
	}
	click("接管并自动接续")
	waitUI(t, tt, "a takeover confirmation for the old owner is rejected", func() bool {
		return tt.HasText("接管并自动接续失败") && w.uiSnap.Task.LeadOwner == "pty:"+competing.Session.ID
	})
	sessions(2)
	if _, err := os.Stat(filepath.Join(workspace, "lead-started")); !os.IsNotExist(err) {
		t.Fatalf("neither ordinary open nor stale takeover may start the configured lead: %v", err)
	}

	resume := filepath.Join(binDir, "resume-fixture")
	if err := os.WriteFile(resume, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > restored-argv\nexec /bin/cat\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.BindTaskSession(ctx, taskID, protocol.BindSessionRequest{
		Provider: "fixture", PTYSessionID: competing.Session.ID, ExternalSessionID: "original",
		Cwd: workspace, ResumeArgv: []string{resume, "--resume", "original"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := cli.DeletePTYSession(ctx, competing.Session.ID); err != nil {
		t.Fatal(err)
	}
	if err := w.RefreshTask(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	if err := w.EnsurePTYAttached(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	sessions(1)
	click("终端操作")
	click("恢复并接管")
	waitUI(t, tt, "restoring dispatch control requires confirmation", func() bool { return tt.HasText("接管任务负责人？") })
	sessions(1)
	click("恢复并接管")
	var argv []byte
	waitUI(t, tt, "the restored conversation is attached and owns the task", func() bool {
		argv, _ = os.ReadFile(filepath.Join(workspace, "restored-argv"))
		return len(argv) > 0 && w.uiTerm != nil && w.uiSessionID != shell.ID &&
			w.uiSessionID != competing.Session.ID && w.uiSnap.Task.LeadOwner == "pty:"+w.uiSessionID
	})
	if string(argv) != "--resume\noriginal\n" {
		t.Fatalf("takeover should restore the original conversation without injecting a prompt: %q", argv)
	}
	cold := NewWorkbench(cli, workspace, "")
	defer cold.DetachPTY()
	if err := cold.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	coldUI := ui.NewTester(cold.View, 1380, 800)
	waitUI(t, coldUI, "another window attaches the running lead instead of launching a new one", func() bool {
		return cold.uiTerm != nil && cold.uiSessionID == w.uiSessionID
	})
	sessions(2)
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
	}, startLeadTerminal)
	if err != nil {
		t.Fatalf("custom with goal leadTerminalRequest failed: %v", err)
	}
	if customGoalReq.Command != customBin || len(customGoalReq.Args) != 2 ||
		customGoalReq.Args[0] != "--fast" || !strings.Contains(customGoalReq.Args[1], "swarx --json status --task t_custom_goal") ||
		strings.HasPrefix(customGoalReq.Args[1], "/swarx ") || strings.HasPrefix(customGoalReq.Args[1], "$swarx ") {
		t.Fatalf("unexpected custom goal request: cmd=%q args=%q", customGoalReq.Command, customGoalReq.Args)
	}

	claudeBin := filepath.Join(binDir, "claude")
	if err := os.WriteFile(claudeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	claudeGoalReq, err := w.leadTerminalRequest(protocol.TaskSnapshot{
		Task:      protocol.Task{ID: "t_claude_goal", LeadAgent: "claude --model sonnet", Goal: "Inspect bug"},
		Workspace: protocol.Workspace{RootPath: wsDir},
	}, startLeadTerminal)
	if err != nil {
		t.Fatalf("claude leadTerminalRequest failed: %v", err)
	}
	if claudeGoalReq.Command != claudeBin || len(claudeGoalReq.Args) != 3 ||
		claudeGoalReq.Args[0] != "--model" || claudeGoalReq.Args[1] != "sonnet" ||
		!strings.HasPrefix(claudeGoalReq.Args[2], "/swarx ") ||
		!strings.Contains(claudeGoalReq.Args[2], "swarx --json status --task t_claude_goal") {
		t.Fatalf("unexpected claude goal request: cmd=%q args=%q", claudeGoalReq.Command, claudeGoalReq.Args)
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

func TestExitedTerminalTabRequiresExplicitNativeResume(t *testing.T) {
	cli := startLeadTestDaemon(t)
	ctx := context.Background()
	workspace := t.TempDir()
	marker := filepath.Join(workspace, "resumed")
	resume := []string{"/bin/sh", "-c", `printf resumed > resumed; exec /bin/cat`}
	created, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: workspace, Title: "绑定对话", LeadAgent: "shell",
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := created.Task.ID
	if _, err := cli.BindTaskSession(ctx, taskID, protocol.BindSessionRequest{
		Provider: "myagent", ExternalSessionID: "old-native-session", Cwd: workspace, ResumeArgv: resume,
	}); err != nil {
		t.Fatal(err)
	}
	tab, err := cli.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{
		WorkspacePath: workspace, Cwd: workspace, Title: "保留的终端", Provider: "shell", ActiveTaskID: taskID,
	})
	if err != nil {
		t.Fatal(err)
	}
	last, err := cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{
		WorkspacePath: workspace, Cwd: workspace, TabID: tab.ID, TaskID: taskID,
		Command: "/bin/sh", Args: []string{"-c", "exit 7"},
	})
	if err != nil {
		t.Fatal(err)
	}
	limit := time.Now().Add(5 * time.Second)
	for {
		tab, err = cli.GetAgentTab(ctx, tab.ID)
		if err != nil {
			t.Fatal(err)
		}
		if tab.TerminalStatus == protocol.PTYExited && tab.ExitCode != nil && *tab.ExitCode == 7 {
			break
		}
		if time.Now().After(limit) {
			t.Fatalf("expected an exited tab with code 7, got %+v", tab)
		}
		time.Sleep(10 * time.Millisecond)
	}
	workbench := NewWorkbench(cli, workspace, "")
	defer workbench.DetachPTY()
	if err := workbench.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	view := ui.NewTester(workbench.View, 1380, 800)
	waitUI(t, view, "finished tab shows its exit code and offers manual resume", func() bool {
		return view.HasText("终端已结束（退出码 7）") && view.HasText("恢复 myagent 会话")
	})
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("opening the ended tab replayed its native binding: %v", err)
	}
	if err := view.Click("恢复 myagent 会话"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, view, "explicit resume opens a new native PTY", func() bool {
		_, err := os.Stat(marker)
		return err == nil && workbench.uiSessionID != "" && workbench.uiSessionID != last.Session.ID
	})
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
		Runtime:             disabledWorkerRuntime{},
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
	create := func(title string) protocol.Task {
		t.Helper()
		created, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
			WorkspacePath: wsDir, Title: title, LeadAgent: "shell",
		})
		if err != nil {
			t.Fatalf("CreateTask: %v", err)
		}
		return created.Task
	}
	bind := func(taskID, externalID string) {
		t.Helper()
		if _, err := cli.BindTaskSession(ctx, taskID, protocol.BindSessionRequest{
			Provider: "myagent", ExternalSessionID: externalID, Cwd: wsDir,
			ResumeArgv: []string{"myagent", "--resume", externalID},
		}); err != nil {
			t.Fatalf("BindTaskSession: %v", err)
		}
	}
	unselected := create("未选中的会话")
	bind(unselected.ID, "sess-unselected")
	cancelled := create("已取消的会话")
	bind(cancelled.ID, "sess-cancelled")
	if _, err := cli.CancelTask(ctx, cancelled.ID, protocol.CancelTaskRequest{}); err != nil {
		t.Fatal(err)
	}
	task := create("Shell")
	taskID := task.ID

	wb := NewWorkbench(cli, wsDir, "")
	defer wb.DetachPTY()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		wb.RunEventLoop(streamCtx)
	}()

	tt := ui.NewTester(wb.View, 1380, 800)
	waitUI(t, tt, "unbound task offers a terminal without creating one", func() bool {
		return wb.uiSnap != nil && wb.uiTerm == nil && tt.HasText("打开终端")
	})
	assertHostedSessions := func(taskID, wantID string) {
		t.Helper()
		resp, err := cli.ListPTYSessions(ctx, client.ListPTYFilter{TaskID: taskID})
		if err != nil {
			t.Fatal(err)
		}
		if wantID == "" {
			if len(resp.Sessions) != 0 {
				t.Fatalf("unexpected hosted sessions: %+v", resp.Sessions)
			}
			return
		}
		if len(resp.Sessions) != 1 || resp.Sessions[0].ID != wantID || resp.Sessions[0].Status != protocol.PTYRunning {
			t.Fatalf("expected one running PTY %s, got %+v", wantID, resp.Sessions)
		}
	}
	if err := wb.EnsurePTYAttached(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	assertHostedSessions(taskID, "")
	assertHostedSessions(unselected.ID, "")
	assertHostedSessions(cancelled.ID, "")

	if err := tt.Click(cancelled.Title); err != nil {
		t.Fatal(err)
	}
	waitUI(t, tt, "cancelled task is selected", func() bool {
		return wb.uiSnap != nil && wb.uiTaskID == cancelled.ID && wb.uiSnap.Task.Status == protocol.TaskCancelled
	})
	if err := wb.EnsurePTYAttached(ctx, cancelled.ID); err != nil {
		t.Fatal(err)
	}
	assertHostedSessions(cancelled.ID, "")
	if wb.uiTerm != nil || tt.HasText("正在恢复终端") {
		t.Fatalf("cancelled task should stay detached: %q", tt.Texts())
	}
	if err := tt.Click(task.Title); err != nil {
		t.Fatal(err)
	}
	waitUI(t, tt, "unbound task is selected again", func() bool { return wb.uiTaskID == taskID && tt.HasText("打开终端") })
	assertLaunch := func(window *Workbench, tester *ui.Tester, externalID string) string {
		t.Helper()
		var parts []string
		waitUI(t, tester, "bound provider starts and attaches its native session", func() bool {
			raw, _ := os.ReadFile(outFile)
			parts = strings.Split(string(bytes.TrimSuffix(raw, []byte{0})), "\x00")
			return window.uiTerm != nil && len(parts) == 5 && parts[2] == window.uiSessionID && parts[4] == externalID && tester.HasText("Shell · myagent")
		})
		wantDir, _ := filepath.EvalSymlinks(wsDir)
		gotDir, _ := filepath.EvalSymlinks(parts[0])
		if gotDir != wantDir || parts[1] != taskID || parts[2] != window.uiSessionID || parts[3] != "--resume" {
			t.Fatalf("unexpected resumed process context/argv: %q", parts)
		}
		assertHostedSessions(taskID, window.uiSessionID)
		return window.uiSessionID
	}
	// A binding published over SSE starts the actual recorded command in the open window.
	bind(taskID, "sess-900")
	firstID := assertLaunch(wb, tt, "sess-900")
	bind(taskID, "sess-901")
	waitUI(t, tt, "replacement binding is visible while the running PTY is reused", func() bool {
		return wb.uiSnap.SessionBinding != nil && wb.uiSnap.SessionBinding.ExternalSessionID == "sess-901" && wb.uiSessionID == firstID
	})
	if err := wb.EnsurePTYAttached(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	assertHostedSessions(taskID, firstID)

	tt.Key(ui.Ctrl, ui.KeyD)
	waitUI(t, tt, "the hosted process exit detaches the terminal", func() bool { return wb.uiTerm == nil })
	exited, err := cli.GetPTYSession(ctx, firstID)
	if err != nil || exited.Status != protocol.PTYExited {
		t.Fatalf("expected PTY %s to exit after foreground EOF: %+v, %v", firstID, exited, err)
	}
	if err := cli.DeletePTYSession(ctx, firstID); err != nil {
		t.Fatal(err)
	}
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := wb.EnsurePTYAttached(ctx, taskID); err != nil {
			t.Fatal(err)
		}
	}
	assertHostedSessions(taskID, "")
	assertHostedSessions(unselected.ID, "")
	assertHostedSessions(cancelled.ID, "")
	stopStream()
	<-streamDone

	// A fresh workbench preserves the ended tab and offers its native binding
	// explicitly, even with a different -cmd for new terminals.
	cold := NewWorkbench(cli, wsDir, "/usr/bin/false")
	defer cold.DetachPTY()
	if err := cold.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	coldUI := ui.NewTester(cold.View, 1380, 800)
	waitUI(t, coldUI, "the ended terminal remains detached", func() bool {
		return cold.uiTerm == nil && coldUI.HasText("恢复 myagent 会话")
	})
	assertHostedSessions(taskID, "")
	if err := coldUI.Click("恢复 myagent 会话"); err != nil {
		t.Fatal(err)
	}
	secondID := assertLaunch(cold, coldUI, "sess-901")
	if secondID == firstID {
		t.Fatalf("new workbench reused stopped PTY %q", secondID)
	}

	// Clearing the binding preserves the running PTY and removes the next auto-start.
	if err := cli.ClearTaskSessionBinding(ctx, taskID); err != nil {
		t.Fatalf("ClearTaskSessionBinding: %v", err)
	}
	if err := cold.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	assertHostedSessions(taskID, secondID)
	coldUI.Key(ui.Ctrl, ui.KeyD)
	waitUI(t, coldUI, "clearing session binding restores plain 打开终端", func() bool {
		return cold.uiSnap != nil && cold.uiSnap.SessionBinding == nil && cold.uiTerm == nil && coldUI.HasText("打开终端")
	})
	if err := cli.DeletePTYSession(ctx, secondID); err != nil {
		t.Fatal(err)
	}
	assertHostedSessions(taskID, "")
}

func TestAGYRecoveryUIOnCompletedTask(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	home := t.TempDir()
	t.Setenv("HOME", home)
	binDir := t.TempDir()
	t.Setenv("PATH", binDir+":/bin:/usr/bin")
	const conversationID = "abcde123-1234-4234-9234-123456789abc"
	agyDir := filepath.Join(home, ".gemini", "antigravity-cli")
	conversations := filepath.Join(agyDir, "conversations")
	transcriptDir := filepath.Join(agyDir, "brain", conversationID, ".system_generated", "logs")
	for _, dir := range []string{conversations, transcriptDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(conversations, conversationID+".pb"), []byte("legacy fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	transcript := []byte("{\"step_index\":0,\"type\":\"USER_INPUT\",\"source\":\"USER_EXPLICIT\"}\n")
	if err := os.WriteFile(filepath.Join(transcriptDir, "transcript.jsonl"), transcript, 0o600); err != nil {
		t.Fatal(err)
	}
	shadowDB := filepath.Join(conversations, conversationID+".db")
	db, err := sql.Open("sqlite", shadowDB)
	if err != nil {
		t.Fatal(err)
	}
	_, execErr := db.Exec("CREATE TABLE steps (id INTEGER PRIMARY KEY)")
	closeErr := db.Close()
	if execErr != nil || closeErr != nil {
		t.Fatalf("create empty AGY database: %v, close: %v", execErr, closeErr)
	}

	// The foreground stand-in waits for the test to observe checking, then logs
	// a redraw with the actual PTY process PID and requested conversation ID.
	const agentScript = `#!/bin/sh
[ "$1" = "--conversation" ] && [ "$3" = "--log-file" ] || exit 0
printf 'hosted AGY fixture ready\n'
[ -d "${4%/*}" ] || exec /bin/cat
printf 'I1125 10:00:00.000001 123 launcher.go:42] Starting language server process with pid %s\n' "$$" > "$4"
while [ ! -f release-redraw ]; do /bin/sleep 0.025; done
printf 'I1125 10:00:00.000002 123 redraw.go:42] Full redraw completed (RerenderAll) for conversation %s (epoch 1, items 17) in 2ms\n' "$2" >> "$4"
exec /bin/cat
`
	if err := os.WriteFile(filepath.Join(binDir, "agy"), []byte(agentScript), 0o755); err != nil {
		t.Fatal(err)
	}
	stateDir, err := os.MkdirTemp("/tmp", "swarx-gui-recovery-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	sock := filepath.Join(stateDir, "d.sock")
	srv, err := daemon.NewServer(daemon.Config{
		SocketPath: sock, StateDir: stateDir, Runtime: disabledWorkerRuntime{}, DisableGlobalConfig: true, MonitorInterval: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	cli := newDaemonClient(sock)
	wsDir := t.TempDir()
	bound, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: wsDir, Title: "已完成的恢复测试", LeadAgent: "shell",
	})
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(wsDir, "agy-resume.log")
	if _, err := cli.BindTaskSession(ctx, bound.Task.ID, protocol.BindSessionRequest{
		Provider: protocol.AgentAntigravity, Cwd: wsDir, ExternalSessionID: conversationID,
		ResumeArgv: []string{"agy", "--conversation", conversationID, "--log-file", logPath},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.CompleteTask(ctx, bound.Task.ID, protocol.CompleteTaskRequest{}); err != nil {
		t.Fatal(err)
	}
	other, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: wsDir, Title: "另一个普通会话", LeadAgent: "shell",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", "/bin/sh")
	wb := NewWorkbench(cli, wsDir, "")
	defer wb.DetachPTY()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		wb.RunEventLoop(streamCtx)
	}()
	tt := ui.NewTester(wb.View, 1380, 800)
	tt.Frame()
	click := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatalf("click %s: %v", label, err)
		}
	}
	if wb.uiTaskID != bound.Task.ID {
		click(bound.Task.Title)
	}
	const conflict = "请先备份该会话文件"
	waitUI(t, tt, "selecting a completed task attempts recovery and shows the actionable conflict", func() bool {
		return wb.uiSnap != nil && wb.uiSnap.Task.Status == protocol.TaskCompleted && tt.HasText(conflict) && tt.HasText("重试恢复")
	})
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("shadowed recovery must not spawn AGY, log stat: %v", err)
	}
	click(other.Task.Title)
	waitUI(t, tt, "ordinary task does not show the other task's conflict", func() bool {
		return wb.uiTaskID == other.Task.ID && tt.HasText("打开终端") && !tt.HasText(conflict) && !tt.HasText("重试恢复")
	})
	click("打开终端")
	waitUI(t, tt, "ordinary PTY opened", func() bool { return wb.uiTerm != nil && wb.uiSessionID != "" })
	ordinaryID := wb.uiSessionID
	click(bound.Task.Title)
	waitUI(t, tt, "shadow conflict remains visible on return", func() bool {
		return wb.uiTaskID == bound.Task.ID && tt.HasText(conflict) && tt.HasText("重试恢复")
	})

	if err := os.Rename(shadowDB, shadowDB+".fixture-backup"); err != nil {
		t.Fatal(err)
	}
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := wb.EnsurePTYAttached(ctx, bound.Task.ID); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText(conflict) || !tt.HasText("重试恢复") || wb.uiTerm != nil {
		t.Fatalf("refresh must keep the failure visible until explicit retry: %q", tt.Texts())
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("refresh must not spawn AGY before explicit retry, log stat: %v", err)
	}
	hasRecovery := func(state string, items int) bool {
		return slices.ContainsFunc(wb.uiSessions, func(session protocol.PTYSession) bool {
			return session.ID == wb.uiSessionID && session.Recovery != nil && session.Recovery.State == state && session.Recovery.Items == items
		})
	}
	noStatusBanner := func() bool {
		return !tt.HasText("正在核对 AGY 会话历史") && !tt.HasText("AGY 报告已渲染") && !tt.HasText("暂时无法确认 AGY")
	}
	click("重试恢复")
	waitUI(t, tt, "real resumed PTY attaches and checking has no status banner", func() bool {
		return wb.uiTerm != nil && strings.Contains(wb.uiTerm.Text(), "hosted AGY fixture ready") && hasRecovery("checking", 0) && noStatusBanner() && !tt.HasText(conflict)
	})
	restoredID := wb.uiSessionID
	if err := os.WriteFile(filepath.Join(wsDir, "release-redraw"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitUI(t, tt, "AGY redraw evidence reaches the open terminal via SSE without a banner", func() bool {
		return wb.uiSessionID == restoredID && hasRecovery("rendered", 17) && noStatusBanner()
	})
	click(other.Task.Title)
	waitUI(t, tt, "ordinary PTY has no AGY recovery notice", func() bool {
		return wb.uiTaskID == other.Task.ID && wb.uiTerm != nil && wb.uiSessionID == ordinaryID && noStatusBanner()
	})
	click(bound.Task.Title)
	waitUI(t, tt, "return shows the bound PTY and its own recovery state", func() bool {
		return wb.uiSessionID == restoredID && hasRecovery("rendered", 17) && noStatusBanner()
	})
	oldView := wb.uiTerm
	click("终端操作")
	click("重连终端")
	waitUI(t, tt, "reattaching the same PTY retains current metadata", func() bool {
		return wb.uiTerm != nil && wb.uiTerm != oldView && wb.uiSessionID == restoredID && hasRecovery("rendered", 17) && noStatusBanner()
	})
	snap, err := cli.GetTask(ctx, bound.Task.ID)
	if err != nil || snap.Task.Status != protocol.TaskCompleted {
		t.Fatalf("resuming a terminal must keep the task completed: %+v, %v", snap, err)
	}

	click(other.Task.Title)
	waitUI(t, tt, "ordinary task is selected before binding AGY", func() bool { return wb.uiSessionID == ordinaryID })
	tt.Type("exit")
	tt.Key(0, ui.KeyEnter)
	waitUI(t, tt, "ordinary terminal closed", func() bool { return wb.uiTaskID == other.Task.ID && wb.uiTerm == nil })
	exited, err := cli.GetPTYSession(ctx, ordinaryID)
	if err != nil || exited.Status != protocol.PTYExited {
		t.Fatalf("expected shell PTY %s to exit: %+v, %v", ordinaryID, exited, err)
	}
	if err := cli.DeletePTYSession(ctx, ordinaryID); err != nil {
		t.Fatal(err)
	}
	// The parent of this configured log is a file, so observation is unavailable
	// on startup. The foreground session itself can still render its prompt.
	unavailableLog := filepath.Join(wsDir, "release-redraw", "unavailable.log")
	const unconfirmedID = "fbcde123-1234-4234-9234-123456789abc"
	if _, err := cli.BindTaskSession(ctx, other.Task.ID, protocol.BindSessionRequest{
		Provider: protocol.AgentAntigravity, Cwd: wsDir, ExternalSessionID: unconfirmedID,
		ResumeArgv: []string{"agy", "--conversation", unconfirmedID, "--log-file", unavailableLog},
	}); err != nil {
		t.Fatal(err)
	}
	waitUI(t, tt, "the replacement native binding is available on the ended tab", func() bool {
		return wb.uiTaskID == other.Task.ID && wb.uiTerm == nil && tt.HasText("恢复 Antigravity 会话")
	})
	click("恢复 Antigravity 会话")
	waitUI(t, tt, "unconfirmed recovery retains its state without blocking the terminal or adding a warning", func() bool {
		return wb.uiTaskID == other.Task.ID && wb.uiSessionID != ordinaryID && wb.uiTerm != nil &&
			strings.Contains(wb.uiTerm.Text(), "hosted AGY fixture ready") && hasRecovery("unconfirmed", 0) && noStatusBanner()
	})
	click("终端操作")
	waitUI(t, tt, "unconfirmed recovery is readable on demand", func() bool {
		return tt.HasText("暂时无法确认 AGY 是否已显示会话历史")
	})
	tt.Key(0, ui.KeyEscape)
	waitUI(t, tt, "terminal menu closes without leaving a warning", noStatusBanner)

	// Exercise the renderer with the empty wire state without waiting for the
	// native observation timeout. The earlier checks use live daemon updates.
	stopStream()
	<-streamDone
	wb.ptyMu.Lock()
	wb.mu.Lock()
	for i := range wb.store.ptySessions {
		if wb.store.ptySessions[i].ID == wb.uiSessionID {
			wb.store.ptySessions[i].Recovery = &protocol.PTYRecovery{State: "empty", Items: 1}
			break
		}
	}
	wb.store.bump()
	wb.mu.Unlock()
	wb.ptyMu.Unlock()
	tt.Frame()
	if !tt.HasText("已发现旧会话历史") || !tt.HasText("当前终端可能是空对话") || wb.uiTerm == nil {
		t.Fatalf("empty recovery should warn above the live terminal: %q", tt.Texts())
	}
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

func TestShellTabTaskReconnectReusesExistingPTYWithoutDuplication(t *testing.T) {
	var createCalls int
	var attachPaths []string
	origTab := protocol.AgentTab{
		ID:           "tab_shell",
		WorkspaceID:  "ws_1",
		Title:        "Shell",
		Provider:     "shell",
		Cwd:          t.TempDir(),
		PTYSessionID: "pty_orig",
		ActiveTaskID: "task_shell",
	}
	sessions := []protocol.PTYSession{
		{
			ID:          "pty_dup",
			WorkspaceID: "ws_1",
			TabID:       "tab_shell",
			TaskID:      "task_shell",
			Command:     "/bin/zsh -l",
			Cwd:         origTab.Cwd,
			Status:      protocol.PTYRunning,
		},
		{
			ID:          "pty_orig",
			WorkspaceID: "ws_1",
			TabID:       "tab_shell",
			TaskID:      "", // Simulate un-synced task_id on older daemon.
			Command:     "/bin/zsh -l",
			Cwd:         origTab.Cwd,
			Status:      protocol.PTYRunning,
		},
	}
	sockDir, err := os.MkdirTemp("", "swarx-gui-sock-*")
	if err != nil {
		t.Fatalf("mkdtemp sock: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "m.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen mock unix: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == protocol.PathPTYSessions:
			createCalls++
			w.WriteHeader(http.StatusConflict)
		case r.Method == http.MethodGet && r.URL.Path == protocol.PathPTYSessions:
			_ = json.NewEncoder(w).Encode(protocol.ListPTYResponse{Sessions: sessions})
		case r.Method == http.MethodGet && r.URL.Path == protocol.PathAgentTabs:
			_ = json.NewEncoder(w).Encode(protocol.ListAgentTabsResponse{Tabs: []protocol.AgentTab{origTab}})
		case r.Method == http.MethodGet && r.URL.Path == protocol.PathTasks+"/task_shell":
			_ = json.NewEncoder(w).Encode(protocol.TaskSnapshot{
				Task: protocol.Task{
					ID:          "task_shell",
					WorkspaceID: "ws_1",
					Title:       "Shell Task",
					LeadOwner:   "pty:pty_orig",
					Status:      protocol.TaskActive,
				},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/attach"):
			attachPaths = append(attachPaths, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})

	wb := NewWorkbench(newDaemonClient(sock), origTab.Cwd, "/bin/sh")
	wb.mu.Lock()
	wb.store.activeTabID = origTab.ID
	wb.store.activeTaskID = origTab.ActiveTaskID
	wb.store.agentTabs = []protocol.AgentTab{origTab}
	wb.store.snapshots["task_shell"] = protocol.TaskSnapshot{
		Task: protocol.Task{
			ID:          "task_shell",
			WorkspaceID: "ws_1",
			Title:       "Shell Task",
			LeadOwner:   "pty:pty_orig",
			Status:      protocol.TaskActive,
		},
	}
	wb.mu.Unlock()

	// Neither EnsurePTYAttached, EnsureTabPTYAttached, nor startTabPTY(nil) may create a second PTY,
	// and all three must target the original PTY rather than pty_dup.
	_ = wb.EnsurePTYAttached(context.Background(), "task_shell")
	_ = wb.EnsureTabPTYAttached(context.Background(), "tab_shell")
	_, _ = wb.startTabPTY(context.Background(), origTab, nil)
	if createCalls != 0 {
		t.Fatalf("expected 0 CreatePTYSession calls when live tab/owner PTY exists, got %d", createCalls)
	}
	wantAttach := protocol.PathPTYSessions + "/pty_orig/attach"
	if len(attachPaths) != 3 {
		t.Fatalf("expected 3 attach attempts to %q, got %v", wantAttach, attachPaths)
	}
	for _, p := range attachPaths {
		if p != wantAttach {
			t.Fatalf("expected attach to %q (never pty_dup), got %v", wantAttach, attachPaths)
		}
	}
}
