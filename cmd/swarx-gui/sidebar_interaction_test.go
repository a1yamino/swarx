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
	"github.com/a1yamino/swarx/internal/daemon"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/ptyhost"
	"github.com/a1yamino/swarx/internal/store"
	"github.com/a1yamino/swarx/internal/swarm"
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
	if err != nil {
		t.Fatalf("start pure tab PTY: %v", err)
	}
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

	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, wsDir, "/bin/sh")
	defer wb.DetachPTY()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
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

	// Expanding the right Swarm inspector on an unbound tab displays the project switcher.
	if err := tt.Click("展开侧栏"); err != nil {
		t.Fatalf("click 展开侧栏: %v", err)
	}
	waitUI(t, tt, "decoupled swarm switcher rendered", func() bool {
		return wb.shouldShowInspector() && tt.HasText("项目协作切换") && tt.HasText("历史协作 Beta")
	})

	// Switch inspector to Alpha while keeping the pure AgentTab PTY uninterrupted.
	if err := tt.Click("查看协作 历史协作 Alpha"); err != nil {
		t.Fatalf("click Alpha switcher pill: %v", err)
	}
	waitUI(t, tt, "inspector displays Alpha while active tab and PTY stay unchanged", func() bool {
		return wb.uiTaskID == "task_hist_1" &&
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
		if err != nil {
			t.Fatal(err)
		}
		pty, err := cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{
			WorkspacePath: workspace, Cwd: workspace, TabID: tab.ID, TaskID: taskID, Command: "/bin/cat",
		})
		if err != nil {
			t.Fatal(err)
		}
		return *tab, pty.Session.ID
	}
	standalone, standalonePTY := makeTab("普通终端", "")
	wb := NewWorkbench(cli, workspace, "/bin/sh")
	defer wb.DetachPTY()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		wb.RunEventLoop(ctx)
	}()
	defer func() {
		cancel()
		<-streamDone
	}()
	view := ui.NewTester(wb.View, 1380, 800)
	waitUI(t, view, "the standalone tab is selected and attached", func() bool {
		return wb.uiActiveTabID == standalone.ID && wb.uiTaskID == "" && wb.uiSessionID == standalonePTY
	})
	if err := view.Click("新对话"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, view, "the conversation form is ready", func() bool {
		return wb.page == pageNewTask && view.HasText("开始对话")
	})
	if err := view.Click("开始对话"); err != nil {
		t.Fatal(err)
	}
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
	if err := view.Click(neighbor.Title); err != nil {
		t.Fatal(err)
	}
	waitUI(t, view, "clicking the neighbor selects its exact instance", func() bool {
		return wb.uiActiveTabID == neighbor.ID && wb.uiTaskID == taskID && wb.uiSessionID == neighborPTY
	})
	wb.selectTask(taskID)
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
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
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if wb.uiActiveTabID != neighbor.ID || wb.uiTerm != nil {
		t.Fatalf("refresh rebound the ended tab to a live PTY: %q %q", wb.uiActiveTabID, wb.uiSessionID)
	}
	remaining, err := cli.ListPTYSessions(ctx, client.ListPTYFilter{TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range remaining.Sessions {
		if session.Status == protocol.PTYRunning && session.ID != conversationPTY {
			t.Fatalf("selection or refresh started a new instance: %+v", remaining.Sessions)
		}
	}
}

func TestWorktreeProjectRailActions(t *testing.T) {
	ctx := context.Background()
	state, err := os.MkdirTemp("/tmp", "swarx-rail-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	dirs, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mainPath := filepath.Join(dirs, "canonical-project")
	worktreePath := filepath.Join(dirs, "first-linked-checkout")
	secondPath := filepath.Join(dirs, "second-linked-checkout")
	historyPath := filepath.Join(dirs, "history-linked-checkout")
	otherPath := filepath.Join(dirs, "unrelated-project")
	for _, path := range []string{mainPath, otherPath} {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = mainPath
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	git("init", "--quiet")
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "--quiet", "--allow-empty", "-m", "initial")
	git("worktree", "add", "--quiet", "--detach", worktreePath)
	git("worktree", "add", "--quiet", "--detach", secondPath)
	git("worktree", "add", "--quiet", "--detach", historyPath)

	st, err := store.Open(ctx, filepath.Join(state, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	coord, err := swarm.New(swarm.Config{
		Store: st, MonitorInterval: -1, DisableGlobalConfig: true,
		LookPath: func(string) (string, error) { return "", exec.ErrNotFound },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coord.Close() })
	srv, err := daemon.NewServer(daemon.Config{SocketPath: filepath.Join(state, "d.sock"), StateDir: state, Coordinator: coord})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(ctx) })
	cli := newDaemonClient(srv.SocketPath())
	createTask := func(path, title string) protocol.Task {
		t.Helper()
		resp, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: path, Title: title, LeadAgent: "shell"})
		if err != nil {
			t.Fatal(err)
		}
		return resp.Task
	}
	other := createTask(otherPath, "Unrelated shell task")
	linked := createTask(worktreePath, "Linked shell task")
	archived := createTask(secondPath, "Archived linked task")
	if err := cli.SetTaskArchived(ctx, archived.ID, true); err != nil {
		t.Fatal(err)
	}
	tab, err := cli.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{
		WorkspacePath: secondPath, Cwd: secondPath, Title: "Linked session tab", Provider: "shell", ResumeArgv: []string{"/bin/sh"},
	})
	if err != nil {
		t.Fatal(err)
	}
	listed, err := cli.ListTasks(ctx, client.ListTasksFilter{IncludeWorkspaces: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, ws := range listed.Workspaces {
		if ws.RootPath == mainPath {
			t.Fatalf("fixture registered a workspace at the main checkout: %+v", ws)
		}
	}

	wb := NewWorkbench(cli, otherPath, "/bin/sh")
	t.Cleanup(wb.DetachPTY)
	wb.nativeHistLoaded = true
	wb.nativeHistAt = time.Now()
	wb.nativeHistory = []nativeSessionEntry{{
		Source: "shell", SessionID: "linked-history", Title: "Historical worktree tab", WorkspacePath: historyPath, ResumeArgv: []string{"/bin/sh"},
	}}
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tester := ui.NewTester(wb.View, 1380, 800)
	click := func(label string) {
		t.Helper()
		if err := tester.Click(label); err != nil {
			t.Fatalf("click %q: %v (visible %q)", label, err, tester.Texts())
		}
	}
	visible := func(label string) bool {
		_, ok := tester.AccessByRole(ui.RoleButton, label)
		return ok
	}
	waitUI(t, tester, "canonical project header with worktree rows", func() bool {
		return visible("折叠项目 "+mainPath) && visible(linked.Title) && visible(tab.Title) && visible(other.Title) &&
			!visible("折叠项目 "+worktreePath) && !visible("折叠项目 "+secondPath)
	})
	click("折叠项目 " + mainPath)
	waitUI(t, tester, "all linked rows hidden by the project header", func() bool {
		return visible("展开项目 "+mainPath) && !visible(linked.Title) && !visible(tab.Title) && visible(other.Title)
	})
	tester.Key(ui.Cmd, ui.Key1)
	waitUI(t, tester, "number shortcut skips the folded project", func() bool { return wb.uiTaskID == other.ID })
	tester.Key(ui.Cmd, ui.KeyK)
	click("执行 " + archived.Title)
	waitUI(t, tester, "command palette reveals the archived row in its project", func() bool {
		return wb.uiTaskID == archived.ID && visible("折叠项目 "+mainPath) && visible(archived.Title)
	})

	checkTerminalDir := func(want string) {
		t.Helper()
		waitUI(t, tester, "attached terminal", func() bool { return wb.uiSessionID != "" && wb.uiTerm != nil })
		session, err := cli.GetPTYSession(ctx, wb.uiSessionID)
		if err != nil {
			t.Fatal(err)
		}
		if session.Cwd != want {
			t.Fatalf("terminal started in %q, want %q", session.Cwd, want)
		}
		if err := cli.DeletePTYSession(ctx, session.ID); err != nil {
			t.Fatal(err)
		}
	}
	click(linked.Title)
	waitUI(t, tester, "worktree conversation selected", func() bool { return wb.uiTaskID == linked.ID })
	click("打开终端")
	checkTerminalDir(worktreePath)
	click(tab.Title)
	waitUI(t, tester, "worktree tab selected", func() bool { return wb.uiActiveTabID == tab.ID })
	click("恢复会话")
	checkTerminalDir(secondPath)
	tester.Key(ui.Cmd, ui.KeyK)
	click("执行 Historical worktree tab")
	waitUI(t, tester, "history creates a tab in a previously unregistered checkout", func() bool {
		return visible("Historical worktree tab") && wb.uiActiveTabID != "" && wb.uiActiveTabID != tab.ID
	})
	checkTerminalDir(historyPath)

	click("在项目新建对话 " + mainPath)
	waitUI(t, tester, "project plus opens the main checkout in the composer", func() bool {
		path, ok := tester.Access("项目目录路径")
		return ok && path.Value == mainPath
	})
	click("返回")
	waitUI(t, tester, "composer closed", func() bool { return wb.page == pageWorkbench })
	click("在项目新建标签 " + mainPath)
	waitUI(t, tester, "new Shell tab selected", func() bool { return wb.activeAgentTab() != nil && wb.activeAgentTab().Title == "Shell" })
	checkTerminalDir(mainPath)
	click("折叠项目 " + mainPath)
	waitUI(t, tester, "new tab is already part of the existing group", func() bool {
		return visible("展开项目 "+mainPath) && !visible("Shell") && !visible(tab.Title) && !visible("Historical worktree tab") && visible(other.Title)
	})
	unrelatedTab, err := cli.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{
		WorkspacePath: otherPath, Cwd: otherPath, Title: "Unrelated tab", Provider: "shell",
	})
	if err != nil {
		t.Fatal(err)
	}
	observer := NewWorkbench(cli, otherPath, "/bin/sh")
	t.Cleanup(observer.DetachPTY)
	if err := observer.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	observerUI := ui.NewTester(observer.View, 1380, 800)
	if err := observerUI.Click(tab.Title); err != nil {
		t.Fatal(err)
	}
	waitUI(t, observerUI, "observer selected a linked tab before project deletion", func() bool {
		return observer.uiActiveTabID == tab.ID && observerUI.HasText(unrelatedTab.Title)
	})
	eventCtx, cancelEvents := context.WithCancel(ctx)
	t.Cleanup(cancelEvents)
	stream, err := cli.SubscribeEvents(eventCtx, client.SubscribeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for ev := range stream.Events() {
			observer.HandleStreamEvent(eventCtx, ev)
		}
	}()
	if err := tester.RightClick("展开项目 " + mainPath); err != nil {
		t.Fatal(err)
	}
	if err := tester.ChooseMenuItem("删除项目"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, tester, "group-wide deletion confirmation", func() bool {
		return visible("删除项目") && strings.Contains(wb.confirmDialog.message, "关联工作树")
	})
	click("删除项目")
	waitUI(t, tester, "deleted project's tasks, workspaces and tabs removed without SSE", func() bool {
		return !visible("展开项目 "+mainPath) && !visible("折叠项目 "+mainPath) && len(wb.uiWorkspaces) == 1 &&
			len(wb.uiAgentTabs) == 0 && len(wb.uiTasks) == 1 && wb.uiTaskID == other.ID && visible(other.Title)
	})
	waitUI(t, observerUI, "observer removes deleted tabs and preserves unrelated tabs after SSE", func() bool {
		_, groupVisible := observerUI.AccessByRole(ui.RoleButton, "折叠项目 "+mainPath)
		return !groupVisible && len(observer.uiAgentTabs) == 1 && observer.uiAgentTabs[0].ID == unrelatedTab.ID &&
			observer.uiActiveTabID == "" && observer.uiTaskID == other.ID && !observerUI.HasText(tab.Title) && observerUI.HasText(unrelatedTab.Title)
	})
	for _, path := range []string{mainPath, worktreePath, secondPath, historyPath, otherPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("checkout %q after deleting desktop records: %v", path, err)
		}
	}
}
