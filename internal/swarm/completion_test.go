package swarm

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestCompleteTaskWaitsForInFlightVerification(t *testing.T) {
	ctx := context.Background()
	promptStarted := make(chan struct{})
	releaseReport := make(chan struct{})
	reportResult := make(chan error, 1)
	var coord *Coordinator
	var submission protocol.SubmitVerifyResponse
	runtime := newScriptedRuntime(func(_ context.Context, cfg SessionConfig) (WorkerSession, error) {
		session := &scriptedSession{id: "session-" + cfg.WorkerID}
		if cfg.WorkerName == "qa" {
			session.onPrompt = func(ctx context.Context, text string, _ *scriptedSession) (TurnResult, error) {
				if !strings.Contains(text, "send for review after initial turn") {
					return TurnResult{StopReason: "end_turn"}, nil
				}
				close(promptStarted)
				select {
				case <-releaseReport:
				case <-ctx.Done():
					return TurnResult{}, ctx.Err()
				}
				_, err := coord.ReportVerify(ctx, cfg.TaskID, protocol.ReportVerifyRequest{
					VerifierID: cfg.WorkerID, TargetID: submission.Worker.ID, RefSHA: submission.RefSHA,
					SubmitPostSeq: submission.Post.Seq, Result: protocol.VerifyPass, Summary: "reproduced and checked",
				})
				reportResult <- err
				return TurnResult{StopReason: "end_turn"}, err
			}
		}
		return session, nil
	})
	coord, repoDir, _ := newTestCoordinator(t, runtime, nil, -1)
	created, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Preserve final report", Goal: "Close after verification", LeadAgent: protocol.AgentAntigravity,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := created.Task.ID
	spawn := func(name string, role protocol.WorkerRole) protocol.Worker {
		t.Helper()
		result, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{Name: name, Role: role, ProfileID: "self", Brief: "initial turn"})
		if err != nil {
			t.Fatal(err)
		}
		return result.Worker
	}
	fixer := spawn("fixer", protocol.RoleFixer)
	qa := spawn("qa", protocol.RoleVerifier)
	workersIdle := func() bool {
		fix, _ := coord.Store().GetWorker(ctx, fixer.ID)
		review, _ := coord.Store().GetWorker(ctx, qa.ID)
		return fix.Status == protocol.WorkerIdle && review.Status == protocol.WorkerIdle
	}
	waitUntil(t, 2*time.Second, "initial turns returned to idle", workersIdle)

	submission, err = coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{WorkerID: fixer.ID, Summary: "send for review after initial turn"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-promptStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("QA did not start reviewing the submission")
	}

	_, err = coord.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{CleanupForced: true})
	var blocked *protocol.Error
	if !errors.As(err, &blocked) || blocked.Code != protocol.ErrConflict ||
		!reflect.DeepEqual(blocked.Details["active_workers"], []string{"@qa (running)"}) {
		t.Fatalf("expected QA to block completion even when cleanup was forced, got %v", err)
	}
	pending, _ := blocked.Details["pending_submissions"].([]protocol.CompletionSubmit)
	if len(pending) != 1 || pending[0].Seq != submission.Post.Seq || pending[0].Verifier != qa.Name {
		t.Fatalf("wrong unresolved submissions: %+v", pending)
	}
	close(releaseReport)
	select {
	case err := <-reportResult:
		if err != nil {
			t.Fatalf("in-flight report could not finish: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("completion interrupted the in-flight verification")
	}
	waitUntil(t, 2*time.Second, "review turn returned to idle", workersIdle)
	completed, err := coord.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{})
	if err != nil || completed.Status != protocol.TaskCompleted {
		t.Fatalf("complete after report: %+v (%v)", completed, err)
	}
	posts, err := coord.Store().ListBoardPosts(ctx, taskID, submission.Post.Seq, 0)
	if err != nil || len(posts) != 2 || posts[0].Kind != protocol.PostVerifyPass || posts[1].Kind != protocol.PostTaskCompleted {
		t.Fatalf("expected the persisted verdict to precede completion, got %+v (%v)", posts, err)
	}
	workers, err := coord.Store().ListWorkers(ctx, taskID)
	if err != nil || len(workers) != 2 {
		t.Fatalf("list workers: %+v (%v)", workers, err)
	}
	for _, worker := range workers {
		if worker.Status != protocol.WorkerStopped || worker.LastError != "" {
			t.Fatalf("ordinary task completion was recorded as an error: %+v", worker)
		}
	}
}

func TestCompleteTaskRecordsLeadAcceptanceOfActualSubmission(t *testing.T) {
	ctx := context.Background()
	coord, repoDir, _ := newTestCoordinator(t, nil, nil, -1)
	created, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Lead review", Goal: "Record explicit acceptance", LeadAgent: protocol.AgentAntigravity,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := created.Task.ID
	fixer, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{Name: "fixer", ProfileID: "self", Brief: "deliver changes"})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{WorkerID: fixer.Worker.ID, Summary: "proposed changes"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: "lead", Kind: protocol.PostVerifyPass, Body: "invented verdict",
	}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("ordinary board message bypassed verdict provenance: %v", err)
	}
	misleading, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: "lead", Body: "claimed a verification result in progress text",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("normal completion accepted a text claim: %v", err)
	}
	if _, err := coord.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{AcceptSubmits: []int64{misleading.Post.Seq}, Reason: "reviewed"}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("accepted a post that was not a submission: %v", err)
	}
	if _, err := coord.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{AcceptSubmits: []int64{sub.Post.Seq}}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("accepted without a reason: %v", err)
	}
	if _, err := coord.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{
		AcceptSubmits: []int64{sub.Post.Seq}, Reason: "Lead ran the reported checks and inspected the diff",
	}); err != nil {
		t.Fatal(err)
	}
	snap, err := coord.GetTaskSnapshot(ctx, taskID)
	if err != nil || snap.Task.Status != protocol.TaskCompleted || snap.WorkerStates[0].UnverifiedSubmitSeq != 0 || snap.Workers[0].VerifiedSHA != "" {
		t.Fatalf("lead acceptance should clear the pending state without claiming independent verification: %+v (%v)", snap, err)
	}
	board, err := coord.ListBoardBySeqs(ctx, taskID, []int64{sub.Post.Seq, snap.LatestBoardSeq}, "")
	if err != nil || len(board.Posts) != 2 || board.Posts[0].Kind != protocol.PostSubmitVerify ||
		board.Posts[1].Kind != protocol.PostTaskCompleted || board.Posts[1].AuthorID != protocol.MemberLead ||
		!strings.Contains(board.Posts[1].Body, "Lead ran the reported checks") {
		t.Fatalf("expected the original post and auditable completion: %+v (%v)", board, err)
	}
}
