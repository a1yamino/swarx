package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestDaemonLeadCompletionChecksSubmissionAnchor(t *testing.T) {
	for _, mode := range []protocol.WorktreeMode{protocol.WorktreeOff, protocol.WorktreeOn} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := context.Background()
			_, lead, repoDir := startTestDaemon(t, nil)
			initGitRepo(t, repoDir)
			if err := os.WriteFile(filepath.Join(repoDir, "value.go"), []byte("package demo\nconst Version = 0\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGitInDir(t, repoDir, "add", "value.go")
			runGitInDir(t, repoDir, "commit", "-m", "track test source")
			task, err := lead.CreateTask(ctx, protocol.CreateTaskRequest{
				WorkspacePath: repoDir, Title: "Lead acceptance", Goal: "Accept only the reviewed source version",
				LeadAgent: protocol.AgentAntigravity, WorktreeMode: mode,
			})
			if err != nil {
				t.Fatal(err)
			}
			taskID := task.Task.ID
			fixer, err := lead.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
				Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "Update tracked source",
				VerifyPaths: []string{"value.go"},
			})
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				snap, err := lead.GetTask(ctx, taskID)
				if err != nil {
					t.Fatal(err)
				}
				if snap.Workers[0].Status == protocol.WorkerIdle {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("worker did not become idle: %+v", snap.Workers[0])
				}
				time.Sleep(10 * time.Millisecond)
			}
			source := filepath.Join(fixer.Worker.WorktreePath, "value.go")
			writeSource := func(contents string) {
				t.Helper()
				if err := os.WriteFile(source, []byte(contents), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			submit := func() *protocol.SubmitVerifyResponse {
				t.Helper()
				sub, err := lead.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{WorkerID: fixer.Worker.ID, Summary: "review this revision"})
				if err != nil || sub.RefSHA == "" {
					t.Fatalf("submit anchored changes: %+v (%v)", sub, err)
				}
				return sub
			}
			writeSource("package demo\nconst Version = 1\n")
			first := submit()
			writeSource("package demo\nconst Version = 2\n")
			accept := protocol.CompleteTaskRequest{AcceptSubmits: []int64{first.Post.Seq}, Reason: "reviewed the source"}
			if _, err := lead.CompleteTask(ctx, taskID, accept); !protocol.IsCode(err, protocol.ErrSHADrift) {
				t.Fatalf("completion must reject a changed tracked source file: %v", err)
			}
			snap, err := lead.GetTask(ctx, taskID)
			if err != nil || snap.Task.Status != protocol.TaskActive || snap.LatestBoardSeq != first.Post.Seq ||
				snap.Workers[0].Status != protocol.WorkerIdle {
				t.Fatalf("drift must keep the task and worker open without a completion post: %+v (%v)", snap, err)
			}
			second := submit()
			if mode == protocol.WorktreeOff {
				if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# unrelated change\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			accept.AcceptSubmits = []int64{second.Post.Seq}
			if completed, err := lead.CompleteTask(ctx, taskID, accept); err != nil || completed.Status != protocol.TaskCompleted {
				t.Fatalf("fresh submission should complete: %+v (%v)", completed, err)
			}
		})
	}
}
