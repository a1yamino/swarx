package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func TestLeadHandoffFencesDispatchAndSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	srv, user, repo := startTestDaemon(t, nil)
	connect := func(source string) *client.Client {
		c := client.New(client.Options{SocketPath: srv.SocketPath(), DisableAutoStart: true, LeadSource: source})
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	a, b := connect("external:first"), connect("pty:second")
	task, err := a.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Handoff", Goal: "Deliver once", LeadAgent: "agy"})
	if err != nil || task.Task.LeadOwner != "external:first" {
		t.Fatalf("create: %+v %v", task, err)
	}
	id := task.Task.ID
	post := protocol.PostMessageRequest{Body: "lead message"}
	if _, err := a.PostMessage(ctx, id, post); err != nil {
		t.Fatal(err)
	}
	_, err = b.SpawnWorker(ctx, id, protocol.SpawnWorkerRequest{Name: "duplicate", Role: protocol.RoleGeneral, ProfileID: "self", Brief: "Duplicate", Worktree: protocol.WorktreeOff})
	if !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("second spawn: %v", err)
	}
	if _, err := b.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("second complete: %v", err)
	}
	snap, err := b.GetTask(ctx, id)
	if err != nil || len(snap.Workers) != 0 || snap.LatestBoardSeq != 1 || snap.Task.Status.Terminal() {
		t.Fatalf("conflicting calls changed state: %+v %v", snap, err)
	}

	// A failed launch leaves the same lead in control.
	expected := task.Task.LeadOwner
	_, err = user.CreatePTYSession(ctx, protocol.CreatePTYRequest{TaskID: id, WorkspacePath: repo, Command: filepath.Join(repo, "missing-command"), ExpectedLeadOwner: &expected})
	if err == nil {
		t.Fatal("missing executable launched")
	}
	if _, err := a.PostMessage(ctx, id, post); err != nil {
		t.Fatalf("old lead lost after failed launch: %v", err)
	}

	if _, err := b.Takeover(ctx, id, expected); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Takeover(ctx, id, expected); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("stale confirmation: %v", err)
	}
	if _, err := a.PostMessage(ctx, id, post); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("revoked lead posted: %v", err)
	}

	cfg := srv.cfg
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Shutdown(ctx)
	if err := reopened.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("restart lost lease: %v", err)
	}
	if _, err := b.PostMessage(ctx, id, post); err != nil {
		t.Fatal(err)
	}
	done, err := b.CompleteTask(ctx, id, protocol.CompleteTaskRequest{})
	if err != nil || done.Status != protocol.TaskCompleted {
		t.Fatalf("owner completion: %+v %v", done, err)
	}
}

func TestTwoLeadsClaimLegacyTaskOnlyOnce(t *testing.T) {
	ctx := context.Background()
	srv, _, repo := startTestDaemon(t, nil)
	// Pre-ownership records and GUI placeholders have no lead owner.
	created, err := srv.coord.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Open", LeadAgent: "agy"})
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, source := range []string{"external:a", "external:b"} {
		go func() {
			c := client.New(client.Options{SocketPath: srv.SocketPath(), LeadSource: source, DisableAutoStart: true})
			defer c.Close()
			<-start
			_, err := c.PostMessage(ctx, created.Task.ID, protocol.PostMessageRequest{Body: source})
			results <- err
		}()
	}
	close(start)
	var success, conflicts int
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			success++
		case protocol.IsCode(err, protocol.ErrConflict):
			conflicts++
		default:
			t.Fatal(err)
		}
	}
	posts, err := srv.store.ListBoardPosts(ctx, created.Task.ID, 0, 0)
	task, taskErr := srv.store.GetTask(ctx, created.Task.ID)
	if success != 1 || conflicts != 1 || err != nil || taskErr != nil || len(posts) != 1 || posts[0].Body != task.LeadOwner {
		t.Fatalf("writes=%d conflicts=%d posts=%+v owner=%s err=%v/%v", success, conflicts, posts, task.LeadOwner, err, taskErr)
	}
}

func TestHandoffDuringWaitLeavesEventForNewLead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv, next, repo := startTestDaemon(t, nil)
	task, err := srv.coord.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Wait handoff", LeadAgent: "agy"})
	if err != nil {
		t.Fatal(err)
	}
	id := task.Task.ID
	prev := client.New(client.Options{SocketPath: srv.SocketPath(), LeadSource: "external:waiting"})
	defer prev.Close()
	wait := make(chan error, 1)
	go func() { _, err := prev.Wait(ctx, id, protocol.WaitRequest{TimeoutSeconds: 4}); wait <- err }()
	for {
		current, err := srv.store.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if current.LeadOwner == "external:waiting" {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := next.Takeover(ctx, id, "external:waiting"); err != nil {
		t.Fatal(err)
	}
	worker, err := next.SpawnWorker(ctx, id, protocol.SpawnWorkerRequest{Name: "writer", ProfileID: "self", Brief: "Ask before proceeding", Worktree: protocol.WorktreeOff})
	if err != nil {
		t.Fatal(err)
	}
	question, err := srv.coord.AskLead(ctx, id, protocol.AskLeadRequest{WorkerID: worker.Worker.ID, Question: "Which fixture?"})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-wait; !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("old wait consumed event: %v", err)
	}
	ev, err := next.Wait(ctx, id, protocol.WaitRequest{TimeoutSeconds: 1})
	if err != nil || ev.Event.Post == nil || ev.Event.Post.Seq != question.Post.Seq {
		t.Fatalf("new lead did not receive question: %+v %v", ev, err)
	}
}
