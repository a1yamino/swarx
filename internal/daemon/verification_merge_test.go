package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestTaskMergeAuthorizationCanBeChangedWithoutAMerge(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	task := h.createTask(protocol.CreateTaskRequest{Title: "Review", Goal: "Check merge authorization"})

	update := func(body string, worker bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, protocol.PathTasks+"/"+task.ID+"/merge-authorization", strings.NewReader(body))
		if worker {
			req.Header.Set(client.HeaderWorkerID, "worker")
		}
		resp := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(resp, req)
		return resp
	}
	if resp := update(`{"allow_lead_merge":true}`, true); resp.Code != http.StatusForbidden {
		t.Fatalf("worker authorization status %d, want 403", resp.Code)
	}
	if resp := update(`{}`, false); resp.Code != http.StatusBadRequest {
		t.Fatalf("missing authorization status %d, want 400", resp.Code)
	}
	for _, tc := range []struct {
		body string
		want bool
	}{{`{"allow_lead_merge":true}`, true}, {`{"allow_lead_merge":false}`, false}} {
		resp := update(tc.body, false)
		var got protocol.Task
		if err := json.Unmarshal(resp.Body.Bytes(), &got); err != nil || resp.Code != http.StatusOK || got.AllowLeadMerge != tc.want {
			t.Fatalf("update to %v returned %d %s (%v)", tc.want, resp.Code, resp.Body.String(), err)
		}
		if snap, err := h.lead.GetTask(ctx, task.ID); err != nil || snap.Task.AllowLeadMerge != tc.want || snap.Task.Status != protocol.TaskActive {
			t.Fatalf("snapshot not updated independently of merging: %+v (%v)", snap, err)
		}
	}
}

func TestDaemonLatestVerificationControlsLeadMerge(t *testing.T) {
	for _, mode := range []string{"live_report", "legacy_record_after_restart"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			h := newHarness(t, nil)
			h.initGit()

			task := h.createTask(protocol.CreateTaskRequest{Title: "Review current verdict", WorktreeMode: protocol.WorktreeOn})
			base := runGitInDir(t, h.repo, "rev-parse", "HEAD")
			verifier, verify, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "verifier", Role: protocol.RoleVerifier, Worktree: protocol.WorktreeOff})
			fixer, author, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "fixer", Role: protocol.RoleFixer, Worktree: protocol.WorktreeOn})

			const filename, contents = "verified.txt", "verified work\n"
			h.writeFile(filepath.Join(fixer.Worker.WorktreePath, filename), contents)
			sub, err := author.SubmitVerify(ctx, task.ID, protocol.SubmitVerifyRequest{Summary: "add verified file"})
			if err != nil || sub.RefSHA == "" {
				t.Fatalf("submit: %+v (%v)", sub, err)
			}
			report := func(result protocol.VerifyResult) *protocol.ReportVerifyResponse {
				t.Helper()
				resp, err := verify.ReportVerify(ctx, task.ID, protocol.ReportVerifyRequest{
					TargetID: fixer.Worker.ID, RefSHA: sub.RefSHA, Result: result, Summary: string(result),
				})
				testutil.NoError(t, err)
				return resp
			}
			if pass := report(protocol.VerifyPass); pass.TaskStatus != protocol.TaskWaitingMerge {
				t.Fatalf("first pass should wait for merge authorization: %+v", pass)
			}

			if mode == "legacy_record_after_restart" {
				_, err := h.srv.store.AppendBoardPost(ctx, protocol.BoardPost{
					TaskID: task.ID, Kind: protocol.PostVerifyFail, RefSHA: sub.RefSHA, AuthorID: verifier.Worker.Name,
					Recipients: []string{fixer.Worker.Name}, Body: "later check failed",
					Metadata: map[string]any{"target_worker_id": fixer.Worker.ID, "target_worker_name": fixer.Worker.Name},
				})
				testutil.NoError(t, err)
				h.restart(nil)
			} else if fail := report(protocol.VerifyFail); fail.Post.Kind != protocol.PostVerifyFail {
				t.Fatalf("expected recorded failure: %+v", fail)
			}

			_, err = h.lead.SetLeadMergeAuthorization(ctx, task.ID, true)
			testutil.NoError(t, err)
			if merge, err := h.lead.Merge(ctx, task.ID, protocol.MergeRequest{
				WorkerID: fixer.Worker.ID, ExpectedSHA: sub.RefSHA, Actor: protocol.MemberLead,
			}); !protocol.IsCode(err, protocol.ErrConflict) {
				t.Fatalf("lead merge after later failure should be rejected: %+v (%v)", merge, err)
			}
			if got := runGitInDir(t, h.repo, "rev-parse", "HEAD"); got != base {
				t.Fatalf("rejected merge changed HEAD from %s to %s", base, got)
			}
			if _, err := os.Stat(filepath.Join(h.repo, filename)); !os.IsNotExist(err) {
				t.Fatalf("rejected commit affected main workspace: %v", err)
			}
			if updated, err := h.srv.store.GetWorker(ctx, fixer.Worker.ID); err != nil || updated.VerifiedSHA != "" {
				t.Fatalf("rejected SHA still marks worker verified: %+v (%v)", updated, err)
			}
			if inbox, err := h.lead.Inbox(ctx, task.ID, protocol.MemberLead); err != nil || len(inbox.WaitingMerge) != 0 {
				t.Fatalf("outdated merge pause remains: %+v (%v)", inbox, err)
			}
			if snap, err := h.lead.GetTask(ctx, task.ID); err != nil || snap.Task.Status != protocol.TaskActive {
				t.Fatalf("task should be active for rework: %+v (%v)", snap, err)
			}
			if mode == "legacy_record_after_restart" {
				if wait, err := h.lead.Wait(ctx, task.ID, protocol.WaitRequest{TimeoutSeconds: 1}); err != nil || wait.Event.Type != protocol.EventHeartbeat {
					t.Fatalf("restart resurfaced rejected verification: %+v (%v)", wait, err)
				}
				return
			}
			if pass := report(protocol.VerifyPass); pass.TaskStatus != protocol.TaskActive {
				t.Fatalf("new pass for same SHA should merge: %+v", pass)
			}
			if got, err := os.ReadFile(filepath.Join(h.repo, filename)); err != nil || string(got) != contents {
				t.Fatalf("new pass did not merge verified work: %q (%v)", got, err)
			}
		})
	}
}

func TestDaemonLeadCompletionChecksSubmissionAnchor(t *testing.T) {
	for _, mode := range []protocol.WorktreeMode{protocol.WorktreeOff, protocol.WorktreeOn} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := t.Context()
			h := newHarness(t, nil)
			h.initGit()
			h.writeFile("value.go", "package demo\nconst Version = 0\n")
			runGitInDir(t, h.repo, "add", "value.go")
			runGitInDir(t, h.repo, "commit", "-m", "track test source")

			task := h.createTask(protocol.CreateTaskRequest{Title: "Lead acceptance", WorktreeMode: mode})
			fixer, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{
				Name: "fixer", Role: protocol.RoleFixer, Brief: "Update source", VerifyPaths: []string{"value.go"},
			})
			h.waitAllIdle(task.ID)

			source := filepath.Join(fixer.Worker.WorktreePath, "value.go")
			submit := func() *protocol.SubmitVerifyResponse {
				t.Helper()
				sub, err := h.lead.SubmitVerify(ctx, task.ID, protocol.SubmitVerifyRequest{WorkerID: fixer.Worker.ID, Summary: "review"})
				if err != nil || sub.RefSHA == "" {
					t.Fatalf("submit: %+v (%v)", sub, err)
				}
				return sub
			}
			h.writeFile(source, "package demo\nconst Version = 1\n")
			first := submit()
			h.writeFile(source, "package demo\nconst Version = 2\n")
			accept := protocol.CompleteTaskRequest{AcceptSubmits: []int64{first.Post.Seq}, Reason: "reviewed"}
			if _, err := h.lead.CompleteTask(ctx, task.ID, accept); !protocol.IsCode(err, protocol.ErrSHADrift) {
				t.Fatalf("completion must reject changed tracked file: %v", err)
			}
			if snap, err := h.lead.GetTask(ctx, task.ID); err != nil || snap.Task.Status != protocol.TaskActive || snap.LatestBoardSeq != first.Post.Seq || snap.Workers[0].Status != protocol.WorkerIdle {
				t.Fatalf("drift must keep task open: %+v (%v)", snap, err)
			}
			second := submit()
			if mode == protocol.WorktreeOff {
				h.writeFile("README.md", "# unrelated change\n")
			}
			accept.AcceptSubmits = []int64{second.Post.Seq}
			if completed, err := h.lead.CompleteTask(ctx, task.ID, accept); err != nil || completed.Status != protocol.TaskCompleted {
				t.Fatalf("fresh submission should complete: %+v (%v)", completed, err)
			}
		})
	}
}

func TestSharedVerificationScopeAndTamperDetection(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	h.initGit()
	h.writeFile("src/logic.go", "first version")
	h.writeFile("deps/[lib]:1", "input")
	h.writeFile(".gitignore", "deps/\n")

	task := h.createTask(protocol.CreateTaskRequest{Title: "shared verification", WorktreeMode: protocol.WorktreeOff})
	if _, err := h.lead.SpawnWorker(ctx, task.ID, protocol.SpawnWorkerRequest{Name: "outside", ProfileID: "self", VerifyPaths: []string{"../other"}}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected invalid relative input: %v", err)
	}

	// 1) Unscoped shared workspace anchor (+patch:) detects both tracked and untracked tampering.
	unscoped, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "unscoped", Role: protocol.RoleFixer, Worktree: protocol.WorktreeOff})
	verifier, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "review", Role: protocol.RoleVerifier, Worktree: protocol.WorktreeOff})
	verify := func(targetID string, r *protocol.SubmitVerifyResponse, want protocol.ErrorCode) {
		t.Helper()
		_, err := h.lead.ReportVerify(ctx, task.ID, protocol.ReportVerifyRequest{
			VerifierID: verifier.Worker.ID, TargetID: targetID, RefSHA: r.RefSHA, SubmitPostSeq: r.Post.Seq, Result: protocol.VerifyPass,
		})
		if want != "" && !protocol.IsCode(err, want) || want == "" && err != nil {
			t.Fatalf("verify target=%s expected %q, got %v", targetID, want, err)
		}
	}

	h.writeFile("README.md", "# demo\nv1\n")
	sub1, err := h.lead.SubmitVerify(ctx, task.ID, protocol.SubmitVerifyRequest{WorkerID: unscoped.Worker.ID, Summary: "v1"})
	if err != nil || !strings.Contains(sub1.RefSHA, "+patch:") {
		t.Fatalf("expected +patch: anchor, got %+v (%v)", sub1, err)
	}
	h.writeFile("README.md", "# demo\nv2-tampered\n")
	verify(unscoped.Worker.ID, sub1, protocol.ErrSHADrift)
	sub2, err := h.lead.SubmitVerify(ctx, task.ID, protocol.SubmitVerifyRequest{WorkerID: unscoped.Worker.ID, Summary: "v2"})
	if err != nil || sub2.RefSHA == sub1.RefSHA {
		t.Fatalf("expected updated anchor: %+v (%v)", sub2, err)
	}
	h.writeFile("extra_untracked.txt", "sneaky\n")
	verify(unscoped.Worker.ID, sub2, protocol.ErrSHADrift)
	sub3, err := h.lead.SubmitVerify(ctx, task.ID, protocol.SubmitVerifyRequest{WorkerID: unscoped.Worker.ID, Summary: "v3"})
	testutil.NoError(t, err)
	verify(unscoped.Worker.ID, sub3, "")

	// 2) Scoped VerifyPaths ignores unrelated changes, catches tracked/ignored/new files in scope, and survives RetryWorker.
	scoped, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, Worktree: protocol.WorktreeOff, VerifyPaths: []string{"src", "deps/[lib]:1", "future"},
	})
	submitScoped := func() *protocol.SubmitVerifyResponse {
		t.Helper()
		r, err := h.lead.SubmitVerify(ctx, task.ID, protocol.SubmitVerifyRequest{
			WorkerID: scoped.Worker.ID, Summary: "check", SamplePaths: []string{"qa/screen.png"},
		})
		if err != nil || !strings.HasPrefix(r.RefSHA, "scope:") {
			t.Fatalf("unexpected scoped anchor: %+v (%v)", r, err)
		}
		return r
	}
	r := submitScoped()
	h.writeFile("qa/screen.png", "independent")
	h.writeFile("src-other/logic.go", "another member")
	h.writeFile("deps/l:1", "literal pathspec decoy")
	runGitInDir(t, h.repo, "add", "src-other")
	runGitInDir(t, h.repo, "commit", "-m", "unrelated scoped fixture")
	verify(scoped.Worker.ID, r, "")

	h.writeFile("src/logic.go", "second version")
	verify(scoped.Worker.ID, r, protocol.ErrSHADrift)
	r = submitScoped()
	h.writeFile("deps/[lib]:1", "changed ignored dependency")
	verify(scoped.Worker.ID, r, protocol.ErrSHADrift)
	r = submitScoped()
	h.writeFile("future/nested/file", "newly present")
	verify(scoped.Worker.ID, r, protocol.ErrSHADrift)

	_, err = h.lead.PostMessage(ctx, task.ID, protocol.PostMessageRequest{
		Kind: protocol.PostBrief, Recipients: []string{"fixer"}, Body: "follow-up", Metadata: map[string]any{"verify_paths": []string{"other"}},
	})
	testutil.NoError(t, err)
	_, err = h.lead.RetryWorker(ctx, task.ID, scoped.Worker.ID, protocol.RetryWorkerRequest{})
	testutil.NoError(t, err)
	if paths, err := h.srv.store.WorkerVerifyPaths(ctx, task.ID, scoped.Worker.ID); err != nil || !slices.Equal(paths, []string{"deps/[lib]:1", "future", "src"}) {
		t.Fatalf("retry lost assignment scope: %q (%v)", paths, err)
	}
	r = submitScoped()
	h.writeFile("future/nested/file", "changed after retry")
	verify(scoped.Worker.ID, r, protocol.ErrSHADrift)
}
