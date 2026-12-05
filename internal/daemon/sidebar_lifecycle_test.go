package daemon

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func newSidebarTestTask(t *testing.T, ctx context.Context, cli *client.Client, root, title string) protocol.Task {
	t.Helper()
	resp, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: root, LeadAgent: protocol.AgentAntigravity, Title: title, Goal: "验证对话管理",
	})
	testutil.NoError(t, err)
	return resp.Task
}

func TestSidebarLifecycleArchivePersists(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h := newHarness(t, nil)
	cli := h.userClient()
	task := newSidebarTestTask(t, ctx, cli, h.repo, "待归档的对话")
	if task.Archived {
		t.Fatalf("new task archived by default: %+v", task)
	}
	if err := h.lead.SetTaskArchived(ctx, task.ID, true); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("lead bypassed interactive user for archive: %v", err)
	}
	if health, err := cli.Health(ctx); err != nil || !health.SidebarLifecycleSupported {
		t.Fatalf("missing SidebarLifecycleSupported: %+v (%v)", health, err)
	}

	sub, _, unsub := h.srv.Coordinator().Events().Subscribe("", "", 8)
	defer unsub()
	testutil.NoError(t, cli.SetTaskArchived(ctx, task.ID, true))
	for notified := false; !notified; {
		select {
		case ev := <-sub:
			notified = ev.TaskID == "" && ev.Type == protocol.StreamTaskListUpdated
		case <-ctx.Done():
			t.Fatal("archive did not emit StreamTaskListUpdated")
		}
	}

	assertArchived := func(want bool) {
		t.Helper()
		exp := task
		exp.Archived = want
		if list, err := cli.ListTasks(ctx, client.ListTasksFilter{WorkspaceID: task.WorkspaceID}); err != nil || len(list.Tasks) != 1 || !reflect.DeepEqual(list.Tasks[0], exp) {
			t.Fatalf("list mismatch: %+v (%v)", list, err)
		}
		if detail, err := cli.GetTask(ctx, task.ID); err != nil || !reflect.DeepEqual(detail.Task, exp) {
			t.Fatalf("detail mismatch: %+v (%v)", detail, err)
		}
	}
	assertArchived(true)

	path := protocol.PathTasks + "/" + task.ID + "/archive"
	for _, body := range []string{`{}`, `{"archived":null}`} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
		req.Header.Set(protocol.HeaderInteractiveUser, "1")
		h.srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("missing archived field returned %d: %s", w.Code, w.Body.String())
		}
	}
	assertArchived(true)

	h.restart(nil)
	assertArchived(true)
	testutil.NoError(t, cli.SetTaskArchived(ctx, task.ID, false))
	assertArchived(false)
}

func TestSidebarLifecycleDeleteProtectsTerminalsClarificationsAndFiles(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h := newHarness(t, nil)
	cli := h.userClient()
	sentinel := filepath.Join(h.repo, "用户文件.txt")
	h.writeFile(sentinel, "保留项目文件")

	archived := newSidebarTestTask(t, ctx, cli, h.repo, "存档")
	active := newSidebarTestTask(t, ctx, cli, h.repo, "终端正在使用")
	neighbor := newSidebarTestTask(t, ctx, cli, t.TempDir(), "另一个项目")
	unused := newSidebarTestTask(t, ctx, cli, h.repo, "空对话")
	if err := h.lead.DeleteTask(ctx, unused.ID); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("lead deleted task: %v", err)
	}
	if err := h.lead.DeleteWorkspace(ctx, active.WorkspaceID); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("lead deleted workspace: %v", err)
	}
	testutil.NoError(t, cli.DeleteTask(ctx, unused.ID))
	testutil.NoError(t, cli.SetTaskArchived(ctx, archived.ID, true))

	// Running terminal blocks both task and workspace deletion.
	pty, err := cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{
		TaskID: active.ID, WorkspacePath: h.repo, Command: "/bin/sh", Args: []string{"-c", "read input"},
	})
	testutil.NoError(t, err)
	if err := cli.DeleteTask(ctx, active.ID); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "终端") {
		t.Fatalf("DeleteTask did not block busy terminal: %v", err)
	}
	if err := cli.DeleteWorkspace(ctx, active.WorkspaceID); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("DeleteWorkspace did not block busy terminal: %v", err)
	}
	if list, err := cli.ListTasks(ctx, client.ListTasksFilter{WorkspaceID: active.WorkspaceID}); err != nil || len(list.Tasks) != 2 {
		t.Fatalf("blocked delete altered tasks: %+v (%v)", list, err)
	}

	// Exit terminal -> workspace deletion cascades tasks/PTYs while preserving user files & neighbor.
	conn, err := cli.AttachPTY(ctx, pty.Session.ID, client.PTYAttachOptions{Mode: client.PTYAttachRaw})
	testutil.NoError(t, err)
	defer conn.Close()
	testutil.NoError(t, conn.WriteInput([]byte("exit\n")))
	for {
		frame, err := conn.ReadFrame()
		testutil.NoError(t, err)
		if frame.Type == protocol.PTYFrameExited {
			break
		}
	}
	testutil.NoError(t, cli.DeleteWorkspace(ctx, active.WorkspaceID))
	for _, task := range []protocol.Task{unused, archived, active} {
		if _, err := cli.GetTask(ctx, task.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
			t.Fatalf("deleted task %s still readable: %v", task.ID, err)
		}
	}
	if _, err := cli.GetTask(ctx, neighbor.ID); err != nil {
		t.Fatalf("neighbor deleted: %v", err)
	}
	if _, err := cli.GetPTYSession(ctx, pty.Session.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("live PTY not cleaned: %v", err)
	}
	if _, err := h.srv.store.GetPTYSession(ctx, pty.Session.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("persisted PTY not cleaned: %v", err)
	}
	if _, err := h.srv.store.GetWorkspace(ctx, active.WorkspaceID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("persisted workspace not cleaned: %v", err)
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "保留项目文件" {
		t.Fatalf("project file altered: %q (%v)", got, err)
	}
	if _, err := cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{TaskID: active.ID, WorkspacePath: h.repo, Command: "/bin/sh"}); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("created PTY for deleted task: %v", err)
	}

	// Pending clarification blocks deletion even after worker is stopped, until task is cancelled.
	clarTask := newSidebarTestTask(t, ctx, cli, h.repo, "待回复澄清")
	member, workerCli, _ := h.spawnWorker(clarTask.ID, protocol.SpawnWorkerRequest{Name: "member", Worktree: protocol.WorktreeOff})
	if err := cli.DeleteTask(ctx, clarTask.ID); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "@member") {
		t.Fatalf("active worker not protected: %v", err)
	}
	question, err := workerCli.AskLead(ctx, clarTask.ID, protocol.AskLeadRequest{Question: "使用哪个起始分支？"})
	testutil.NoError(t, err)
	_, err = cli.StopWorker(ctx, clarTask.ID, member.Worker.ID, protocol.StopWorkerRequest{})
	testutil.NoError(t, err)
	if err := cli.DeleteTask(ctx, clarTask.ID); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "澄清") {
		t.Fatalf("pending clarification not protected: %v", err)
	}
	_, err = h.srv.store.GetBoardPost(ctx, clarTask.ID, question.Post.Seq)
	testutil.NoError(t, err)
	_, err = cli.CancelTask(ctx, clarTask.ID, protocol.CancelTaskRequest{})
	testutil.NoError(t, err)
	testutil.NoError(t, cli.DeleteTask(ctx, clarTask.ID))
	if _, err := h.srv.store.GetWorker(ctx, member.Worker.ID); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("worker not cascade-deleted: %v", err)
	}
	if _, err := h.srv.store.GetBoardPost(ctx, clarTask.ID, question.Post.Seq); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("board post not cascade-deleted: %v", err)
	}
}

func TestEnsureWorkspaceRegistersOnlyTheProject(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h := newHarness(t, nil)
	cli := h.userClient()
	h.initGit()
	linked := filepath.Join(filepath.Dir(h.repo), "linked checkout")
	runGitInDir(t, h.repo, "worktree", "add", "--detach", linked)
	projectPath, err := filepath.EvalSymlinks(h.repo)
	testutil.NoError(t, err)

	file := filepath.Join(h.repo, "existing file")
	h.writeFile(file, "")
	for _, p := range []string{"", ".", filepath.Join(h.repo, "missing"), file} {
		if _, err := cli.EnsureWorkspace(ctx, p); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("EnsureWorkspace(%q) = %v, want invalid argument", p, err)
		}
	}
	worker := h.client(client.Options{WorkerID: "worker", WorkerToken: "token"})
	for name, caller := range map[string]*client.Client{"lead": h.lead, "worker": worker} {
		if _, err := caller.EnsureWorkspace(ctx, h.repo); !protocol.IsCode(err, protocol.ErrForbidden) {
			t.Fatalf("EnsureWorkspace as %s = %v, want forbidden", name, err)
		}
	}
	if initial, err := cli.ListTasks(ctx, client.ListTasksFilter{IncludeWorkspaces: true}); err != nil || len(initial.Workspaces) != 0 {
		t.Fatalf("rejected calls registered workspace: %+v (%v)", initial, err)
	}

	events, err := cli.SubscribeEvents(ctx, client.SubscribeOptions{})
	testutil.NoError(t, err)
	defer events.Close()
	mainWS, err := cli.EnsureWorkspace(ctx, h.repo)
	if err != nil || mainWS.ID == "" || mainWS.RootPath != h.repo || mainWS.ProjectPath != projectPath {
		t.Fatalf("EnsureWorkspace: %+v (%v)", mainWS, err)
	}
	select {
	case ev, ok := <-events.Events():
		if !ok || ev.Type != protocol.StreamTaskListUpdated || ev.TaskID != "" {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("missing StreamTaskListUpdated")
	}
	if rep, err := cli.EnsureWorkspace(ctx, h.repo+string(os.PathSeparator)+"."); err != nil || rep.ID != mainWS.ID {
		t.Fatalf("EnsureWorkspace not idempotent: %+v (%v)", rep, err)
	}
	other, err := cli.EnsureWorkspace(ctx, linked)
	if err != nil || other.ID == "" || other.ID == mainWS.ID || other.RootPath != linked || other.ProjectPath != projectPath {
		t.Fatalf("linked checkout workspace: %+v (%v)", other, err)
	}
	if list, err := cli.ListTasks(ctx, client.ListTasksFilter{IncludeWorkspaces: true}); err != nil || len(list.Tasks) != 0 || len(list.Workspaces) != 2 {
		t.Fatalf("unexpected task/workspace list: %+v (%v)", list, err)
	}
	if tabs, err := cli.ListAgentTabs(ctx, "", true); err != nil || len(tabs.Tabs) != 0 {
		t.Fatalf("registration created tabs: %+v (%v)", tabs, err)
	}
	if ptys, err := cli.ListPTYSessions(ctx, client.ListPTYFilter{}); err != nil || len(ptys.Sessions) != 0 {
		t.Fatalf("registration created PTYs: %+v (%v)", ptys, err)
	}
}

func TestWorkspaceDiffReadsOnlyRegisteredWorkspaceWithoutCreatingTask(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h := newHarness(t, nil)
	cli := h.userClient()

	register := func(p string) string {
		t.Helper()
		ws, err := cli.EnsureWorkspace(ctx, p)
		testutil.NoError(t, err)
		return ws.ID
	}
	read := func(id string) protocol.WorkspaceDiffResponse {
		t.Helper()
		resp, err := cli.WorkspaceDiff(ctx, id)
		testutil.NoError(t, err)
		return *resp
	}

	if _, err := cli.WorkspaceDiff(ctx, "ws_unknown"); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("unregistered project: %v", err)
	}
	if _, err := cli.WorkspaceDiff(ctx, h.repo); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("path as ID: %v", err)
	}
	id := register(h.repo)
	if resp := read(id); resp.IsGit {
		t.Fatalf("ordinary dir reported as git: %+v", resp)
	}

	runGitInDir(t, h.repo, "init", "-b", "main")
	if resp := read(id); !resp.IsGit || resp.Diff.HeadSHA != "" || len(resp.Diff.ChangedFiles) != 0 || resp.Diff.Patch != "" {
		t.Fatalf("empty git repo: %+v", resp)
	}
	h.writeFile("initial.txt", "staged\n")
	runGitInDir(t, h.repo, "add", "initial.txt")
	h.writeFile("initial.txt", "staged\nunstaged\n")
	h.writeFile("new.txt", "untracked\n")
	if resp := read(id); !resp.IsGit || resp.Diff.HeadSHA != "" || !slices.Equal(resp.Diff.ChangedFiles, []string{"initial.txt", "new.txt"}) || !strings.Contains(resp.Diff.Patch, "+staged\n+unstaged\n") {
		t.Fatalf("unborn repo diff: %+v", resp)
	}

	scope := filepath.Join(h.repo, "scope")
	h.writeFile(filepath.Join(scope, "tracked.txt"), "original\n")
	runGitInDir(t, h.repo, "add", "initial.txt", "new.txt", "scope/tracked.txt")
	runGitInDir(t, h.repo, "commit", "-m", "initial commit")
	scopeID := register(scope)
	if resp := read(scopeID); !resp.IsGit || resp.Diff.HeadSHA == "" || len(resp.Diff.ChangedFiles) != 0 || resp.Diff.Patch != "" {
		t.Fatalf("clean git scope: %+v", resp)
	}
	if _, err := h.client(client.Options{WorkerID: "worker", WorkerToken: "token"}).WorkspaceDiff(ctx, scopeID); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("worker diff = %v, want forbidden", err)
	}

	h.writeFile("initial.txt", "outside\n")
	h.writeFile("scope/tracked.txt", "staged\n")
	runGitInDir(t, h.repo, "add", "scope/tracked.txt")
	h.writeFile("scope/tracked.txt", "staged\nunstaged\n")
	h.writeFile("scope/untracked.txt", "untracked\n")
	runGitInDir(t, h.repo, "config", "status.showUntrackedFiles", "no")
	indexPath := filepath.Join(h.repo, ".git", "index")
	before, err := os.ReadFile(indexPath)
	testutil.NoError(t, err)
	if resp := read(scopeID); !slices.Equal(resp.Diff.ChangedFiles, []string{"scope/tracked.txt", "scope/untracked.txt"}) || !strings.Contains(resp.Diff.Patch, "+staged\n+unstaged\n") || strings.Contains(resp.Diff.Patch, "initial.txt") {
		t.Fatalf("scoped diff: %+v", resp)
	}
	if after, err := os.ReadFile(indexPath); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("diff mutated git index: %v", err)
	}

	testutil.NoError(t, os.Rename(scope, scope+"-moved"))
	if _, err := cli.WorkspaceDiff(ctx, scopeID); !protocol.IsCode(err, protocol.ErrInternal) {
		t.Fatalf("moved dir: %v", err)
	}
	h.writeFile(".git/HEAD", "broken HEAD\n")
	if _, err := cli.WorkspaceDiff(ctx, id); !protocol.IsCode(err, protocol.ErrInternal) {
		t.Fatalf("corrupt HEAD: %v", err)
	}
	if tasks, err := cli.ListTasks(ctx, client.ListTasksFilter{IncludeWorkspaces: true}); err != nil || len(tasks.Tasks) != 0 || len(tasks.Workspaces) != 2 {
		t.Fatalf("diff created tasks: %+v (%v)", tasks, err)
	}
	if tabs, err := cli.ListAgentTabs(ctx, "", true); err != nil || len(tabs.Tabs) != 0 {
		t.Fatalf("diff created tabs: %+v (%v)", tabs, err)
	}
	if ptys, err := cli.ListPTYSessions(ctx, client.ListPTYFilter{}); err != nil || len(ptys.Sessions) != 0 {
		t.Fatalf("diff created PTYs: %+v (%v)", ptys, err)
	}
}
