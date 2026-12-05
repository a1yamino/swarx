package daemon

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func TestWorkspaceDiffReadsOnlyRegisteredWorkspaceWithoutCreatingTask(t *testing.T) {
	srv, _, repo := startTestDaemon(t, nil)
	cli := client.New(client.Options{SocketPath: srv.SocketPath(), DisableAutoStart: true, InteractiveUser: true})
	defer cli.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	register := func(path string) string {
		t.Helper()
		ws, err := cli.EnsureWorkspace(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return ws.ID
	}
	read := func(id string) protocol.WorkspaceDiffResponse {
		t.Helper()
		resp, err := cli.WorkspaceDiff(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return *resp
	}

	if _, err := cli.WorkspaceDiff(ctx, "ws_unknown"); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("unregistered project: got %v, want not_found", err)
	}
	if _, err := cli.WorkspaceDiff(ctx, repo); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("workspace path as ID: got %v, want invalid_argument", err)
	}

	id := register(repo)
	if resp := read(id); resp.IsGit {
		t.Fatalf("ordinary directory: got %+v, want a non-Git workspace", resp)
	}

	runGitInDir(t, repo, "init", "-b", "main")
	if resp := read(id); !resp.IsGit || resp.Diff.HeadSHA != "" || len(resp.Diff.ChangedFiles) != 0 || resp.Diff.Patch != "" {
		t.Fatalf("empty Git repository: got %+v, want a clean Git workspace with no HEAD", resp)
	}
	write(filepath.Join(repo, "initial.txt"), "staged\n")
	runGitInDir(t, repo, "add", "initial.txt")
	write(filepath.Join(repo, "initial.txt"), "staged\nunstaged\n")
	write(filepath.Join(repo, "new.txt"), "untracked\n")
	if resp := read(id); !resp.IsGit || resp.Diff.HeadSHA != "" ||
		!slices.Equal(resp.Diff.ChangedFiles, []string{"initial.txt", "new.txt"}) ||
		!strings.Contains(resp.Diff.Patch, "+staged\n+unstaged\n") {
		t.Fatalf("unborn repository with changes: got %+v, want staged and unstaged patch and untracked name", resp)
	}

	scope := filepath.Join(repo, "scope")
	if err := os.Mkdir(scope, 0o700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(scope, "tracked.txt"), "original\n")
	runGitInDir(t, repo, "add", "initial.txt", "new.txt", "scope/tracked.txt")
	runGitInDir(t, repo, "commit", "-m", "initial commit")
	scopeID := register(scope)
	if resp := read(scopeID); !resp.IsGit || resp.Diff.HeadSHA == "" || len(resp.Diff.ChangedFiles) != 0 || resp.Diff.Patch != "" {
		t.Fatalf("clean Git directory: got %+v, want an existing HEAD and empty diff", resp)
	}
	worker := client.New(client.Options{SocketPath: srv.SocketPath(), DisableAutoStart: true, WorkerID: "worker", WorkerToken: "token"})
	defer worker.Close()
	if _, err := worker.WorkspaceDiff(ctx, scopeID); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("project diff as worker: got %v, want forbidden", err)
	}

	write(filepath.Join(repo, "initial.txt"), "outside the registered subdirectory\n")
	write(filepath.Join(scope, "tracked.txt"), "staged\n")
	runGitInDir(t, repo, "add", "scope/tracked.txt")
	write(filepath.Join(scope, "tracked.txt"), "staged\nunstaged\n")
	write(filepath.Join(scope, "untracked.txt"), "untracked\n")
	runGitInDir(t, repo, "config", "status.showUntrackedFiles", "no")
	indexPath := filepath.Join(repo, ".git", "index")
	before, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	resp := read(scopeID)
	if !slices.Equal(resp.Diff.ChangedFiles, []string{"scope/tracked.txt", "scope/untracked.txt"}) ||
		!strings.Contains(resp.Diff.Patch, "+staged\n+unstaged\n") ||
		strings.Contains(resp.Diff.Patch, "initial.txt") {
		t.Fatalf("scoped staged, unstaged and untracked changes: got %+v", resp)
	}
	after, err := os.ReadFile(indexPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("reading diff changed Git index: %v", err)
	}

	if err := os.Rename(scope, scope+"-moved"); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.WorkspaceDiff(ctx, scopeID); !protocol.IsCode(err, protocol.ErrInternal) {
		t.Fatalf("registered directory moved: got %v, want an error", err)
	}
	write(filepath.Join(repo, ".git", "HEAD"), "broken HEAD\n")
	if _, err := cli.WorkspaceDiff(ctx, id); !protocol.IsCode(err, protocol.ErrInternal) {
		t.Fatalf("corrupt Git metadata: got %v, want an error", err)
	}
	if tasks, err := cli.ListTasks(ctx, client.ListTasksFilter{IncludeWorkspaces: true}); err != nil || len(tasks.Tasks) != 0 || len(tasks.Workspaces) != 2 {
		t.Fatalf("diff changed workspace or task records: %+v, %v", tasks, err)
	}
	if tabs, err := cli.ListAgentTabs(ctx, "", true); err != nil || len(tabs.Tabs) != 0 {
		t.Fatalf("diff created agent tabs: %+v, %v", tabs, err)
	}
	if ptys, err := cli.ListPTYSessions(ctx, client.ListPTYFilter{}); err != nil || len(ptys.Sessions) != 0 {
		t.Fatalf("diff started PTY sessions: %+v, %v", ptys, err)
	}
}
