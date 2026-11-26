//go:build darwin || linux

package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func TestSidebarDeletionWithLiveInteractiveShells(t *testing.T) {
	srv, _, root := startTestDaemon(t, nil)
	cli := client.New(client.Options{SocketPath: srv.SocketPath(), DisableAutoStart: true, InteractiveUser: true})
	defer cli.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	task := newSidebarTestTask(t, ctx, cli, root, "终端作业")
	const prompt = "READY_FOR_INPUT> "
	write := func(conn *client.PTYConn, input string) {
		t.Helper()
		if err := conn.WriteInput([]byte(input)); err != nil {
			t.Fatal(err)
		}
	}
	expectOutput := func(conn *client.PTYConn, want string) {
		t.Helper()
		var output strings.Builder
		for !strings.Contains(output.String(), want) {
			frame, err := conn.ReadFrame()
			if err != nil {
				t.Fatalf("等待 %q 时收到 %q: %v", want, output.String(), err)
			}
			if frame.Type == protocol.PTYFrameOutput || frame.Type == protocol.PTYFrameSnapshot {
				output.Write(frame.Data)
			}
		}
	}
	openShell := func(taskID string) *client.PTYConn {
		t.Helper()
		pty, err := cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{
			TaskID: taskID, WorkspacePath: root, Cwd: root, Command: "/bin/bash", Args: []string{"-i"},
			Env: map[string]string{"HOME": t.TempDir(), "HISTFILE": "/dev/null", "INPUTRC": "/dev/null"},
		})
		if err != nil {
			t.Fatal(err)
		}
		conn, err := cli.AttachPTY(ctx, pty.Session.ID, client.PTYAttachOptions{Mode: client.PTYAttachRaw})
		if err != nil {
			t.Fatal(err)
		}
		context.AfterFunc(ctx, func() { _ = conn.Close() })
		// Splitting the marker prevents terminal echo from satisfying the assertion.
		write(conn, "PS1='READY_'\"FOR_INPUT> \"\n")
		expectOutput(conn, prompt)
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
	write(bound, "/bin/sh -c 'printf \"FORE%s\\n\" GROUND; exec /bin/sleep 30'\n")
	expectOutput(bound, "FOREGROUND")
	if err := cli.DeleteTask(ctx, task.ID); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("前台命令运行时删除对话应返回冲突: %v", err)
	}
	write(bound, "\x03")
	expectOutput(bound, prompt)

	write(bound, "/bin/sleep 30 & job=$!\n")
	expectOutput(bound, prompt)
	if err := cli.DeleteTask(ctx, task.ID); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("后台作业运行时删除对话应返回冲突: %v", err)
	}
	if err := cli.DeleteWorkspace(ctx, task.WorkspaceID); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("后台作业运行时删除项目应返回冲突: %v", err)
	}
	write(bound, "kill \"$job\"; wait \"$job\"\n")
	expectOutput(bound, prompt)
	if err := cli.DeleteTask(ctx, task.ID); err != nil {
		t.Fatalf("作业结束后无需退出 Shell 即可删除对话: %v", err)
	}
	if _, err := cli.GetTask(ctx, task.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("删除后仍能访问对话: %v", err)
	}
	expectRemoved(bound)

	write(unbound, "PS1='NEIGHBOR_'\"ALIVE> \"\n")
	expectOutput(unbound, "NEIGHBOR_ALIVE> ")
	if _, err := srv.store.GetPTYSession(ctx, unbound.SessionID()); err != nil {
		t.Fatalf("删除对话损坏了同项目独立终端的持久记录: %v", err)
	}
	if err := cli.DeleteWorkspace(ctx, task.WorkspaceID); err != nil {
		t.Fatalf("项目含独立空闲 Shell 时应可删除: %v", err)
	}
	expectRemoved(unbound)
}
