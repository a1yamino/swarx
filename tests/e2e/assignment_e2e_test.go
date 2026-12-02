package e2e_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/tests/fakeacp"
)

func TestE2EAssignmentRouting(t *testing.T) {
	ctx := context.Background()
	type delivery struct{ name, prompt string }
	deliveries := make(chan delivery, 10)
	capture := func(name string) e2eWorkerHandler {
		return func(_ context.Context, tc *fakeacp.TurnContext, _ *mcpSession) (sdk.PromptResponse, error) {
			if strings.Contains(tc.PromptText, "[assignment]") {
				deliveries <- delivery{name, tc.PromptText}
			}
			return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
		}
	}
	rig := newE2ERig(t, e2eRigOptions{
		MonitorInterval: -1,
		Handlers: map[string]e2eWorkerHandler{
			"alice": capture("alice"), "bob": capture("bob"), "isolated": capture("isolated"),
		},
	})
	reviewRoot, err := filepath.EvalSymlinks(rig.repoDir)
	if err != nil {
		t.Fatal(err)
	}
	lead := rig.newLeadMCP()
	defer lead.close()

	var created protocol.CreateTaskResponse
	lead.callTool("swarm_create_task", map[string]any{
		"workspace_path": rig.repoDir, "title": "Route assignments", "goal": "Check one assignee per deliverable",
		"lead_agent": protocol.AgentAntigravity, "worktree_mode": protocol.WorktreeOff,
	}, &created)
	id := created.Task.ID
	spawn := func(name string, role protocol.WorkerRole, mode protocol.WorktreeMode) protocol.Worker {
		t.Helper()
		var resp protocol.SpawnWorkerResponse
		lead.callTool("swarm_spawn", map[string]any{
			"task_id": id, "name": name, "role": role, "profile_id": "self", "brief": "Initial context", "worktree": mode,
		}, &resp)
		return resp.Worker
	}
	alice := spawn("alice", protocol.RoleFixer, protocol.WorktreeOff)
	bob := spawn("bob", protocol.RoleVerifier, protocol.WorktreeOff)
	isolated := spawn("isolated", protocol.RoleFixer, protocol.WorktreeOn)
	if alice.WorktreePath != bob.WorktreePath || isolated.WorktreePath == alice.WorktreePath {
		t.Fatalf("expected one shared worktree and one independent worktree: alice=%q bob=%q isolated=%q", alice.WorktreePath, bob.WorktreePath, isolated.WorktreePath)
	}
	waitUntilE2E(t, 5*time.Second, "all workers are idle", func() bool {
		snap, err := rig.cli.GetTask(ctx, id)
		return err == nil && workerStatusByID(snap.Workers, alice.ID) == protocol.WorkerIdle &&
			workerStatusByID(snap.Workers, bob.ID) == protocol.WorkerIdle && workerStatusByID(snap.Workers, isolated.ID) == protocol.WorkerIdle
	})

	token, ok := rig.srv.Coordinator().WorkerToken(alice.ID)
	if !ok {
		t.Fatal("missing worker token")
	}
	worker := client.New(client.Options{SocketPath: rig.sockPath, DisableAutoStart: true, WorkerID: alice.ID, WorkerToken: token})
	defer worker.Close()
	var note protocol.PostMessageResponse
	lead.callTool("swarm_post", map[string]any{"task_id": id, "body": "For the board @alice and @bob"}, &note)
	if note.Post.Kind != protocol.PostProgress || len(note.Post.Recipients) != 0 {
		t.Fatalf("ordinary note changed behavior: %+v", note.Post)
	}
	assign := protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentImplementation,
		Body: "Please implement follow-up @bob", Recipients: []string{alice.Name},
	}
	if _, err := worker.PostMessage(ctx, id, assign); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("authenticated worker was not denied an assignment as lead: %v", err)
	}
	for _, tc := range []struct {
		name       string
		recipients []string
	}{
		{name: "omitted"},
		{name: "broadcast", recipients: []string{" @all "}},
		{name: "group with one member", recipients: []string{" @VERIFIERS "}},
		{name: "lead", recipients: []string{"@lead"}},
		{name: "multiple", recipients: []string{alice.Name, bob.ID}},
		{name: "unknown", recipients: []string{"unknown"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := assign
			req.Recipients = tc.recipients
			if _, err := rig.cli.PostMessage(ctx, id, req); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
				t.Fatalf("invalid recipient accepted: %v", err)
			}
		})
	}
	for _, req := range []protocol.PostMessageRequest{
		{Kind: protocol.PostAssignment, Body: "missing assignment type", Recipients: []string{alice.Name}},
		{Kind: protocol.PostProgress, AssignmentType: protocol.AssignmentImplementation, Body: "assignment type on progress"},
	} {
		if _, err := rig.cli.PostMessage(ctx, id, req); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("invalid assignment type accepted: %v", err)
		}
	}
	if _, err := rig.cli.StopWorker(ctx, id, alice.ID, protocol.StopWorkerRequest{Reason: "pause assignment intake"}); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.cli.PostMessage(ctx, id, assign); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("expected stopped worker assignment conflict, got %v", err)
	}
	if _, err := rig.cli.RetryWorker(ctx, id, alice.ID, protocol.RetryWorkerRequest{Prompt: "Ready to receive more work"}); err != nil {
		t.Fatal(err)
	}
	snap, err := rig.cli.GetTask(ctx, id)
	if err != nil || snap.LatestBoardSeq != note.Post.Seq {
		t.Fatalf("invalid requests changed the board: %+v (%v)", snap, err)
	}

	expectDelivery := func(kind protocol.AssignmentType, assignee protocol.Worker, post protocol.BoardPost) {
		t.Helper()
		if post.Kind != protocol.PostAssignment || !slices.Equal(post.Recipients, []string{assignee.Name}) ||
			post.Metadata["assignment_type"] != string(kind) || post.Metadata["target_worker_id"] != assignee.ID {
			t.Fatalf("assignment has wrong routing or metadata: %+v", post)
		}
		board, err := rig.cli.ListBoard(ctx, id, client.ListBoardOptions{Seqs: []int64{post.Seq}})
		if err != nil || len(board.Posts) != 1 || !slices.Equal(board.Posts[0].Recipients, []string{assignee.Name}) {
			t.Fatalf("assignment not persisted to its canonical recipient: %+v (%v)", board, err)
		}
		select {
		case got := <-deliveries:
			if got.name != assignee.Name || !strings.Contains(got.prompt, fmt.Sprintf("#%d [assignment] from lead", post.Seq)) ||
				!strings.Contains(got.prompt, "assignment_type: "+string(kind)) || !strings.Contains(got.prompt, post.Body) {
				t.Fatalf("wrong worker or prompt for assignment: %+v", got)
			}
			if kind == protocol.AssignmentReview && (post.Metadata["worktree_path"] != reviewRoot || !strings.Contains(got.prompt, "worktree_path: "+reviewRoot)) {
				t.Fatalf("review did not use the task workspace: %+v (%q)", post.Metadata, got.prompt)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("assignment #%d did not wake @%s", post.Seq, assignee.Name)
		}
	}
	var posted protocol.PostMessageResponse
	lead.callTool("swarm_assign", map[string]any{
		"task_id": id, "assignment_type": "implementation", "body": assign.Body,
		"member": " @" + alice.ID + " ",
	}, &posted)
	expectDelivery(protocol.AssignmentImplementation, alice, posted.Post)

	for _, target := range []string{alice.ID, bob.ID} {
		req := assign
		req.Recipients = []string{target}
		if _, err := rig.cli.PostMessage(ctx, id, req); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), fmt.Sprintf("#%d", posted.Post.Seq)) {
			t.Fatalf("expected conflict naming pending assignment for %s, got %v", target, err)
		}
	}
	for _, candidate := range []struct {
		worker protocol.Worker
		kind   protocol.AssignmentType
	}{{bob, protocol.AssignmentReview}, {isolated, protocol.AssignmentImplementation}} {
		req := assign
		req.Recipients = []string{candidate.worker.ID}
		req.AssignmentType = candidate.kind
		req.Metadata = map[string]any{"assignment_type": "unknown", "target_worker_id": alice.ID}
		resp, err := rig.cli.PostMessage(ctx, id, req)
		if err != nil {
			t.Fatalf("assign %s to @%s: %v", candidate.kind, candidate.worker.Name, err)
		}
		expectDelivery(candidate.kind, candidate.worker, resp.Post)
	}

	if _, err := rig.cli.CompleteTask(ctx, id, protocol.CompleteTaskRequest{Interrupt: true, Reason: "End routing fixture"}); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.cli.PostMessage(ctx, id, assign); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("assignment reopened a completed task: %v", err)
	}
	closed, err := rig.cli.GetTask(ctx, id)
	if err != nil || closed.Task.Status != protocol.TaskCompleted || closed.Task.Round != created.Task.Round {
		t.Fatalf("rejected assignment changed the completed round: %+v (%v)", closed, err)
	}
	reopened, err := rig.cli.ReopenTask(ctx, id, protocol.ReopenTaskRequest{Reason: "Start a new round"})
	if err != nil || reopened.Task.Round <= closed.Task.Round {
		t.Fatalf("reopen task: %+v (%v)", reopened, err)
	}
	assign.Recipients = []string{alice.ID}
	if _, err := rig.cli.PostMessage(ctx, id, assign); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("assignment accepted a previous round worker: %v", err)
	}
	round, err := rig.cli.GetTask(ctx, id)
	if err != nil || round.LatestBoardSeq != reopened.LatestBoardSeq {
		t.Fatalf("stale worker assignment changed board: %+v (%v)", round, err)
	}
}
