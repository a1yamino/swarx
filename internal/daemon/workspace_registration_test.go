//go:build darwin || linux

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func TestEnsureWorkspaceRegistersOnlyTheProject(t *testing.T) {
	srv, lead, root := startTestDaemon(t, nil)
	cli := client.New(client.Options{SocketPath: srv.SocketPath(), DisableAutoStart: true, InteractiveUser: true})
	defer cli.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	initGitRepo(t, root)
	linked := filepath.Join(filepath.Dir(root), "linked checkout")
	runGitInDir(t, root, "worktree", "add", "--detach", linked)
	projectPath, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "existing file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", ".", filepath.Join(root, "missing"), file} {
		if _, err := cli.EnsureWorkspace(ctx, path); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("EnsureWorkspace(%q) = %v, want invalid argument", path, err)
		}
	}
	worker := client.New(client.Options{SocketPath: srv.SocketPath(), DisableAutoStart: true, WorkerID: "worker", WorkerToken: "token"})
	defer worker.Close()
	for name, caller := range map[string]*client.Client{"lead": lead, "worker": worker} {
		if _, err := caller.EnsureWorkspace(ctx, root); !protocol.IsCode(err, protocol.ErrForbidden) {
			t.Fatalf("EnsureWorkspace as %s = %v, want forbidden", name, err)
		}
	}
	initial, err := cli.ListTasks(ctx, client.ListTasksFilter{IncludeWorkspaces: true})
	if err != nil || len(initial.Workspaces) != 0 {
		t.Fatalf("rejected requests registered a workspace: %+v, %v", initial, err)
	}

	events, err := cli.SubscribeEvents(ctx, client.SubscribeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	main, err := cli.EnsureWorkspace(ctx, root)
	if err != nil || main.ID == "" || main.RootPath != root || main.ProjectPath != projectPath {
		t.Fatalf("EnsureWorkspace(%q) = %+v, %v", root, main, err)
	}
	select {
	case ev, ok := <-events.Events():
		if !ok || ev.Type != protocol.StreamTaskListUpdated || ev.TaskID != "" {
			t.Fatalf("registration event = %+v, want global task list update", ev)
		}
	case <-ctx.Done():
		t.Fatal("workspace registration did not publish a list update")
	}
	if repeated, err := cli.EnsureWorkspace(ctx, root+string(os.PathSeparator)+"."); err != nil || repeated.ID != main.ID {
		t.Fatalf("selecting the same directory created a different workspace: %+v, %v", repeated, err)
	}
	other, err := cli.EnsureWorkspace(ctx, linked)
	if err != nil || other.ID == "" || other.ID == main.ID || other.RootPath != linked || other.ProjectPath != projectPath {
		t.Fatalf("registering linked checkout = %+v, %v, want a separate workspace in project %q", other, err, projectPath)
	}

	list, err := cli.ListTasks(ctx, client.ListTasksFilter{IncludeWorkspaces: true})
	if err != nil || len(list.Tasks) != 0 || len(list.Workspaces) != 2 {
		t.Fatalf("task list after registration = %+v, %v", list, err)
	}
	for _, ws := range list.Workspaces {
		if (ws.ID != main.ID && ws.ID != other.ID) || ws.ProjectPath != projectPath {
			t.Fatalf("listed workspace = %+v, want a registered workspace in project %q", ws, projectPath)
		}
	}
	if tabs, err := cli.ListAgentTabs(ctx, "", true); err != nil || len(tabs.Tabs) != 0 {
		t.Fatalf("agent tabs after registration = %+v, %v", tabs, err)
	}
	if ptys, err := cli.ListPTYSessions(ctx, client.ListPTYFilter{}); err != nil || len(ptys.Sessions) != 0 {
		t.Fatalf("PTY sessions after registration = %+v, %v", ptys, err)
	}
}
