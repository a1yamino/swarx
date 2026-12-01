package swarm

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/a1yamino/swarx/internal/policy"
	"github.com/a1yamino/swarx/internal/protocol"
)

func TestSubmitVerifyMetadataAndVerifierWakeupPrompt(t *testing.T) {
	ctx := context.Background()
	verifierPrompts := make(chan string, 4)

	rt := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
		return &scriptedSession{
			id:     "sess-" + cfg.WorkerName,
			driver: cfg.Profile.Agent,
			onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
				if cfg.WorkerName == "verifier" {
					verifierPrompts <- text
				}
				return TurnResult{StopReason: "end_turn"}, nil
			},
		}, nil
	})
	wt := newStubWorktree()
	wt.diffPatch = "diff --git a/exporter.go b/exporter.go\n" + strings.Repeat("+line\n", 400)
	coord, repoDir, _ := newTestCoordinator(t, rt, wt, -1)

	taskResp, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir,
		Title:         "Handoff metadata",
		Goal:          "Carry worktree, samples, and verify commands on the board",
		LeadAgent:     protocol.AgentAntigravity,
		WorktreeMode:  protocol.WorktreeAuto,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := taskResp.Task.ID

	verifier, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "Verify changes",
	})
	if err != nil {
		t.Fatalf("SpawnWorker verifier: %v", err)
	}
	// The verifier receives an actual evidence directory under its workspace.
	select {
	case prompt := <-verifierPrompts:
		outputDirs, err := filepath.Glob(filepath.Join(repoDir, ".swarx-verify-*"))
		if err != nil || len(outputDirs) != 1 || !strings.Contains(prompt, outputDirs[0]) {
			t.Fatalf("missing verification output handoff: dirs=%v, err=%v", outputDirs, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("verifier initial turn did not run")
	}
	waitUntil(t, 2*time.Second, "verifier idle", func() bool {
		gw, _ := coord.Store().GetWorker(ctx, verifier.Worker.ID)
		return gw.Status == protocol.WorkerIdle
	})

	// Shared-directory worker (fixer-1 under WorktreeAuto) writes cleaned repoDir as worktree_path.
	fixerShared, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-shared", Role: protocol.RoleFixer, ProfileID: "self", Brief: "Shared fix",
	})
	if err != nil {
		t.Fatalf("SpawnWorker fixer-shared: %v", err)
	}
	// Isolated worktree worker (fixer-iso) writes isolated worktree path.
	fixerIso, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-iso", Role: protocol.RoleFixer, ProfileID: "self", Brief: "Isolated fix", Worktree: protocol.WorktreeOn,
	})
	if err != nil {
		t.Fatalf("SpawnWorker fixer-iso: %v", err)
	}

	subShared, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID:       fixerShared.Worker.ID,
		Summary:        "Shared submit with blank optional slices",
		SamplePaths:    []string{"  ", "\t"},
		VerifyCommands: []string{""},
	})
	if err != nil {
		t.Fatalf("SubmitVerify shared: %v", err)
	}
	if got := metaString(subShared.Post.Metadata, "worktree_path"); got != filepath.Clean(repoDir) {
		t.Fatalf("expected shared worktree_path=%q, got %q", filepath.Clean(repoDir), got)
	}
	if _, hasSamples := subShared.Post.Metadata["sample_paths"]; hasSamples {
		t.Fatalf("expected blank sample_paths omitted, got %+v", subShared.Post.Metadata["sample_paths"])
	}
	if _, hasCmds := subShared.Post.Metadata["verify_commands"]; hasCmds {
		t.Fatalf("expected blank verify_commands omitted, got %+v", subShared.Post.Metadata["verify_commands"])
	}
	// Drain shared submit wakeup before isolated submit.
	select {
	case <-verifierPrompts:
	case <-time.After(2 * time.Second):
		t.Fatal("verifier did not wake for shared submit")
	}

	subIso, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID:       fixerIso.Worker.ID,
		Summary:        "Isolated CSV fix ready",
		SamplePaths:    []string{"  testdata/empty.csv ", "", " testdata/quoted.csv"},
		VerifyCommands: []string{" CGO_ENABLED=0 go test -run TestCSV ./...", "  "},
	})
	if err != nil {
		t.Fatalf("SubmitVerify iso: %v", err)
	}
	if got := metaString(subIso.Post.Metadata, "worktree_path"); got != fixerIso.Worker.WorktreePath {
		t.Fatalf("expected isolated worktree_path=%q, got %q", fixerIso.Worker.WorktreePath, got)
	}
	if samples := metaStringSlice(subIso.Post.Metadata, "sample_paths"); len(samples) != 2 || samples[0] != "testdata/empty.csv" || samples[1] != "testdata/quoted.csv" {
		t.Fatalf("unexpected cleaned sample_paths: %+v", samples)
	}
	if cmds := metaStringSlice(subIso.Post.Metadata, "verify_commands"); len(cmds) != 1 || cmds[0] != "CGO_ENABLED=0 go test -run TestCSV ./..." {
		t.Fatalf("unexpected cleaned verify_commands: %+v", cmds)
	}

	var wakePrompt string
	select {
	case wakePrompt = <-verifierPrompts:
	case <-time.After(2 * time.Second):
		t.Fatal("verifier did not wake for isolated submit")
	}
	for _, want := range []string{
		fmtSeq(subIso.Post.Seq),
		"ref_sha=" + subIso.RefSHA,
		"author_worker_id: " + fixerIso.Worker.ID,
		"branch_name: " + fixerIso.Worker.BranchName,
		"worktree_path: " + fixerIso.Worker.WorktreePath,
		"changed_files: exporter.go",
		"sample_paths: testdata/empty.csv, testdata/quoted.csv",
		"verify_commands: CGO_ENABLED=0 go test -run TestCSV ./...",
		"stat: 1 file changed, 2 insertions(+)",
		"patch_summary:",
		"... (truncated)",
	} {
		if !strings.Contains(wakePrompt, want) {
			t.Fatalf("verifier wakeup prompt missing %q:\n%s", want, wakePrompt)
		}
	}
}

func fmtSeq(seq int64) string {
	return fmt.Sprintf("#%d", seq)
}

func TestListBoardBySeqsDoesNotAdvanceCursor(t *testing.T) {
	ctx := context.Background()
	coord, repoDir, _ := newTestCoordinator(t, nil, nil, -1)

	taskResp, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Seq fetch", Goal: "Preserve cursor", LeadAgent: protocol.AgentAntigravity,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := taskResp.Task.ID
	fixer, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "brief #1",
	})
	if err != nil {
		t.Fatalf("SpawnWorker: %v", err)
	}
	for i := 2; i <= 5; i++ {
		if _, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
			AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Body: "update",
		}); err != nil {
			t.Fatalf("PostMessage %d: %v", i, err)
		}
	}

	// Mark read at seq 1 first so we can verify ListBoardBySeqs([5, 2, 5]) leaves cursor at 1.
	if _, err := coord.Store().MarkRead(ctx, taskID, fixer.Worker.Name, 1); err != nil {
		t.Fatalf("MarkRead: %v", err)
	}

	for _, bad := range [][]int64{nil, {}, {1, 0}, {-1}} {
		if _, err := coord.ListBoardBySeqs(ctx, taskID, bad, fixer.Worker.Name); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument for seqs=%v, got %v", bad, err)
		}
	}

	resp, err := coord.ListBoardBySeqs(ctx, taskID, []int64{5, 2, 5}, fixer.Worker.Name)
	if err != nil {
		t.Fatalf("ListBoardBySeqs: %v", err)
	}
	if resp.LatestSeq != 5 || len(resp.Posts) != 2 || resp.Posts[0].Seq != 2 || resp.Posts[1].Seq != 5 {
		t.Fatalf("unexpected ListBoardBySeqs response: %+v", resp)
	}

	cur, err := coord.Store().GetMemberCursor(ctx, taskID, fixer.Worker.Name)
	if err != nil || cur.LastReadSeq != 1 || cur.LastProcessedSeq != 0 {
		t.Fatalf("ListBoardBySeqs must not advance member_cursors.last_read_seq, got %+v (%v)", cur, err)
	}
}

func TestReportVerifySubmitPostSeqValidationAndAssociation(t *testing.T) {
	ctx := context.Background()
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, nil, wt, -1)

	taskResp, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Submit seq link", Goal: "Validate and link submit_post_seq",
		LeadAgent: protocol.AgentAntigravity, ReworkLimit: 2, WorktreeMode: protocol.WorktreeOn,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := taskResp.Task.ID

	fixerA, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-a", Role: protocol.RoleFixer, ProfileID: "self", Brief: "a", Worktree: protocol.WorktreeOn,
	})
	fixerB, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-b", Role: protocol.RoleFixer, ProfileID: "self", Brief: "b", Worktree: protocol.WorktreeOn,
	})
	verifier, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "v", Worktree: protocol.WorktreeOff,
	})

	subA1, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fixerA.Worker.ID, Summary: "A first try",
	})
	if err != nil {
		t.Fatalf("SubmitVerify A1: %v", err)
	}
	subB1, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fixerB.Worker.ID, Summary: "B first try",
	})
	if err != nil {
		t.Fatalf("SubmitVerify B1: %v", err)
	}

	// Negative submit_post_seq -> ErrInvalidArgument.
	if _, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixerA.Worker.ID, RefSHA: subA1.RefSHA,
		Result: protocol.VerifyFail, Summary: "neg", SubmitPostSeq: -1,
	}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for negative submit_post_seq, got %v", err)
	}

	// Non-submit_verify post (brief #1) -> ErrInvalidArgument.
	if _, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixerA.Worker.ID, RefSHA: subA1.RefSHA,
		Result: protocol.VerifyFail, Summary: "wrong kind", SubmitPostSeq: 1,
	}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument when submit_post_seq points to brief, got %v", err)
	}

	// Another worker's submit_verify -> ErrInvalidArgument.
	if _, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixerA.Worker.ID, RefSHA: subA1.RefSHA,
		Result: protocol.VerifyFail, Summary: "wrong author", SubmitPostSeq: subB1.Post.Seq,
	}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument when submit_post_seq belongs to another worker, got %v", err)
	}

	// Explicit submit_post_seq from fixerA's OLD submission after fixerA submits a new SHA -> ErrSHADrift!
	subA2, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fixerA.Worker.ID, Summary: "A second try",
	})
	if err != nil {
		t.Fatalf("SubmitVerify A2: %v", err)
	}
	if _, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixerA.Worker.ID, RefSHA: subA2.RefSHA,
		Result: protocol.VerifyFail, Summary: "sha mismatch with old submit", SubmitPostSeq: subA1.Post.Seq,
	}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("expected ErrSHADrift when submit_post_seq ref_sha differs from report ref_sha, got %v", err)
	}

	// SubmitPostSeq == 0 auto-associates latest matching submit_verify (subA2), and VerifyFail writes it.
	fail1, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixerA.Worker.ID, RefSHA: subA2.RefSHA,
		Result: protocol.VerifyFail, Summary: "fail 1 auto link",
	})
	if err != nil {
		t.Fatalf("ReportVerify fail 1: %v", err)
	}
	if got := metaInt64(fail1.Post.Metadata, "submit_post_seq"); got != subA2.Post.Seq {
		t.Fatalf("expected auto-linked submit_post_seq=%d on failPost, got %d (%+v)", subA2.Post.Seq, got, fail1.Post.Metadata)
	}
	formattedFail := formatPostsForPrompt([]protocol.BoardPost{fail1.Post})
	if !strings.Contains(formattedFail, "submit_post_seq: #") {
		t.Fatalf("expected formatted verify_fail prompt to contain submit_post_seq, got:\n%s", formattedFail)
	}

	// Explicit SubmitPostSeq on 2nd failure trips escalation; escPost MUST inherit submit_post_seq!
	subA3, _ := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fixerA.Worker.ID, Summary: "A third try",
	})
	escResp, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixerA.Worker.ID, RefSHA: subA3.RefSHA,
		Result: protocol.VerifyFail, Summary: "fail 2 escalates", SubmitPostSeq: subA3.Post.Seq,
	})
	if err != nil || !escResp.Escalated {
		t.Fatalf("expected escalation on 2nd fail, got %+v (%v)", escResp, err)
	}
	if got := metaInt64(escResp.Post.Metadata, "submit_post_seq"); got != subA3.Post.Seq {
		t.Fatalf("expected escPost to inherit submit_post_seq=%d, got %d", subA3.Post.Seq, got)
	}

	// VerifyPass writes submit_post_seq on passPost too.
	passResp, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixerB.Worker.ID, RefSHA: subB1.RefSHA,
		Result: protocol.VerifyPass, Summary: "B passed", SubmitPostSeq: subB1.Post.Seq,
	})
	if err != nil {
		t.Fatalf("ReportVerify pass B: %v", err)
	}
	if got := metaInt64(passResp.Post.Metadata, "submit_post_seq"); got != subB1.Post.Seq {
		t.Fatalf("expected passPost submit_post_seq=%d, got %d", subB1.Post.Seq, got)
	}

	// ReportVerify without any SubmitVerify post on board leaves submit_post_seq unset (0).
	noSubPass, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixerA.Worker.ID, RefSHA: subA3.RefSHA,
		Result: protocol.VerifyPass, Summary: "ok",
	})
	if err != nil {
		t.Fatalf("ReportVerify A3 pass: %v", err)
	}
	if got := metaInt64(noSubPass.Post.Metadata, "submit_post_seq"); got != subA3.Post.Seq {
		t.Fatalf("expected A3 pass auto-linked to subA3 seq=%d, got %d", subA3.Post.Seq, got)
	}

	taskNoSub, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "No submit", Goal: "Shared no submit", LeadAgent: protocol.AgentAntigravity, WorktreeMode: protocol.WorktreeOff,
	})
	sharedFixer, _ := coord.SpawnWorker(ctx, taskNoSub.Task.ID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "work",
	})
	sharedVer, _ := coord.SpawnWorker(ctx, taskNoSub.Task.ID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "verify",
	})
	// Anchored headSHA without any SubmitVerify post on board -> submit_post_seq stays omitted (0).
	noSubPass2, err := coord.ReportVerify(ctx, taskNoSub.Task.ID, protocol.ReportVerifyRequest{
		VerifierID: sharedVer.Worker.ID, TargetID: sharedFixer.Worker.ID, RefSHA: sharedFixer.Worker.HeadSHA,
		Result: protocol.VerifyPass, Summary: "direct pass without submit",
	})
	if err != nil {
		t.Fatalf("ReportVerify without submit post: %v", err)
	}
	if _, exists := noSubPass2.Post.Metadata["submit_post_seq"]; exists {
		t.Fatalf("expected submit_post_seq omitted when no submit_verify exists, got %+v", noSubPass2.Post.Metadata)
	}

	// Non-git shared workspace (wt == nil): empty RefSHA SubmitVerify + empty RefSHA ReportVerify auto-links submit_post_seq!
	coordNoGit, repoDirNoGit, _ := newTestCoordinator(t, nil, nil, -1)
	tNoGit, _ := coordNoGit.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDirNoGit, Title: "Non-git shared", Goal: "Auto-link empty ref_sha", LeadAgent: protocol.AgentAntigravity, WorktreeMode: protocol.WorktreeOff,
	})
	ngFixer, _ := coordNoGit.SpawnWorker(ctx, tNoGit.Task.ID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "work",
	})
	ngVer, _ := coordNoGit.SpawnWorker(ctx, tNoGit.Task.ID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "verify",
	})
	ngSub, err := coordNoGit.SubmitVerify(ctx, tNoGit.Task.ID, protocol.SubmitVerifyRequest{
		WorkerID: ngFixer.Worker.ID, Summary: "non-git ready",
	})
	if err != nil || ngSub.RefSHA != "" {
		t.Fatalf("expected empty ref_sha in non-git shared workspace, got %+v (%v)", ngSub, err)
	}
	ngPass, err := coordNoGit.ReportVerify(ctx, tNoGit.Task.ID, protocol.ReportVerifyRequest{
		VerifierID: ngVer.Worker.ID, TargetID: ngFixer.Worker.ID, Result: protocol.VerifyPass, Summary: "non-git pass",
	})
	if err != nil {
		t.Fatalf("non-git ReportVerify: %v", err)
	}
	if got := metaInt64(ngPass.Post.Metadata, "submit_post_seq"); got != ngSub.Post.Seq {
		t.Fatalf("expected non-git ReportVerify auto-linked to submit_post_seq=%d, got %d", ngSub.Post.Seq, got)
	}
}

func TestWorkerActivityIsolationChunkFoldingAndThrottle(t *testing.T) {
	ctx := context.Background()
	coord, repoDir, _ := newTestCoordinator(t, nil, nil, -1)

	created, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Activity isolation", Goal: "Per-worker buffers and throttle", LeadAgent: protocol.AgentAntigravity,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.ID
	wA, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-a", Role: protocol.RoleFixer, ProfileID: "self", Brief: "a",
	})
	wB, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-b", Role: protocol.RoleFixer, ProfileID: "self", Brief: "b",
	})

	base := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)

	// Worker A records 4 non-chunk events (tool_call, tool_call_update, warning, error),
	// then floods 50 thought_chunk + 100 large UTF-8 message_chunk events.
	for i, kind := range []string{"tool_call", "tool_call_update", "warning", "error"} {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		coord.recordWorkerActivity(taskID, protocol.WorkerActivityEvent{
			TaskID: taskID, WorkerID: wA.Worker.ID, WorkerName: wA.Worker.Name,
			Kind: kind, ToolName: "read_file", Text: kind, Timestamp: ts,
		})
	}
	for i := 0; i < 50; i++ {
		ts := base.Add(time.Duration(10+i) * time.Millisecond)
		coord.recordWorkerActivity(taskID, protocol.WorkerActivityEvent{
			TaskID: taskID, WorkerID: wA.Worker.ID, WorkerName: wA.Worker.Name,
			Kind: "thought_chunk", Text: "thinking...", Timestamp: ts,
		})
	}
	for i := 0; i < 100; i++ {
		ts := base.Add(time.Duration(100+i) * time.Millisecond)
		coord.recordWorkerActivity(taskID, protocol.WorkerActivityEvent{
			TaskID: taskID, WorkerID: wA.Worker.ID, WorkerName: wA.Worker.Name,
			Kind: "message_chunk", Text: "中文块-" + strings.Repeat("甲", 10) + "|", Timestamp: ts,
		})
	}
	// Worker B records 2 tool calls in parallel.
	for i := 0; i < 2; i++ {
		ts := base.Add(time.Duration(5+i) * time.Millisecond)
		coord.recordWorkerActivity(taskID, protocol.WorkerActivityEvent{
			TaskID: taskID, WorkerID: wB.Worker.ID, WorkerName: wB.Worker.Name,
			Kind: "tool_call", ToolName: "run_test", Text: "test", Timestamp: ts,
		})
	}

	snap, err := coord.GetTaskSnapshot(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTaskSnapshot: %v", err)
	}

	var aToolCount, aChunkCount, bToolCount int
	for _, ev := range snap.RecentActivities {
		if ev.WorkerID == wA.Worker.ID {
			if ev.Kind == "message_chunk" || ev.Kind == "thought_chunk" {
				aChunkCount++
				if len(ev.Text) > maxActivityChunkTextBytes {
					t.Fatalf("expected folded chunk <= %d bytes, got %d", maxActivityChunkTextBytes, len(ev.Text))
				}
				if !utf8.ValidString(ev.Text) {
					t.Fatalf("folded chunk truncated mid-UTF8 rune: %q", ev.Text)
				}
			} else {
				aToolCount++
			}
		}
		if ev.WorkerID == wB.Worker.ID && ev.Kind == "tool_call" {
			bToolCount++
		}
	}
	if aToolCount != 4 || aChunkCount != 1 || bToolCount != 2 {
		t.Fatalf("expected A tools=4 chunks=1 and B tools=2 (chunks must not evict tools), got A=(%d,%d) B=%d", aToolCount, aChunkCount, bToolCount)
	}
	// Verify chronological ascending order.
	for i := 1; i < len(snap.RecentActivities); i++ {
		if snap.RecentActivities[i].Timestamp.Before(snap.RecentActivities[i-1].Timestamp) {
			t.Fatalf("recent activities not sorted chronologically at index %d", i)
		}
	}

	// Verify touchWorkerActivity persistence throttle (chunks throttled >= 2s, persistNow=true immediate).
	t0 := base.Add(10 * time.Second)
	tHalf := t0.Add(500 * time.Millisecond)
	tLater := t0.Add(2500 * time.Millisecond)
	tTool := tLater.Add(100 * time.Millisecond)

	coord.touchWorkerActivity(taskID, wA.Worker.ID, t0, false)
	dbW, _ := coord.Store().GetWorker(ctx, wA.Worker.ID)
	if dbW.LastActivityAt == nil || !dbW.LastActivityAt.Equal(t0) {
		t.Fatalf("expected initial chunk persisted at t0=%v, got %v", t0, dbW.LastActivityAt)
	}

	coord.touchWorkerActivity(taskID, wA.Worker.ID, tHalf, false)
	dbW, _ = coord.Store().GetWorker(ctx, wA.Worker.ID)
	if !dbW.LastActivityAt.Equal(t0) {
		t.Fatalf("expected chunk at +500ms throttled in SQLite (stay %v), got %v", t0, dbW.LastActivityAt)
	}
	// In-memory snapshot MUST reflect tHalf immediately!
	snap2, _ := coord.GetTaskSnapshot(ctx, taskID)
	var memMerged *time.Time
	for _, w := range snap2.Workers {
		if w.ID == wA.Worker.ID {
			memMerged = w.LastActivityAt
		}
	}
	if memMerged == nil || !memMerged.Equal(tHalf) {
		t.Fatalf("expected TaskSnapshot.Workers.LastActivityAt merged to %v, got %v", tHalf, memMerged)
	}

	coord.touchWorkerActivity(taskID, wA.Worker.ID, tLater, false)
	dbW, _ = coord.Store().GetWorker(ctx, wA.Worker.ID)
	if !dbW.LastActivityAt.Equal(tLater) {
		t.Fatalf("expected chunk at +2.5s persisted to SQLite (%v), got %v", tLater, dbW.LastActivityAt)
	}

	coord.touchWorkerActivity(taskID, wA.Worker.ID, tTool, true)
	dbW, _ = coord.Store().GetWorker(ctx, wA.Worker.ID)
	if !dbW.LastActivityAt.Equal(tTool) {
		t.Fatalf("expected persistNow=true to persist immediately (%v), got %v", tTool, dbW.LastActivityAt)
	}

	// Completing task clears activity tracking buffers and timestamps.
	if _, err := coord.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{Summary: "done"}); err != nil {
		t.Fatalf("CompleteTask: %v", err)
	}
	if acts := coord.listRecentActivities(taskID); len(acts) != 0 {
		t.Fatalf("expected clearTaskTracking to purge workerActivities, got %d", len(acts))
	}
	coord.mu.Lock()
	_, hasActAt := coord.workerActivityAt[wA.Worker.ID]
	coord.mu.Unlock()
	if hasActAt {
		t.Fatal("expected clearTaskTracking to clear workerActivityAt")
	}
}

func TestTaskSnapshotWorkerStatesWaitingOnAndUnverifiedSubmit(t *testing.T) {
	ctx := context.Background()
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, nil, wt, -1)

	taskResp, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Snapshot states", Goal: "Expose waiting_on and cursors",
		LeadAgent: protocol.AgentAntigravity, LeadApprovalMode: protocol.ApprovalManual,
		AllowLeadMerge: false, WorktreeMode: protocol.WorktreeOn,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := taskResp.Task.ID

	verifier, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "verify", Worktree: protocol.WorktreeOff,
	})
	fSubmit, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-submit", Role: protocol.RoleFixer, ProfileID: "self", Brief: "submit", Worktree: protocol.WorktreeOn, Verifier: verifier.Worker.Name,
	})
	fClar, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-clar", Role: protocol.RoleFixer, ProfileID: "self", Brief: "clar", Worktree: protocol.WorktreeOn,
	})
	fMerge, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-merge", Role: protocol.RoleFixer, ProfileID: "self", Brief: "merge", Worktree: protocol.WorktreeOn, Verifier: verifier.Worker.Name,
	})

	subPending, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fSubmit.Worker.ID, Summary: "waiting on verifier",
	})
	if err != nil {
		t.Fatalf("SubmitVerify fSubmit: %v", err)
	}
	if _, err := coord.AskLead(ctx, taskID, protocol.AskLeadRequest{
		WorkerID: fClar.Worker.ID, Question: "Need input?",
	}); err != nil {
		t.Fatalf("AskLead fClar: %v", err)
	}
	subMerge, _ := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fMerge.Worker.ID, Summary: "ready to merge",
	})
	if _, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fMerge.Worker.ID, RefSHA: subMerge.RefSHA,
		Result: protocol.VerifyPass, Summary: "ok",
	}); err != nil {
		t.Fatalf("ReportVerify pass fMerge: %v", err)
	}
	// Record a live activity for fSubmit so LastActivity is non-nil.
	coord.recordWorkerActivity(taskID, protocol.WorkerActivityEvent{
		TaskID: taskID, WorkerID: fSubmit.Worker.ID, WorkerName: fSubmit.Worker.Name,
		Kind: "tool_call", ToolName: "go_test", Timestamp: time.Now().UTC(),
	})

	snap, err := coord.GetTaskSnapshot(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTaskSnapshot: %v", err)
	}
	if len(snap.MemberCursors) == 0 {
		t.Fatal("expected MemberCursors populated in TaskSnapshot")
	}
	states := make(map[string]protocol.WorkerRuntimeState, len(snap.WorkerStates))
	for _, st := range snap.WorkerStates {
		states[st.WorkerName] = st
	}

	stSub := states[fSubmit.Worker.Name]
	if stSub.UnverifiedSubmitSeq != subPending.Post.Seq || stSub.UnverifiedSubmitSHA != subPending.RefSHA ||
		stSub.AssignedVerifierName != verifier.Worker.Name || stSub.WaitingOn != verifier.Worker.Name ||
		stSub.LastActivity == nil || stSub.LastActivity.ToolName != "go_test" {
		t.Fatalf("unexpected fixer-submit runtime state: %+v", stSub)
	}
	if stClar := states[fClar.Worker.Name]; stClar.WaitingOn != protocol.MemberLead {
		t.Fatalf("expected fixer-clar waiting_on=lead, got %+v", stClar)
	}
	if stMerge := states[fMerge.Worker.Name]; stMerge.WaitingOn != protocol.MemberUser || stMerge.UnverifiedSubmitSeq != 0 {
		t.Fatalf("expected fixer-merge waiting_on=user and unverified_submit_seq=0, got %+v", stMerge)
	}
	// Check permission waiting_on as well.
	permCtx, cancelPerm := context.WithCancel(ctx)
	defer cancelPerm()
	go func() {
		_, _ = coord.EvaluateWorkerPermission(permCtx, taskID, verifier.Worker.ID, PermissionPrompt{
			ToolName: "shell", Action: policy.ActionCommand, Command: "git push origin x",
		})
	}()
	waitUntil(t, 2*time.Second, "verifier waiting_permission", func() bool {
		w, _ := coord.Store().GetWorker(ctx, verifier.Worker.ID)
		return w.Status == protocol.WorkerWaitingPermission
	})
	snapPerm, _ := coord.GetTaskSnapshot(ctx, taskID)
	for _, st := range snapPerm.WorkerStates {
		if st.WorkerID == verifier.Worker.ID && st.WaitingOn != protocol.MemberUser {
			t.Fatalf("expected verifier waiting_permission in manual mode waiting_on=user, got %+v", st)
		}
	}
}

func TestMonitorPingsIdleVerifierWhilePeerBusyAndRevivesStoppedVerifier(t *testing.T) {
	ctx := context.Background()

	t.Run("idle verifier pinged while peer worker is actively streaming", func(t *testing.T) {
		var verifierTurns atomic.Int32
		busyCh := make(chan struct{})
		releaseBusy := make(chan struct{})
		var activityFnMu sync.Mutex
		var busyActivity ActivityHandler

		rt := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
			if cfg.WorkerName == "fixer-busy" {
				activityFnMu.Lock()
				busyActivity = cfg.OnActivity
				activityFnMu.Unlock()
			}
			return &scriptedSession{
				id:     "sess-" + cfg.WorkerName,
				driver: cfg.Profile.Agent,
				onPrompt: func(pctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
					switch cfg.WorkerName {
					case "verifier":
						verifierTurns.Add(1)
					case "fixer-busy":
						select {
						case <-busyCh:
						default:
							close(busyCh)
						}
						select {
						case <-releaseBusy:
						case <-pctx.Done():
							return TurnResult{}, pctx.Err()
						}
					}
					return TurnResult{StopReason: "end_turn"}, nil
				},
			}, nil
		})
		wt := newStubWorktree()
		coord, repoDir, _ := newTestCoordinator(t, rt, wt, 80*time.Millisecond)
		defer close(releaseBusy)

		taskResp, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
			WorkspacePath: repoDir, Title: "Peer busy blindspot", Goal: "Ping silent verifier even while peer active", LeadAgent: protocol.AgentAntigravity,
		})
		taskID := taskResp.Task.ID

		fixerSub, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
			Name: "fixer-sub", Role: protocol.RoleFixer, ProfileID: "self", Brief: "sub",
		})
		verifier, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
			Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "verify",
		})
		waitUntil(t, 2*time.Second, "verifier initial idle", func() bool {
			gw, _ := coord.Store().GetWorker(ctx, verifier.Worker.ID)
			return verifierTurns.Load() == 1 && gw.Status == protocol.WorkerIdle
		})

		// Fixer-sub submits -> verifier runs turn 2 without calling ReportVerify and becomes idle.
		sub, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
			WorkerID: fixerSub.Worker.ID, Summary: "awaiting review",
		})
		if err != nil {
			t.Fatalf("SubmitVerify: %v", err)
		}
		waitUntil(t, 2*time.Second, "verifier turn 2 idle", func() bool {
			gw, _ := coord.Store().GetWorker(ctx, verifier.Worker.ID)
			return verifierTurns.Load() == 2 && gw.Status == protocol.WorkerIdle
		})

		// Now spawn a busy peer worker that stays Active() and emits chunks every 15ms!
		if _, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
			Name: "fixer-busy", Role: protocol.RoleFixer, ProfileID: "self", Brief: "busy loop",
		}); err != nil {
			t.Fatalf("SpawnWorker fixer-busy: %v", err)
		}
		<-busyCh
		stopPump := make(chan struct{})
		defer close(stopPump)
		go func() {
			tk := time.NewTicker(15 * time.Millisecond)
			defer tk.Stop()
			for {
				select {
				case <-stopPump:
					return
				case <-tk.C:
					activityFnMu.Lock()
					fn := busyActivity
					activityFnMu.Unlock()
					if fn != nil {
						fn(protocol.WorkerActivityEvent{
							TaskID: taskID, Kind: "message_chunk", Text: "working...", Timestamp: time.Now().UTC(),
						})
					}
				}
			}
		}()

		// Even while fixer-busy is continuously active, @monitor MUST ping @verifier for the unverified submit!
		waitUntil(t, 2*time.Second, "verifier woken by @monitor despite busy peer", func() bool {
			return verifierTurns.Load() >= 3
		})
		board, _ := coord.ListBoard(ctx, taskID, 0, 0, "")
		var verifierPing *protocol.BoardPost
		for i := range board.Posts {
			p := board.Posts[i]
			if p.Kind == protocol.PostMonitorPing && hasDirectRecipient(p.Recipients, "verifier") {
				verifierPing = &p
			}
			if p.Kind == protocol.PostMonitorPing && hasDirectRecipient(p.Recipients, protocol.MemberLead) {
				t.Fatalf("did not expect @lead ping while fixer-busy is active, got %+v", p)
			}
		}
		if verifierPing == nil {
			t.Fatal("expected @monitor ping for verifier")
		}
		if metaInt64(verifierPing.Metadata, "submit_post_seq") != sub.Post.Seq ||
			metaString(verifierPing.Metadata, "author_worker_id") != fixerSub.Worker.ID ||
			metaString(verifierPing.Metadata, "author_worker_name") != fixerSub.Worker.Name {
			t.Fatalf("expected monitor_ping metadata to include submit_post_seq/author_worker_id/name, got %+v", verifierPing.Metadata)
		}
	})

	t.Run("stopped verifier revived by monitor ping", func(t *testing.T) {
		var verifierTurns atomic.Int32
		rt := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
			return &scriptedSession{
				id:       nonEmpty(cfg.ResumeSessionID, "sess-"+cfg.WorkerName),
				driver:   cfg.Profile.Agent,
				resumeID: cfg.ResumeSessionID,
				onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
					if cfg.WorkerName == "verifier" {
						verifierTurns.Add(1)
					}
					return TurnResult{StopReason: "end_turn"}, nil
				},
			}, nil
		})
		wt := newStubWorktree()
		coord, repoDir, _ := newTestCoordinator(t, rt, wt, 80*time.Millisecond)

		taskResp, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
			WorkspacePath: repoDir, Title: "Stopped verifier", Goal: "Revive stopped verifier", LeadAgent: protocol.AgentAntigravity,
		})
		taskID := taskResp.Task.ID
		fixer, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
			Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "fix",
		})
		verifier, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
			Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "verify",
		})
		waitUntil(t, 2*time.Second, "verifier initial turn", func() bool {
			return verifierTurns.Load() == 1
		})

		// Submit while verifier is active/idle -> wait for turn 2, or stop verifier before submit via explicit Verifiers.
		if _, err := coord.StopWorker(ctx, taskID, verifier.Worker.ID, protocol.StopWorkerRequest{Reason: "paused"}); err != nil {
			t.Fatalf("StopWorker: %v", err)
		}
		if _, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
			WorkerID: fixer.Worker.ID, Summary: "needs stopped verifier", Verifiers: []string{verifier.Worker.Name},
		}); err != nil {
			t.Fatalf("SubmitVerify: %v", err)
		}
		// SubmitVerify wakes stopped verifier directly OR if verifier stays stopped without verifying, monitor revives it.
		// Stop verifier again after any direct wakeup if it ran turn 2 without reporting, then monitor revives turn 3!
		waitUntil(t, 2*time.Second, "verifier ran turn 2", func() bool {
			gw, _ := coord.Store().GetWorker(ctx, verifier.Worker.ID)
			return verifierTurns.Load() >= 2 && gw.Status == protocol.WorkerIdle
		})
		if _, err := coord.StopWorker(ctx, taskID, verifier.Worker.ID, protocol.StopWorkerRequest{Reason: "paused again"}); err != nil {
			t.Fatalf("StopWorker 2: %v", err)
		}
		waitUntil(t, 2*time.Second, "stopped verifier revived by monitor_ping", func() bool {
			return verifierTurns.Load() >= 3
		})
		board, _ := coord.ListBoard(ctx, taskID, 0, 0, "")
		var sawPing bool
		for _, p := range board.Posts {
			if p.Kind == protocol.PostMonitorPing && hasDirectRecipient(p.Recipients, verifier.Worker.Name) {
				sawPing = true
				break
			}
		}
		if !sawPing {
			t.Fatalf("expected monitor_ping post targeting stopped verifier, got %+v", board.Posts)
		}
	})
}

func TestExplicitRecipientsInitialPromptCostDisciplineAndUserOnlyApproval(t *testing.T) {
	ctx := context.Background()
	prompts := make(map[string]string)
	var pmu sync.Mutex

	rt := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
		return &scriptedSession{
			id:     "sess-" + cfg.WorkerName,
			driver: cfg.Profile.Agent,
			onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
				pmu.Lock()
				if _, exists := prompts[cfg.WorkerName]; !exists {
					prompts[cfg.WorkerName] = text
				}
				pmu.Unlock()
				return TurnResult{StopReason: "end_turn"}, nil
			},
		}, nil
	})
	coord, repoDir, _ := newTestCoordinator(t, rt, nil, -1)

	taskResp, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "P0-3 rules", Goal: "Cost discipline and mention boundaries", LeadAgent: protocol.AgentAntigravity,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := taskResp.Task.ID

	if _, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "Verify code",
	}); err != nil {
		t.Fatalf("SpawnWorker verifier: %v", err)
	}
	if _, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "Fix bug", Verifier: "verifier",
	}); err != nil {
		t.Fatalf("SpawnWorker fixer: %v", err)
	}

	waitUntil(t, 2*time.Second, "initial prompts recorded", func() bool {
		pmu.Lock()
		defer pmu.Unlock()
		return prompts["verifier"] != "" && prompts["fixer"] != ""
	})

	pmu.Lock()
	fixerInit := prompts["fixer"]
	verifierInit := prompts["verifier"]
	pmu.Unlock()

	for _, tool := range []string{"worker_post", "worker_submit_verify", "worker_report_verify", "worker_ask_lead", "worker_read_board", "worker_diff"} {
		if !strings.Contains(fixerInit, tool) || !strings.Contains(verifierInit, tool) {
			t.Fatalf("initial prompt missing tool %q", tool)
		}
	}
	for _, want := range []string{"Team Roster:", "@verifier", "@fixer", "paired_verifier: @verifier", "Body @names are plain text", "#seq"} {
		if !strings.Contains(fixerInit, want) {
			t.Fatalf("fixer initial prompt missing %q:\n%s", want, fixerInit)
		}
	}
	if !strings.Contains(verifierInit, "worker_report_verify") || !strings.Contains(verifierInit, "submit_post_seq") {
		t.Fatalf("verifier initial prompt missing verifier handoff workflow:\n%s", verifierInit)
	}

	// Text that resembles a worker, a broadcast or a scoped package stays in the body.
	body := "@all @oai/sky @codex @lead @fixer 请@verifier"
	postResp, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{Body: body})
	if err != nil || postResp.Post.Body != body || len(postResp.Post.Recipients) != 0 {
		t.Fatalf("board-only post: %+v (%v)", postResp, err)
	}

	before := postResp.Post.Seq
	for _, bad := range []string{"oai", "@", "monitor"} {
		_, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{Recipients: []string{"fixer", bad}, Body: "reject whole post"})
		if !protocol.IsCode(err, protocol.ErrInvalidArgument) || !strings.Contains(err.Error(), bad) || !strings.Contains(err.Error(), "fixer") || !strings.Contains(err.Error(), "verifiers") {
			t.Fatalf("invalid recipient %q: %v", bad, err)
		}
	}
	if seq, err := coord.Store().LatestBoardSeq(ctx, taskID); err != nil || seq != before {
		t.Fatalf("invalid posts advanced board from %d to %d (%v)", before, seq, err)
	}

	// SetApprovalMode strict user check.
	for _, badActor := range []string{"", "lead", "fixer"} {
		if _, err := coord.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
			Mode: protocol.ApprovalAlwaysAllow, UpdatedBy: badActor,
		}); !protocol.IsCode(err, protocol.ErrForbidden) {
			t.Fatalf("expected ErrForbidden for UpdatedBy=%q, got %v", badActor, err)
		}
	}
	okResp, err := coord.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
		Mode: protocol.ApprovalLeadDelegated, UpdatedBy: " USER ",
	})
	if err != nil || okResp.Task.LeadApprovalMode != protocol.ApprovalLeadDelegated {
		t.Fatalf("expected user SetApprovalMode to succeed, got %+v (%v)", okResp, err)
	}
}
