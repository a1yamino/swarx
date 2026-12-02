package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func TestSharedImplementationCompletionAcceptsBothDeliveriesAtLatestAnchor(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		git          bool
		secondWorker bool
	}{
		{name: "same-member-git", git: true},
		{name: "same-member-directory"},
		{name: "two-members-git", git: true, secondWorker: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newImplementationFixture(t, scenario.git)
			writer := f.spawn("writer", protocol.RoleFixer)
			first := f.assign("writer", protocol.AssignmentImplementation)
			f.write("first.txt", "first deliverable")
			old := f.submit(writer, first)
			name := "writer"
			if scenario.secondWorker {
				name = "second"
				writer = f.spawn(name, protocol.RoleFixer)
			}
			second := f.assign(name, protocol.AssignmentImplementation)
			f.write("second.txt", "second deliverable")
			newest := f.submit(writer, second)
			if old.RefSHA == newest.RefSHA {
				t.Fatal("distinct shared workspace contents must produce distinct anchors")
			}
			if _, err := writer.SubmitVerify(t.Context(), f.id, protocol.SubmitVerifyRequest{Summary: "Missing owning assignment"}); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), fmt.Sprintf("assignment_seq=%d", second)) {
				t.Fatalf("untagged submission after the second delivery bypassed its assignment: %v", err)
			}
			for _, sub := range []protocol.SubmitVerifyResponse{old, newest} {
				if _, err := f.lead.CompleteTask(t.Context(), f.id, protocol.CompleteTaskRequest{
					AcceptSubmits: []int64{sub.Post.Seq}, Reason: "Read this one deliverable",
				}); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "unresolved submissions") {
					t.Fatalf("one accepted submission cleared its sibling: %v", err)
				}
			}
			complete := protocol.CompleteTaskRequest{
				AcceptSubmits: []int64{old.Post.Seq, newest.Post.Seq}, Reason: "Read both deliverables in the final shared workspace",
			}
			f.write("second.txt", "unsubmitted edit")
			if _, err := f.lead.CompleteTask(t.Context(), f.id, complete); !protocol.IsCode(err, protocol.ErrSHADrift) {
				t.Fatalf("an edit after the latest accepted submission did not block completion: %v", err)
			}
			f.write("second.txt", "second deliverable")
			task, err := f.lead.CompleteTask(t.Context(), f.id, complete)
			if err != nil || task.Status != protocol.TaskCompleted {
				t.Fatalf("the lead could not accept both deliveries: %+v (%v)", task, err)
			}
			history, err := f.lead.ListBoard(t.Context(), f.id, client.ListBoardOptions{SinceSeq: newest.Post.Seq})
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(history.Posts, func(p protocol.BoardPost) bool { return p.Kind == protocol.PostTaskCompleted })
			if i < 0 {
				t.Fatal("missing completion post")
			}
			meta := history.Posts[i].Metadata
			ids, _ := meta["accepted_submit_seqs"].([]any)
			coverage, _ := meta["accepted_submit_anchor_seqs"].(map[string]any)
			if !slices.Equal(ids, []any{float64(old.Post.Seq), float64(newest.Post.Seq)}) || coverage[strconv.FormatInt(old.Post.Seq, 10)] != float64(newest.Post.Seq) {
				t.Fatalf("completion did not retain both acceptance decisions and the covering anchor: %+v", meta)
			}
		})
	}
}

func TestSharedImplementationLeadAcceptanceUsesIndependentlyVerifiedAnchor(t *testing.T) {
	f := newImplementationFixture(t, true)
	ctx := t.Context()
	writer := f.spawn("writer", protocol.RoleFixer)
	first := f.assign("writer", protocol.AssignmentImplementation)
	f.write("first.txt", "lead-routed deliverable")
	old := f.submit(writer, first)
	qa := f.spawn("qa", protocol.RoleVerifier)
	second := f.assign("writer", protocol.AssignmentImplementation)
	f.write("second.txt", "independently verified deliverable")
	newest := f.submit(writer, second)
	accept := protocol.CompleteTaskRequest{AcceptSubmits: []int64{old.Post.Seq}, Reason: "Read the first deliverable"}
	if _, err := f.lead.CompleteTask(ctx, f.id, accept); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("accepting the earlier delivery bypassed independent verification: %v", err)
	}
	if _, err := qa.ReportVerify(ctx, f.id, protocol.ReportVerifyRequest{
		TargetID: newest.Worker.ID, RefSHA: newest.RefSHA, SubmitPostSeq: newest.Post.Seq, Result: protocol.VerifyPass, Summary: "Verified the current workspace for the second delivery",
	}); err != nil {
		t.Fatal(err)
	}
	task, err := f.lead.CompleteTask(ctx, f.id, accept)
	if err != nil || task.Status != protocol.TaskCompleted {
		t.Fatalf("a verified latest anchor could not support explicit acceptance of the preceding delivery: %+v (%v)", task, err)
	}
}

func TestSharedImplementationCompletesAfterInitialBriefDelivery(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		git    bool
		scoped bool
	}{
		{name: "git-full-brief", git: true},
		{name: "git-ignored-brief-input", git: true, scoped: true},
		{name: "directory-scoped-brief", scoped: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newImplementationFixture(t, scenario.git)
			ctx := t.Context()
			var paths []string
			if scenario.scoped {
				paths = []string{"brief-input.txt"}
				if scenario.git {
					f.write(".gitignore", "brief-input.txt\n")
				}
			}
			writer := f.spawn("writer", protocol.RoleFixer, paths...)
			f.write("brief-input.txt", "initial brief result")
			brief := f.submit(writer, 0)
			assignment := f.assign("writer", protocol.AssignmentImplementation)
			f.write("follow-up.txt", "formal assignment result")
			followUp := f.submit(writer, assignment)
			if brief.RefSHA == "" || followUp.RefSHA == "" || brief.RefSHA == followUp.RefSHA {
				t.Fatalf("the fixture needs separately anchored deliveries: %q and %q", brief.RefSHA, followUp.RefSHA)
			}
			accept := protocol.CompleteTaskRequest{
				AcceptSubmits: []int64{brief.Post.Seq, followUp.Post.Seq}, Reason: "Read both deliveries",
			}
			if scenario.scoped {
				f.write("brief-input.txt", "change to the brief after the follow-up")
				if _, err := f.lead.CompleteTask(ctx, f.id, accept); !protocol.IsCode(err, protocol.ErrSHADrift) || !strings.Contains(err.Error(), "shared workspace drifted from "+brief.RefSHA) {
					t.Fatalf("acceptance did not rehash the brief's original declared scope: %v", err)
				}
				f.write("brief-input.txt", "initial brief result")
			}
			result, err := f.lead.CompleteTask(ctx, f.id, accept)
			if err != nil || result.Status != protocol.TaskCompleted {
				t.Fatalf("explicit acceptance of a brief and a formal assignment did not complete: %+v (%v)", result, err)
			}
			board, err := f.lead.ListBoard(ctx, f.id, client.ListBoardOptions{SinceSeq: followUp.Post.Seq})
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(board.Posts, func(p protocol.BoardPost) bool { return p.Kind == protocol.PostTaskCompleted })
			if i < 0 {
				t.Fatal("missing completion post")
			}
			metadata := board.Posts[i].Metadata
			accepted, _ := metadata["accepted_submit_seqs"].([]any)
			if !slices.Equal(accepted, []any{float64(brief.Post.Seq), float64(followUp.Post.Seq)}) {
				t.Fatalf("completion lost either the brief or the follow-up acceptance: %+v", metadata)
			}
			coverage, _ := metadata["accepted_submit_anchor_seqs"].(map[string]any)
			anchor, covered := coverage[strconv.FormatInt(brief.Post.Seq, 10)]
			if scenario.scoped && covered || !scenario.scoped && anchor != float64(followUp.Post.Seq) {
				t.Fatalf("completion used the wrong anchor for the original brief: %+v", metadata)
			}
		})
	}
}

func TestSharedImplementationReworkKeepsOwningAssignment(t *testing.T) {
	f := newImplementationFixture(t, true)
	ctx := t.Context()
	writer := f.spawn("writer", protocol.RoleFixer)
	other := f.spawn("other", protocol.RoleFixer)
	qa := f.spawn("qa", protocol.RoleVerifier)
	assignment := f.assign("writer", protocol.AssignmentImplementation)
	f.write("delivery.txt", "initial implementation")
	first := f.submit(writer, assignment)
	blocksNewWriter := func() {
		t.Helper()
		for _, name := range []string{"other", "writer"} {
			if _, err := f.lead.PostMessage(ctx, f.id, protocol.PostMessageRequest{
				Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentImplementation, Recipients: []string{name}, Body: "Start new work",
			}); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), fmt.Sprintf("#%d", assignment)) {
				t.Fatalf("@%s can start a second implementation while #%d owns the workspace: %v", name, assignment, err)
			}
		}
	}
	blocksNewWriter()
	review := f.assign("writer", protocol.AssignmentReview)
	report := func(sub protocol.SubmitVerifyResponse, result protocol.VerifyResult) (*protocol.ReportVerifyResponse, error) {
		return qa.ReportVerify(ctx, f.id, protocol.ReportVerifyRequest{
			TargetID: sub.Worker.ID, RefSHA: sub.RefSHA, SubmitPostSeq: sub.Post.Seq, Result: result, Summary: "Checked the submitted implementation",
		})
	}
	failed, err := report(first, protocol.VerifyFail)
	if err != nil {
		t.Fatal(err)
	}
	if failed.Post.Metadata["assignment_seq"] != float64(assignment) || failed.Post.Metadata["submit_post_seq"] != float64(first.Post.Seq) {
		t.Fatalf("verifier failure lost the exact assignment and its rejected submission: %+v", failed.Post.Metadata)
	}
	snapshot, err := f.lead.GetTask(ctx, f.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.PendingAssignments) != 2 || snapshot.PendingAssignments[0].Seq != assignment || snapshot.PendingAssignments[1].Seq != review {
		t.Fatalf("failure did not reopen the original assignment alongside the review: %+v", snapshot.PendingAssignments)
	}
	blocksNewWriter()
	if _, err := report(first, protocol.VerifyPass); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("pass on a failed delivery bypassed the required resubmission: %v", err)
	}
	for _, seq := range []int64{0, review} {
		if _, err := writer.SubmitVerify(ctx, f.id, protocol.SubmitVerifyRequest{AssignmentSeq: seq, Summary: "Wrong rework assignment"}); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("rework submitted with sequence #%d: %v", seq, err)
		}
	}
	if _, err := other.SubmitVerify(ctx, f.id, protocol.SubmitVerifyRequest{Summary: "Bypass shared writer ownership"}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("unassigned member anchored a shared workspace during another member's rework: %v", err)
	}
	f.write("delivery.txt", "reworked implementation")
	fixed := f.submit(writer, assignment)
	blocksNewWriter()
	if _, err := report(first, protocol.VerifyFail); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("stale verifier report reopened a newer delivery: %v", err)
	}
	if _, err := report(fixed, protocol.VerifyPass); err != nil {
		t.Fatal(err)
	}
	next := f.assign("other", protocol.AssignmentImplementation)
	snapshot, err = f.lead.GetTask(ctx, f.id)
	if err != nil || len(snapshot.PendingAssignments) != 2 || snapshot.PendingAssignments[0].Seq != review || snapshot.PendingAssignments[1].Seq != next {
		t.Fatalf("verified rework did not restore the normal assignment flow: %+v (%v)", snapshot, err)
	}
	if _, err := report(fixed, protocol.VerifyFail); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), fmt.Sprintf("#%d", next)) {
		t.Fatalf("late rejection woke the old writer while the new assignment owns the shared directory: %v", err)
	}
	after, err := f.lead.GetTask(ctx, f.id)
	if err != nil || after.LatestBoardSeq != snapshot.LatestBoardSeq {
		t.Fatalf("rejected late verdict changed the board: %+v (%v)", after, err)
	}
}

func TestSharedImplementationRecoversPreviouslyGrantedAssignmentBeforeRework(t *testing.T) {
	f := newImplementationFixture(t, true)
	ctx := t.Context()
	original := f.spawn("original", protocol.RoleFixer)
	next := f.spawn("next", protocol.RoleFixer)
	qa := f.spawn("qa", protocol.RoleVerifier)
	firstAssignment := f.assign("original", protocol.AssignmentImplementation)
	f.write("original.txt", "initial implementation")
	first := f.submit(original, firstAssignment)
	report := func(sub protocol.SubmitVerifyResponse, result protocol.VerifyResult) {
		t.Helper()
		_, err := qa.ReportVerify(ctx, f.id, protocol.ReportVerifyRequest{
			TargetID: sub.Worker.ID, RefSHA: sub.RefSHA, SubmitPostSeq: sub.Post.Seq, Result: result, Summary: "Checked the submitted implementation",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	report(first, protocol.VerifyFail)
	nextWorker, err := f.srv.store.GetWorkerByName(ctx, f.id, "next")
	if err != nil {
		t.Fatal(err)
	}
	// Older releases could grant this assignment while an earlier delivery
	// already needed rework. Use the same persisted post shape for recovery.
	priorGrant, err := f.srv.store.AppendBoardPost(ctx, protocol.BoardPost{
		TaskID: f.id, AuthorID: protocol.MemberLead, Kind: protocol.PostAssignment, Recipients: []string{"next"}, Body: "Already granted work",
		Metadata: map[string]any{"assignment_type": string(protocol.AssignmentImplementation), "target_worker_id": nextWorker.ID, "target_worker_name": nextWorker.Name},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertReworkWaits := func() {
		t.Helper()
		if _, err := original.SubmitVerify(ctx, f.id, protocol.SubmitVerifyRequest{
			AssignmentSeq: firstAssignment, Summary: "Rework must wait for the existing grant",
		}); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), fmt.Sprintf("#%d", priorGrant.Seq)) {
			t.Fatalf("older rework can displace already granted work, or recovery is not actionable: %v", err)
		}
	}
	assertReworkWaits()
	f.write("next.txt", "already granted implementation")
	newer := f.submit(next, priorGrant.Seq)
	assertReworkWaits()
	report(newer, protocol.VerifyPass)
	f.write("original.txt", "corrected implementation")
	fixed := f.submit(original, firstAssignment)
	report(fixed, protocol.VerifyPass)
	completed, err := f.lead.CompleteTask(ctx, f.id, protocol.CompleteTaskRequest{})
	if err != nil || completed.Status != protocol.TaskCompleted {
		t.Fatalf("the historical overlap did not recover through normal completion: %+v (%v)", completed, err)
	}
}

type implementationFixture struct {
	t        *testing.T
	srv      *Server
	lead     *client.Client
	id, root string
}

func newImplementationFixture(t *testing.T, useGit bool) implementationFixture {
	t.Helper()
	srv, lead, root := startTestDaemon(t, nil)
	if useGit {
		initGitRepo(t, root)
	}
	task, err := lead.CreateTask(t.Context(), protocol.CreateTaskRequest{
		WorkspacePath: root, Title: "Shared formal deliveries", LeadAgent: protocol.AgentAntigravity, WorktreeMode: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatal(err)
	}
	return implementationFixture{t: t, srv: srv, lead: lead, id: task.Task.ID, root: root}
}

func (f implementationFixture) spawn(name string, role protocol.WorkerRole, verifyPaths ...string) *client.Client {
	f.t.Helper()
	spawned, err := f.lead.SpawnWorker(f.t.Context(), f.id, protocol.SpawnWorkerRequest{Name: name, Role: role, ProfileID: "self", VerifyPaths: verifyPaths})
	if err != nil {
		f.t.Fatal(err)
	}
	token, ok := f.srv.Coordinator().WorkerToken(spawned.Worker.ID)
	if !ok {
		f.t.Fatalf("missing token for @%s", name)
	}
	c := client.New(client.Options{SocketPath: f.srv.SocketPath(), DisableAutoStart: true, WorkerID: spawned.Worker.ID, WorkerToken: token})
	f.t.Cleanup(func() { _ = c.Close() })
	return c
}

func (f implementationFixture) write(path, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.root, path), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f implementationFixture) assign(name string, kind protocol.AssignmentType) int64 {
	f.t.Helper()
	post, err := f.lead.PostMessage(f.t.Context(), f.id, protocol.PostMessageRequest{
		Kind: protocol.PostAssignment, AssignmentType: kind, Recipients: []string{name}, Body: "Own this work through delivery",
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return post.Post.Seq
}

func (f implementationFixture) submit(worker *client.Client, seq int64) protocol.SubmitVerifyResponse {
	f.t.Helper()
	sub, err := worker.SubmitVerify(f.t.Context(), f.id, protocol.SubmitVerifyRequest{AssignmentSeq: seq, Summary: "Submitted assigned work"})
	if err != nil {
		f.t.Fatal(err)
	}
	return *sub
}
