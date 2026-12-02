package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/mcp"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/worktree"
)

func TestSharedIntegrationVerificationCompletesCurrentCoveredSubmissions(t *testing.T) {
	ctx := t.Context()
	srv, lead, repo := startTestDaemon(t, nil)
	initGitRepo(t, repo)
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, path), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".gitignore", "local-dependency\n")
	write("local-dependency", "dependency at submission\n")
	canonicalRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	workspaceAlias := filepath.Join(filepath.Dir(repo), "workspace-alias")
	if err := os.Symlink(repo, workspaceAlias); err != nil {
		t.Fatal(err)
	}
	task, err := lead.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: workspaceAlias, Title: "Integrated release", LeadAgent: protocol.AgentAntigravity, WorktreeMode: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatal(err)
	}
	id := task.Task.ID
	spawn := func(name string, role protocol.WorkerRole, mode protocol.WorktreeMode, paths ...string) (*client.Client, protocol.Worker, string) {
		t.Helper()
		created, err := lead.SpawnWorker(ctx, id, protocol.SpawnWorkerRequest{
			Name: name, Role: role, Worktree: mode, ProfileID: "self", VerifyPaths: paths,
		})
		if err != nil {
			t.Fatal(err)
		}
		worker := created.Worker
		token, ok := srv.Coordinator().WorkerToken(worker.ID)
		if !ok {
			t.Fatalf("no token for %s", name)
		}
		cli := client.New(client.Options{SocketPath: srv.SocketPath(), DisableAutoStart: true, WorkerID: worker.ID, WorkerToken: token})
		t.Cleanup(func() { _ = cli.Close() })
		return cli, worker, token
	}
	authorA, _, _ := spawn("first", protocol.RoleFixer, protocol.WorktreeOff)
	authorB, workerB, _ := spawn("second", protocol.RoleFixer, protocol.WorktreeOff, "second.txt", "local-dependency")
	reviewer, reviewWorker, token := spawn("qa", protocol.RoleVerifier, protocol.WorktreeOff)
	isolatedReviewer, _, _ := spawn("isolated-qa", protocol.RoleVerifier, protocol.WorktreeOn)
	workerMCP, err := mcp.NewServer(reviewer, mcp.Config{Mode: mcp.ModeWorker, TaskID: id, WorkerID: reviewWorker.ID, WorkerToken: token})
	if err != nil {
		t.Fatal(err)
	}
	callWorker := func(tool string, args any, dst any) {
		t.Helper()
		req, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args},
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := workerMCP.HandleMessage(ctx, req)
		var reply struct {
			Result mcp.CallToolResult `json:"result"`
		}
		if err := json.Unmarshal(raw, &reply); err != nil || reply.Result.IsError || len(reply.Result.Content) != 1 {
			t.Fatalf("%s did not succeed: %s (%v)", tool, raw, err)
		}
		if err := json.Unmarshal([]byte(reply.Result.Content[0].Text), dst); err != nil {
			t.Fatalf("%s did not return its post: %v", tool, err)
		}
	}
	submit := func(author *client.Client) protocol.SubmitVerifyResponse {
		t.Helper()
		res, err := author.SubmitVerify(ctx, id, protocol.SubmitVerifyRequest{Summary: "Review this shard", Verifiers: []string{protocol.MemberLead}})
		if err != nil {
			t.Fatal(err)
		}
		return *res
	}
	snapshot := func(coverage ...int64) int64 {
		t.Helper()
		var result protocol.PostMessageResponse
		callWorker("worker_integration_snapshot", protocol.IntegrationSnapshotRequest{CoveredSubmitSeqs: coverage}, &result)
		if result.Post.Kind != protocol.PostIntegrationSnapshot || result.Post.Metadata["worktree_path"] != canonicalRepo {
			t.Fatalf("reviewer must test the final shared workspace: %+v", result.Post)
		}
		return result.Post.Seq
	}
	verdict := func(seq int64, result protocol.VerifyResult) int64 {
		t.Helper()
		var post protocol.ReportVerifyResponse
		callWorker("worker_report_verify", map[string]any{
			"integration_snapshot_seq": seq, "result": result, "summary": "Ran two release checks",
		}, &post)
		return post.Post.Seq
	}
	idle := func() {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			state, err := lead.GetTask(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			active := false
			for _, w := range state.Workers {
				active = active || w.Status.Active() || w.Status.Blocked()
			}
			if !active {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("test workers did not finish: %+v", state.Workers)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	blocked := func(want protocol.ErrorCode, wantText string) {
		t.Helper()
		idle()
		if _, err := lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{}); !protocol.IsCode(err, want) || !strings.Contains(err.Error(), wantText) {
			t.Fatalf("normal completion should report %s (%s): %v", want, wantText, err)
		}
	}
	write("first.txt", "first shard\n")
	first := submit(authorA)
	write("second.txt", "second shard\n")
	second := submit(authorB)
	blocked(protocol.ErrConflict, "unresolved submissions")
	if _, err := lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{AcceptSubmits: []int64{first.Post.Seq, second.Post.Seq}, Reason: "old review"}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("earlier whole-workspace fragment must drift after the other shard arrives: %v", err)
	}
	request := protocol.IntegrationSnapshotRequest{CoveredSubmitSeqs: []int64{first.Post.Seq}}
	if _, err := authorA.IntegrationSnapshot(ctx, id, request); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("fixer created an integration snapshot: %v", err)
	}
	if _, err := isolatedReviewer.IntegrationSnapshot(ctx, id, request); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("isolated verifier created a snapshot for another directory: %v", err)
	}
	partial := snapshot(first.Post.Seq)
	if _, err := lead.ReportVerify(ctx, id, protocol.ReportVerifyRequest{
		VerifierID: reviewWorker.ID, IntegrationSnapshotSeq: partial, Result: protocol.VerifyPass, Summary: "spoofed",
	}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("unauthenticated lead attached an integration verdict: %v", err)
	}
	verdict(partial, protocol.VerifyPass)
	blocked(protocol.ErrConflict, "@second")

	prepared := snapshot(first.Post.Seq, second.Post.Seq)
	write("local-dependency", "changed before verdict\n")
	if _, err := reviewer.ReportVerify(ctx, id, protocol.ReportVerifyRequest{
		IntegrationSnapshotSeq: prepared, Result: protocol.VerifyPass, Summary: "stale test results",
	}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("a declared Git-ignored input drifted unnoticed: %v", err)
	}
	write("local-dependency", "dependency at submission\n")
	verdict(prepared, protocol.VerifyPass)
	if _, err := reviewer.ReportVerify(ctx, id, protocol.ReportVerifyRequest{
		TargetID: workerB.ID, RefSHA: second.RefSHA, SubmitPostSeq: second.Post.Seq, Result: protocol.VerifyFail, Summary: "independent check found a bug",
	}); err != nil {
		t.Fatal(err)
	}
	blocked(protocol.ErrConflict, "@second")
	verdict(prepared, protocol.VerifyPass)
	blocked(protocol.ErrConflict, "@second")
	updated := submit(authorB)
	if updated.RefSHA != second.RefSHA || updated.Post.Seq <= second.Post.Seq {
		t.Fatalf("test must deliver a new submission with the same file anchor: %+v", updated)
	}
	blocked(protocol.ErrConflict, "@second")

	prepared = snapshot(first.Post.Seq, second.Post.Seq, updated.Post.Seq)
	verdict(prepared, protocol.VerifyPass)
	verdict(prepared, protocol.VerifyFail)
	blocked(protocol.ErrConflict, "integration verification failed")
	prepared = snapshot(first.Post.Seq, second.Post.Seq, updated.Post.Seq)
	verdict(prepared, protocol.VerifyPass)
	write("README.md", "changes outside both shard scopes invalidate final verification\n")
	blocked(protocol.ErrSHADrift, "take a new snapshot")

	prepared = snapshot(first.Post.Seq, second.Post.Seq, updated.Post.Seq)
	final := verdict(prepared, protocol.VerifyPass)
	idle()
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
	wake, err := lead.Wait(ctx, id, protocol.WaitRequest{SinceSeq: prepared, TimeoutSeconds: 1})
	if err != nil || wake.Event.Post == nil || wake.Event.Post.Seq != final || wake.Event.Post.Kind != protocol.PostVerifyPass {
		t.Fatalf("lead must receive the persisted integration verdict after restart: %+v (%v)", wake, err)
	}
	completed, err := lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{Summary: "Release passed"})
	if err != nil || completed.Status != protocol.TaskCompleted {
		t.Fatalf("ordinary completion must consume the current integration verdict: %+v (%v)", completed, err)
	}
	board, err := lead.ListBoard(ctx, id, client.ListBoardOptions{SinceSeq: final})
	if err != nil || len(board.Posts) != 1 {
		t.Fatalf("expected one persisted completion post: %+v (%v)", board, err)
	}
	post := board.Posts[0]
	if post.Kind != protocol.PostTaskCompleted || post.Metadata["interrupted"] == true || post.Metadata["integration_verify_post_seq"] != float64(final) ||
		!reflect.DeepEqual(post.Metadata["covered_submit_seqs"], []any{float64(first.Post.Seq), float64(second.Post.Seq), float64(updated.Post.Seq)}) ||
		!reflect.DeepEqual(post.Metadata["superseded_submit_seqs"], []any{float64(second.Post.Seq)}) {
		t.Fatalf("incorrect completion audit: %+v", post)
	}
	if unchanged, err := os.ReadFile(filepath.Join(repo, "second.txt")); err != nil || string(unchanged) != "second shard\n" {
		t.Fatalf("completion modified the shared workspace: %q (%v)", unchanged, err)
	}
}

func TestSharedIntegrationVerificationRejectsIsolatedSubmission(t *testing.T) {
	ctx := t.Context()
	srv, lead, repo := startTestDaemon(t, nil)
	initGitRepo(t, repo)
	created, err := lead.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "Mixed worktrees", LeadAgent: protocol.AgentAntigravity, WorktreeMode: protocol.WorktreeOff})
	if err != nil {
		t.Fatal(err)
	}
	id := created.Task.ID
	fixer, err := lead.SpawnWorker(ctx, id, protocol.SpawnWorkerRequest{Name: "isolated-fixer", Role: protocol.RoleFixer, ProfileID: "self", Worktree: protocol.WorktreeOn})
	if err != nil || fixer.Worker.BranchName == "" {
		t.Fatalf("isolated worktree missing: %+v (%v)", fixer, err)
	}
	if err := os.WriteFile(filepath.Join(fixer.Worker.WorktreePath, "isolated.txt"), []byte("exists only on the worker branch"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub, err := lead.SubmitVerify(ctx, id, protocol.SubmitVerifyRequest{WorkerID: fixer.Worker.ID, Summary: "Isolated branch"})
	if err != nil {
		t.Fatal(err)
	}
	qa, err := lead.SpawnWorker(ctx, id, protocol.SpawnWorkerRequest{Name: "qa", Role: protocol.RoleVerifier, ProfileID: "self"})
	if err != nil {
		t.Fatal(err)
	}
	token, ok := srv.Coordinator().WorkerToken(qa.Worker.ID)
	if !ok {
		t.Fatal("verifier token not initialized")
	}
	reviewer := client.New(client.Options{SocketPath: srv.SocketPath(), DisableAutoStart: true, WorkerID: qa.Worker.ID, WorkerToken: token})
	t.Cleanup(func() { _ = reviewer.Close() })
	if _, err := reviewer.IntegrationSnapshot(ctx, id, protocol.IntegrationSnapshotRequest{CoveredSubmitSeqs: []int64{sub.Post.Seq}}); !protocol.IsCode(err, protocol.ErrInvalidArgument) || !strings.Contains(err.Error(), "requires individual verification") {
		t.Fatalf("shared snapshot accepted an isolated submission: %v", err)
	}
	current, err := srv.Coordinator().Store().GetWorker(ctx, fixer.Worker.ID)
	if err != nil || current.VerifiedSHA != "" || current.HeadSHA != sub.RefSHA {
		t.Fatalf("isolated submission verification was modified: %+v (%v)", current, err)
	}
}

func TestNonGitSharedIntegrationVerificationAndVerifyDirCleanup(t *testing.T) {
	ctx := t.Context()
	srv, lead, workspace := startTestDaemon(t, nil)
	// Intentionally NO initGitRepo(t, workspace): plain shared directory.
	write := func(rel, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(workspace, rel), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("mod_a.js", "export const a = 1;\n")
	write("mod_b.js", "export const b = 2;\n")

	task, err := lead.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: workspace, Title: "Plain Dir Release", LeadAgent: protocol.AgentAntigravity, WorktreeMode: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatal(err)
	}
	id := task.Task.ID

	spawn := func(name string, role protocol.WorkerRole, paths ...string) (*client.Client, protocol.Worker) {
		t.Helper()
		created, err := lead.SpawnWorker(ctx, id, protocol.SpawnWorkerRequest{
			Name: name, Role: role, Worktree: protocol.WorktreeOff, ProfileID: "self", VerifyPaths: paths,
		})
		if err != nil {
			t.Fatal(err)
		}
		tok, ok := srv.Coordinator().WorkerToken(created.Worker.ID)
		if !ok {
			t.Fatalf("missing token for %s", name)
		}
		cli := client.New(client.Options{SocketPath: srv.SocketPath(), DisableAutoStart: true, WorkerID: created.Worker.ID, WorkerToken: tok})
		t.Cleanup(func() { _ = cli.Close() })
		return cli, created.Worker
	}

	fixerA, _ := spawn("fixer-a", protocol.RoleFixer, "mod_a.js")
	fixerB, _ := spawn("fixer-b", protocol.RoleFixer, "mod_b.js")
	qa, qaWorker := spawn("qa", protocol.RoleVerifier)

	subB, err := fixerB.SubmitVerify(ctx, id, protocol.SubmitVerifyRequest{Summary: "B ready", Verifiers: []string{protocol.MemberLead}})
	if err != nil {
		t.Fatal(err)
	}
	assigned, err := lead.PostMessage(ctx, id, protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentImplementation, Recipients: []string{"fixer-a"}, Body: "Deliver the integrated module"})
	if err != nil {
		t.Fatal(err)
	}
	subA, err := fixerA.SubmitVerify(ctx, id, protocol.SubmitVerifyRequest{AssignmentSeq: assigned.Post.Seq, Summary: "A ready"})
	if err != nil {
		t.Fatal(err)
	}

	// Built integration artifact outside individual fixer verify_paths.
	write("bundle.html", "<html>v1</html>\n")

	if _, err := qa.IntegrationSnapshot(ctx, id, protocol.IntegrationSnapshotRequest{CoveredSubmitSeqs: []int64{subA.Post.Seq}, VerifyPaths: []string{"../outside"}}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("whole-directory submission must still validate request paths: %v", err)
	}
	snap, err := qa.IntegrationSnapshot(ctx, id, protocol.IntegrationSnapshotRequest{
		CoveredSubmitSeqs: []int64{subA.Post.Seq, subB.Post.Seq},
		VerifyPaths:       []string{"bundle.html"},
	})
	if err != nil {
		t.Fatalf("non-git IntegrationSnapshot failed: %v", err)
	}

	// Simulate verifier temporary output directory (.swarx-verify-*); writing evidence must NOT cause drift.
	verifyDir := filepath.Join(workspace, ".swarx-verify-test123")
	if err := os.MkdirAll(verifyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verifyDir, "e2e-report.json"), []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := srv.Coordinator().Store().UpdateWorkerVerificationOutputDir(ctx, qaWorker.ID, verifyDir); err != nil {
		t.Fatal(err)
	}

	if _, err := qa.ReportVerify(ctx, id, protocol.ReportVerifyRequest{
		VerifierID: qaWorker.ID, IntegrationSnapshotSeq: snap.Post.Seq, Result: protocol.VerifyPass, Summary: "E2E passed",
	}); err != nil {
		t.Fatalf("ReportVerify after .swarx-verify-* write failed: %v", err)
	}

	// Tampering with bundle.html must be caught by CompleteTask with ErrSHADrift.
	write("bundle.html", "<html>tampered</html>\n")
	if _, err := lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{Summary: "Should fail drift"}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("expected ErrSHADrift on tampered bundle.html, got %v", err)
	}

	// Restore bundle.html -> ordinary completion succeeds and cleans up .swarx-verify-*.
	write("bundle.html", "<html>v1</html>\n")
	completed, err := lead.CompleteTask(ctx, id, protocol.CompleteTaskRequest{Summary: "Plain dir release passed"})
	if err != nil || completed.Status != protocol.TaskCompleted {
		t.Fatalf("CompleteTask failed: %+v (%v)", completed, err)
	}
	if _, err := os.Stat(verifyDir); !os.IsNotExist(err) {
		t.Fatalf("expected .swarx-verify-* cleaned up on normal completion, stat=%v", err)
	}

	// Inverse path (L2): interrupted completion preserves .swarx-verify-*, and
	// CleanupVerificationOutput never deletes non-.swarx-verify-* directories.
	regularDir := filepath.Join(workspace, "keep-me")
	if err := os.MkdirAll(regularDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := worktree.CleanupVerificationOutput(workspace, regularDir); err != nil {
		t.Fatalf("CleanupVerificationOutput regularDir: %v", err)
	}
	if _, err := os.Stat(regularDir); err != nil {
		t.Fatalf("CleanupVerificationOutput must not delete non-verify dir: %v", err)
	}

	t2, err := lead.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: workspace, Title: "Interrupted Release", LeadAgent: protocol.AgentAntigravity, WorktreeMode: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatal(err)
	}
	qa2Resp, err := lead.SpawnWorker(ctx, t2.Task.ID, protocol.SpawnWorkerRequest{
		Name: "qa2", Role: protocol.RoleVerifier, ProfileID: "self",
	})
	if err != nil {
		t.Fatal(err)
	}
	interruptDir := filepath.Join(workspace, ".swarx-verify-interrupt")
	if err := os.MkdirAll(interruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := srv.Coordinator().Store().UpdateWorkerVerificationOutputDir(ctx, qa2Resp.Worker.ID, interruptDir); err != nil {
		t.Fatal(err)
	}
	if _, err := lead.CompleteTask(ctx, t2.Task.ID, protocol.CompleteTaskRequest{
		Interrupt: true, Reason: "preserve evidence",
	}); err != nil {
		t.Fatalf("interrupted CompleteTask failed: %v", err)
	}
	if _, err := os.Stat(interruptDir); err != nil {
		t.Fatalf("expected .swarx-verify-* preserved on interrupted completion: %v", err)
	}
}
