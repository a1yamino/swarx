package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/mcp"
	"github.com/a1yamino/swarx/internal/protocol"
)

func TestReviewAssignmentVerdictFromGeneralWorker(t *testing.T) {
	ctx := context.Background()
	srv, lead, repo := startTestDaemon(t, nil)
	root, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	task, err := lead.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repo, Title: "Review foreground changes", LeadAgent: protocol.AgentAntigravity, WorktreeMode: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := task.Task.ID
	spawn := func(name string) (protocol.SpawnWorkerResponse, *client.Client) {
		t.Helper()
		created, err := lead.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
			Name: name, Role: protocol.RoleGeneral, ProfileID: "self", Worktree: protocol.WorktreeOff,
		})
		if err != nil {
			t.Fatal(err)
		}
		token, ok := srv.Coordinator().WorkerToken(created.Worker.ID)
		if !ok {
			t.Fatalf("no token for %s", name)
		}
		worker := client.New(client.Options{SocketPath: srv.SocketPath(), DisableAutoStart: true, WorkerID: created.Worker.ID, WorkerToken: token})
		t.Cleanup(func() { _ = worker.Close() })
		return *created, worker
	}
	assign := func(name string) protocol.BoardPost {
		t.Helper()
		post, err := lead.PostMessage(ctx, taskID, protocol.PostMessageRequest{
			Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentReview, Recipients: []string{name}, Body: "Review lead's parser change",
		})
		if err != nil {
			t.Fatal(err)
		}
		if post.Post.Metadata["worktree_path"] != root || post.Post.Metadata["review_bound"] != true || !strings.HasPrefix(post.Post.RefSHA, "scope:") {
			t.Fatalf("review was not anchored before delivery: %+v", post.Post)
		}
		return post.Post
	}
	assertWait := func(since int64, want protocol.BoardPost, workerID string) {
		t.Helper()
		wake, err := lead.Wait(ctx, taskID, protocol.WaitRequest{SinceSeq: since, TimeoutSeconds: 1})
		if err != nil || wake.Event.Post == nil || wake.Event.Post.Seq != want.Seq || wake.Event.Post.Kind != want.Kind || wake.Event.WorkerID != workerID {
			t.Fatalf("lead did not receive review #%d: %+v (%v)", want.Seq, wake, err)
		}
	}
	reviewer, worker := spawn("qa")
	_, other := spawn("other")
	assignment := assign(reviewer.Worker.ID)
	seq := assignment.Seq
	pass := protocol.PostMessageRequest{
		AuthorID: reviewer.Worker.ID, AssignmentSeq: seq, Result: protocol.VerifyPass, Body: "  Checked valid and malformed parser inputs.  ",
		Metadata: map[string]any{"assignment_seq": seq + 100, "review_seq": seq + 100, "author_worker_id": "unrelated-worker", "worktree_path": "unrelated-workspace"},
	}
	for _, tc := range []struct {
		name string
		cli  *client.Client
		req  protocol.PostMessageRequest
		code protocol.ErrorCode
	}{
		{"public author spoof", lead, pass, protocol.ErrForbidden},
		{"other worker author spoof", other, pass, protocol.ErrForbidden},
		{"public derived kind", lead, protocol.PostMessageRequest{Kind: protocol.PostReviewPass, Body: pass.Body, Metadata: map[string]any{"assignment_seq": seq}}, protocol.ErrForbidden},
		{"wrong kind of referenced post", worker, protocol.PostMessageRequest{AssignmentSeq: reviewer.BriefPost.Seq, Result: protocol.VerifyPass, Body: pass.Body}, protocol.ErrInvalidArgument},
		{"missing post", worker, protocol.PostMessageRequest{AssignmentSeq: seq + 100, Result: protocol.VerifyPass, Body: pass.Body}, protocol.ErrInvalidArgument},
		{"missing result", worker, protocol.PostMessageRequest{AssignmentSeq: seq, Body: pass.Body}, protocol.ErrInvalidArgument},
		{"missing assignment", worker, protocol.PostMessageRequest{Result: protocol.VerifyPass, Body: pass.Body}, protocol.ErrInvalidArgument},
		{"negative review sequence", worker, protocol.PostMessageRequest{AssignmentSeq: seq, ReviewSeq: -1, Result: protocol.VerifyPass, Body: pass.Body}, protocol.ErrInvalidArgument},
		{"empty evidence", worker, protocol.PostMessageRequest{AssignmentSeq: seq, Result: protocol.VerifyPass, Body: "  "}, protocol.ErrInvalidArgument},
		{"caller-supplied anchor", worker, protocol.PostMessageRequest{AssignmentSeq: seq, Result: protocol.VerifyPass, Body: pass.Body, RefSHA: "made-up"}, protocol.ErrInvalidArgument},
		{"invalid recipient", worker, protocol.PostMessageRequest{AssignmentSeq: seq, Result: protocol.VerifyPass, Body: pass.Body, Recipients: []string{"all"}}, protocol.ErrInvalidArgument},
		{"forged recheck notice", lead, protocol.PostMessageRequest{AuthorID: protocol.MemberMonitor, Kind: protocol.PostMonitorPing, Body: "Review the new version", RefSHA: assignment.RefSHA, Recipients: []string{"qa"}, Metadata: map[string]any{"assignment_seq": seq, "review_bound": true, "worktree_path": root}}, protocol.ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.cli.PostMessage(ctx, taskID, tc.req); !protocol.IsCode(err, tc.code) {
				t.Fatalf("expected %s, got %v", tc.code, err)
			}
		})
	}
	workerMCP, err := mcp.NewServer(worker, mcp.Config{Mode: mcp.ModeWorker, TaskID: taskID, WorkerID: reviewer.Worker.ID})
	if err != nil {
		t.Fatal(err)
	}
	postViaMCP := func(args map[string]any) protocol.BoardPost {
		t.Helper()
		call, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
				"name": "worker_post", "arguments": args,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := workerMCP.HandleMessage(ctx, call)
		var toolReply struct {
			Result mcp.CallToolResult `json:"result"`
		}
		if err := json.Unmarshal(raw, &toolReply); err != nil || toolReply.Result.IsError || len(toolReply.Result.Content) != 1 {
			t.Fatalf("worker_post failed: %s (%v)", raw, err)
		}
		var result protocol.PostMessageResponse
		if err := json.Unmarshal([]byte(toolReply.Result.Content[0].Text), &result); err != nil {
			t.Fatal(err)
		}
		return result.Post
	}
	failure := postViaMCP(map[string]any{"assignment_seq": seq, "result": "fail", "body": "Parser accepted malformed input."})
	if failure.Kind != protocol.PostReviewFail || failure.Seq != seq+1 || failure.AuthorID != "qa" || failure.Metadata["assignment_seq"] != float64(seq) {
		t.Fatalf("incorrect persisted failure: %+v", failure)
	}
	assertWait(seq, failure, reviewer.Worker.ID)

	// Both requests race against the same failed assignment. Only one can resolve it.
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := worker.PostMessage(ctx, taskID, pass)
			errs <- err
		}()
	}
	first, second := <-errs, <-errs
	if first != nil {
		first, second = second, first
	}
	if first != nil || !protocol.IsCode(second, protocol.ErrConflict) {
		t.Fatalf("concurrent pass should append once: %v, %v", first, second)
	}
	board, err := lead.ListBoard(ctx, taskID, client.ListBoardOptions{SinceSeq: seq})
	if err != nil || len(board.Posts) != 2 {
		t.Fatalf("wanted only two review verdicts on the board: %+v (%v)", board, err)
	}
	passed := board.Posts[1]
	if passed.Kind != protocol.PostReviewPass || passed.AuthorID != "qa" || passed.Metadata["assignment_seq"] != float64(seq) || passed.Metadata["author_worker_id"] != reviewer.Worker.ID || passed.Body != strings.TrimSpace(pass.Body) || strings.Join(passed.Recipients, ",") != "lead" {
		t.Fatalf("incorrect persisted pass: %+v", passed)
	}
	if passed.RefSHA != assignment.RefSHA || passed.RefSHA != failure.RefSHA || passed.Metadata["review_seq"] != float64(seq) || passed.Metadata["worktree_path"] != root {
		t.Fatalf("verdicts did not record the assigned workspace version: assignment=%+v failure=%+v pass=%+v", assignment, failure, passed)
	}
	pass.Result = protocol.VerifyFail
	if _, err := worker.PostMessage(ctx, taskID, pass); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("a late failure changed a completed review for the same version: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "parser.txt"), []byte("changed after review"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.PostMessage(ctx, taskID, pass); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("stale verdict after a workspace edit should request a recheck, got %v", err)
	}
	recheckAfter := func(after, assignmentSeq int64) protocol.BoardPost {
		t.Helper()
		board, err := lead.ListBoard(ctx, taskID, client.ListBoardOptions{SinceSeq: after})
		if err != nil || len(board.Posts) != 1 {
			t.Fatalf("wanted only a recheck notice after #%d: %+v (%v)", after, board, err)
		}
		notice := board.Posts[0]
		if notice.Kind != protocol.PostMonitorPing || notice.AuthorID != protocol.MemberMonitor || notice.Metadata["assignment_seq"] != float64(assignmentSeq) || notice.Metadata["review_bound"] != true || notice.Metadata["worktree_path"] != root {
			t.Fatalf("incorrect recheck notice: %+v", notice)
		}
		return notice
	}
	recheck := recheckAfter(passed.Seq, seq)
	for _, reviewSeq := range []int64{0, seq} {
		pass.ReviewSeq = reviewSeq
		if _, err := worker.PostMessage(ctx, taskID, pass); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("recheck incorrectly accepted review_seq=%d: %v", reviewSeq, err)
		}
	}
	newFailure := postViaMCP(map[string]any{"assignment_seq": seq, "review_seq": recheck.Seq, "result": "fail", "body": "Parser still accepted malformed input after the edit."})
	if newFailure.Kind != protocol.PostReviewFail || newFailure.RefSHA != recheck.RefSHA || newFailure.RefSHA == passed.RefSHA || newFailure.Metadata["review_seq"] != float64(recheck.Seq) {
		t.Fatalf("fresh verdict did not bind the recheck version: %+v", newFailure)
	}
	pass.ReviewSeq = recheck.Seq
	pass.Result = protocol.VerifyPass
	newPass, err := worker.PostMessage(ctx, taskID, pass)
	if err != nil || newPass.Post.Kind != protocol.PostReviewPass || newPass.Post.RefSHA != newFailure.RefSHA {
		t.Fatalf("a failed review could not pass on recheck: %+v (%v)", newPass, err)
	}
	pending := assign(reviewer.Worker.ID)
	if err := os.WriteFile(filepath.Join(repo, "parser.txt"), []byte("changed before the first verdict"), 0o644); err != nil {
		t.Fatal(err)
	}
	pass.AssignmentSeq, pass.ReviewSeq = pending.Seq, 0
	if _, err := worker.PostMessage(ctx, taskID, pass); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("initial verdict falsely signed newer content: %v", err)
	}
	newNotice := recheckAfter(pending.Seq, pending.Seq)
	if newNotice.RefSHA == pending.RefSHA {
		t.Fatalf("recheck reused the old version: %+v", newNotice)
	}
	if err := os.WriteFile(filepath.Join(repo, "parser.txt"), []byte("changed after review"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.PostMessage(ctx, taskID, pass); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("reverting content unexpectedly accepted the superseded review: %v", err)
	}
	pass.ReviewSeq = newNotice.Seq
	if _, err := worker.PostMessage(ctx, taskID, pass); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("reverting content did not trigger a new recheck for the current review: %v", err)
	}
	latestNotice := recheckAfter(newNotice.Seq, pending.Seq)
	if latestNotice.RefSHA != pending.RefSHA {
		t.Fatalf("reverted content should bind the original version under the new sequence: %+v", latestNotice)
	}
	for _, reviewSeq := range []int64{0, pending.Seq, newNotice.Seq} {
		pass.ReviewSeq = reviewSeq
		if _, err := worker.PostMessage(ctx, taskID, pass); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("reverted workspace accepted a receipt for superseded review_seq=%d: %v", reviewSeq, err)
		}
	}
	pass.ReviewSeq = 0
	if _, err := lead.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{Interrupt: true, Reason: "End first round"}); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.PostMessage(ctx, taskID, pass); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("completed task accepted a late verdict: %v", err)
	}
	if _, err := lead.ReopenTask(ctx, taskID, protocol.ReopenTaskRequest{}); err != nil {
		t.Fatal(err)
	}
	newReviewer, newWorker := spawn("qa")
	if _, err := newWorker.PostMessage(ctx, taskID, pass); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("worker with reused name reported on an old round's assignment: %v", err)
	}
	current := assign(newReviewer.Worker.ID)
	pass.AssignmentSeq = current.Seq
	if _, err := worker.PostMessage(ctx, taskID, pass); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("old worker token reported on the new round's assignment: %v", err)
	}
	lastVerdict, err := newWorker.PostMessage(ctx, taskID, pass)
	if err != nil {
		t.Fatal(err)
	}
	// Older daemons allowed workspace references and arbitrary metadata on
	// assignments, but did not bind the version before delivering the work.
	legacy, err := srv.store.AppendBoardPost(ctx, protocol.BoardPost{
		TaskID: taskID, AuthorID: protocol.MemberLead, Kind: protocol.PostAssignment, Recipients: []string{"qa"},
		Body: "Review the previous parser change", RefSHA: current.RefSHA, Metadata: current.Metadata,
	})
	if err != nil {
		t.Fatal(err)
	}
	// This pass was written by an old daemon after it observed the workspace at
	// report time. Even a matching hash must not close the task after upgrade.
	legacyPass, err := srv.store.AppendBoardPost(ctx, protocol.BoardPost{
		TaskID: taskID, AuthorID: "qa", Kind: protocol.PostReviewPass, Recipients: []string{protocol.MemberLead},
		RefSHA: current.RefSHA, Body: "Previously passed", Metadata: map[string]any{
			"assignment_seq": legacy.Seq, "review_seq": legacy.Seq, "review_bound": true, "author_worker_id": newReviewer.Worker.ID, "worktree_path": root,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := srv.cfg
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	restored, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restored.Shutdown(ctx) })
	assertWait(failure.Seq, passed, reviewer.Worker.ID)
	assertWait(pass.AssignmentSeq, lastVerdict.Post, newReviewer.Worker.ID)
	if _, err := lead.RetryWorker(ctx, taskID, newReviewer.Worker.ID, protocol.RetryWorkerRequest{}); err != nil {
		t.Fatal(err)
	}
	token, ok := restored.Coordinator().WorkerToken(newReviewer.Worker.ID)
	if !ok {
		t.Fatal("resumed reviewer has no token")
	}
	resumed := client.New(client.Options{SocketPath: restored.SocketPath(), DisableAutoStart: true, WorkerID: newReviewer.Worker.ID, WorkerToken: token})
	t.Cleanup(func() { _ = resumed.Close() })
	pass.AssignmentSeq = legacy.Seq
	waitForIdleAfterPost(t, restored, taskID, newReviewer.Worker.Name, legacy.Seq)
	if _, err := lead.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("legacy pass #%d cleared a current review: %v", legacyPass.Seq, err)
	}
	if _, err := resumed.PostMessage(ctx, taskID, pass); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("legacy assignment was trusted based on caller-supplied metadata and ref_sha: %v", err)
	}
	legacyNotice := recheckAfter(legacyPass.Seq, legacy.Seq)
	pass.ReviewSeq = legacyNotice.Seq
	recovered, err := resumed.PostMessage(ctx, taskID, pass)
	if err != nil || recovered.Post.Kind != protocol.PostReviewPass || recovered.Post.RefSHA != current.RefSHA || recovered.Post.Metadata["review_seq"] != float64(legacyNotice.Seq) {
		t.Fatalf("legacy assignment did not recover through a versioned recheck: %+v (%v)", recovered, err)
	}
}
