package swarm

import (
	"context"
	"errors"
	"path/filepath"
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

func TestReopenCompletedTaskIsolatesRoundsAndSameNameMembersAcrossRestart(t *testing.T) {
	ctx := context.Background()
	woke := make(chan string, 8)
	runtime := newScriptedRuntime(func(_ context.Context, cfg SessionConfig) (WorkerSession, error) {
		return &scriptedSession{
			id: "sess-" + cfg.WorkerID,
			onPrompt: func(_ context.Context, text string, _ *scriptedSession) (TurnResult, error) {
				woke <- cfg.WorkerID + ":" + cfg.WorkerName + ":" + text
				return TurnResult{StopReason: "end_turn"}, nil
			},
		}, nil
	})
	wt := newStubWorktree()
	coord, repoDir, homeDir := newTestCoordinator(t, runtime, wt, -1)
	created, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Multi-round work", Goal: "Round 1 goal", LeadAgent: protocol.AgentAntigravity,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := created.Task.ID

	// Round 1: fixer + verifier complete and close the task.
	f1, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "round 1 fix", Verifier: "verifier"})
	if err != nil {
		t.Fatal(err)
	}
	v1, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "round 1 verify"})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "round 1 workers idle", func() bool {
		a, _ := coord.Store().GetWorker(ctx, f1.Worker.ID)
		b, _ := coord.Store().GetWorker(ctx, v1.Worker.ID)
		return a.Status == protocol.WorkerIdle && b.Status == protocol.WorkerIdle
	})

	sub1, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{WorkerID: f1.Worker.ID, Summary: "round 1 submit"})
	if err != nil {
		t.Fatal(err)
	}
	// Wait for the async @verifier wake triggered by SubmitVerify (with Verifier:"verifier")
	// to complete so @verifier does not enter a turn concurrently with CompleteTask.
	select {
	case msg := <-woke:
		if !strings.HasPrefix(msg, v1.Worker.ID+":") {
			// Drain any initial turn if buffered, then wait for v1 submit notification.
			select {
			case <-woke:
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for verifier wake after SubmitVerify")
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for verifier wake after SubmitVerify")
	}
	if _, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: v1.Worker.ID, TargetID: f1.Worker.ID, RefSHA: sub1.RefSHA,
		SubmitPostSeq: sub1.Post.Seq, Result: protocol.VerifyPass, Summary: "round 1 verified",
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "round 1 verifier idle before completion", func() bool {
		b, _ := coord.Store().GetWorker(ctx, v1.Worker.ID)
		return b.Status == protocol.WorkerIdle
	})
	if _, err := coord.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{Summary: "round 1 done"}); err != nil {
		t.Fatalf("complete round 1: %v", err)
	}

	before, err := coord.GetTaskSnapshot(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{Body: "follow up", Recipients: []string{"fixer"}}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("automatic reopen addressed to prior-round worker: %v", err)
	}
	after, err := coord.GetTaskSnapshot(ctx, taskID)
	if err != nil || after.Task.Status != protocol.TaskCompleted || after.Task.Round != 1 || after.LatestBoardSeq != before.LatestBoardSeq {
		t.Fatalf("invalid post reopened task: %+v (%v)", after, err)
	}

	// Reopen in-place for Round 2 with a new goal.
	snap2, err := coord.ReopenTask(ctx, taskID, protocol.ReopenTaskRequest{Reason: "follow-up polish", Goal: "Round 2 goal"})
	if err != nil {
		t.Fatalf("ReopenTask: %v", err)
	}
	if snap2.Task.Status != protocol.TaskActive || snap2.Task.Round != 2 || snap2.Task.Goal != "Round 2 goal" {
		t.Fatalf("unexpected reopened snapshot: %+v", snap2.Task)
	}

	// Drain round 1 wakeup tokens before Round 2 actions.
	for len(woke) > 0 {
		<-woke
	}

	// Spawn fresh @fixer and @verifier with the exact same names in Round 2.
	f2, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "round 2 fix", Verifier: "verifier"})
	if err != nil {
		t.Fatalf("spawn round 2 fixer: %v", err)
	}
	v2, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "round 2 verify"})
	if err != nil {
		t.Fatalf("spawn round 2 verifier: %v", err)
	}
	if f2.Worker.Round != 2 || v2.Worker.Round != 2 || f2.Worker.ID == f1.Worker.ID {
		t.Fatalf("expected distinct round 2 workers, f1=%+v f2=%+v", f1.Worker, f2.Worker)
	}
	waitUntil(t, 2*time.Second, "round 2 workers idle", func() bool {
		a, _ := coord.Store().GetWorker(ctx, f2.Worker.ID)
		b, _ := coord.Store().GetWorker(ctx, v2.Worker.ID)
		return a.Status == protocol.WorkerIdle && b.Status == protocol.WorkerIdle
	})

	if _, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{Recipients: []string{f1.Worker.ID}, Body: "stale ID"}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("stale worker ID routed to same-name worker: %v", err)
	}
	// @all broadcast in Round 2 must never wake Round 1 stopped workers.
	if _, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"all"}, Body: "round 2 check-in",
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	for len(woke) > 0 {
		msg := <-woke
		if strings.HasPrefix(msg, f1.Worker.ID+":") || strings.HasPrefix(msg, v1.Worker.ID+":") {
			t.Fatalf("@all woke prior-round worker: %s", msg)
		}
	}

	// Round 2 submission cannot be satisfied by Round 1 pass, and must verify cleanly in Round 2.
	sub2, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{WorkerID: f2.Worker.ID, Summary: "round 2 submit"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected unverified Round 2 submit to block CompleteTask, got %v", err)
	}
	if _, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: v2.Worker.ID, TargetID: f2.Worker.ID, RefSHA: sub2.RefSHA,
		SubmitPostSeq: sub2.Post.Seq, Result: protocol.VerifyPass, Summary: "round 2 verified",
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "round 2 verifier idle", func() bool {
		b, _ := coord.Store().GetWorker(ctx, v2.Worker.ID)
		return b.Status == protocol.WorkerIdle
	})

	// Cold daemon restart before final CompleteTask: prior-round workers must remain stopped, round=2 preserved.
	coord.Close()
	coord2, err := New(Config{
		Store:              coord.Store(),
		Runtime:            runtime,
		Worktree:           wt,
		GlobalProfilesPath: filepath.Join(filepath.Dir(homeDir), "config", "profiles.yaml"),
		GlobalPolicyPath:   filepath.Join(filepath.Dir(homeDir), "config", "policy.yaml"),
		HomeDir:            homeDir,
		LookPath: fakeLookPath(map[string]string{
			"agy":       "/opt/homebrew/bin/agy",
			"codex":     "/opt/homebrew/bin/codex",
			"codex-acp": "/opt/homebrew/bin/codex-acp",
		}),
		MonitorInterval: -1,
	})
	if err != nil {
		t.Fatalf("rehydrate coordinator: %v", err)
	}
	defer coord2.Close()
	rehydratedSnap, err := coord2.GetTaskSnapshot(ctx, taskID)
	if err != nil || rehydratedSnap.Task.Round != 2 || rehydratedSnap.Task.Status != protocol.TaskActive {
		t.Fatalf("unexpected post-restart snapshot: %+v (%v)", rehydratedSnap, err)
	}
	r1Fix, _ := coord2.Store().GetWorker(ctx, f1.Worker.ID)
	if r1Fix.Status != protocol.WorkerStopped || r1Fix.Round != 1 {
		t.Fatalf("expected Round 1 fixer to remain stopped at round 1 after restart, got %+v", r1Fix)
	}
	if _, err := coord2.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{Summary: "round 2 done"}); err != nil {
		t.Fatalf("complete round 2 after restart: %v", err)
	}

	// Terminal tasks (cancelled/failed) must still reject ReopenTask with ErrConflict.
	cancelled, err := coord2.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Cancelled work", Goal: "cancel me", LeadAgent: protocol.AgentAntigravity,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord2.CancelTask(ctx, cancelled.Task.ID, protocol.CancelTaskRequest{Reason: "abort"}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord2.ReopenTask(ctx, cancelled.Task.ID, protocol.ReopenTaskRequest{Reason: "should fail"}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict reopening cancelled task, got %v", err)
	}
}

func TestNewAssignmentCannotSupersedeAnotherAssignmentsSubmission(t *testing.T) {
	worker := protocol.Worker{ID: "member1", Name: "sol"}
	assignment := func(seq int64) protocol.BoardPost {
		return protocol.BoardPost{Seq: seq, Kind: protocol.PostAssignment, AuthorID: protocol.MemberLead, Recipients: []string{worker.Name}, Metadata: map[string]any{"assignment_type": "implementation", "target_worker_id": worker.ID, "target_worker_name": worker.Name}}
	}
	submit := func(seq, assignmentSeq int64) protocol.BoardPost {
		return protocol.BoardPost{Seq: seq, Kind: protocol.PostSubmitVerify, AuthorID: worker.Name, Recipients: []string{protocol.MemberLead}, Metadata: map[string]any{"assignment_seq": assignmentSeq, "author_worker_id": worker.ID}}
	}
	history := []protocol.BoardPost{assignment(1), submit(2, 1), assignment(3)}
	if err := checkSubmissionAssignment(history, worker.ID, 1); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("late retry from first assignment could deliver the second: %v", err)
	}
	history = append(history, submit(4, 3), submit(5, 3))
	req := protocol.CompleteTaskRequest{AcceptSubmits: []int64{5}, Reason: "Reviewed latest output"}
	if err := reviewTaskCompletion(req, &protocol.BoardPost{}, []protocol.Worker{worker}, history, integrationReview{}, nil); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "#2 @sol") {
		t.Fatalf("the first assignment should still need acceptance: %v", err)
	}
	req.AcceptSubmits = []int64{2, 5}
	if err := reviewTaskCompletion(req, &protocol.BoardPost{}, []protocol.Worker{worker}, history, integrationReview{}, nil); err != nil {
		t.Fatal(err)
	}
}
