package swarm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestContextInjectionRestoresImplementationHandoff(t *testing.T) {
	ctx := context.Background()
	coord, task, prompts := newHandoffTask(t)
	old, _ := spawnHandoffWorker(t, coord, task.ID, "Round one brief")
	postHandoffAssignment(t, coord, old, protocol.AssignmentImplementation, "Round one formal requirements")
	if _, err := coord.CompleteTask(ctx, task.ID, protocol.CompleteTaskRequest{Interrupt: true, Reason: "Superseded scope"}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.ReopenTask(ctx, task.ID, protocol.ReopenTaskRequest{}); err != nil {
		t.Fatal(err)
	}
	worker, _ := spawnHandoffWorker(t, coord, task.ID, "Round two brief")
	if worker.ID == old.ID || worker.Name != old.Name || worker.Round == old.Round {
		t.Fatalf("expected distinct round identities for the same member name: old=%+v current=%+v", old, worker)
	}
	assignment := postHandoffAssignment(t, coord, worker, protocol.AssignmentImplementation, "Preserve escaping in the exporter")
	waitHandoffProcessed(t, coord, worker, assignment.Seq)
	sub, err := coord.SubmitVerify(ctx, task.ID, protocol.SubmitVerifyRequest{WorkerID: worker.ID, AssignmentSeq: assignment.Seq, Summary: "Submitted initial exporter change"})
	if err != nil {
		t.Fatal(err)
	}
	addHandoffTraffic(t, coord, task.ID)
	longNote := "Relevant note " + strings.Repeat("转义", 2000) + "tail of long note"
	note, err := coord.PostMessage(ctx, task.ID, protocol.PostMessageRequest{Kind: protocol.PostReply, Recipients: []string{worker.Name}, Body: longNote})
	if err != nil {
		t.Fatal(err)
	}
	waitHandoffProcessed(t, coord, worker, note.Post.Seq)
	retry := func() string {
		t.Helper()
		res, err := coord.RetryWorker(ctx, task.ID, worker.ID, protocol.RetryWorkerRequest{})
		if err != nil || res.Handoff != "context_injection" {
			t.Fatalf("retry must use context injection after session/load fails: %+v, %v", res, err)
		}
		return receiveHandoffPrompt(t, prompts)
	}
	prompt := retry()
	requireHandoffText(t, prompt, assignment.Body, fmt.Sprintf("assignment_seq=%d", assignment.Seq), "Round two brief",
		fmt.Sprintf("#%d [submit_verify]", sub.Post.Seq), sub.Post.Body, sub.RefSHA, "Await verification of this submission.",
		"Relevant note", "... (truncated)", "worker_read_board(seqs=[...])")
	for _, excluded := range []string{"Round one brief", "Round one formal requirements", "tail of long note", "Unrelated traffic"} {
		if strings.Contains(prompt, excluded) {
			t.Fatalf("handoff included %q", excluded)
		}
	}
	if !utf8.ValidString(prompt) {
		t.Fatal("handoff truncation split a UTF-8 character")
	}

	fail, err := coord.ReportVerify(ctx, task.ID, protocol.ReportVerifyRequest{
		VerifierID: protocol.MemberLead, TargetID: worker.ID, RefSHA: sub.RefSHA, SubmitPostSeq: sub.Post.Seq,
		Result: protocol.VerifyFail, Summary: "Restore quote escaping for empty values",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitHandoffProcessed(t, coord, worker, fail.Post.Seq)
	addHandoffTraffic(t, coord, task.ID)
	prompt = retry()
	requireHandoffText(t, prompt, assignment.Body, sub.Post.Body, fmt.Sprintf("#%d [verify_fail]", fail.Post.Seq), fail.Post.Body,
		fmt.Sprintf("worker_submit_verify(assignment_seq=%d, summary=...)", assignment.Seq))
	if strings.Contains(prompt, "Await verification of this submission.") {
		t.Fatal("the failed submission is still presented as awaiting verification")
	}
}

func TestContextInjectionRestoresReviewCheckpoint(t *testing.T) {
	ctx := context.Background()
	coord, task, prompts := newHandoffTask(t)
	if _, err := coord.SetProfile(ctx, protocol.SetProfileRequest{ID: "codex", Agent: "codex"}); err != nil {
		t.Fatal(err)
	}
	worker, workspace := spawnHandoffWorker(t, coord, task.ID, "Read project conventions")
	assignment := postHandoffAssignment(t, coord, worker, protocol.AssignmentReview, "Review boundary conditions and confirm the error case")
	waitHandoffProcessed(t, coord, worker, assignment.Seq)
	report := protocol.PostMessageRequest{AuthorID: worker.ID, AssignmentSeq: assignment.Seq, Result: protocol.VerifyPass, Body: "Original boundary check passed"}
	pass, err := coord.PostMessage(ctx, task.ID, report)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "inputs.txt"), []byte("changed after review"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.PostMessage(ctx, task.ID, report); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("changed review inputs must require a new checkpoint: %v", err)
	}
	board, err := coord.ListBoard(ctx, task.ID, pass.Post.Seq, 0, "")
	if err != nil || len(board.Posts) != 1 || board.Posts[0].Kind != protocol.PostMonitorPing {
		t.Fatalf("expected a recheck following the previous verdict: %+v, %v", board, err)
	}
	checkpoint := board.Posts[0]
	waitHandoffProcessed(t, coord, worker, checkpoint.Seq)
	addHandoffTraffic(t, coord, task.ID)
	res, err := coord.SwitchWorkerProfile(ctx, task.ID, worker.ID, protocol.SwitchProfileRequest{ProfileID: "codex"})
	if err != nil || res.Handoff != "context_injection" {
		t.Fatalf("cross-driver switch must use context injection: %+v, %v", res, err)
	}
	prompt := receiveHandoffPrompt(t, prompts)
	requireHandoffText(t, prompt, assignment.Body, fmt.Sprintf("#%d [review_pass]", pass.Post.Seq), pass.Post.Body,
		fmt.Sprintf("#%d [monitor_ping]", checkpoint.Seq), checkpoint.RefSHA, workspace,
		fmt.Sprintf("worker_post(assignment_seq=%d, review_seq=%d, result=pass|fail, body=...)", assignment.Seq, checkpoint.Seq))
	if strings.Contains(prompt, "Review passed for the recorded version.") {
		t.Fatal("the superseded pass is still presented as the current review")
	}
}

func newHandoffTask(t *testing.T) (*Coordinator, protocol.Task, <-chan string) {
	t.Helper()
	prompts := make(chan string, 1)
	runtime := newScriptedRuntime(func(_ context.Context, cfg SessionConfig) (WorkerSession, error) {
		if cfg.ResumeSessionID != "" {
			return nil, protocol.NewError(protocol.ErrConflict, "session/load unavailable")
		}
		return &scriptedSession{id: "test-native-session", driver: cfg.Profile.Agent, onPrompt: func(_ context.Context, prompt string, _ *scriptedSession) (TurnResult, error) {
			if strings.HasPrefix(prompt, "Context handoff") {
				prompts <- prompt
			}
			return TurnResult{StopReason: "end_turn"}, nil
		}}, nil
	})
	coord, workspace, _ := newTestCoordinator(t, runtime, newStubWorktree(), -1)
	created, err := coord.CreateTask(context.Background(), protocol.CreateTaskRequest{
		WorkspacePath: workspace, Title: "Handoff", Goal: "Continue current work", LeadAgent: protocol.AgentAntigravity,
		WorktreeMode: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatal(err)
	}
	return coord, created.Task, prompts
}

func spawnHandoffWorker(t *testing.T, coord *Coordinator, taskID, brief string) (protocol.Worker, string) {
	t.Helper()
	resp, err := coord.SpawnWorker(context.Background(), taskID, protocol.SpawnWorkerRequest{Name: "fixer", ProfileID: "self", Brief: brief})
	if err != nil {
		t.Fatal(err)
	}
	w := resp.Worker
	waitUntil(t, 2*time.Second, "initial worker idle", func() bool {
		worker, _ := coord.Store().GetWorker(context.Background(), w.ID)
		return worker.Status == protocol.WorkerIdle
	})
	return w, w.WorktreePath
}

func postHandoffAssignment(t *testing.T, coord *Coordinator, worker protocol.Worker, kind protocol.AssignmentType, body string) protocol.BoardPost {
	t.Helper()
	res, err := coord.PostMessage(context.Background(), worker.TaskID, protocol.PostMessageRequest{
		Kind: protocol.PostAssignment, Recipients: []string{worker.ID}, AssignmentType: kind, Body: body,
	})
	if err != nil {
		t.Fatal(err)
	}
	return res.Post
}

func addHandoffTraffic(t *testing.T, coord *Coordinator, taskID string) {
	t.Helper()
	for range 55 {
		if _, err := coord.PostMessage(context.Background(), taskID, protocol.PostMessageRequest{Kind: protocol.PostReply, Body: "Unrelated traffic"}); err != nil {
			t.Fatal(err)
		}
	}
}

func waitHandoffProcessed(t *testing.T, coord *Coordinator, worker protocol.Worker, seq int64) {
	t.Helper()
	waitUntil(t, 2*time.Second, "worker processed addressed board post", func() bool {
		cur, err := coord.Store().GetMemberCursor(context.Background(), worker.TaskID, worker.Name)
		return err == nil && cur.LastProcessedSeq >= seq
	})
}

func receiveHandoffPrompt(t *testing.T, prompts <-chan string) string {
	t.Helper()
	select {
	case prompt := <-prompts:
		return prompt
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not receive handoff prompt")
		return ""
	}
}

func requireHandoffText(t *testing.T, prompt string, expected ...string) {
	t.Helper()
	for _, text := range expected {
		if !strings.Contains(prompt, text) {
			t.Fatalf("handoff missing %q:\n%s", text, prompt)
		}
	}
}
