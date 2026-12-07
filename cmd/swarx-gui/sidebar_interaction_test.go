package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/ptyhost"
	"github.com/a1yamino/swarx/internal/testutil"
)

func TestPureAgentTabRailAttachmentAndDecoupledSwarmSwitcher(t *testing.T) {
	daemon := startTestDaemonServer(t)
	wsDir := t.TempDir()
	now := time.Now().UTC()

	hostedPTY, err := daemon.ptyMgr.Start(ptyhost.StartOptions{
		ID:          "tab_pure_pty",
		WorkspaceID: "ws_1",
		TabID:       "tab_pure",
		Command:     "/bin/sh",
		Env:         map[string]string{"PS1": "TAB$ ", "ENV": ""},
		Cols:        80,
		Rows:        24,
	})
	testutil.NoError(t, err, "start pure tab PTY")
	_ = hostedPTY

	daemon.mu.Lock()
	daemon.tasks = []protocol.Task{
		{
			ID:          "task_hist_1",
			WorkspaceID: "ws_1",
			Title:       "历史协作 Alpha",
			Goal:        "修复调度",
			LeadAgent:   protocol.AgentCodex,
			Status:      protocol.TaskCompleted,
			Round:       1,
			CreatedAt:   now,
			UpdatedAt:   now,
		},
		{
			ID:          "task_hist_2",
			WorkspaceID: "ws_1",
			Title:       "历史协作 Beta",
			Goal:        "补齐文档",
			LeadAgent:   protocol.AgentCodex,
			Status:      protocol.TaskActive,
			Round:       1,
			CreatedAt:   now,
			UpdatedAt:   now,
		},
	}
	daemon.snapshots["task_hist_1"] = protocol.TaskSnapshot{
		Task:      daemon.tasks[0],
		Workspace: protocol.Workspace{ID: "ws_1", RootPath: wsDir},
		SessionBinding: &protocol.SessionBinding{
			TaskID:            "task_hist_1",
			Provider:          protocol.AgentCodex,
			ExternalSessionID: "codex-alpha-session",
			Cwd:               wsDir,
			ResumeArgv:        []string{"codex", "resume", "codex-alpha-session"},
			UpdatedAt:         now,
		},
	}
	daemon.snapshots["task_hist_2"] = protocol.TaskSnapshot{
		Task:      daemon.tasks[1],
		Workspace: protocol.Workspace{ID: "ws_1", RootPath: wsDir},
	}
	daemon.boards["task_hist_1"] = []protocol.BoardPost{{ID: "b1", TaskID: "task_hist_1", Seq: 1, AuthorID: "lead", Kind: protocol.PostReply, Body: "Alpha 协作结论", CreatedAt: now}}
	daemon.boards["task_hist_2"] = []protocol.BoardPost{{ID: "b2", TaskID: "task_hist_2", Seq: 1, AuthorID: "lead", Kind: protocol.PostReply, Body: "Beta 协作进行中", CreatedAt: now}}
	daemon.agentTabs = []protocol.AgentTab{
		{
			ID:           "tab_pure",
			WorkspaceID:  "ws_1",
			Title:        "Codex Main",
			Provider:     protocol.AgentCodex,
			Cwd:          wsDir,
			PTYSessionID: "tab_pure_pty",
			CreatedAt:    now,
			UpdatedAt:    now,
		},
	}
	daemon.mu.Unlock()

	wb := loadWorkbenchFixture(t, daemon, wsDir, "/bin/sh")
	wb.selectTab("tab_pure")

	tt := ui.NewTester(wb.View, 1380, 820)
	waitUI(t, tt, "pure AgentTab attached to PTY with collapsed inspector", func() bool {
		return wb.uiActiveTabID == "tab_pure" &&
			wb.uiTaskID == "" &&
			wb.uiTerm != nil &&
			strings.Contains(wb.uiTerm.Text(), "TAB$") &&
			!wb.shouldShowInspector() &&
			tt.HasText("Codex Main")
	})
	origSession := wb.uiSessionID

	// Unbound terminals do not expose unrelated project tasks in the sidebar or top bar.
	if tt.HasText("历史协作 Alpha") || tt.HasText("历史协作 Beta") {
		t.Fatalf("external tasks must not appear in the left sidebar: %q", tt.Texts())
	}
	if _, hasCollab := tt.Access("协作"); hasCollab {
		t.Fatal("unbound terminal must not expose collaboration toggle")
	}

	// Once the foreground agent session matches task_hist_1, the right sidebar can expand to view it while keeping the PTY live.
	daemon.mu.Lock()
	daemon.agentTabs[0].ExternalSessionID = "codex-alpha-session"
	daemon.mu.Unlock()
	refreshWorkbenchUI(t, context.Background(), wb)
	waitUI(t, tt, "session-linked terminal resolves task_hist_1", func() bool {
		_, hasCollab := tt.Access("协作")
		return wb.uiTaskID == "task_hist_1" && wb.uiActiveTabID == "tab_pure" && wb.uiSessionID == origSession && hasCollab
	})
	clickUI(t, tt, "协作")
	waitUI(t, tt, "inspector displays Alpha while active tab and PTY stay unchanged", func() bool {
		return wb.shouldShowInspector() &&
			tt.HasText("Alpha 协作结论") &&
			wb.uiTaskID == "task_hist_1" &&
			wb.uiActiveTabID == "tab_pure" &&
			wb.uiSessionID == origSession &&
			wb.uiTerm != nil
	})
}

func TestCreatingConversationFromStandaloneTabKeepsExactSelection(t *testing.T) {
	cli := startLeadTestDaemon(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	workspace := t.TempDir()
	makeTab := func(title, taskID string) (protocol.AgentTab, string) {
		t.Helper()
		tab, err := cli.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{
			WorkspacePath: workspace, Cwd: workspace, Title: title, Provider: "shell", ActiveTaskID: taskID,
		})
		testutil.NoError(t, err)
		pty, err := cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{
			WorkspacePath: workspace, Cwd: workspace, TabID: tab.ID, TaskID: taskID, Command: "/bin/cat",
		})
		testutil.NoError(t, err)
		return *tab, pty.Session.ID
	}
	standalone, standalonePTY := makeTab("普通终端", "")
	wb := loadTestWorkbench(t, ctx, cli, workspace, "/bin/sh")
	startTestWorkbenchEvents(t, ctx, wb)
	view := ui.NewTester(wb.View, 1380, 800)
	waitUI(t, view, "the standalone tab is selected and attached", func() bool {
		return wb.uiActiveTabID == standalone.ID && wb.uiTaskID == "" && wb.uiSessionID == standalonePTY
	})
	wb.openConversationComposer("")
	waitUI(t, view, "the conversation form is ready", func() bool {
		return wb.page == pageNewTask && view.HasText("开始对话")
	})
	testutil.NoError(t, view.Click("开始对话"))
	waitUI(t, view, "the newly created conversation owns the selection and terminal", func() bool {
		return wb.page == pageWorkbench && wb.uiTaskID != "" && wb.uiActiveTabID != standalone.ID &&
			wb.uiSessionID != "" && wb.uiSessionID != standalonePTY
	})
	taskID, conversationPTY := wb.uiTaskID, wb.uiSessionID
	active, err := cli.ListPTYSessions(ctx, client.ListPTYFilter{TaskID: taskID})
	if err != nil || len(active.Sessions) != 1 || active.Sessions[0].ID != conversationPTY {
		t.Fatalf("expected one PTY for the conversation, got %+v, %v", active, err)
	}
	conversationTabID := active.Sessions[0].TabID
	if conversationTabID == "" {
		t.Fatalf("new conversation PTY %q has no stable tab", conversationPTY)
	}
	waitUI(t, view, "the tab event adopts the already attached conversation terminal", func() bool {
		return wb.uiActiveTabID == conversationTabID && wb.uiTaskID == taskID && wb.uiSessionID == conversationPTY
	})
	neighbor, neighborPTY := makeTab("同任务的另一个终端", taskID)
	waitUI(t, view, "the neighbor's events do not replace the selected terminal", func() bool {
		return view.HasText(neighbor.Title) && wb.uiActiveTabID == conversationTabID && wb.uiSessionID == conversationPTY
	})
	testutil.NoError(t, view.Click(neighbor.Title))
	waitUI(t, view, "clicking the neighbor selects its exact instance", func() bool {
		return wb.uiActiveTabID == neighbor.ID && wb.uiTaskID == taskID && wb.uiSessionID == neighborPTY
	})
	wb.selectTask(taskID)
	refreshWorkbenchUI(t, ctx, wb)
	view.Frame()
	if wb.uiActiveTabID != neighbor.ID || wb.uiSessionID != neighborPTY {
		t.Fatalf("refresh replaced selected tab or instance: %q %q", wb.uiActiveTabID, wb.uiSessionID)
	}
	if _, err := cli.EndAgentTab(ctx, neighbor.ID); err != nil {
		t.Fatal(err)
	}
	waitUI(t, view, "an ended tab does not attach to an active neighbor on the same task", func() bool {
		return wb.uiActiveTabID == neighbor.ID && wb.uiSessionID == "" && wb.uiTerm == nil
	})
	refreshWorkbenchUI(t, ctx, wb)
	view.Frame()
	if wb.uiActiveTabID != neighbor.ID || wb.uiTerm != nil {
		t.Fatalf("refresh rebound the ended tab to a live PTY: %q %q", wb.uiActiveTabID, wb.uiSessionID)
	}
	remaining, err := cli.ListPTYSessions(ctx, client.ListPTYFilter{TaskID: taskID})
	testutil.NoError(t, err)
	for _, session := range remaining.Sessions {
		if session.Status == protocol.PTYRunning && session.ID != conversationPTY {
			t.Fatalf("selection or refresh started a new instance: %+v", remaining.Sessions)
		}
	}
}

func TestWorktreeProjectRailActions(t *testing.T) {
	ctx := context.Background()
	state := testutil.ShortTempDir(t, "swarx-rail-")
	dirs, err := filepath.EvalSymlinks(t.TempDir())
	testutil.NoError(t, err)
	mainPath := filepath.Join(dirs, "canonical-project")
	worktreePath := filepath.Join(dirs, "first-linked-checkout")
	secondPath := filepath.Join(dirs, "second-linked-checkout")
	historyPath := filepath.Join(dirs, "history-linked-checkout")
	otherPath := filepath.Join(dirs, "unrelated-project")
	for _, path := range []string{mainPath, otherPath} {
		testutil.NoError(t, os.Mkdir(path, 0o755))
	}
	initTestGitWorktrees(t, mainPath, nil, worktreePath, secondPath, historyPath)

	cli := startStoredWorkbenchDaemon(t, ctx, state, func(string) (string, error) { return "", exec.ErrNotFound })

	createTask := func(path, title string) protocol.Task {
		t.Helper()
		resp, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: path, Title: title, LeadAgent: "shell"})
		testutil.NoError(t, err)
		return resp.Task
	}
	other := createTask(otherPath, "Unrelated shell task")
	linked := createTask(worktreePath, "Linked shell task")
	archived := createTask(secondPath, "Archived linked task")
	testutil.NoError(t, cli.SetTaskArchived(ctx, archived.ID, true))
	_, err = cli.BindTaskSession(ctx, archived.ID, protocol.BindSessionRequest{
		Provider:          "shell",
		ExternalSessionID: "archived-sess-1",
		Cwd:               secondPath,
		ResumeArgv:        []string{"/bin/sh"},
	})
	testutil.NoError(t, err)
	tab, err := cli.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{
		WorkspacePath: secondPath, Cwd: secondPath, Title: "Linked session tab", Provider: "shell", ResumeArgv: []string{"/bin/sh"},
	})
	testutil.NoError(t, err)
	listed, err := cli.ListTasks(ctx, client.ListTasksFilter{IncludeWorkspaces: true})
	testutil.NoError(t, err)
	for _, ws := range listed.Workspaces {
		if ws.RootPath == mainPath {
			t.Fatalf("fixture registered a workspace at the main checkout: %+v", ws)
		}
	}

	wb := newTestWorkbench(t, cli, otherPath, "/bin/sh")
	wb.nativeHistLoaded = true
	wb.nativeHistAt = time.Now()
	wb.nativeHistory = []nativeSessionEntry{{
		Source: "shell", SessionID: "linked-history", Title: "Historical worktree tab", WorkspacePath: historyPath, ResumeArgv: []string{"/bin/sh"},
	}}
	refreshWorkbenchUI(t, ctx, wb)
	tester := ui.NewTester(wb.View, 1380, 800)
	visible := func(label string) bool {
		_, ok := tester.AccessByRole(ui.RoleButton, label)
		return ok
	}
	waitUI(t, tester, "only workbench terminal tabs appear in left rail (not external tasks)", func() bool {
		return visible(tab.Title) && !visible(linked.Title) && !visible(other.Title) && !visible(archived.Title) &&
			tester.HasText("Idle") && !tester.HasText("折叠项目")
	})

	checkTerminalDir := func(want string) {
		t.Helper()
		waitUI(t, tester, "attached terminal", func() bool { return wb.uiSessionID != "" && wb.uiTerm != nil })
		session, err := cli.GetPTYSession(ctx, wb.uiSessionID)
		testutil.NoError(t, err)
		if session.Cwd != want {
			t.Fatalf("terminal started in %q, want %q", session.Cwd, want)
		}
		testutil.NoError(t, cli.DeletePTYSession(ctx, session.ID))
	}

	// Cmd+K finds the historical task and opens a new terminal resuming its recorded session.
	tester.Key(ui.Cmd, ui.KeyK)
	waitUI(t, tester, "command palette lists historical task", func() bool { return wb.cmdPalette.open && tester.HasText(archived.Title) })
	clickUI(t, tester, "执行 "+archived.Title)
	waitUI(t, tester, "historical task opened a terminal and linked its task data", func() bool {
		return wb.uiTaskID == archived.ID && wb.uiActiveTabID != "" && wb.uiActiveTabID != tab.ID && visible(archived.Title)
	})
	archivedTabID := wb.uiActiveTabID
	checkTerminalDir(secondPath)

	// Selecting the same historical task again in Cmd+K switches straight to the existing terminal without creating a duplicate.
	clickUI(t, tester, tab.Title)
	waitUI(t, tester, "switched away to tab", func() bool { return wb.uiActiveTabID == tab.ID })
	tester.Key(ui.Cmd, ui.KeyK)
	waitUI(t, tester, "palette shows already-open badge", func() bool { return wb.cmdPalette.open && tester.HasText("已打开") })
	clickUI(t, tester, "执行 "+archived.Title)
	waitUI(t, tester, "switched directly to existing terminal", func() bool { return wb.uiActiveTabID == archivedTabID })

	tester.Key(ui.Cmd, ui.KeyK)
	clickUI(t, tester, "执行 Historical worktree tab")
	waitUI(t, tester, "history creates a tab in a previously unregistered checkout", func() bool {
		return visible("Historical worktree tab") && wb.uiActiveTabID != "" && wb.uiActiveTabID != tab.ID && wb.uiActiveTabID != archivedTabID
	})
	checkTerminalDir(historyPath)

	for _, path := range []string{mainPath, worktreePath, secondPath, historyPath, otherPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("checkout %q after workbench operations: %v", path, err)
		}
	}
}
