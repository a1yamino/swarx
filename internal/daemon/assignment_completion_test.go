package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func TestAssignmentRequiresItsOwnDeliveryAndReview(t *testing.T) {
	ctx := t.Context()
	srv, lead, root := startTestDaemon(t, nil)
	initGitRepo(t, root)
	task, err := lead.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: root, Title: "Reassign research members", LeadAgent: "agy", WorktreeMode: protocol.WorktreeOff})
	if err != nil {
		t.Fatal(err)
	}
	id := task.Task.ID
	spawn := func(name string) *client.Client {
		t.Helper()
		member, err := lead.SpawnWorker(ctx, id, protocol.SpawnWorkerRequest{Name: name, ProfileID: "self", VerifyPaths: []string{"original-scope.txt"}})
		if err != nil {
			t.Fatal(err)
		}
		token, ok := srv.Coordinator().WorkerToken(member.Worker.ID)
		if !ok {
			t.Fatal("missing worker token")
		}
		c := client.New(client.Options{SocketPath: srv.SocketPath(), DisableAutoStart: true, WorkerID: member.Worker.ID, WorkerToken: token})
		t.Cleanup(func() { c.Close() })
		return c
	}
	writer, reviewer := spawn("writer"), spawn("reviewer")
	assign := func(name string, kind protocol.AssignmentType) int64 {
		t.Helper()
		r, err := lead.PostMessage(ctx, id, protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: kind, Recipients: []string{name}, Body: "Implement or review the new CLI output"})
		if err != nil {
			t.Fatal(err)
		}
		return r.Post.Seq
	}
	writeSeq := assign("writer", protocol.AssignmentImplementation)
	reviewSeq := assign("reviewer", protocol.AssignmentReview)
	waitForIdleAfterPost(t, srv, id, "writer", writeSeq)
	waitForIdleAfterPost(t, srv, id, "reviewer", reviewSeq)
	if _, err := writer.PostMessage(ctx, id, protocol.PostMessageRequest{Body: "done", Kind: protocol.PostReply}); err != nil {
		t.Fatal(err)
	}
	var reviewVersion int64
	report := func(result protocol.VerifyResult, body string) {
		t.Helper()
		if _, err := reviewer.PostMessage(ctx, id, protocol.PostMessageRequest{AssignmentSeq: reviewSeq, ReviewSeq: reviewVersion, Result: result, Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	report(protocol.VerifyFail, "Missing output for the empty input")
	blocked := func(req protocol.CompleteTaskRequest, expected string) {
		t.Helper()
		_, err := lead.CompleteTask(ctx, id, req)
		if !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), expected) {
			t.Fatalf("wanted %s blocker, got %v", expected, err)
		}
	}
	blocked(protocol.CompleteTaskRequest{}, "outstanding assignments")
	submit := func(seq int64) (*protocol.SubmitVerifyResponse, error) {
		return writer.SubmitVerify(ctx, id, protocol.SubmitVerifyRequest{AssignmentSeq: seq, Summary: "Added CLI output"})
	}
	if _, err := submit(0); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("untagged delivery cleared formal assignment: %v", err)
	}
	if _, err := submit(reviewSeq); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("unrelated delivery accepted: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "new-cli-output.txt"), []byte("first"), 0644); err != nil {
		t.Fatal(err)
	}
	sub, err := submit(writeSeq)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := lead.GetTask(ctx, id)
	if err != nil || len(snap.PendingAssignments) != 1 || snap.PendingAssignments[0].Seq != reviewSeq {
		t.Fatalf("wrong outstanding work: %+v %v", snap, err)
	}
	accept := protocol.CompleteTaskRequest{AcceptSubmits: []int64{sub.Post.Seq}, Reason: "Read submitted output"}
	reminders := func() []protocol.BoardPost {
		t.Helper()
		history, err := lead.ListBoard(ctx, id, client.ListBoardOptions{SinceSeq: reviewSeq})
		if err != nil {
			t.Fatal(err)
		}
		var out []protocol.BoardPost
		for _, p := range history.Posts {
			if p.Kind == protocol.PostMonitorPing && p.Metadata["assignment_seq"] == float64(reviewSeq) && len(p.Recipients) == 1 && p.Recipients[0] == "reviewer" {
				out = append(out, p)
			}
		}
		return out
	}
	if _, err := lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{AcceptSubmits: []int64{-1}, Reason: "invalid"}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("malformed acceptance: %v", err)
	}
	blocked(protocol.CompleteTaskRequest{}, "unresolved submissions")
	if len(reminders()) != 0 {
		t.Fatal("invalid acceptance or pending submission enqueued a recheck")
	}
	refresh := func(count int) int64 {
		t.Helper()
		if _, err := lead.CompleteTask(ctx, id, accept); !protocol.IsCode(err, protocol.ErrSHADrift) {
			t.Fatalf("wanted review drift: %v", err)
		}
		posts := reminders()
		if len(posts) != count {
			t.Fatalf("wanted %d rechecks, got %+v", count, posts)
		}
		waitForIdleAfterPost(t, srv, id, "reviewer", posts[count-1].Seq)
		return posts[count-1].Seq
	}
	reviewVersion = refresh(1)
	report(protocol.VerifyPass, "Confirmed output on empty input")
	if err := os.WriteFile(filepath.Join(root, "new-cli-output.txt"), []byte("revised"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := lead.CompleteTask(ctx, id, accept); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("expected submission drift: %v", err)
	}
	if len(reminders()) != 1 {
		t.Fatal("stale implementation submission caused a recheck of the wrong candidate")
	}
	sub, err = submit(writeSeq)
	if err != nil {
		t.Fatal(err)
	}
	accept.AcceptSubmits = []int64{sub.Post.Seq}
	reviewVersion = refresh(2)
	blocked(accept, "outstanding assignments")
	if len(reminders()) != 2 {
		t.Fatal("duplicate notice for the same version")
	}
	// The same pass must trigger another notice when the candidate changes again.
	if err := os.WriteFile(filepath.Join(root, "new-cli-output.txt"), []byte("final"), 0644); err != nil {
		t.Fatal(err)
	}
	sub, err = submit(writeSeq)
	if err != nil {
		t.Fatal(err)
	}
	accept.AcceptSubmits = []int64{sub.Post.Seq}
	reviewVersion = refresh(3)
	report(protocol.VerifyFail, "Revised output still needs a heading")
	blocked(accept, "outstanding assignments")
	report(protocol.VerifyPass, "Rechecked the revised output and confirmed the heading is optional")
	if _, err := lead.CompleteTask(ctx, id, accept); err != nil {
		t.Fatal(err)
	}
}

func waitForIdleAfterPost(t *testing.T, srv *Server, id, name string, seq int64) {
	t.Helper()
	ctx := t.Context()
	deadline := time.Now().Add(4 * time.Second)
	for {
		cursor, err := srv.store.GetMemberCursor(ctx, id, name)
		if err != nil {
			t.Fatal(err)
		}
		w, err := srv.store.GetWorkerByName(ctx, id, name)
		if err != nil {
			t.Fatal(err)
		}
		if cursor.LastProcessedSeq >= seq && w.Status == protocol.WorkerIdle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("@%s failed to consume #%d and become idle: cursor=%d status=%s", name, seq, cursor.LastProcessedSeq, w.Status)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
