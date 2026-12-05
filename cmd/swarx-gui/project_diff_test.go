package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func TestProjectDiffWithoutCollaboration(t *testing.T) {
	ctx := context.Background()
	cli := startLeadTestDaemon(t)
	wb := NewWorkbench(cli, "", "/bin/sh")
	defer wb.DetachPTY()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(wb.View, 1380, 820)
	click := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatalf("click %q: %v", label, err)
		}
	}

	click("改动")
	waitUI(t, tt, "no registered project", func() bool { return tt.HasText("未选择项目") })
	wb.addProject(t.TempDir())
	waitUI(t, tt, "non-Git project", func() bool { return tt.HasText("当前项目不是 Git 工作树") })

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(t.TempDir(), "linked-checkout")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if result, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, result)
		}
	}
	writeFile := func(dir, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "project.txt"), []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "--quiet")
	writeFile(root, "original")
	git("add", "project.txt")
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "--quiet", "-m", "initial")
	git("worktree", "add", "--quiet", "--detach", linked)

	wb.addProject(root)
	waitUI(t, tt, "clean registered project without terminals", func() bool {
		return tt.HasText("工作树干净") && wb.uiActiveTabID == "" && wb.uiTaskID == ""
	})
	writeFile(root, "main checkout line")
	click("刷新 Diff")
	waitUI(t, tt, "updated patch after manual refresh", func() bool { return tt.HasText("+main checkout line") })
	click("查看完整 Diff")
	waitUI(t, tt, "full patch dialog is rendered", func() bool {
		_, canCopy := tt.Access("复制完整 Diff")
		return canCopy && tt.HasText("+main checkout line")
	})
	click("关闭")
	for _, tabLabel := range []string{"Board", "Graph", "Members"} {
		if _, exists := tt.Access(tabLabel); exists {
			t.Fatalf("project Diff exposed collaboration control %q", tabLabel)
		}
	}

	openShell := "在项目新建终端 " + root
	waitUI(t, tt, "project terminal button after dismissing the patch", func() bool {
		_, available := tt.Access(openShell)
		return available
	})
	click(openShell)
	waitUI(t, tt, "ordinary Shell is attached", func() bool {
		tab := wb.activeAgentTab()
		return tab != nil && tab.Provider == "shell" && wb.uiTerm != nil
	})
	click("改动")
	waitUI(t, tt, "project patch in an ordinary Shell", func() bool { return tt.HasText("+main checkout line") })
	originalSession := wb.uiSessionID
	click("文件")
	waitUI(t, tt, "project file available from the Shell", func() bool {
		_, ok := tt.Access("预览文件 project.txt")
		return ok
	})
	click("预览文件 project.txt")
	waitUI(t, tt, "project file opened without replacing the terminal", func() bool {
		return wb.fileBrowser != nil && wb.fileBrowser.preview != nil && wb.fileBrowser.preview.editor != nil &&
			wb.uiSessionID == originalSession && wb.uiTaskID == ""
	})
	click("改动")
	waitUI(t, tt, "return to the same project diff", func() bool { return tt.HasText("+main checkout line") })

	writeFile(linked, "linked checkout line")
	tab, err := cli.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{
		WorkspacePath: linked,
		Cwd:           linked,
		Title:         "Linked Codex",
		Provider:      protocol.AgentCodex,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	waitUI(t, tt, "standalone linked worktree tab", func() bool { return tt.HasText(tab.Title) })
	click(tab.Title)
	waitUI(t, tt, "linked tab is active", func() bool { return wb.uiActiveTabID == tab.ID })
	click("改动")
	waitUI(t, tt, "linked worktree patch in standalone Codex tab", func() bool {
		return tt.HasText("+linked checkout line") && !tt.HasText("+main checkout line")
	})
	if tasks, err := cli.ListTasks(ctx, client.ListTasksFilter{}); err != nil || len(tasks.Tasks) != 0 {
		t.Fatalf("project Diff created a collaboration: %+v, %v", tasks, err)
	}

	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: linked, Title: "同项目协作", LeadAgent: "shell",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	waitUI(t, tt, "collaboration available from project Diff", func() bool {
		_, available := tt.Access("查看协作 " + task.Task.Title)
		return available
	})
	click("查看协作 " + task.Task.Title)
	waitUI(t, tt, "collaboration inspector on the original tab", func() bool {
		_, hasBoard := tt.Access("Board")
		return hasBoard && wb.uiTaskID == task.Task.ID && wb.uiActiveTabID == tab.ID
	})
	click("文件")
	waitUI(t, tt, "Files also available while inspecting the collaboration", func() bool {
		_, canOpen := tt.Access("预览文件 project.txt")
		return wb.fileBrowser != nil && wb.fileBrowser.workspace.root == linked && wb.uiTaskID == task.Task.ID && canOpen
	})
	click("查看项目 Diff")
	waitUI(t, tt, "project Diff restored on the original tab", func() bool {
		return tt.HasText("+linked checkout line") && wb.uiTaskID == "" && wb.uiActiveTabID == tab.ID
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
		writeTestJSON(w, http.StatusOK, protocol.WorkspaceDiffResponse{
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
