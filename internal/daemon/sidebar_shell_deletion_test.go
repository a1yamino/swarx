//go:build darwin || linux

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func openSidebarTestShell(t *testing.T, ctx context.Context, cli *client.Client, req protocol.CreatePTYRequest) *client.PTYConn {
	t.Helper()
	req.Command, req.Args = "/bin/bash", []string{"-i"}
	req.Env = map[string]string{"HOME": t.TempDir(), "HISTFILE": "/dev/null", "INPUTRC": "/dev/null"}
	pty, err := cli.CreatePTYSession(ctx, req)
	testutil.NoError(t, err)
	conn, err := cli.AttachPTY(ctx, pty.Session.ID, client.PTYAttachOptions{Mode: client.PTYAttachRaw})
	testutil.NoError(t, err)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	t.Cleanup(func() { stop(); _ = conn.Close() })
	return conn
}

func runSidebarShellCommand(t *testing.T, conn *client.PTYConn, input, wantOutput string) {
	t.Helper()
	testutil.NoError(t, conn.WriteInput([]byte(input)))
	var output strings.Builder
	for !strings.Contains(output.String(), wantOutput) {
		frame, err := conn.ReadFrame()
		if err != nil {
			t.Fatalf("waiting for %q, got %q: %v", wantOutput, output.String(), err)
		}
		if frame.Type == protocol.PTYFrameOutput || frame.Type == protocol.PTYFrameSnapshot {
			output.Write(frame.Data)
		}
	}
}

func TestSidebarDeletionWithLiveInteractiveShells(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h := newHarness(t, nil)
	cli := h.userClient()

	task := newSidebarTestTask(t, ctx, cli, h.repo, "终端作业")
	const prompt = "READY_FOR_INPUT> "
	openShell := func(taskID string) *client.PTYConn {
		t.Helper()
		conn := openSidebarTestShell(t, ctx, cli, protocol.CreatePTYRequest{TaskID: taskID, WorkspacePath: h.repo, Cwd: h.repo})
		runSidebarShellCommand(t, conn, "PS1='READY_'\"FOR_INPUT> \"\n", prompt)
		_, err := h.srv.store.GetPTYSession(ctx, conn.SessionID())
		testutil.NoError(t, err)
		return conn
	}
	expectRemoved := func(conn *client.PTYConn) {
		t.Helper()
		if _, err := cli.GetPTYSession(ctx, conn.SessionID()); !protocol.IsCode(err, protocol.ErrNotFound) {
			t.Fatalf("live PTY still present: %v", err)
		}
		if _, err := h.srv.store.GetPTYSession(ctx, conn.SessionID()); !protocol.IsCode(err, protocol.ErrNotFound) {
			t.Fatalf("persisted PTY still present: %v", err)
		}
	}

	bound := openShell(task.ID)
	unbound := openShell("")

	runSidebarShellCommand(t, bound, "/bin/sh -c 'printf \"FORE%s\\n\" GROUND; exec /bin/sleep 30'\n", "FOREGROUND")
	if err := cli.DeleteTask(ctx, task.ID); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("foreground command should block DeleteTask: %v", err)
	}
	runSidebarShellCommand(t, bound, "\x03", prompt)

	runSidebarShellCommand(t, bound, "/bin/sleep 30 & job=$!\n", prompt)
	if err := cli.DeleteTask(ctx, task.ID); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("background job should block DeleteTask: %v", err)
	}
	if err := cli.DeleteWorkspace(ctx, task.WorkspaceID); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("background job should block DeleteWorkspace: %v", err)
	}
	runSidebarShellCommand(t, bound, "kill \"$job\"; wait \"$job\"\n", prompt)
	testutil.NoError(t, cli.DeleteTask(ctx, task.ID))
	if _, err := cli.GetTask(ctx, task.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("deleted task still readable: %v", err)
	}
	expectRemoved(bound)

	runSidebarShellCommand(t, unbound, "PS1='NEIGHBOR_'\"ALIVE> \"\n", "NEIGHBOR_ALIVE> ")
	_, err := h.srv.store.GetPTYSession(ctx, unbound.SessionID())
	testutil.NoError(t, err)
	testutil.NoError(t, cli.DeleteWorkspace(ctx, task.WorkspaceID))
	expectRemoved(unbound)
}

func TestProjectDeletionProtectsAllWorktrees(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	h := newHarness(t, nil)
	cli := h.userClient()
	h.initGit()

	for _, name := range []string{"app", "app-extra"} {
		h.writeFile(filepath.Join(name, "README.md"), name)
	}
	runGitInDir(t, h.repo, "add", "app", "app-extra")
	runGitInDir(t, h.repo, "commit", "-m", "Add project directories")
	linked := filepath.Join(filepath.Dir(h.repo), "linked checkout")
	terminalOnly := filepath.Join(filepath.Dir(h.repo), "terminal checkout")
	runGitInDir(t, h.repo, "worktree", "add", "--detach", linked)
	runGitInDir(t, h.repo, "worktree", "add", "--detach", terminalOnly)
	mainPath, linkedPath, terminalPath := filepath.Join(h.repo, "app"), filepath.Join(linked, "app"), filepath.Join(terminalOnly, "app")
	for _, dir := range []string{mainPath, linkedPath, terminalPath} {
		h.writeFile(filepath.Join(dir, "unsaved.txt"), dir)
	}

	mainTask := newSidebarTestTask(t, ctx, cli, mainPath, "主检出对话")
	linkedTask := newSidebarTestTask(t, ctx, cli, linkedPath, "关联检出对话")
	neighbor := newSidebarTestTask(t, ctx, cli, filepath.Join(linked, "app-extra"), "同仓其他项目")
	standalone := newSidebarTestTask(t, ctx, cli, t.TempDir(), "独立目录")
	for _, task := range []protocol.Task{linkedTask, neighbor, standalone} {
		if task.WorkspaceID == mainTask.WorkspaceID {
			t.Fatalf("expected distinct workspace ID: %+v", task)
		}
	}
	testutil.NoError(t, cli.SetTaskArchived(ctx, linkedTask.ID, true))
	if err := h.lead.DeleteProject(ctx, mainTask.WorkspaceID); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("lead deleted project: %v", err)
	}
	if err := cli.DeleteProject(ctx, ""); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("empty ID should return invalid argument: %v", err)
	}

	tab, err := cli.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{WorkspacePath: terminalPath, Cwd: terminalPath, Title: "独立终端"})
	testutil.NoError(t, err)
	conn := openSidebarTestShell(t, ctx, cli, protocol.CreatePTYRequest{TabID: tab.ID, WorkspacePath: terminalPath})
	const prompt = "PROJECT_READY> "
	runSidebarShellCommand(t, conn, "PS1='PROJECT_'\"READY> \"\n", prompt)
	runSidebarShellCommand(t, conn, "/bin/sh -c 'printf \"PROJECT_%s\\n\" BUSY; exec /bin/sleep 30'\n", "PROJECT_BUSY")

	assertPresent := func(tasks ...protocol.Task) {
		t.Helper()
		for _, task := range tasks {
			_, err := cli.GetTask(ctx, task.ID)
			testutil.NoError(t, err)
			_, err = h.srv.store.GetWorkspace(ctx, task.WorkspaceID)
			testutil.NoError(t, err)
		}
	}
	if err := cli.DeleteProject(ctx, mainTask.WorkspaceID); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "终端") {
		t.Fatalf("busy terminal in sibling worktree must block project delete: %v", err)
	}
	assertPresent(mainTask, linkedTask, neighbor, standalone)
	if cur, err := cli.GetPTYSession(ctx, conn.SessionID()); err != nil || cur.Status == protocol.PTYExited {
		t.Fatalf("terminal killed on rejected delete: %+v (%v)", cur, err)
	}

	testutil.NoError(t, cli.DeleteWorkspace(ctx, mainTask.WorkspaceID))
	if _, err := cli.GetTask(ctx, mainTask.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("workspace delete missed task: %v", err)
	}
	if err := cli.DeleteProject(ctx, mainTask.WorkspaceID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("stale representative ID accepted: %v", err)
	}
	assertPresent(linkedTask, neighbor, standalone)

	mainTask = newSidebarTestTask(t, ctx, cli, mainPath, "主检出新对话")
	runSidebarShellCommand(t, conn, "\x03", prompt)
	member, err := cli.SpawnWorker(ctx, linkedTask.ID, protocol.SpawnWorkerRequest{Name: "member", ProfileID: "self", Worktree: protocol.WorktreeOff})
	testutil.NoError(t, err)
	if err := cli.DeleteProject(ctx, mainTask.WorkspaceID); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "@member") {
		t.Fatalf("active member in sibling worktree must block project delete: %v", err)
	}
	assertPresent(mainTask, linkedTask, neighbor, standalone)
	_, err = cli.StopWorker(ctx, linkedTask.ID, member.Worker.ID, protocol.StopWorkerRequest{})
	testutil.NoError(t, err)
	runSidebarShellCommand(t, conn, "PS1='STILL_'\"OPEN> \"\n", "STILL_OPEN> ")
	session, exists := h.srv.PTYManager().Get(conn.SessionID())
	if !exists || !session.IsAlive() {
		t.Fatal("idle shell should still be alive")
	}

	testutil.NoError(t, cli.DeleteProject(ctx, linkedTask.WorkspaceID))
	for _, task := range []protocol.Task{mainTask, linkedTask} {
		if _, err := cli.GetTask(ctx, task.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
			t.Fatalf("task %s survived project delete: %v", task.Title, err)
		}
	}
	for _, wsID := range []string{mainTask.WorkspaceID, linkedTask.WorkspaceID, tab.WorkspaceID} {
		if _, err := h.srv.store.GetWorkspace(ctx, wsID); !protocol.IsCode(err, protocol.ErrNotFound) {
			t.Fatalf("workspace %s survived project delete: %v", wsID, err)
		}
	}
	if session.IsAlive() {
		t.Fatal("idle shell still running after project delete")
	}
	if _, err := cli.GetPTYSession(ctx, conn.SessionID()); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("PTY survived project delete: %v", err)
	}
	if _, err := h.srv.store.GetPTYSession(ctx, conn.SessionID()); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("persisted PTY survived project delete: %v", err)
	}
	if _, err := h.srv.store.GetAgentTab(ctx, tab.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("tab survived project delete: %v", err)
	}
	assertPresent(neighbor, standalone)
	for _, dir := range []string{mainPath, linkedPath, terminalPath} {
		if got, err := os.ReadFile(filepath.Join(dir, "unsaved.txt")); err != nil || string(got) != dir {
			t.Fatalf("file modified in %s: %q (%v)", dir, got, err)
		}
	}
}
