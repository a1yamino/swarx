package swarm

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestClarificationInboxKeepsUnansweredQuestionsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	coord, repoDir, _ := newTestCoordinator(t, nil, nil, -1)
	taskID := mustCreateTask(t, ctx, coord, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Export", Goal: "Agree on CSV output", LeadAgent: protocol.AgentAntigravity,
	}).Task.ID
	addWorker := func(name string) protocol.Worker {
		t.Helper()
		return mustSpawnWorker(t, ctx, coord, taskID, protocol.SpawnWorkerRequest{Name: name, ProfileID: "self"}).Worker
	}
	ask := func(worker protocol.Worker, question string) int64 {
		t.Helper()
		result, err := coord.AskLead(ctx, taskID, protocol.AskLeadRequest{WorkerID: worker.ID, Question: question})
		testutil.NoError(t, err)
		return result.Post.Seq
	}
	writer, reviewer := addWorker("writer"), addWorker("reviewer")
	headings := ask(writer, "Keep headers in an empty export?")
	_, err := coord.Store().MarkRead(ctx, taskID, protocol.MemberLead, headings)
	testutil.NoError(t, err)
	encoding := ask(writer, "What encoding should the export use?")
	formats := ask(reviewer, "Which date format should the tests expect?")
	timezone := ask(reviewer, "Which timezone should the tests expect?")
	ordinary := mustPostMessage(t, ctx, coord, taskID, protocol.PostMessageRequest{
		AuthorID: writer.Name, Body: "Sample data is ready.", Recipients: []string{protocol.MemberLead},
	})
	_, err = coord.Store().AppendBoardPost(ctx, protocol.BoardPost{
		TaskID: taskID, AuthorID: protocol.MemberLead, Kind: protocol.PostReply, Body: "Use UTC.",
		Recipients: []string{reviewer.Name},
		Metadata:   map[string]any{"target_worker_id": reviewer.ID, "target_worker_name": reviewer.Name},
	})
	testutil.NoError(t, err)
	for _, invalid := range []protocol.ReplyRequest{
		{WorkerID: reviewer.ID, ReplyToSeq: encoding, Body: "Belongs to another member."},
		{WorkerID: writer.ID, ReplyToSeq: ordinary.Post.Seq, Body: "This post is ordinary progress."},
	} {
		if _, err := coord.ReplyClarification(ctx, taskID, invalid); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("mismatched reply accepted: %+v (%v)", invalid, err)
		}
	}
	_, err = coord.ReplyClarification(ctx, taskID, protocol.ReplyRequest{
		AuthorID: protocol.MemberUser, ReplyToSeq: encoding, Body: "Use UTF-8.",
	})
	testutil.NoError(t, err)
	if status, err := coord.Store().GetWorker(ctx, writer.ID); err != nil || status.Status != protocol.WorkerWaitingClarification {
		t.Fatalf("writer should still be waiting for the headers answer: %+v (%v)", status, err)
	}

	dbPath := coord.Store().Path()
	testutil.NoError(t, coord.Close())
	reopened := openStoredTestCoordinator(t, ctx, dbPath, Config{MonitorInterval: -1})
	inbox, err := reopened.Inbox(ctx, taskID, protocol.MemberLead)
	testutil.NoError(t, err)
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
	_, err = reopened.ReplyClarification(ctx, taskID, protocol.ReplyRequest{ReplyToSeq: headings, Body: "Keep the headers."})
	testutil.NoError(t, err)
	if status, err := reopened.Store().GetWorker(ctx, writer.ID); err != nil || status.Status != protocol.WorkerIdle {
		t.Fatalf("writer should be idle after their last answer: %+v (%v)", status, err)
	}
}

func TestLiveWorkerWaitsForAllClarifications(t *testing.T) {
	for _, tc := range []struct {
		name         string
		questions    int
		partialReply bool
	}{
		{name: "direct_message_with_unanswered_question", questions: 1},
		{name: "broadcast_after_first_of_two_answers", questions: 2, partialReply: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var coordinator *Coordinator
			var turns atomic.Int32
			questionPosts := make(chan protocol.BoardPost, tc.questions)
			nextPrompt := make(chan string, 1)
			finishFirstTurn := make(chan struct{})
			rt := newPromptRuntime(func(pctx context.Context, cfg SessionConfig, text string) (TurnResult, error) {
				if turns.Add(1) == 1 {
					for range tc.questions {
						q, err := coordinator.AskLead(pctx, cfg.TaskID, protocol.AskLeadRequest{WorkerID: cfg.WorkerID, Question: "Need decision before proceeding"})
						if err != nil {
							return TurnResult{}, err
						}
						questionPosts <- q.Post
					}
					if tc.partialReply {
						select {
						case <-finishFirstTurn:
						case <-pctx.Done():
							return TurnResult{}, pctx.Err()
						}
					}
				} else {
					select {
					case nextPrompt <- text:
					case <-pctx.Done():
						return TurnResult{}, pctx.Err()
					}
				}
				return TurnResult{StopReason: "end_turn"}, nil
			})
			coord, repoDir, _ := newTestCoordinator(t, rt, nil, -1)
			coordinator = coord
			taskID := mustCreateTask(t, ctx, coord, protocol.CreateTaskRequest{WorkspacePath: repoDir, Title: tc.name, Goal: "Wait for decisions", LeadAgent: protocol.AgentAntigravity}).Task.ID
			worker := mustSpawnWorker(t, ctx, coord, taskID, protocol.SpawnWorkerRequest{Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "Ask before proceeding"})
			waitUntil(t, 2*time.Second, "worker reached clarification state", func() bool {
				member, statusErr := coord.Store().GetWorker(ctx, worker.Worker.ID)
				cursor, cursorErr := coord.Store().GetMemberCursor(ctx, taskID, "fixer")
				return statusErr == nil && cursorErr == nil && member.Status == protocol.WorkerWaitingClarification && (tc.partialReply || cursor.LastProcessedSeq > 0) && len(questionPosts) == tc.questions
			})

			recipients := []string{"fixer"}
			if tc.partialReply {
				first := <-questionPosts
				_, err := coord.ReplyClarification(ctx, taskID, protocol.ReplyRequest{ReplyToSeq: first.Seq, Body: "First answer only"})
				testutil.NoError(t, err)
				recipients = []string{protocol.MemberAll}
			}
			if pending, err := coord.listPendingClarifications(ctx, taskID); err != nil || len(pending) != 1 {
				t.Fatalf("expected one still-unanswered question, pending=%+v err=%v", pending, err)
			}
			mustPostMessage(t, ctx, coord, taskID, protocol.PostMessageRequest{AuthorID: protocol.MemberLead, Recipients: recipients, Body: "Unrelated progress"})
			close(finishFirstTurn)
			select {
			case text := <-nextPrompt:
				stillPending, err := coord.listPendingClarifications(ctx, taskID)
				t.Fatalf("worker issued next ACP prompt with %d unanswered question(s) (err=%v). Prompt: %s", len(stillPending), err, text)
			case <-time.After(100 * time.Millisecond):
			}
			last := <-questionPosts
			_, err := coord.ReplyClarification(ctx, taskID, protocol.ReplyRequest{ReplyToSeq: last.Seq, Body: "Final decision"})
			testutil.NoError(t, err)
			text := recvWithin(t, nextPrompt, 2*time.Second, "worker resume after final answer")
			want := []string{"Unrelated progress", "Final decision"}
			if tc.partialReply {
				want = append(want, "First answer only")
			}
			for _, message := range want {
				if !strings.Contains(text, message) {
					t.Fatalf("resumed prompt missing %q: %s", message, text)
				}
			}
		})
	}
}
