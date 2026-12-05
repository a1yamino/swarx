//go:build darwin || linux

package daemon

import (
	"context"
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
	t.Cleanup(func() {
		stop()
		_ = conn.Close()
	})
	return conn
}

func runSidebarShellCommand(t *testing.T, conn *client.PTYConn, input, wantOutput string) {
	t.Helper()
	testutil.NoError(t, conn.WriteInput([]byte(input)))
	var output strings.Builder
	for !strings.Contains(output.String(), wantOutput) {
		frame, err := conn.ReadFrame()
		if err != nil {
			t.Fatalf("等待 %q 时收到 %q: %v", wantOutput, output.String(), err)
		}
		if frame.Type == protocol.PTYFrameOutput || frame.Type == protocol.PTYFrameSnapshot {
			output.Write(frame.Data)
		}
	}
}

func TestSidebarDeletionWithLiveInteractiveShells(t *testing.T) {
	srv, _, root := startTestDaemon(t, nil)
	cli := newSidebarTestClient(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	task := newSidebarTestTask(t, ctx, cli, root, "终端作业")
	const prompt = "READY_FOR_INPUT> "
	openShell := func(taskID string) *client.PTYConn {
		t.Helper()
		conn := openSidebarTestShell(t, ctx, cli, protocol.CreatePTYRequest{TaskID: taskID, WorkspacePath: root, Cwd: root})
		// Splitting the marker prevents terminal echo from satisfying the assertion.
		runSidebarShellCommand(t, conn, "PS1='READY_'\"FOR_INPUT> \"\n", prompt)
		if _, err := srv.store.GetPTYSession(ctx, conn.SessionID()); err != nil {
			t.Fatalf("创建终端后缺少持久记录: %v", err)
		}
		return conn
	}
	expectRemoved := func(conn *client.PTYConn) {
		t.Helper()
		if _, err := cli.GetPTYSession(ctx, conn.SessionID()); !protocol.IsCode(err, protocol.ErrNotFound) {
			t.Fatalf("删除后仍能访问在线终端: %v", err)
		}
		if _, err := srv.store.GetPTYSession(ctx, conn.SessionID()); !protocol.IsCode(err, protocol.ErrNotFound) {
			t.Fatalf("删除后仍有终端持久记录: %v", err)
		}
	}
	bound := openShell(task.ID)
	unbound := openShell("")

	// The child has the foreground before it emits this marker and stays silent afterwards.
	runSidebarShellCommand(t, bound, "/bin/sh -c 'printf \"FORE%s\\n\" GROUND; exec /bin/sleep 30'\n", "FOREGROUND")
	if err := cli.DeleteTask(ctx, task.ID); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("前台命令运行时删除对话应返回冲突: %v", err)
	}
	runSidebarShellCommand(t, bound, "\x03", prompt)

	runSidebarShellCommand(t, bound, "/bin/sleep 30 & job=$!\n", prompt)
	if err := cli.DeleteTask(ctx, task.ID); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("后台作业运行时删除对话应返回冲突: %v", err)
	}
	if err := cli.DeleteWorkspace(ctx, task.WorkspaceID); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("后台作业运行时删除项目应返回冲突: %v", err)
	}
	runSidebarShellCommand(t, bound, "kill \"$job\"; wait \"$job\"\n", prompt)
	testutil.NoError(t, cli.DeleteTask(ctx, task.ID), "作业结束后无需退出 Shell 即可删除对话")
	if _, err := cli.GetTask(ctx, task.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("删除后仍能访问对话: %v", err)
	}
	expectRemoved(bound)

	runSidebarShellCommand(t, unbound, "PS1='NEIGHBOR_'\"ALIVE> \"\n", "NEIGHBOR_ALIVE> ")
	if _, err := srv.store.GetPTYSession(ctx, unbound.SessionID()); err != nil {
		t.Fatalf("删除对话损坏了同项目独立终端的持久记录: %v", err)
	}
	testutil.NoError(t, cli.DeleteWorkspace(ctx, task.WorkspaceID), "项目含独立空闲 Shell 时应可删除")
	expectRemoved(unbound)
}
