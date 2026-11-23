package swarm

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestLiveWorkerWaitsForAllClarifications(t *testing.T) {
	cases := []struct {
		name         string
		questions    int
		partialReply bool
	}{
		{name: "direct_message_with_unanswered_question", questions: 1},
		{name: "broadcast_after_first_of_two_answers", questions: 2, partialReply: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var coordinator *Coordinator
			var turns atomic.Int32
			questionPosts := make(chan protocol.BoardPost, tc.questions)
			nextPrompt := make(chan string, 1)
			finishFirstTurn := make(chan struct{})
			rt := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
				return &scriptedSession{
					id:     "sess-live-clarification",
					driver: cfg.Profile.Agent,
					onPrompt: func(pctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
						if turns.Add(1) == 1 {
							for range tc.questions {
								question, err := coordinator.AskLead(pctx, cfg.TaskID, protocol.AskLeadRequest{WorkerID: cfg.WorkerID, Question: "Need decision before proceeding"})
								if err != nil {
									return TurnResult{}, err
								}
								questionPosts <- question.Post
							}
							// Queue the broadcast before this turn ends, so the runner also
							// exercises its board check without waiting for a fresh signal.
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
					},
				}, nil
			})
			coord, repoDir, _ := newTestCoordinator(t, rt, nil, -1)
			coordinator = coord
			task, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repoDir, Title: tc.name, Goal: "Wait for decisions", LeadAgent: protocol.AgentAntigravity})
			if err != nil {
				t.Fatal(err)
			}
			taskID := task.Task.ID
			worker, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "Ask before proceeding"})
			if err != nil {
				t.Fatal(err)
			}
			waitUntil(t, 2*time.Second, "worker reached clarification state", func() bool {
				member, statusErr := coord.Store().GetWorker(ctx, worker.Worker.ID)
				cursor, cursorErr := coord.Store().GetMemberCursor(ctx, taskID, "fixer")
				return statusErr == nil && cursorErr == nil && member.Status == protocol.WorkerWaitingClarification && (tc.partialReply || cursor.LastProcessedSeq > 0) && len(questionPosts) == tc.questions
			})

			recipients := []string{"fixer"}
			if tc.partialReply {
				first := <-questionPosts
				if _, err := coord.ReplyClarification(ctx, taskID, protocol.ReplyRequest{ReplyToSeq: first.Seq, Body: "First answer only"}); err != nil {
					t.Fatal(err)
				}
				recipients = []string{protocol.MemberAll}
			}
			pending, err := coord.listPendingClarifications(ctx, taskID)
			if err != nil || len(pending) != 1 {
				t.Fatalf("expected one still-unanswered question, pending=%+v err=%v", pending, err)
			}
			if _, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{AuthorID: protocol.MemberLead, Recipients: recipients, Body: "Unrelated progress"}); err != nil {
				t.Fatal(err)
			}
			close(finishFirstTurn)
			select {
			case text := <-nextPrompt:
				stillPending, err := coord.listPendingClarifications(ctx, taskID)
				t.Fatalf("worker issued next ACP prompt with %d unanswered question(s) (err=%v). Prompt: %s", len(stillPending), err, text)
			case <-time.After(100 * time.Millisecond):
			}
			last := <-questionPosts
			if _, err := coord.ReplyClarification(ctx, taskID, protocol.ReplyRequest{ReplyToSeq: last.Seq, Body: "Final decision"}); err != nil {
				t.Fatal(err)
			}
			select {
			case text := <-nextPrompt:
				want := []string{"Unrelated progress", "Final decision"}
				if tc.partialReply {
					want = append(want, "First answer only")
				}
				for _, message := range want {
					if !strings.Contains(text, message) {
						t.Fatalf("resumed prompt missing %q: %s", message, text)
					}
				}
			case <-time.After(2 * time.Second):
				t.Fatal("worker did not resume after the final answer")
			}
		})
	}
}
