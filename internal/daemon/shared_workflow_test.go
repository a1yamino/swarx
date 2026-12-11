package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/mcp"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/internal/worktree"
)

type sharedFixture struct {
	*testHarness
	id string
}

func newSharedFixture(t *testing.T, useGit bool) *sharedFixture {
	t.Helper()
	h := newHarness(t, nil)
	if useGit {
		h.initGit()
	}
	task := h.createTask(protocol.CreateTaskRequest{Title: "Shared workflow", WorktreeMode: protocol.WorktreeOff})
	return &sharedFixture{testHarness: h, id: task.ID}
}

func (f *sharedFixture) spawn(name string, role protocol.WorkerRole, verifyPaths ...string) (protocol.SpawnWorkerResponse, *client.Client, string) {
	f.t.Helper()
	return f.spawnWorker(f.id, protocol.SpawnWorkerRequest{Name: name, Role: role, Worktree: protocol.WorktreeOff, VerifyPaths: verifyPaths})
}

func (f *sharedFixture) assign(name string, kind protocol.AssignmentType) protocol.BoardPost {
	f.t.Helper()
	post, err := f.lead.PostMessage(f.t.Context(), f.id, protocol.PostMessageRequest{
		Kind: protocol.PostAssignment, AssignmentType: kind, Recipients: []string{name}, Body: "Own this work through delivery",
	})
	testutil.NoError(f.t, err, "assign "+name)
	return post.Post
}

func (f *sharedFixture) submit(worker *client.Client, seq int64) protocol.SubmitVerifyResponse {
	f.t.Helper()
	sub, err := worker.SubmitVerify(f.t.Context(), f.id, protocol.SubmitVerifyRequest{AssignmentSeq: seq, Summary: "Submitted assigned work"})
	testutil.NoError(f.t, err, "submit")
	return *sub
}

func TestAssignmentRequiresItsOwnDeliveryAndReview(t *testing.T) {
	ctx := t.Context()
	f := newSharedFixture(t, true)
	_, writer, _ := f.spawn("writer", protocol.RoleGeneral, "original-scope.txt")
	_, reviewer, _ := f.spawn("reviewer", protocol.RoleGeneral, "original-scope.txt")

	writeSeq := f.assign("writer", protocol.AssignmentImplementation).Seq
	reviewSeq := f.assign("reviewer", protocol.AssignmentReview).Seq
	f.waitIdle(f.id, "writer", writeSeq)
	f.waitIdle(f.id, "reviewer", reviewSeq)
	_, err := writer.PostMessage(ctx, f.id, protocol.PostMessageRequest{Body: "done", Kind: protocol.PostReply})
	testutil.NoError(t, err)

	var reviewVersion int64
	report := func(result protocol.VerifyResult, body string) {
		t.Helper()
		_, err := reviewer.PostMessage(ctx, f.id, protocol.PostMessageRequest{AssignmentSeq: reviewSeq, ReviewSeq: reviewVersion, Result: result, Body: body})
		testutil.NoError(t, err)
	}
	blocked := func(req protocol.CompleteTaskRequest, want string) {
		t.Helper()
		if _, err := f.lead.CompleteTask(ctx, f.id, req); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), want) {
			t.Fatalf("wanted %s blocker, got %v", want, err)
		}
	}
	report(protocol.VerifyFail, "Missing output for empty input")
	blocked(protocol.CompleteTaskRequest{}, "outstanding assignments")

	for _, badSeq := range []int64{0, reviewSeq} {
		if _, err := writer.SubmitVerify(ctx, f.id, protocol.SubmitVerifyRequest{AssignmentSeq: badSeq, Summary: "Bad seq"}); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("invalid assignment_seq=%d accepted: %v", badSeq, err)
		}
	}
	f.writeFile("new-cli-output.txt", "first")
	sub := f.submit(writer, writeSeq)
	if snap, err := f.lead.GetTask(ctx, f.id); err != nil || len(snap.PendingAssignments) != 1 || snap.PendingAssignments[0].Seq != reviewSeq {
		t.Fatalf("wrong outstanding work: %+v (%v)", snap, err)
	}

	accept := protocol.CompleteTaskRequest{AcceptSubmits: []int64{sub.Post.Seq}, Reason: "Read output"}
	reminders := func() []protocol.BoardPost {
		t.Helper()
		history, err := f.lead.ListBoard(ctx, f.id, client.ListBoardOptions{SinceSeq: reviewSeq})
		testutil.NoError(t, err)
		var out []protocol.BoardPost
		for _, p := range history.Posts {
			if p.Kind == protocol.PostMonitorPing && p.Metadata["assignment_seq"] == float64(reviewSeq) && len(p.Recipients) == 1 && p.Recipients[0] == "reviewer" {
				out = append(out, p)
			}
		}
		return out
	}
	if _, err := f.lead.CompleteTask(ctx, f.id, protocol.CompleteTaskRequest{AcceptSubmits: []int64{-1}, Reason: "invalid"}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("malformed acceptance: %v", err)
	}
	blocked(protocol.CompleteTaskRequest{}, "unresolved submissions")
	if len(reminders()) != 0 {
		t.Fatal("invalid acceptance enqueued a recheck")
	}

	refresh := func(count int) int64 {
		t.Helper()
		if _, err := f.lead.CompleteTask(ctx, f.id, accept); !protocol.IsCode(err, protocol.ErrSHADrift) {
			t.Fatalf("wanted review drift: %v", err)
		}
		posts := reminders()
		if len(posts) != count {
			t.Fatalf("wanted %d rechecks, got %+v", count, posts)
		}
		f.waitIdle(f.id, "reviewer", posts[count-1].Seq)
		return posts[count-1].Seq
	}
	reviewVersion = refresh(1)
	report(protocol.VerifyPass, "Confirmed output on empty input")

	f.writeFile("new-cli-output.txt", "revised")
	if _, err := f.lead.CompleteTask(ctx, f.id, accept); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("expected submission drift: %v", err)
	}
	if len(reminders()) != 1 {
		t.Fatal("stale submission triggered wrong recheck")
	}
	sub = f.submit(writer, writeSeq)
	accept.AcceptSubmits = []int64{sub.Post.Seq}
	reviewVersion = refresh(2)
	blocked(accept, "outstanding assignments")
	if len(reminders()) != 2 {
		t.Fatal("duplicate notice for same version")
	}

	f.writeFile("new-cli-output.txt", "final")
	sub = f.submit(writer, writeSeq)
	accept.AcceptSubmits = []int64{sub.Post.Seq}
	reviewVersion = refresh(3)
	report(protocol.VerifyFail, "Still needs a heading")
	blocked(accept, "outstanding assignments")
	report(protocol.VerifyPass, "Confirmed heading is optional")
	_, err = f.lead.CompleteTask(ctx, f.id, accept)
	testutil.NoError(t, err)
}

func TestSharedImplementationDeliveriesAndAcceptance(t *testing.T) {
	t.Run("accepts-both-deliveries-at-latest-anchor", func(t *testing.T) {
		for _, sc := range []struct {
			name         string
			git          bool
			secondWorker bool
		}{
			{name: "same-member-git", git: true},
			{name: "same-member-directory"},
			{name: "two-members-git", git: true, secondWorker: true},
		} {
			t.Run(sc.name, func(t *testing.T) {
				ctx := t.Context()
				f := newSharedFixture(t, sc.git)
				_, writer, _ := f.spawn("writer", protocol.RoleFixer)
				first := f.assign("writer", protocol.AssignmentImplementation).Seq
				f.writeFile("first.txt", "first deliverable")
				old := f.submit(writer, first)

				name := "writer"
				if sc.secondWorker {
					name = "second"
					_, writer, _ = f.spawn(name, protocol.RoleFixer)
				}
				second := f.assign(name, protocol.AssignmentImplementation).Seq
				f.writeFile("second.txt", "second deliverable")
				newest := f.submit(writer, second)
				if old.RefSHA == newest.RefSHA {
					t.Fatal("distinct contents must produce distinct anchors")
				}
				if _, err := writer.SubmitVerify(ctx, f.id, protocol.SubmitVerifyRequest{Summary: "Untagged"}); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), fmt.Sprintf("assignment_seq=%d", second)) {
					t.Fatalf("untagged submission bypassed assignment: %v", err)
				}
				for _, sub := range []protocol.SubmitVerifyResponse{old, newest} {
					if _, err := f.lead.CompleteTask(ctx, f.id, protocol.CompleteTaskRequest{AcceptSubmits: []int64{sub.Post.Seq}, Reason: "one"}); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "unresolved submissions") {
						t.Fatalf("single accept cleared sibling: %v", err)
					}
				}
				complete := protocol.CompleteTaskRequest{AcceptSubmits: []int64{old.Post.Seq, newest.Post.Seq}, Reason: "both"}
				f.writeFile("second.txt", "unsubmitted edit")
				if _, err := f.lead.CompleteTask(ctx, f.id, complete); !protocol.IsCode(err, protocol.ErrSHADrift) {
					t.Fatalf("post-submit edit did not block completion: %v", err)
				}
				f.writeFile("second.txt", "second deliverable")
				if task, err := f.lead.CompleteTask(ctx, f.id, complete); err != nil || task.Status != protocol.TaskCompleted {
					t.Fatalf("CompleteTask: %+v (%v)", task, err)
				}
				history, err := f.lead.ListBoard(ctx, f.id, client.ListBoardOptions{SinceSeq: newest.Post.Seq})
				testutil.NoError(t, err)
				i := slices.IndexFunc(history.Posts, func(p protocol.BoardPost) bool { return p.Kind == protocol.PostTaskCompleted })
				if i < 0 {
					t.Fatal("missing completion post")
				}
				meta := history.Posts[i].Metadata
				ids, _ := meta["accepted_submit_seqs"].([]any)
				cov, _ := meta["accepted_submit_anchor_seqs"].(map[string]any)
				if !slices.Equal(ids, []any{float64(old.Post.Seq), float64(newest.Post.Seq)}) || cov[strconv.FormatInt(old.Post.Seq, 10)] != float64(newest.Post.Seq) {
					t.Fatalf("unexpected completion metadata: %+v", meta)
				}
			})
		}
	})

	t.Run("lead-acceptance-uses-independently-verified-anchor", func(t *testing.T) {
		ctx := t.Context()
		f := newSharedFixture(t, true)
		_, writer, _ := f.spawn("writer", protocol.RoleFixer)
		first := f.assign("writer", protocol.AssignmentImplementation).Seq
		f.writeFile("first.txt", "lead-routed")
		old := f.submit(writer, first)
		_, qa, _ := f.spawn("qa", protocol.RoleVerifier)
		second := f.assign("writer", protocol.AssignmentImplementation).Seq
		f.writeFile("second.txt", "verified")
		newest := f.submit(writer, second)
		accept := protocol.CompleteTaskRequest{AcceptSubmits: []int64{old.Post.Seq}, Reason: "first"}
		if _, err := f.lead.CompleteTask(ctx, f.id, accept); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("bypassed independent verification: %v", err)
		}
		_, err := qa.ReportVerify(ctx, f.id, protocol.ReportVerifyRequest{
			TargetID: newest.Worker.ID, RefSHA: newest.RefSHA, SubmitPostSeq: newest.Post.Seq, Result: protocol.VerifyPass, Summary: "verified",
		})
		testutil.NoError(t, err)
		if task, err := f.lead.CompleteTask(ctx, f.id, accept); err != nil || task.Status != protocol.TaskCompleted {
			t.Fatalf("CompleteTask: %+v (%v)", task, err)
		}
	})

	t.Run("completes-after-initial-brief-delivery", func(t *testing.T) {
		for _, sc := range []struct {
			name   string
			git    bool
			scoped bool
		}{
			{name: "git-full-brief", git: true},
			{name: "git-ignored-brief-input", git: true, scoped: true},
			{name: "directory-scoped-brief", scoped: true},
		} {
			t.Run(sc.name, func(t *testing.T) {
				ctx := t.Context()
				f := newSharedFixture(t, sc.git)
				var paths []string
				if sc.scoped {
					paths = []string{"brief-input.txt"}
					if sc.git {
						f.writeFile(".gitignore", "brief-input.txt\n")
					}
				}
				_, writer, _ := f.spawn("writer", protocol.RoleFixer, paths...)
				f.writeFile("brief-input.txt", "initial brief result")
				brief := f.submit(writer, 0)
				assignment := f.assign("writer", protocol.AssignmentImplementation).Seq
				f.writeFile("follow-up.txt", "formal assignment result")
				followUp := f.submit(writer, assignment)
				if brief.RefSHA == "" || followUp.RefSHA == "" || brief.RefSHA == followUp.RefSHA {
					t.Fatalf("need distinct anchors: %q vs %q", brief.RefSHA, followUp.RefSHA)
				}
				accept := protocol.CompleteTaskRequest{AcceptSubmits: []int64{brief.Post.Seq, followUp.Post.Seq}, Reason: "both"}
				if sc.scoped {
					f.writeFile("brief-input.txt", "changed brief")
					if _, err := f.lead.CompleteTask(ctx, f.id, accept); !protocol.IsCode(err, protocol.ErrSHADrift) || !strings.Contains(err.Error(), "shared workspace drifted from "+brief.RefSHA) {
						t.Fatalf("did not rehash brief scope: %v", err)
					}
					f.writeFile("brief-input.txt", "initial brief result")
				}
				if res, err := f.lead.CompleteTask(ctx, f.id, accept); err != nil || res.Status != protocol.TaskCompleted {
					t.Fatalf("CompleteTask: %+v (%v)", res, err)
				}
				board, err := f.lead.ListBoard(ctx, f.id, client.ListBoardOptions{SinceSeq: followUp.Post.Seq})
				testutil.NoError(t, err)
				i := slices.IndexFunc(board.Posts, func(p protocol.BoardPost) bool { return p.Kind == protocol.PostTaskCompleted })
				if i < 0 {
					t.Fatal("missing completion post")
				}
				meta := board.Posts[i].Metadata
				accepted, _ := meta["accepted_submit_seqs"].([]any)
				cov, _ := meta["accepted_submit_anchor_seqs"].(map[string]any)
				anchor, covered := cov[strconv.FormatInt(brief.Post.Seq, 10)]
				if !slices.Equal(accepted, []any{float64(brief.Post.Seq), float64(followUp.Post.Seq)}) || (sc.scoped && covered) || (!sc.scoped && anchor != float64(followUp.Post.Seq)) {
					t.Fatalf("unexpected completion metadata: %+v", meta)
				}
			})
		}
	})
}

func TestSharedImplementationReworkOwnershipAndRecovery(t *testing.T) {
	t.Run("rework-keeps-owning-assignment", func(t *testing.T) {
		ctx := t.Context()
		f := newSharedFixture(t, true)
		_, writer, _ := f.spawn("writer", protocol.RoleFixer)
		_, other, _ := f.spawn("other", protocol.RoleFixer)
		_, qa, _ := f.spawn("qa", protocol.RoleVerifier)

		assignment := f.assign("writer", protocol.AssignmentImplementation).Seq
		f.writeFile("delivery.txt", "initial")
		first := f.submit(writer, assignment)

		blocksNewWriter := func() {
			t.Helper()
			for _, name := range []string{"other", "writer"} {
				if _, err := f.lead.PostMessage(ctx, f.id, protocol.PostMessageRequest{
					Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentImplementation, Recipients: []string{name}, Body: "New work",
				}); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), fmt.Sprintf("#%d", assignment)) {
					t.Fatalf("@%s bypassed ownership of #%d: %v", name, assignment, err)
				}
			}
		}
		blocksNewWriter()
		review := f.assign("writer", protocol.AssignmentReview).Seq
		report := func(sub protocol.SubmitVerifyResponse, res protocol.VerifyResult) (*protocol.ReportVerifyResponse, error) {
			return qa.ReportVerify(ctx, f.id, protocol.ReportVerifyRequest{
				TargetID: sub.Worker.ID, RefSHA: sub.RefSHA, SubmitPostSeq: sub.Post.Seq, Result: res, Summary: "checked",
			})
		}
		failed, err := report(first, protocol.VerifyFail)
		if err != nil || failed.Post.Metadata["assignment_seq"] != float64(assignment) || failed.Post.Metadata["submit_post_seq"] != float64(first.Post.Seq) {
			t.Fatalf("fail metadata: %+v (%v)", failed, err)
		}
		if snap, err := f.lead.GetTask(ctx, f.id); err != nil || len(snap.PendingAssignments) != 2 || snap.PendingAssignments[0].Seq != assignment || snap.PendingAssignments[1].Seq != review {
			t.Fatalf("expected reopened assignment + review: %+v (%v)", snap, err)
		}
		blocksNewWriter()
		if _, err := report(first, protocol.VerifyPass); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("pass on failed delivery bypassed resubmission: %v", err)
		}
		for _, seq := range []int64{0, review} {
			if _, err := writer.SubmitVerify(ctx, f.id, protocol.SubmitVerifyRequest{AssignmentSeq: seq, Summary: "Wrong"}); !protocol.IsCode(err, protocol.ErrConflict) {
				t.Fatalf("wrong seq %d accepted: %v", seq, err)
			}
		}
		if _, err := other.SubmitVerify(ctx, f.id, protocol.SubmitVerifyRequest{Summary: "Bypass"}); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("unassigned member bypassed rework ownership: %v", err)
		}

		f.writeFile("delivery.txt", "reworked")
		fixed := f.submit(writer, assignment)
		blocksNewWriter()
		if _, err := report(first, protocol.VerifyFail); !protocol.IsCode(err, protocol.ErrSHADrift) {
			t.Fatalf("stale report reopened newer delivery: %v", err)
		}
		_, err = report(fixed, protocol.VerifyPass)
		testutil.NoError(t, err)
		next := f.assign("other", protocol.AssignmentImplementation).Seq
		snap, err := f.lead.GetTask(ctx, f.id)
		if err != nil || len(snap.PendingAssignments) != 2 || snap.PendingAssignments[0].Seq != review || snap.PendingAssignments[1].Seq != next {
			t.Fatalf("verified rework did not restore flow: %+v (%v)", snap, err)
		}
		if _, err := report(fixed, protocol.VerifyFail); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), fmt.Sprintf("#%d", next)) {
			t.Fatalf("late rejection bypassed new grant: %v", err)
		}
		if after, err := f.lead.GetTask(ctx, f.id); err != nil || after.LatestBoardSeq != snap.LatestBoardSeq {
			t.Fatalf("rejected verdict mutated board: %+v (%v)", after, err)
		}
	})

	t.Run("recovers-historical-overlap", func(t *testing.T) {
		ctx := t.Context()
		f := newSharedFixture(t, true)
		_, original, _ := f.spawn("original", protocol.RoleFixer)
		nextResp, next, _ := f.spawn("next", protocol.RoleFixer)
		_, qa, _ := f.spawn("qa", protocol.RoleVerifier)
		firstAssignment := f.assign("original", protocol.AssignmentImplementation).Seq
		f.writeFile("original.txt", "initial")
		first := f.submit(original, firstAssignment)
		report := func(sub protocol.SubmitVerifyResponse, res protocol.VerifyResult) {
			t.Helper()
			_, err := qa.ReportVerify(ctx, f.id, protocol.ReportVerifyRequest{
				TargetID: sub.Worker.ID, RefSHA: sub.RefSHA, SubmitPostSeq: sub.Post.Seq, Result: res, Summary: "checked",
			})
			testutil.NoError(t, err)
		}
		report(first, protocol.VerifyFail)
		priorGrant, err := f.srv.store.AppendBoardPost(ctx, protocol.BoardPost{
			TaskID: f.id, AuthorID: protocol.MemberLead, Kind: protocol.PostAssignment, Recipients: []string{"next"}, Body: "Already granted",
			Metadata: map[string]any{"assignment_type": string(protocol.AssignmentImplementation), "target_worker_id": nextResp.Worker.ID, "target_worker_name": nextResp.Worker.Name},
		})
		testutil.NoError(t, err)
		assertWaits := func() {
			t.Helper()
			if _, err := original.SubmitVerify(ctx, f.id, protocol.SubmitVerifyRequest{AssignmentSeq: firstAssignment, Summary: "Wait"}); !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), fmt.Sprintf("#%d", priorGrant.Seq)) {
				t.Fatalf("rework displaced existing grant: %v", err)
			}
		}
		assertWaits()
		f.writeFile("next.txt", "granted")
		newer := f.submit(next, priorGrant.Seq)
		assertWaits()
		report(newer, protocol.VerifyPass)
		f.writeFile("original.txt", "corrected")
		report(f.submit(original, firstAssignment), protocol.VerifyPass)
		if completed, err := f.lead.CompleteTask(ctx, f.id, protocol.CompleteTaskRequest{}); err != nil || completed.Status != protocol.TaskCompleted {
			t.Fatalf("historical overlap did not complete: %+v (%v)", completed, err)
		}
	})
}

func TestSharedIntegrationVerification(t *testing.T) {
	t.Run("git-covered-submissions-and-restart", func(t *testing.T) {
		ctx := t.Context()
		h := newHarness(t, nil)
		h.initGit()
		h.writeFile(".gitignore", "local-dependency\n")
		h.writeFile("local-dependency", "dependency at submission\n")
		canonicalRepo, err := filepath.EvalSymlinks(h.repo)
		testutil.NoError(t, err)
		workspaceAlias := filepath.Join(filepath.Dir(h.repo), "workspace-alias")
		testutil.NoError(t, os.Symlink(h.repo, workspaceAlias))

		task := h.createTask(protocol.CreateTaskRequest{WorkspacePath: workspaceAlias, Title: "Integrated release", WorktreeMode: protocol.WorktreeOff})
		id := task.ID
		_, authorA, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "first", Role: protocol.RoleFixer, Worktree: protocol.WorktreeOff})
		workerBResp, authorB, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "second", Role: protocol.RoleFixer, Worktree: protocol.WorktreeOff, VerifyPaths: []string{"second.txt", "local-dependency"}})
		reviewResp, reviewer, tok := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "qa", Role: protocol.RoleVerifier, Worktree: protocol.WorktreeOff})
		_, isolatedReviewer, _ := h.spawnWorker(id, protocol.SpawnWorkerRequest{Name: "isolated-qa", Role: protocol.RoleVerifier, Worktree: protocol.WorktreeOn})
		workerMCP, err := mcp.NewServer(reviewer, mcp.Config{Mode: mcp.ModeWorker, TaskID: id, WorkerID: reviewResp.Worker.ID, WorkerToken: tok})
		testutil.NoError(t, err)

		submit := func(author *client.Client) protocol.SubmitVerifyResponse {
			t.Helper()
			res, err := author.SubmitVerify(ctx, id, protocol.SubmitVerifyRequest{Summary: "Shard", Verifiers: []string{protocol.MemberLead}})
			testutil.NoError(t, err)
			return *res
		}
		snapshot := func(coverage ...int64) int64 {
			t.Helper()
			var res protocol.PostMessageResponse
			callWorkerMCP(t, workerMCP, "worker_integration_snapshot", protocol.IntegrationSnapshotRequest{CoveredSubmitSeqs: coverage}, &res)
			if res.Post.Kind != protocol.PostIntegrationSnapshot || res.Post.Metadata["worktree_path"] != canonicalRepo {
				t.Fatalf("unexpected snapshot: %+v", res.Post)
			}
			return res.Post.Seq
		}
		verdict := func(seq int64, res protocol.VerifyResult) int64 {
			t.Helper()
			var post protocol.ReportVerifyResponse
			callWorkerMCP(t, workerMCP, "worker_report_verify", map[string]any{"integration_snapshot_seq": seq, "result": res, "summary": "Ran checks"}, &post)
			return post.Post.Seq
		}
		blocked := func(code protocol.ErrorCode, want string) {
			t.Helper()
			h.waitAllIdle(id)
			if _, err := h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, code) || !strings.Contains(err.Error(), want) {
				t.Fatalf("expected %s (%s), got %v", code, want, err)
			}
		}

		h.writeFile("first.txt", "first shard\n")
		first := submit(authorA)
		h.writeFile("second.txt", "second shard\n")
		second := submit(authorB)
		blocked(protocol.ErrConflict, "unresolved submissions")
		if _, err := h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{AcceptSubmits: []int64{first.Post.Seq, second.Post.Seq}, Reason: "old"}); !protocol.IsCode(err, protocol.ErrSHADrift) {
			t.Fatalf("expected drift on earlier whole-workspace fragment: %v", err)
		}

		req := protocol.IntegrationSnapshotRequest{CoveredSubmitSeqs: []int64{first.Post.Seq}}
		if _, err := authorA.IntegrationSnapshot(ctx, id, req); !protocol.IsCode(err, protocol.ErrForbidden) {
			t.Fatalf("fixer created snapshot: %v", err)
		}
		if _, err := isolatedReviewer.IntegrationSnapshot(ctx, id, req); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("isolated verifier created snapshot: %v", err)
		}
		partial := snapshot(first.Post.Seq)
		if _, err := h.lead.ReportVerify(ctx, id, protocol.ReportVerifyRequest{VerifierID: reviewResp.Worker.ID, IntegrationSnapshotSeq: partial, Result: protocol.VerifyPass, Summary: "spoof"}); !protocol.IsCode(err, protocol.ErrForbidden) {
			t.Fatalf("unauthenticated lead posted integration verdict: %v", err)
		}
		verdict(partial, protocol.VerifyPass)
		blocked(protocol.ErrConflict, "@second")

		prepared := snapshot(first.Post.Seq, second.Post.Seq)
		h.writeFile("local-dependency", "changed before verdict\n")
		if _, err := reviewer.ReportVerify(ctx, id, protocol.ReportVerifyRequest{IntegrationSnapshotSeq: prepared, Result: protocol.VerifyPass, Summary: "stale"}); !protocol.IsCode(err, protocol.ErrSHADrift) {
			t.Fatalf("git-ignored input drifted unnoticed: %v", err)
		}
		h.writeFile("local-dependency", "dependency at submission\n")
		verdict(prepared, protocol.VerifyPass)
		_, err = reviewer.ReportVerify(ctx, id, protocol.ReportVerifyRequest{
			TargetID: workerBResp.Worker.ID, RefSHA: second.RefSHA, SubmitPostSeq: second.Post.Seq, Result: protocol.VerifyFail, Summary: "bug",
		})
		testutil.NoError(t, err)
		blocked(protocol.ErrConflict, "@second")
		verdict(prepared, protocol.VerifyPass)
		blocked(protocol.ErrConflict, "@second")

		updated := submit(authorB)
		if updated.RefSHA != second.RefSHA || updated.Post.Seq <= second.Post.Seq {
			t.Fatalf("expected same-anchor resubmission: %+v", updated)
		}
		blocked(protocol.ErrConflict, "@second")

		prepared = snapshot(first.Post.Seq, second.Post.Seq, updated.Post.Seq)
		verdict(prepared, protocol.VerifyPass)
		verdict(prepared, protocol.VerifyFail)
		blocked(protocol.ErrConflict, "integration verification failed")

		prepared = snapshot(first.Post.Seq, second.Post.Seq, updated.Post.Seq)
		verdict(prepared, protocol.VerifyPass)
		h.writeFile("README.md", "outside shard change\n")
		blocked(protocol.ErrSHADrift, "take a new snapshot")

		prepared = snapshot(first.Post.Seq, second.Post.Seq, updated.Post.Seq)
		final := verdict(prepared, protocol.VerifyPass)
		h.waitAllIdle(id)
		h.restart(nil)

		if wake, err := h.lead.Wait(ctx, id, protocol.WaitRequest{SinceSeq: prepared, TimeoutSeconds: 1}); err != nil || wake.Event.Post == nil || wake.Event.Post.Seq != final || wake.Event.Post.Kind != protocol.PostVerifyPass {
			t.Fatalf("lead missed persisted verdict after restart: %+v (%v)", wake, err)
		}
		if completed, err := h.lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{Summary: "Release passed"}); err != nil || completed.Status != protocol.TaskCompleted {
			t.Fatalf("CompleteTask: %+v (%v)", completed, err)
		}
		board, err := h.lead.ListBoard(ctx, id, client.ListBoardOptions{SinceSeq: final})
		if err != nil || len(board.Posts) != 1 {
			t.Fatalf("expected 1 completion post: %+v (%v)", board, err)
		}
		post := board.Posts[0]
		if post.Kind != protocol.PostTaskCompleted || post.Metadata["interrupted"] == true || post.Metadata["integration_verify_post_seq"] != float64(final) ||
			!reflect.DeepEqual(post.Metadata["covered_submit_seqs"], []any{float64(first.Post.Seq), float64(second.Post.Seq), float64(updated.Post.Seq)}) ||
			!reflect.DeepEqual(post.Metadata["superseded_submit_seqs"], []any{float64(second.Post.Seq)}) {
			t.Fatalf("incorrect completion audit: %+v", post)
		}
		if unchanged, err := os.ReadFile(filepath.Join(h.repo, "second.txt")); err != nil || string(unchanged) != "second shard\n" {
			t.Fatalf("completion modified workspace: %q (%v)", unchanged, err)
		}
	})

	t.Run("rejects-isolated-submission", func(t *testing.T) {
		ctx := t.Context()
		f := newSharedFixture(t, true)
		fixer, _, _ := f.spawnWorker(f.id, protocol.SpawnWorkerRequest{Name: "isolated-fixer", Role: protocol.RoleFixer, Worktree: protocol.WorktreeOn})
		if fixer.Worker.BranchName == "" {
			t.Fatalf("isolated worktree missing: %+v", fixer)
		}
		f.writeFile(filepath.Join(fixer.Worker.WorktreePath, "isolated.txt"), "branch only")
		sub, err := f.lead.SubmitVerify(ctx, f.id, protocol.SubmitVerifyRequest{WorkerID: fixer.Worker.ID, Summary: "Isolated"})
		testutil.NoError(t, err)
		_, reviewer, _ := f.spawn("qa", protocol.RoleVerifier)
		if _, err := reviewer.IntegrationSnapshot(ctx, f.id, protocol.IntegrationSnapshotRequest{CoveredSubmitSeqs: []int64{sub.Post.Seq}}); !protocol.IsCode(err, protocol.ErrInvalidArgument) || !strings.Contains(err.Error(), "requires individual verification") {
			t.Fatalf("shared snapshot accepted isolated submission: %v", err)
		}
		if current, err := f.srv.store.GetWorker(ctx, fixer.Worker.ID); err != nil || current.VerifiedSHA != "" || current.HeadSHA != sub.RefSHA {
			t.Fatalf("isolated worker state modified: %+v (%v)", current, err)
		}
	})

	t.Run("non-git-and-verify-dir-cleanup", func(t *testing.T) {
		ctx := t.Context()
		f := newSharedFixture(t, false)
		f.writeFile("mod_a.js", "export const a = 1;\n")
		f.writeFile("mod_b.js", "export const b = 2;\n")
		_, fixerA, _ := f.spawn("fixer-a", protocol.RoleFixer, "mod_a.js")
		_, fixerB, _ := f.spawn("fixer-b", protocol.RoleFixer, "mod_b.js")
		qaResp, qa, _ := f.spawn("qa", protocol.RoleVerifier)

		subB, err := fixerB.SubmitVerify(ctx, f.id, protocol.SubmitVerifyRequest{Summary: "B ready", Verifiers: []string{protocol.MemberLead}})
		testutil.NoError(t, err)
		assigned := f.assign("fixer-a", protocol.AssignmentImplementation).Seq
		subA := f.submit(fixerA, assigned)
		f.writeFile("bundle.html", "<html>v1</html>\n")

		if _, err := qa.IntegrationSnapshot(ctx, f.id, protocol.IntegrationSnapshotRequest{CoveredSubmitSeqs: []int64{subA.Post.Seq}, VerifyPaths: []string{"../outside"}}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("invalid verify_paths accepted: %v", err)
		}
		snap, err := qa.IntegrationSnapshot(ctx, f.id, protocol.IntegrationSnapshotRequest{CoveredSubmitSeqs: []int64{subA.Post.Seq, subB.Post.Seq}, VerifyPaths: []string{"bundle.html"}})
		testutil.NoError(t, err)

		verifyDir := filepath.Join(f.repo, ".swarx-verify-test123")
		f.writeFile(filepath.Join(verifyDir, "e2e-report.json"), `{"ok":true}`)
		testutil.NoError(t, f.srv.store.UpdateWorkerVerificationOutputDir(ctx, qaResp.Worker.ID, verifyDir))
		_, err = qa.ReportVerify(ctx, f.id, protocol.ReportVerifyRequest{
			VerifierID: qaResp.Worker.ID, IntegrationSnapshotSeq: snap.Post.Seq, Result: protocol.VerifyPass, Summary: "E2E passed",
		})
		testutil.NoError(t, err)

		f.writeFile("bundle.html", "<html>tampered</html>\n")
		if _, err := f.lead.CompleteTask(ctx, f.id, protocol.CompleteTaskRequest{Summary: "drift"}); !protocol.IsCode(err, protocol.ErrSHADrift) {
			t.Fatalf("expected ErrSHADrift on tampered bundle.html, got %v", err)
		}
		f.writeFile("bundle.html", "<html>v1</html>\n")
		if completed, err := f.lead.CompleteTask(ctx, f.id, protocol.CompleteTaskRequest{Summary: "passed"}); err != nil || completed.Status != protocol.TaskCompleted {
			t.Fatalf("CompleteTask: %+v (%v)", completed, err)
		}
		if _, err := os.Stat(verifyDir); !os.IsNotExist(err) {
			t.Fatalf("expected .swarx-verify-* cleaned up, stat=%v", err)
		}

		// Inverse path: non-verify dir untouched & interrupted completion preserves .swarx-verify-*.
		regularDir := filepath.Join(f.repo, "keep-me")
		testutil.NoError(t, os.MkdirAll(regularDir, 0o755))
		testutil.NoError(t, worktree.CleanupVerificationOutput(f.repo, regularDir))
		if _, err := os.Stat(regularDir); err != nil {
			t.Fatalf("regular dir removed: %v", err)
		}
		t2 := f.createTask(protocol.CreateTaskRequest{Title: "Interrupted", WorktreeMode: protocol.WorktreeOff})
		qa2, _, _ := f.spawnWorker(t2.ID, protocol.SpawnWorkerRequest{Name: "qa2", Role: protocol.RoleVerifier})
		interruptDir := filepath.Join(f.repo, ".swarx-verify-interrupt")
		testutil.NoError(t, os.MkdirAll(interruptDir, 0o700))
		testutil.NoError(t, f.srv.store.UpdateWorkerVerificationOutputDir(ctx, qa2.Worker.ID, interruptDir))
		_, err = f.lead.CompleteTask(ctx, t2.ID, protocol.CompleteTaskRequest{Interrupt: true, Reason: "preserve"})
		testutil.NoError(t, err)
		if _, err := os.Stat(interruptDir); err != nil {
			t.Fatalf("interrupted completion removed .swarx-verify-*: %v", err)
		}
	})
}

func TestReviewAssignmentVerdictFromGeneralWorker(t *testing.T) {
	ctx := t.Context()
	f := newSharedFixture(t, false)
	root, err := filepath.EvalSymlinks(f.repo)
	testutil.NoError(t, err)

	assignReview := func(name string) protocol.BoardPost {
		t.Helper()
		p := f.assign(name, protocol.AssignmentReview)
		if p.Metadata["worktree_path"] != root || p.Metadata["review_bound"] != true || !strings.HasPrefix(p.RefSHA, "scope:") {
			t.Fatalf("review not anchored before delivery: %+v", p)
		}
		return p
	}
	assertWait := func(since int64, want protocol.BoardPost, workerID string) {
		t.Helper()
		if wake, err := f.lead.Wait(ctx, f.id, protocol.WaitRequest{SinceSeq: since, TimeoutSeconds: 1}); err != nil || wake.Event.Post == nil || wake.Event.Post.Seq != want.Seq || wake.Event.Post.Kind != want.Kind || wake.Event.WorkerID != workerID {
			t.Fatalf("lead missed review #%d: %+v (%v)", want.Seq, wake, err)
		}
	}

	reviewer, worker, _ := f.spawn("qa", protocol.RoleGeneral)
	_, other, _ := f.spawn("other", protocol.RoleGeneral)
	assignment := assignReview(reviewer.Worker.ID)
	seq := assignment.Seq
	pass := protocol.PostMessageRequest{
		AuthorID: reviewer.Worker.ID, AssignmentSeq: seq, Result: protocol.VerifyPass, Body: "  Checked valid and malformed inputs.  ",
		Metadata: map[string]any{"assignment_seq": seq + 100, "review_seq": seq + 100, "author_worker_id": "unrelated", "worktree_path": "unrelated"},
	}
	for _, tc := range []struct {
		name string
		cli  *client.Client
		req  protocol.PostMessageRequest
		code protocol.ErrorCode
	}{
		{"public author spoof", f.lead, pass, protocol.ErrForbidden},
		{"other worker spoof", other, pass, protocol.ErrForbidden},
		{"public derived kind", f.lead, protocol.PostMessageRequest{Kind: protocol.PostReviewPass, Body: pass.Body, Metadata: map[string]any{"assignment_seq": seq}}, protocol.ErrForbidden},
		{"wrong referenced kind", worker, protocol.PostMessageRequest{AssignmentSeq: reviewer.BriefPost.Seq, Result: protocol.VerifyPass, Body: pass.Body}, protocol.ErrInvalidArgument},
		{"missing post", worker, protocol.PostMessageRequest{AssignmentSeq: seq + 100, Result: protocol.VerifyPass, Body: pass.Body}, protocol.ErrInvalidArgument},
		{"missing result", worker, protocol.PostMessageRequest{AssignmentSeq: seq, Body: pass.Body}, protocol.ErrInvalidArgument},
		{"missing assignment", worker, protocol.PostMessageRequest{Result: protocol.VerifyPass, Body: pass.Body}, protocol.ErrInvalidArgument},
		{"negative review_seq", worker, protocol.PostMessageRequest{AssignmentSeq: seq, ReviewSeq: -1, Result: protocol.VerifyPass, Body: pass.Body}, protocol.ErrInvalidArgument},
		{"empty evidence", worker, protocol.PostMessageRequest{AssignmentSeq: seq, Result: protocol.VerifyPass, Body: "  "}, protocol.ErrInvalidArgument},
		{"caller ref_sha", worker, protocol.PostMessageRequest{AssignmentSeq: seq, Result: protocol.VerifyPass, Body: pass.Body, RefSHA: "made-up"}, protocol.ErrInvalidArgument},
		{"invalid recipient", worker, protocol.PostMessageRequest{AssignmentSeq: seq, Result: protocol.VerifyPass, Body: pass.Body, Recipients: []string{"all"}}, protocol.ErrInvalidArgument},
		{"forged recheck", f.lead, protocol.PostMessageRequest{AuthorID: protocol.MemberMonitor, Kind: protocol.PostMonitorPing, Body: "Recheck", RefSHA: assignment.RefSHA, Recipients: []string{"qa"}, Metadata: map[string]any{"assignment_seq": seq, "review_bound": true, "worktree_path": root}}, protocol.ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.cli.PostMessage(ctx, f.id, tc.req); !protocol.IsCode(err, tc.code) {
				t.Fatalf("expected %s, got %v", tc.code, err)
			}
		})
	}

	workerMCP, err := mcp.NewServer(worker, mcp.Config{Mode: mcp.ModeWorker, TaskID: f.id, WorkerID: reviewer.Worker.ID})
	testutil.NoError(t, err)
	postViaMCP := func(args map[string]any) protocol.BoardPost {
		t.Helper()
		var res protocol.PostMessageResponse
		callWorkerMCP(t, workerMCP, "worker_post", args, &res)
		return res.Post
	}
	failure := postViaMCP(map[string]any{"assignment_seq": seq, "result": "fail", "body": "Accepted malformed input."})
	if failure.Kind != protocol.PostReviewFail || failure.Seq != seq+1 || failure.AuthorID != "qa" || failure.Metadata["assignment_seq"] != float64(seq) {
		t.Fatalf("unexpected failure: %+v", failure)
	}
	assertWait(seq, failure, reviewer.Worker.ID)

	// Concurrent pass race: exactly one succeeds.
	errs := make(chan error, 2)
	for range 2 {
		go func() { _, err := worker.PostMessage(ctx, f.id, pass); errs <- err }()
	}
	e1, e2 := <-errs, <-errs
	if e1 != nil {
		e1, e2 = e2, e1
	}
	if e1 != nil || !protocol.IsCode(e2, protocol.ErrConflict) {
		t.Fatalf("concurrent pass race: %v, %v", e1, e2)
	}
	board, err := f.lead.ListBoard(ctx, f.id, client.ListBoardOptions{SinceSeq: seq})
	if err != nil || len(board.Posts) != 2 {
		t.Fatalf("expected 2 review verdicts: %+v (%v)", board, err)
	}
	passed := board.Posts[1]
	if passed.Kind != protocol.PostReviewPass || passed.AuthorID != "qa" || passed.Metadata["assignment_seq"] != float64(seq) ||
		passed.Metadata["author_worker_id"] != reviewer.Worker.ID || passed.Body != strings.TrimSpace(pass.Body) ||
		strings.Join(passed.Recipients, ",") != "lead" || passed.RefSHA != assignment.RefSHA || passed.RefSHA != failure.RefSHA ||
		passed.Metadata["review_seq"] != float64(seq) || passed.Metadata["worktree_path"] != root {
		t.Fatalf("unexpected persisted pass: %+v", passed)
	}
	pass.Result = protocol.VerifyFail
	if _, err := worker.PostMessage(ctx, f.id, pass); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("late fail changed completed review: %v", err)
	}

	// Drift + recheck + content revert superseding earlier review_seq.
	recheckAfter := func(after, assignSeq int64) protocol.BoardPost {
		t.Helper()
		b, err := f.lead.ListBoard(ctx, f.id, client.ListBoardOptions{SinceSeq: after})
		if err != nil || len(b.Posts) != 1 {
			t.Fatalf("wanted 1 recheck after #%d: %+v (%v)", after, b, err)
		}
		n := b.Posts[0]
		if n.Kind != protocol.PostMonitorPing || n.AuthorID != protocol.MemberMonitor || n.Metadata["assignment_seq"] != float64(assignSeq) || n.Metadata["review_bound"] != true || n.Metadata["worktree_path"] != root {
			t.Fatalf("unexpected recheck notice: %+v", n)
		}
		return n
	}
	f.writeFile("parser.txt", "changed after review")
	if _, err := worker.PostMessage(ctx, f.id, pass); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("expected drift after edit: %v", err)
	}
	recheck := recheckAfter(passed.Seq, seq)
	for _, rs := range []int64{0, seq} {
		pass.ReviewSeq = rs
		if _, err := worker.PostMessage(ctx, f.id, pass); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("superseded review_seq=%d accepted: %v", rs, err)
		}
	}
	newFailure := postViaMCP(map[string]any{"assignment_seq": seq, "review_seq": recheck.Seq, "result": "fail", "body": "Still broken"})
	if newFailure.Kind != protocol.PostReviewFail || newFailure.RefSHA != recheck.RefSHA || newFailure.RefSHA == passed.RefSHA || newFailure.Metadata["review_seq"] != float64(recheck.Seq) {
		t.Fatalf("fresh fail did not bind recheck: %+v", newFailure)
	}
	pass.ReviewSeq, pass.Result = recheck.Seq, protocol.VerifyPass
	if newPass, err := worker.PostMessage(ctx, f.id, pass); err != nil || newPass.Post.Kind != protocol.PostReviewPass || newPass.Post.RefSHA != newFailure.RefSHA {
		t.Fatalf("recheck pass failed: %+v (%v)", newPass, err)
	}

	pending := assignReview(reviewer.Worker.ID)
	f.writeFile("parser.txt", "changed before first verdict")
	pass.AssignmentSeq, pass.ReviewSeq = pending.Seq, 0
	if _, err := worker.PostMessage(ctx, f.id, pass); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("expected drift on initial verdict: %v", err)
	}
	newNotice := recheckAfter(pending.Seq, pending.Seq)
	if newNotice.RefSHA == pending.RefSHA {
		t.Fatalf("recheck reused old version: %+v", newNotice)
	}
	f.writeFile("parser.txt", "changed after review")
	if _, err := worker.PostMessage(ctx, f.id, pass); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("reverting accepted superseded review: %v", err)
	}
	pass.ReviewSeq = newNotice.Seq
	if _, err := worker.PostMessage(ctx, f.id, pass); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("reverting did not trigger new recheck: %v", err)
	}
	latestNotice := recheckAfter(newNotice.Seq, pending.Seq)
	if latestNotice.RefSHA != pending.RefSHA {
		t.Fatalf("reverted content should bind original hash: %+v", latestNotice)
	}
	for _, rs := range []int64{0, pending.Seq, newNotice.Seq} {
		pass.ReviewSeq = rs
		if _, err := worker.PostMessage(ctx, f.id, pass); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("superseded review_seq=%d accepted after revert: %v", rs, err)
		}
	}

	// Completed task rejects late verdicts; reopened round isolates old/new workers; legacy unversioned review recovers after restart.
	pass.ReviewSeq = 0
	_, err = f.lead.CompleteTask(ctx, f.id, protocol.CompleteTaskRequest{Interrupt: true, Reason: "End round 1"})
	testutil.NoError(t, err)
	if _, err := worker.PostMessage(ctx, f.id, pass); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("completed task accepted late verdict: %v", err)
	}
	_, err = f.lead.ReopenTask(ctx, f.id, protocol.ReopenTaskRequest{})
	testutil.NoError(t, err)
	newReviewer, newWorker, _ := f.spawn("qa", protocol.RoleGeneral)
	if _, err := newWorker.PostMessage(ctx, f.id, pass); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("reused name reported on old round: %v", err)
	}
	current := assignReview(newReviewer.Worker.ID)
	pass.AssignmentSeq = current.Seq
	if _, err := worker.PostMessage(ctx, f.id, pass); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("old token reported on new round: %v", err)
	}
	lastVerdict, err := newWorker.PostMessage(ctx, f.id, pass)
	testutil.NoError(t, err)

	legacy, err := f.srv.store.AppendBoardPost(ctx, protocol.BoardPost{
		TaskID: f.id, AuthorID: protocol.MemberLead, Kind: protocol.PostAssignment, Recipients: []string{"qa"},
		Body: "Legacy review", RefSHA: current.RefSHA, Metadata: current.Metadata,
	})
	testutil.NoError(t, err)
	legacyPass, err := f.srv.store.AppendBoardPost(ctx, protocol.BoardPost{
		TaskID: f.id, AuthorID: "qa", Kind: protocol.PostReviewPass, Recipients: []string{protocol.MemberLead},
		RefSHA: current.RefSHA, Body: "Previously passed", Metadata: map[string]any{
			"assignment_seq": legacy.Seq, "review_seq": legacy.Seq, "review_bound": true, "author_worker_id": newReviewer.Worker.ID, "worktree_path": root,
		},
	})
	testutil.NoError(t, err)

	f.restart(nil)
	assertWait(failure.Seq, passed, reviewer.Worker.ID)
	assertWait(pass.AssignmentSeq, lastVerdict.Post, newReviewer.Worker.ID)
	_, err = f.lead.RetryWorker(ctx, f.id, newReviewer.Worker.ID, protocol.RetryWorkerRequest{})
	testutil.NoError(t, err)
	resumed, _ := f.workerClient(newReviewer.Worker.ID)
	pass.AssignmentSeq = legacy.Seq
	f.waitIdle(f.id, newReviewer.Worker.Name, legacy.Seq)
	if _, err := f.lead.CompleteTask(ctx, f.id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("legacy pass cleared current review: %v", err)
	}
	if _, err := resumed.PostMessage(ctx, f.id, pass); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("legacy assignment trusted without recheck: %v", err)
	}
	legacyNotice := recheckAfter(legacyPass.Seq, legacy.Seq)
	pass.ReviewSeq = legacyNotice.Seq
	if rec, err := resumed.PostMessage(ctx, f.id, pass); err != nil || rec.Post.Kind != protocol.PostReviewPass || rec.Post.RefSHA != current.RefSHA || rec.Post.Metadata["review_seq"] != float64(legacyNotice.Seq) {
		t.Fatalf("legacy review did not recover: %+v (%v)", rec, err)
	}
}
