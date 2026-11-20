package swarm

import (
	"context"
	"slices"
	"testing"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/store"
)

func TestClarificationInboxKeepsUnansweredQuestionsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	coord, repoDir, _ := newTestCoordinator(t, nil, nil, -1)
	created, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Export", Goal: "Agree on CSV output", LeadAgent: protocol.AgentAntigravity,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := created.Task.ID
	addWorker := func(name string) protocol.Worker {
		t.Helper()
		result, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{Name: name, ProfileID: "self"})
		if err != nil {
			t.Fatal(err)
		}
		return result.Worker
	}
	ask := func(worker protocol.Worker, question string) int64 {
		t.Helper()
		result, err := coord.AskLead(ctx, taskID, protocol.AskLeadRequest{WorkerID: worker.ID, Question: question})
		if err != nil {
			t.Fatal(err)
		}
		return result.Post.Seq
	}
	writer := addWorker("writer")
	reviewer := addWorker("reviewer")
	headings := ask(writer, "Keep headers in an empty export?")
	if _, err := coord.Store().MarkRead(ctx, taskID, protocol.MemberLead, headings); err != nil {
		t.Fatal(err)
	}
	encoding := ask(writer, "What encoding should the export use?")
	formats := ask(reviewer, "Which date format should the tests expect?")
	timezone := ask(reviewer, "Which timezone should the tests expect?")
	ordinary, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: writer.Name, Body: "Sample data is ready.", Recipients: []string{protocol.MemberLead},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Before sequence references were provided, replies could identify just
	// their recipient. Such a reply resolves that worker's most recent question.
	if _, err := coord.Store().AppendBoardPost(ctx, protocol.BoardPost{
		TaskID: taskID, AuthorID: protocol.MemberLead, Kind: protocol.PostReply, Body: "Use UTC.",
		Recipients: []string{reviewer.Name},
		Metadata:   map[string]any{"target_worker_id": reviewer.ID, "target_worker_name": reviewer.Name},
	}); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []protocol.ReplyRequest{
		{WorkerID: reviewer.ID, ReplyToSeq: encoding, Body: "Belongs to another member."},
		{WorkerID: writer.ID, ReplyToSeq: ordinary.Post.Seq, Body: "This post is ordinary progress."},
	} {
		if _, err := coord.ReplyClarification(ctx, taskID, invalid); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("mismatched reply accepted: %+v (%v)", invalid, err)
		}
	}
	if _, err := coord.ReplyClarification(ctx, taskID, protocol.ReplyRequest{
		AuthorID: protocol.MemberUser, ReplyToSeq: encoding, Body: "Use UTF-8.",
	}); err != nil {
		t.Fatal(err)
	}
	if status, err := coord.Store().GetWorker(ctx, writer.ID); err != nil || status.Status != protocol.WorkerWaitingClarification {
		t.Fatalf("writer should still be waiting for the headers answer: %+v (%v)", status, err)
	}

	st, err := store.Open(ctx, coord.Store().Path())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := coord.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(Config{Store: st, MonitorInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	inbox, err := reopened.Inbox(ctx, taskID, protocol.MemberLead)
	if err != nil {
		t.Fatal(err)
	}
	var pending []int64
	for _, post := range inbox.PendingClarifications {
		pending = append(pending, post.Seq)
	}
	if !slices.Equal(pending, []int64{headings, formats}) {
		t.Fatalf("pending questions %v, want %v (answered %d and %d)", pending, []int64{headings, formats}, encoding, timezone)
	}
	if inbox.Cursor.LastReadSeq != headings || !slices.ContainsFunc(inbox.UnreadPosts, func(post protocol.BoardPost) bool {
		return post.Seq == ordinary.Post.Seq
	}) {
		t.Fatalf("answer changed the read cursor or removed ordinary unread progress: %+v", inbox)
	}
	if _, err := reopened.ReplyClarification(ctx, taskID, protocol.ReplyRequest{ReplyToSeq: headings, Body: "Keep the headers."}); err != nil {
		t.Fatal(err)
	}
	if status, err := reopened.Store().GetWorker(ctx, writer.ID); err != nil || status.Status != protocol.WorkerIdle {
		t.Fatalf("writer should be idle after their last answer: %+v (%v)", status, err)
	}
}
