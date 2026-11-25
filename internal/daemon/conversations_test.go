package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func newSidebarTestTask(t *testing.T, ctx context.Context, cli *client.Client, root, title string) protocol.Task {
	t.Helper()
	resp, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: root, LeadAgent: protocol.AgentAntigravity, Title: title, Goal: "验证对话管理",
	})
	if err != nil {
		t.Fatal(err)
	}
	return resp.Task
}

func TestSidebarLifecycleArchivePersists(t *testing.T) {
	srv, lead, root := startTestDaemon(t, nil)
	cli := client.New(client.Options{SocketPath: srv.SocketPath(), DisableAutoStart: true, InteractiveUser: true})
	defer cli.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	task := newSidebarTestTask(t, ctx, cli, root, "待归档的对话")
	if task.Archived {
		t.Fatalf("新建对话被默认归档: %+v", task)
	}
	if err := lead.SetTaskArchived(ctx, task.ID, true); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("前台代理可绕过桌面用户执行归档: %v", err)
	}
	health, err := cli.Health(ctx)
	if err != nil || !health.SidebarLifecycleSupported {
		t.Fatalf("daemon 未声明侧栏操作能力: %+v，%v", health, err)
	}
	subscriber, _, unsubscribe := srv.Coordinator().Events().Subscribe("", "", 8)
	defer unsubscribe()
	if err := cli.SetTaskArchived(ctx, task.ID, true); err != nil {
		t.Fatal(err)
	}
	for notified := false; !notified; {
		select {
		case ev := <-subscriber:
			notified = ev.TaskID == "" && ev.Type == protocol.StreamTaskListUpdated
		case <-ctx.Done():
			t.Fatal("归档未发出全局列表更新")
		}
	}

	assertTask := func(cli *client.Client, archived bool) {
		t.Helper()
		want := task
		want.Archived = archived
		list, err := cli.ListTasks(ctx, client.ListTasksFilter{WorkspaceID: task.WorkspaceID})
		if err != nil || len(list.Tasks) != 1 || !reflect.DeepEqual(list.Tasks[0], want) {
			t.Fatalf("列表对话与预期不同: %+v，%v", list, err)
		}
		detail, err := cli.GetTask(ctx, task.ID)
		if err != nil || !reflect.DeepEqual(detail.Task, want) {
			t.Fatalf("归档改动了额外字段或详情与列表不一致: %+v，%v", detail, err)
		}
	}
	assertTask(cli, true)

	path := protocol.PathTasks + "/" + task.ID + "/archive"
	for _, body := range []string{`{}`, `{"archived":null}`} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
		req.Header.Set(protocol.HeaderInteractiveUser, "1")
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("缺失明确归档状态仍通过 (%d) %s", w.Code, w.Body.String())
		}
	}
	assertTask(cli, true)

	if err := srv.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewServer(srv.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Shutdown(context.Background()) })
	if err := restarted.Start(ctx); err != nil {
		t.Fatal(err)
	}
	assertTask(cli, true)
	if err := cli.SetTaskArchived(ctx, task.ID, false); err != nil {
		t.Fatal(err)
	}
	assertTask(cli, false)
}

func TestSidebarLifecycleDeleteProtectsProjectAndTerminals(t *testing.T) {
	srv, lead, root := startTestDaemon(t, nil)
	cli := client.New(client.Options{SocketPath: srv.SocketPath(), DisableAutoStart: true, InteractiveUser: true})
	defer cli.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sentinel := filepath.Join(root, "用户文件.txt")
	if err := os.WriteFile(sentinel, []byte("保留项目文件"), 0o600); err != nil {
		t.Fatal(err)
	}
	archived := newSidebarTestTask(t, ctx, cli, root, "存档")
	active := newSidebarTestTask(t, ctx, cli, root, "终端正在使用")
	neighbor := newSidebarTestTask(t, ctx, cli, t.TempDir(), "另一个项目")
	unused := newSidebarTestTask(t, ctx, cli, root, "刚创建的空对话")
	if err := lead.DeleteTask(ctx, unused.ID); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("前台代理可绕过桌面用户删除对话: %v", err)
	}
	if err := lead.DeleteWorkspace(ctx, active.WorkspaceID); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("前台代理可绕过桌面用户删除项目: %v", err)
	}
	if err := cli.DeleteTask(ctx, unused.ID); err != nil {
		t.Fatalf("空对话无法删除: %v", err)
	}
	if err := cli.SetTaskArchived(ctx, archived.ID, true); err != nil {
		t.Fatal(err)
	}
	pty, err := cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{
		TaskID: active.ID, WorkspacePath: root, Command: "/bin/sh", Args: []string{"-c", "read input"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cli.DeleteTask(ctx, active.ID); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "终端") {
		t.Fatalf("对话删除没有拦截运行中的终端: %v", err)
	}
	if err := cli.DeleteWorkspace(ctx, active.WorkspaceID); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("项目删除没有拦截运行中的终端: %v", err)
	}
	if list, err := cli.ListTasks(ctx, client.ListTasksFilter{WorkspaceID: active.WorkspaceID}); err != nil || len(list.Tasks) != 2 {
		t.Fatalf("阻止删除后项目对话丢失: %+v，%v", list, err)
	}
	conn, err := cli.AttachPTY(ctx, pty.Session.ID, client.PTYAttachOptions{Mode: client.PTYAttachRaw})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.WriteInput([]byte("exit\n")); err != nil {
		t.Fatal(err)
	}
	for {
		frame, err := conn.ReadFrame()
		if err != nil {
			t.Fatalf("期待终端退出通知: %v", err)
		}
		if frame.Type == protocol.PTYFrameExited {
			break
		}
	}
	if err := cli.DeleteWorkspace(ctx, active.WorkspaceID); err != nil {
		t.Fatalf("终端退出后项目无法删除: %v", err)
	}
	for _, task := range []protocol.Task{unused, archived, active} {
		if _, err := cli.GetTask(ctx, task.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
			t.Fatalf("删除后仍能访问对话 %s: %v", task.ID, err)
		}
	}
	if _, err := cli.GetTask(ctx, neighbor.ID); err != nil {
		t.Fatalf("邻近项目被误删: %v", err)
	}
	if _, err := cli.GetPTYSession(ctx, pty.Session.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("在线终端缓存未清除: %v", err)
	}
	if _, err := srv.store.GetPTYSession(ctx, pty.Session.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("终端持久记录未清除: %v", err)
	}
	if _, err := srv.store.GetWorkspace(ctx, active.WorkspaceID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("项目持久记录未清除: %v", err)
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "保留项目文件" {
		t.Fatalf("项目文件被改动: %q，%v", got, err)
	}
	if _, err := cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{TaskID: active.ID, WorkspacePath: root, Command: "/bin/sh"}); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("可以为已删除的对话启动终端: %v", err)
	}
}

func TestSidebarLifecycleDeleteProtectsPendingClarification(t *testing.T) {
	srv, _, root := startTestDaemon(t, nil)
	cli := client.New(client.Options{SocketPath: srv.SocketPath(), DisableAutoStart: true, InteractiveUser: true})
	defer cli.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	task := newSidebarTestTask(t, ctx, cli, root, "成员有待回复的对话")
	member, err := cli.SpawnWorker(ctx, task.ID, protocol.SpawnWorkerRequest{Name: "member", ProfileID: "self", Worktree: protocol.WorktreeOff})
	if err != nil {
		t.Fatal(err)
	}
	if err := cli.DeleteTask(ctx, task.ID); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "@member") {
		t.Fatalf("未保护成员会话: %v", err)
	}
	token, ok := srv.Coordinator().WorkerToken(member.Worker.ID)
	if !ok {
		t.Fatal("无法取得测试成员身份")
	}
	worker := client.New(client.Options{SocketPath: srv.SocketPath(), DisableAutoStart: true, WorkerID: member.Worker.ID, WorkerToken: token})
	defer worker.Close()
	question, err := worker.AskLead(ctx, task.ID, protocol.AskLeadRequest{Question: "使用哪个起始分支？"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.StopWorker(ctx, task.ID, member.Worker.ID, protocol.StopWorkerRequest{}); err != nil {
		t.Fatal(err)
	}
	snap, err := cli.GetTask(ctx, task.ID)
	if err != nil || snap.Task.Status != protocol.TaskActive || len(snap.Workers) != 1 || snap.Workers[0].Status != protocol.WorkerStopped {
		t.Fatalf("停止成员后应只剩待回复的澄清: %+v，%v", snap, err)
	}
	if err := cli.DeleteTask(ctx, task.ID); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "澄清") {
		t.Fatalf("未保护已停成员留下的待办: %v", err)
	}
	if _, err := srv.store.GetBoardPost(ctx, task.ID, question.Post.Seq); err != nil {
		t.Fatalf("拒绝删除后丢失澄清帖: %v", err)
	}
	if _, err := cli.CancelTask(ctx, task.ID, protocol.CancelTaskRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := cli.DeleteTask(ctx, task.ID); err != nil {
		t.Fatalf("取消协作后无法删除已结束的历史: %v", err)
	}
	if _, err := srv.store.GetWorker(ctx, member.Worker.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("成员记录未级联删除: %v", err)
	}
	if _, err := srv.store.GetBoardPost(ctx, task.ID, question.Post.Seq); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("消息板记录未级联删除: %v", err)
	}
}
