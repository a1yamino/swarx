package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func TestProjectDiffWithoutCollaboration(t *testing.T) {
	ctx := context.Background()
	cli := startLeadTestDaemon(t)
	wb := loadTestWorkbench(t, ctx, cli, "", "/bin/sh")
	tt := ui.NewTester(wb.View, 1380, 820)

	registerProject := func(path string) {
		t.Helper()
		ws, err := cli.EnsureWorkspace(ctx, path)
		testutil.NoError(t, err)
		_, _, _, err = wb.refreshTaskList(ctx)
		testutil.NoError(t, err)
		wb.postUI(func() { wb.selectedWorkspace = ws.RootPath })
	}

	clickUI(t, tt, "改动")
	waitUI(t, tt, "no registered project", func() bool { return tt.HasText("未选择项目") })
	registerProject(t.TempDir())
	waitUI(t, tt, "non-Git project", func() bool { return tt.HasText("当前项目不是 Git 工作树") })

	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.NoError(t, err)
	linked := filepath.Join(t.TempDir(), "linked-checkout")
	writeFile := func(dir, content string) {
		t.Helper()
		testutil.NoError(t, os.WriteFile(filepath.Join(dir, "project.txt"), []byte(content+"\n"), 0o644))
	}
	initTestGitWorktrees(t, root, map[string]string{"project.txt": "original\n"}, linked)

	registerProject(root)
	waitUI(t, tt, "clean registered project without terminals", func() bool {
		return tt.HasText("工作树干净") && wb.uiActiveTabID == "" && wb.uiTaskID == ""
	})
	writeFile(root, "main checkout line")
	clickUI(t, tt, "刷新 Diff")
	waitUI(t, tt, "updated patch after manual refresh", func() bool { return tt.HasText("+main checkout line") })
	clickUI(t, tt, "查看完整 Diff")
	waitUI(t, tt, "full patch dialog is rendered", func() bool {
		_, canCopy := tt.Access("复制完整 Diff")
		return canCopy && tt.HasText("+main checkout line")
	})
	clickUI(t, tt, "关闭")
	for _, tabLabel := range []string{"Board", "Members"} {
		if _, exists := tt.Access(tabLabel); exists {
			t.Fatalf("project Diff exposed collaboration control %q", tabLabel)
		}
	}

	wb.openPlainTerminal(root)
	waitUI(t, tt, "ordinary Shell is attached", func() bool {
		tab := wb.activeAgentTab()
		return tab != nil && tab.Provider == "shell" && wb.uiTerm != nil
	})
	clickUI(t, tt, "改动")
	waitUI(t, tt, "project patch in an ordinary Shell", func() bool { return tt.HasText("+main checkout line") })
	originalSession := wb.uiSessionID
	clickUI(t, tt, "文件")
	waitUI(t, tt, "project file available from the Shell", func() bool {
		_, ok := tt.Access("预览文件 project.txt")
		return ok
	})
	clickUI(t, tt, "预览文件 project.txt")
	waitUI(t, tt, "project file opened without replacing the terminal", func() bool {
		return wb.fileBrowser != nil && wb.fileBrowser.preview != nil && wb.fileBrowser.preview.editor != nil &&
			wb.uiSessionID == originalSession && wb.uiTaskID == ""
	})
	clickUI(t, tt, "改动")
	waitUI(t, tt, "return to the same project diff", func() bool { return tt.HasText("+main checkout line") })

	writeFile(linked, "linked checkout line")
	tab, err := cli.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{
		WorkspacePath:     linked,
		Cwd:               linked,
		Title:             "Linked Codex",
		Provider:          protocol.AgentCodex,
		ExternalSessionID: "codex-linked-1",
	})
	testutil.NoError(t, err)
	refreshWorkbenchUI(t, ctx, wb)
	waitUI(t, tt, "standalone linked worktree tab", func() bool { return tt.HasText(tab.Title) })
	clickUI(t, tt, tab.Title)
	waitUI(t, tt, "linked tab is active", func() bool { return wb.uiActiveTabID == tab.ID })
	clickUI(t, tt, "改动")
	waitUI(t, tt, "linked worktree patch in standalone Codex tab", func() bool {
		return tt.HasText("+linked checkout line") && !tt.HasText("+main checkout line")
	})
	if tasks, err := cli.ListTasks(ctx, client.ListTasksFilter{}); err != nil || len(tasks.Tasks) != 0 {
		t.Fatalf("project Diff created a collaboration: %+v, %v", tasks, err)
	}

	// An unrelated external task in the same repo must not appear in the sidebar or attach to this tab.
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: linked, Title: "同项目协作", LeadAgent: protocol.AgentCodex,
	})
	testutil.NoError(t, err)
	refreshWorkbenchUI(t, ctx, wb)
	tt.Frame()
	if tt.HasText(task.Task.Title) {
		t.Fatalf("external task must not appear in left sidebar: %q", tt.Texts())
	}
	if _, hasCollab := tt.Access("协作"); hasCollab {
		t.Fatal("unbound terminal must not expose collaboration panel for an unrelated task")
	}

	// Once the task is linked to this foreground agent session, the right sidebar can expand to view it.
	_, err = cli.BindTaskSession(ctx, task.Task.ID, protocol.BindSessionRequest{
		Provider: protocol.AgentCodex, ExternalSessionID: "codex-linked-1", Cwd: linked,
		ResumeArgv: []string{"codex", "resume", "codex-linked-1"},
	})
	testutil.NoError(t, err)
	refreshWorkbenchUI(t, ctx, wb)
	waitUI(t, tt, "session-linked terminal exposes collaboration toggle", func() bool {
		_, hasCollab := tt.Access("协作")
		return wb.uiTaskID == task.Task.ID && wb.uiActiveTabID == tab.ID && hasCollab
	})
	clickUI(t, tt, "协作")
	waitUI(t, tt, "collaboration inspector opens for session-linked task", func() bool {
		_, hasBoard := tt.Access("Board")
		return hasBoard && wb.uiTaskID == task.Task.ID && wb.uiActiveTabID == tab.ID
	})
	clickUI(t, tt, "文件")
	waitUI(t, tt, "Files also available while inspecting the collaboration", func() bool {
		_, canOpen := tt.Access("预览文件 project.txt")
		return wb.fileBrowser != nil && wb.fileBrowser.workspace.root == linked && wb.uiTaskID == task.Task.ID && canOpen
	})
}

func TestProjectDiffDiscardsLateWorkspaceResponse(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		filename := "current.txt"
		switch r.URL.Path {
		case protocol.PathWorkspaces + "/first/diff":
			close(firstStarted)
			select {
			case <-releaseFirst:
			case <-r.Context().Done():
				return
			}
			filename = "stale.txt"
		case protocol.PathWorkspaces + "/second/diff":
		default:
			http.NotFound(w, r)
			return
		}
		testutil.WriteJSON(w, http.StatusOK, protocol.WorkspaceDiffResponse{
			IsGit: true,
			Diff:  protocol.BranchDiff{ChangedFiles: []string{filename}},
		})
	}))
	defer server.Close()
	dialer := net.Dialer{}
	cli := client.New(client.Options{
		DisableAutoStart: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", server.Listener.Addr().String())
		},
	})
	defer cli.Close()
	wb := NewWorkbench(cli, "", "")
	redraw := make(chan struct{}, 2)
	wb.SetCallbacks(func() { redraw <- struct{}{} }, nil)
	wait := func(done <-chan struct{}) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("project Diff request did not reach the expected stage")
		}
	}
	wb.uiWorkspaces = []protocol.Workspace{{ID: "first", RootPath: "/first"}, {ID: "second", RootPath: "/second"}}
	wb.selectedWorkspace = "/first"
	wb.syncProjectDiff(true)
	wait(firstStarted)

	wb.uiAgentTabs = []protocol.AgentTab{{ID: "tab", WorkspaceID: "second"}}
	wb.uiActiveTabID = "tab"
	wb.syncProjectDiff(true)
	wait(redraw)
	wb.applyUIActions()
	close(releaseFirst)
	wait(redraw)
	wb.applyUIActions()

	current := wb.projectDiff
	if current.workspace.ID != "second" || current.response == nil ||
		len(current.response.Diff.ChangedFiles) != 1 || current.response.Diff.ChangedFiles[0] != "current.txt" {
		t.Fatalf("late project Diff response replaced the current workspace's result: %+v", current)
	}
}
