package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/swarm"
)

func TestWorkerWorktreeSelectionUsesLinkedTaskRoot(t *testing.T) {
	ctx := t.Context()
	opened := make(chan swarm.SessionConfig, 8)
	_, cli, repo := startTestDaemon(t, func(cfg *Config) {
		cfg.Runtime = &callbackRuntime{onOpen: func(cfg swarm.SessionConfig) swarm.WorkerSession {
			opened <- cfg
			return &noopSession{id: "session-" + cfg.WorkerName}
		}}
	})
	initGitRepo(t, repo)
	linked := filepath.Join(filepath.Dir(repo), "linked-task")
	if out, err := exec.CommandContext(ctx, "git", "-C", repo, "worktree", "add", "-b", "task-base", linked).CombinedOutput(); err != nil {
		t.Fatalf("create linked task worktree: %v\n%s", err, out)
	}
	linked, err := filepath.EvalSymlinks(linked)
	if err != nil {
		t.Fatal(err)
	}
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: linked, Title: "Linked task", LeadAgent: protocol.AgentAntigravity,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		role      protocol.WorkerRole
		requested protocol.WorktreeMode
		mode      protocol.WorktreeMode
		scope     protocol.WorktreeScope
		reason    protocol.WorktreeReason
	}{
		{"first", protocol.RoleFixer, "", protocol.WorktreeAuto, protocol.WorktreeShared, protocol.WorktreeReasonAutoNoWriters},
		{"review", protocol.RoleVerifier, "", protocol.WorktreeAuto, protocol.WorktreeShared, protocol.WorktreeReasonAutoVerifier},
		{"second", protocol.RoleFixer, "", protocol.WorktreeAuto, protocol.WorktreeIsolated, protocol.WorktreeReasonAutoOtherWriter},
		{"shared", protocol.RoleFixer, protocol.WorktreeOff, protocol.WorktreeOff, protocol.WorktreeShared, protocol.WorktreeReasonModeOff},
		{"independent", protocol.RoleVerifier, protocol.WorktreeOn, protocol.WorktreeOn, protocol.WorktreeIsolated, protocol.WorktreeReasonModeOn},
		{"auto-review", protocol.RoleVerifier, protocol.WorktreeAuto, protocol.WorktreeAuto, protocol.WorktreeIsolated, protocol.WorktreeReasonAutoOtherWriter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{
				Name: tc.name, Role: tc.role, Worktree: tc.requested, ProfileID: "self",
			})
			if err != nil {
				t.Fatal(err)
			}
			check := func(w protocol.Worker) {
				t.Helper()
				if w.WorktreeRequested != tc.requested || w.WorktreeMode != tc.mode || w.WorktreeScope != tc.scope || w.WorktreeReason != tc.reason {
					t.Fatalf("unexpected selection: %+v", w)
				}
				if w.TaskRootGitKind != protocol.TaskRootGitLinkedWorktree || w.TaskRootBranch != "task-base" {
					t.Fatalf("expected the task checkout's original Git branch: %+v", w)
				}
				if tc.scope == protocol.WorktreeShared {
					if w.WorktreePath != linked || w.BranchName != "" {
						t.Fatalf("shared member should use the linked task checkout: %+v", w)
					}
				} else {
					wantBranch := "swarm/" + task.Task.ID + "/" + tc.name
					if w.WorktreePath == linked || w.BranchName != wantBranch {
						t.Fatalf("isolated member should have a dedicated checkout: %+v", w)
					}
					out, err := exec.CommandContext(ctx, "git", "-C", w.WorktreePath, "branch", "--show-current").Output()
					if err != nil || string(out) != wantBranch+"\n" {
						t.Fatalf("isolated checkout has branch %q, want %q (%v)", out, wantBranch, err)
					}
				}
			}
			check(resp.Worker)

			select {
			case cfg := <-opened:
				if cfg.WorkerID != resp.Worker.ID || cfg.Cwd != resp.Worker.WorktreePath {
					t.Fatalf("runtime did not start in reported directory: worker=%s cwd=%s", cfg.WorkerID, cfg.Cwd)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("runtime session did not open")
			}

			snap, err := cli.GetTask(ctx, task.Task.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, worker := range snap.Workers {
				if worker.ID == resp.Worker.ID {
					check(worker)
					return
				}
			}
			t.Fatalf("status omitted worker %s", resp.Worker.ID)
		})
	}

	if out, err := exec.CommandContext(ctx, "git", "-C", linked, "switch", "--detach").CombinedOutput(); err != nil {
		t.Fatalf("detach task worktree: %v\n%s", err, out)
	}
	detached, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{
		Name: "detached", Worktree: protocol.WorktreeOff, ProfileID: "self",
	})
	if err != nil {
		t.Fatal(err)
	}
	if detached.Worker.TaskRootGitKind != protocol.TaskRootGitLinkedWorktree || detached.Worker.TaskRootBranch != "" {
		t.Fatalf("expected detached HEAD to retain the linked worktree type: %+v", detached.Worker)
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", repo, "worktree", "remove", linked).CombinedOutput(); err != nil {
		t.Fatalf("remove linked task worktree: %v\n%s", err, out)
	}
	if _, err := os.Stat(linked); !os.IsNotExist(err) {
		t.Fatalf("linked worktree should be absent before querying history: %v", err)
	}
	snap, err := cli.GetTask(ctx, task.Task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Workers) != 7 {
		t.Fatalf("history should include all members: %+v", snap.Workers)
	}
	for _, w := range snap.Workers {
		wantBranch := "task-base"
		if w.ID == detached.Worker.ID {
			wantBranch = ""
		}
		if w.TaskRootGitKind != protocol.TaskRootGitLinkedWorktree || w.TaskRootBranch != wantBranch {
			t.Fatalf("task checkout at spawn must persist after branch change and removal: %+v", w)
		}
	}
}

func TestWorkerWorktreeSelectionRecordsNonGitFallback(t *testing.T) {
	ctx := t.Context()
	_, cli, dir := startTestDaemon(t, nil)
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: dir, Title: "Plain directory", LeadAgent: protocol.AgentAntigravity,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "second"} {
		if _, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{Name: name, ProfileID: "self"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{
		Name: "isolated", ProfileID: "self", Worktree: protocol.WorktreeOn,
	}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("forcing isolation outside Git should fail: %v", err)
	}
	snap, err := cli.GetTask(ctx, task.Task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Workers) != 3 {
		t.Fatalf("expected three worker records, got %+v", snap.Workers)
	}
	for _, w := range snap.Workers {
		switch w.Name {
		case "first":
			if w.WorktreeScope != protocol.WorktreeShared || w.WorktreeReason != protocol.WorktreeReasonAutoNoWriters {
				t.Fatalf("first worker already selected shared mode: %+v", w)
			}
		case "second":
			if w.WorktreeRequested != "" || w.WorktreeMode != protocol.WorktreeAuto || w.WorktreeScope != protocol.WorktreeShared ||
				w.WorktreeReason != protocol.WorktreeReasonGitUnavailable || w.WorktreePath != dir ||
				w.TaskRootGitKind != "" || w.TaskRootBranch != "" {
				t.Fatalf("second worker should report fallback to the actual shared directory: %+v", w)
			}
		case "isolated":
			if w.WorktreeRequested != protocol.WorktreeOn || w.WorktreeMode != protocol.WorktreeOn || w.WorktreeScope != "" ||
				w.WorktreeReason != "" || w.WorktreePath != "" || w.Status != protocol.WorkerFailed || w.LastError == "" {
				t.Fatalf("failed preparation should keep request and error without inventing a directory: %+v", w)
			}
		}
	}
}
