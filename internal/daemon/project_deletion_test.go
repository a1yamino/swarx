//go:build darwin || linux

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func TestProjectDeletionProtectsAllWorktrees(t *testing.T) {
	srv, lead, root := startTestDaemon(t, nil)
	cli := newSidebarTestClient(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	initGitRepo(t, root)
	for _, name := range []string{"app", "app-extra"} {
		dir := filepath.Join(root, name)
		testutil.NoError(t, os.Mkdir(dir, 0o755))
		testutil.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte(name), 0o644))
	}
	runGitInDir(t, root, "add", "app", "app-extra")
	runGitInDir(t, root, "commit", "-m", "Add project directories")
	linked := filepath.Join(filepath.Dir(root), "linked checkout")
	terminalOnly := filepath.Join(filepath.Dir(root), "terminal checkout")
	runGitInDir(t, root, "worktree", "add", "--detach", linked)
	runGitInDir(t, root, "worktree", "add", "--detach", terminalOnly)
	mainPath := filepath.Join(root, "app")
	linkedPath := filepath.Join(linked, "app")
	terminalPath := filepath.Join(terminalOnly, "app")
	for _, dir := range []string{mainPath, linkedPath, terminalPath} {
		testutil.NoError(t, os.WriteFile(filepath.Join(dir, "unsaved.txt"), []byte(dir), 0o600))
	}

	mainTask := newSidebarTestTask(t, ctx, cli, mainPath, "主检出对话")
	linkedTask := newSidebarTestTask(t, ctx, cli, linkedPath, "关联检出对话")
	neighbor := newSidebarTestTask(t, ctx, cli, filepath.Join(linked, "app-extra"), "同仓其他项目")
	standalone := newSidebarTestTask(t, ctx, cli, t.TempDir(), "独立目录")
	for _, task := range []protocol.Task{linkedTask, neighbor, standalone} {
		if task.WorkspaceID == mainTask.WorkspaceID {
			t.Fatalf("对话应保留各自的 workspace ID: %+v", task)
		}
	}
	testutil.NoError(t, cli.SetTaskArchived(ctx, linkedTask.ID, true))
	if err := lead.DeleteProject(ctx, mainTask.WorkspaceID); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("前台代理可删除项目: %v", err)
	}
	if err := cli.DeleteProject(ctx, ""); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("空标识应返回参数错误: %v", err)
	}

	tab, err := cli.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{WorkspacePath: terminalPath, Cwd: terminalPath, Title: "独立终端"})
	testutil.NoError(t, err)
	conn := openSidebarTestShell(t, ctx, cli, protocol.CreatePTYRequest{TabID: tab.ID, WorkspacePath: terminalPath})
	// Split markers so input echo cannot satisfy an output assertion.
	const prompt = "PROJECT_READY> "
	runSidebarShellCommand(t, conn, "PS1='PROJECT_'\"READY> \"\n", prompt)
	runSidebarShellCommand(t, conn, "/bin/sh -c 'printf \"PROJECT_%s\\n\" BUSY; exec /bin/sleep 30'\n", "PROJECT_BUSY")

	assertTasksPresent := func(tasks ...protocol.Task) {
		t.Helper()
		for _, task := range tasks {
			if _, err := cli.GetTask(ctx, task.ID); err != nil {
				t.Fatalf("对话 %s 应仍可读: %v", task.Title, err)
			}
			if _, err := srv.store.GetWorkspace(ctx, task.WorkspaceID); err != nil {
				t.Fatalf("对话 %s 的工作区应仍可读: %v", task.Title, err)
			}
		}
	}
	if err := cli.DeleteProject(ctx, mainTask.WorkspaceID); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "终端") {
		t.Fatalf("其他检出中的无任务终端应阻止整组删除: %v", err)
	}
	assertTasksPresent(mainTask, linkedTask, neighbor, standalone)
	if current, err := cli.GetPTYSession(ctx, conn.SessionID()); err != nil || current.Status == protocol.PTYExited {
		t.Fatalf("拒绝删除后终端应继续运行: %+v, %v", current, err)
	}
	testutil.NoError(t, cli.DeleteWorkspace(ctx, mainTask.WorkspaceID), "旧接口应只删除指定工作区")
	if _, err := cli.GetTask(ctx, mainTask.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("旧接口未删除指定工作区的对话: %v", err)
	}
	if err := cli.DeleteProject(ctx, mainTask.WorkspaceID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("已过期的代表 ID 应拒绝删除: %v", err)
	}
	assertTasksPresent(linkedTask, neighbor, standalone)
	mainTask = newSidebarTestTask(t, ctx, cli, mainPath, "主检出新对话")
	runSidebarShellCommand(t, conn, "\x03", prompt)

	member, err := cli.SpawnWorker(ctx, linkedTask.ID, protocol.SpawnWorkerRequest{Name: "member", ProfileID: "self", Worktree: protocol.WorktreeOff})
	testutil.NoError(t, err)
	if err := cli.DeleteProject(ctx, mainTask.WorkspaceID); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "@member") {
		t.Fatalf("其他检出中的协作成员应阻止整组删除: %v", err)
	}
	assertTasksPresent(mainTask, linkedTask, neighbor, standalone)
	if _, err := cli.StopWorker(ctx, linkedTask.ID, member.Worker.ID, protocol.StopWorkerRequest{}); err != nil {
		t.Fatal(err)
	}
	runSidebarShellCommand(t, conn, "PS1='STILL_'\"OPEN> \"\n", "STILL_OPEN> ")
	session, exists := srv.PTYManager().Get(conn.SessionID())
	if !exists || !session.IsAlive() {
		t.Fatal("两次拒绝删除后空闲 shell 应仍然存活")
	}
	testutil.NoError(t, cli.DeleteProject(ctx, linkedTask.WorkspaceID), "终端和协作结束后，应能从任一检出删除整组")
	for _, task := range []protocol.Task{mainTask, linkedTask} {
		if _, err := cli.GetTask(ctx, task.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
			t.Fatalf("整组删除后仍能访问对话 %s: %v", task.Title, err)
		}
	}
	for _, workspaceID := range []string{mainTask.WorkspaceID, linkedTask.WorkspaceID, tab.WorkspaceID} {
		if _, err := srv.store.GetWorkspace(ctx, workspaceID); !protocol.IsCode(err, protocol.ErrNotFound) {
			t.Fatalf("整组删除后仍存在工作区 %s: %v", workspaceID, err)
		}
	}
	if session.IsAlive() {
		t.Fatal("整组删除后空闲 shell 仍在运行")
	}
	if _, err := cli.GetPTYSession(ctx, conn.SessionID()); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("整组删除后仍能访问终端: %v", err)
	}
	if _, err := srv.store.GetPTYSession(ctx, conn.SessionID()); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("整组删除后仍有终端持久化记录: %v", err)
	}
	if _, err := srv.store.GetAgentTab(ctx, tab.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("整组删除后仍有标签记录: %v", err)
	}
	assertTasksPresent(neighbor, standalone)
	for _, dir := range []string{mainPath, linkedPath, terminalPath} {
		if got, err := os.ReadFile(filepath.Join(dir, "unsaved.txt")); err != nil || string(got) != dir {
			t.Fatalf("删除修改了检出中的文件 %s: %q, %v", dir, got, err)
		}
	}
}
