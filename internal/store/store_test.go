package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("Open(%q): %v", dbPath, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func createTestWorkspace(t *testing.T, ctx context.Context, s *Store) protocol.Workspace {
	t.Helper()
	ws, err := s.EnsureWorkspace(ctx, t.TempDir())
	testutil.NoError(t, err, "EnsureWorkspace")
	return ws
}

func createTestTask(t *testing.T, ctx context.Context, s *Store, workspaceID, title, goal string) protocol.Task {
	t.Helper()
	task, err := s.CreateTask(ctx, protocol.Task{
		WorkspaceID: workspaceID, Title: title, Goal: goal, LeadAgent: protocol.AgentAntigravity,
	})
	testutil.NoError(t, err, "CreateTask")
	return task
}

func createTestWorker(t *testing.T, ctx context.Context, s *Store, taskID, name string, role protocol.WorkerRole) protocol.Worker {
	t.Helper()
	worker, err := s.CreateWorker(ctx, protocol.Worker{
		TaskID: taskID, Name: name, Role: role, ProfileID: "self", Driver: protocol.AgentAntigravity,
	})
	testutil.NoError(t, err, "CreateWorker")
	return worker
}

func TestOpenWALForeignKeysAndIdempotentMigrations(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "nested", "state.db")

	s, err := Open(ctx, dbPath)
	testutil.NoError(t, err, "Open")
	mode, err := s.JournalMode(ctx)
	testutil.NoError(t, err, "JournalMode")
	if strings.ToLower(mode) != "wal" {
		t.Fatalf("expected WAL journal_mode, got %q", mode)
	}
	fk, err := s.ForeignKeysEnabled(ctx)
	if err != nil || !fk {
		t.Fatalf("expected foreign_keys=ON, got enabled=%v err=%v", fk, err)
	}
	v, err := s.SchemaVersion(ctx)
	if err != nil || v != migrations[len(migrations)-1].version {
		t.Fatalf("expected current schema version, got v=%d err=%v", v, err)
	}

	// Verify all required tables exist.
	requiredTables := []string{
		"workspaces",
		"tasks",
		"workers",
		"board_posts",
		"member_cursors",
		"permission_requests",
		"pty_sessions",
		"waiting_merges",
		"task_session_bindings",
		"model_catalogs",
	}
	for _, tbl := range requiredTables {
		var name string
		if err := s.DB().QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name=?", tbl).Scan(&name); err != nil {
			t.Fatalf("expected table %q to exist: %v", tbl, err)
		}
	}

	// Verify foreign key constraint is genuinely enforced (creating task for nonexistent workspace fails).
	if _, err := s.CreateTask(ctx, protocol.Task{
		WorkspaceID: "ws_missing",
		Title:       "orphan",
		Goal:        "should fail FK",
		LeadAgent:   protocol.AgentAntigravity,
	}); err == nil {
		t.Fatal("expected foreign key violation for nonexistent workspace_id")
	}

	_ = s.Close()

	// Re-open the same database file to verify idempotent migrations.
	s2, err := Open(ctx, dbPath)
	testutil.NoError(t, err, "re-open")
	defer s2.Close()
	if v2, err := s2.SchemaVersion(ctx); err != nil || v2 != migrations[len(migrations)-1].version {
		t.Fatalf("expected current schema version on reopen, got %d (%v)", v2, err)
	}
}

func TestForegroundModelMigrationPreservesLegacyWorker(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v1.db")
	legacy, err := sql.Open("sqlite", dbPath)
	testutil.NoError(t, err, "open legacy fixture")
	defer legacy.Close()
	if _, err := legacy.ExecContext(ctx, migrations[0].sql+`
CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL);
INSERT INTO schema_migrations VALUES (1, 'initial_schema', '2026-01-01T00:00:00Z');
INSERT INTO workspaces VALUES ('ws-1', '/legacy', '2026-01-01T00:00:00Z');
INSERT INTO tasks (id, workspace_id, title, goal, lead_agent, lead_profile, created_at, updated_at)
VALUES ('task-1', 'ws-1', 'Existing task', 'Existing goal', 'codex', '', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
INSERT INTO workers (id, task_id, name, role, profile_id, driver, native_session_id, worktree_path, updated_at)
VALUES ('worker-1', 'task-1', 'Existing worker', 'general', 'self', 'codex', 'session-1', '/legacy', '2026-01-01T00:00:00Z');
`); err != nil {
		t.Fatalf("seed legacy fixture: %v", err)
	}
	testutil.NoError(t, legacy.Close(), "close legacy fixture")

	s, err := Open(ctx, dbPath)
	testutil.NoError(t, err, "migrate legacy database")
	defer s.Close()
	worker, err := s.GetWorker(ctx, "worker-1")
	if err != nil || worker.NativeSessionID != "session-1" || worker.ForegroundModel != "" || worker.VerifiedSHA != "" || worker.AssignedVerifier != "" || worker.LastActivityAt != nil {
		t.Fatalf("expected legacy worker to keep its session with default recovery columns, got %+v (%v)", worker, err)
	}
	if worker.WorktreePath != "/legacy" || worker.WorktreeScope != protocol.WorktreeShared ||
		worker.WorktreeRequested != "" || worker.WorktreeMode != "" || worker.WorktreeReason != "" ||
		worker.TaskRootGitKind != "" || worker.TaskRootBranch != "" {
		t.Fatalf("expected migration to preserve the legacy workspace without inventing provenance, got %+v", worker)
	}
	task, err := s.GetTask(ctx, "task-1")
	if err != nil || task.LeadWaitSeq != 0 || task.Archived {
		t.Fatalf("expected legacy task to migrate as unarchived with lead_wait_seq=0, got %+v (%v)", task, err)
	}
	if v, err := s.SchemaVersion(ctx); err != nil || v != migrations[len(migrations)-1].version {
		t.Fatalf("expected legacy DB upgraded to current schema version, got %d (%v)", v, err)
	}
}

func TestMigrationV3RecoveryStateAndWaitingMergesCRUD(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	ws := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, ws.ID, "Recovery state test", "Verify v3 columns and waiting_merges")

	// UpdateTaskLeadWaitSeq must be strictly monotonic.
	testutil.NoError(t, s.UpdateTaskLeadWaitSeq(ctx, task.ID, 5), "UpdateTaskLeadWaitSeq(5)")
	testutil.NoError(t, s.UpdateTaskLeadWaitSeq(ctx, task.ID, 3), "UpdateTaskLeadWaitSeq(3)")
	gotTask, err := s.GetTask(ctx, task.ID)
	if err != nil || gotTask.LeadWaitSeq != 5 {
		t.Fatalf("expected lead_wait_seq=5 (monotonic), got %+v (%v)", gotTask, err)
	}
	testutil.NoError(t, s.UpdateTaskLeadWaitSeq(ctx, task.ID, 9), "UpdateTaskLeadWaitSeq(9)")
	gotTask, err = s.GetTask(ctx, task.ID)
	if err != nil || gotTask.LeadWaitSeq != 9 {
		t.Fatalf("expected lead_wait_seq=9, got %+v (%v)", gotTask, err)
	}

	w1, err := s.CreateWorker(ctx, protocol.Worker{
		TaskID:           task.ID,
		Name:             "fixer-1",
		Role:             protocol.RoleFixer,
		ProfileID:        "self",
		Driver:           protocol.AgentAntigravity,
		AssignedVerifier: "verifier-1",
		Status:           protocol.WorkerIdle,
	})
	testutil.NoError(t, err, "CreateWorker w1")
	w2, err := s.CreateWorker(ctx, protocol.Worker{
		TaskID:    task.ID,
		Name:      "fixer-2",
		Role:      protocol.RoleFixer,
		ProfileID: "self",
		Driver:    protocol.AgentAntigravity,
		Status:    protocol.WorkerIdle,
	})
	testutil.NoError(t, err, "CreateWorker w2")

	testutil.NoError(t, s.UpdateWorkerVerifiedSHA(ctx, w1.ID, "abc123def"), "UpdateWorkerVerifiedSHA")
	if _, c, err := s.AppendVerificationReport(ctx, w1.ID, protocol.BoardPost{
		TaskID: task.ID, AuthorID: "verifier-1", Kind: protocol.PostVerifyFail, Body: "fail 1", RefSHA: "sha1",
	}, nil); err != nil || c != 1 {
		t.Fatalf("AppendVerificationReport fail 1: count=%d err=%v", c, err)
	}
	if _, c, err := s.AppendVerificationReport(ctx, w1.ID, protocol.BoardPost{
		TaskID: task.ID, AuthorID: "verifier-1", Kind: protocol.PostVerifyFail, Body: "fail 2", RefSHA: "sha2",
	}, nil); err != nil || c != 2 {
		t.Fatalf("AppendVerificationReport fail 2: count=%d err=%v", c, err)
	}
	if _, _, err := s.AppendVerificationReport(ctx, w1.ID, protocol.BoardPost{
		TaskID: task.ID, AuthorID: "verifier-1", Kind: protocol.PostVerifyPass, Body: "pass", RefSHA: "abc123def",
	}, nil); err != nil {
		t.Fatalf("AppendVerificationReport pass: %v", err)
	}
	gotW1, err := s.GetWorker(ctx, w1.ID)
	if err != nil || gotW1.VerifiedSHA != "abc123def" || gotW1.AssignedVerifier != "verifier-1" || gotW1.ReworkCount != 0 {
		t.Fatalf("unexpected worker after v3 updates: %+v (%v)", gotW1, err)
	}

	// Waiting merges CRUD: upsert insert + upsert update + delete single + delete task.
	testutil.NoError(t, s.UpsertWaitingMerge(ctx, task.ID, protocol.MergeConflictInfo{
		WorkerID:        w1.ID,
		WorkerName:      w1.Name,
		BranchName:      "swarm/t/fixer-1",
		BaseSHA:         "base1",
		HeadSHA:         "head1",
		Reason:          "unauthorized",
		ConflictedFiles: nil,
		Message:         "need user auth",
	}), "UpsertWaitingMerge w1")
	testutil.NoError(t, s.UpsertWaitingMerge(ctx, task.ID, protocol.MergeConflictInfo{
		WorkerID:        w1.ID,
		WorkerName:      w1.Name,
		BranchName:      "swarm/t/fixer-1",
		BaseSHA:         "base1",
		HeadSHA:         "head1",
		Reason:          "merge_conflict",
		ConflictedFiles: []string{"a.go", "b.go"},
		Message:         "conflict on a.go and b.go",
	}), "UpsertWaitingMerge w1 update")
	testutil.NoError(t, s.UpsertWaitingMerge(ctx, task.ID, protocol.MergeConflictInfo{
		WorkerID:   w2.ID,
		WorkerName: w2.Name,
		BranchName: "swarm/t/fixer-2",
		Reason:     "dirty_worktree",
		Message:    "dirty main tree",
	}), "UpsertWaitingMerge w2")

	list, err := s.ListWaitingMerges(ctx, task.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("expected 2 waiting_merges, got %+v (%v)", list, err)
	}
	byWorker := make(map[string]protocol.MergeConflictInfo, len(list))
	for _, item := range list {
		byWorker[item.WorkerID] = item
	}
	if got := byWorker[w1.ID]; got.Reason != "merge_conflict" || len(got.ConflictedFiles) != 2 {
		t.Fatalf("expected updated w1 merge conflict, got %+v", got)
	}
	if got := byWorker[w2.ID]; got.Reason != "dirty_worktree" {
		t.Fatalf("expected w2 dirty_worktree merge pause, got %+v", got)
	}

	testutil.NoError(t, s.DeleteWaitingMerge(ctx, task.ID, w1.ID), "DeleteWaitingMerge")
	list, err = s.ListWaitingMerges(ctx, task.ID)
	if err != nil || len(list) != 1 || list[0].WorkerID != w2.ID {
		t.Fatalf("expected only w2 remaining after DeleteWaitingMerge, got %+v (%v)", list, err)
	}

	testutil.NoError(t, s.DeleteTaskWaitingMerges(ctx, task.ID), "DeleteTaskWaitingMerges")
	list, err = s.ListWaitingMerges(ctx, task.ID)
	if err != nil || len(list) != 0 {
		t.Fatalf("expected 0 waiting_merges after DeleteTaskWaitingMerges, got %+v (%v)", list, err)
	}
}

func TestWorkspacesTasksWorkersAndPTYCRUD(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	repoDir := t.TempDir()
	ws1, err := s.EnsureWorkspace(ctx, repoDir)
	testutil.NoError(t, err, "EnsureWorkspace 1")
	ws2, err := s.EnsureWorkspace(ctx, repoDir)
	testutil.NoError(t, err, "EnsureWorkspace 2")
	if ws1.ID != ws2.ID {
		t.Fatalf("expected EnsureWorkspace idempotent, got %s vs %s", ws1.ID, ws2.ID)
	}

	task, err := s.CreateTask(ctx, protocol.Task{
		WorkspaceID:        ws1.ID,
		Title:              "Fix CSV export",
		Goal:               "Fix empty order blank line and escaping",
		Conventions:        []string{"no API changes", "CGO_ENABLED=0"},
		AllowedProfiles:    []string{"self", "codex"},
		LeadAgent:          protocol.AgentAntigravity,
		LeadProfile:        "self",
		LeadApprovalMode:   protocol.ApprovalManual,
		AllowLeadMerge:     false,
		ActiveWorktreeMode: protocol.WorktreeOn,
	})
	testutil.NoError(t, err, "CreateTask")
	if task.ReworkLimit != protocol.DefaultReworkLimit {
		t.Fatalf("expected default rework_limit=3, got %d", task.ReworkLimit)
	}

	testutil.NoError(t, s.UpdateTaskApprovalMode(ctx, task.ID, protocol.ApprovalAlwaysAllow), "UpdateTaskApprovalMode")
	testutil.NoError(t, s.UpdateTaskAllowLeadMerge(ctx, task.ID, true), "UpdateTaskAllowLeadMerge")
	testutil.NoError(t, s.UpdateTaskStatus(ctx, task.ID, protocol.TaskWaitingMerge), "UpdateTaskStatus")
	gotTask, err := s.GetTask(ctx, task.ID)
	testutil.NoError(t, err, "GetTask")
	if gotTask.LeadApprovalMode != protocol.ApprovalAlwaysAllow || !gotTask.AllowLeadMerge || gotTask.Status != protocol.TaskWaitingMerge {
		t.Fatalf("unexpected task after updates: %+v", gotTask)
	}
	if len(gotTask.Conventions) != 2 || len(gotTask.AllowedProfiles) != 2 {
		t.Fatalf("expected conventions and allowed_profiles preserved: %+v", gotTask)
	}

	w, err := s.CreateWorker(ctx, protocol.Worker{
		TaskID:       task.ID,
		Name:         "fixer",
		Role:         protocol.RoleFixer,
		ProfileID:    "self",
		Driver:       protocol.AgentAntigravity,
		WorktreePath: "/tmp/wt/fixer",
		BranchName:   "swarm/task/fixer",
		BaseSHA:      "aaaa",
		HeadSHA:      "aaaa",
		Status:       protocol.WorkerRunning,
	})
	testutil.NoError(t, err, "CreateWorker")
	// Duplicate worker name in same task must fail with ErrConflict.
	if _, err := s.CreateWorker(ctx, protocol.Worker{
		TaskID:    task.ID,
		Name:      "fixer",
		Role:      protocol.RoleFixer,
		ProfileID: "self",
		Driver:    protocol.AgentAntigravity,
	}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict for duplicate worker name, got %v", err)
	}

	testutil.NoError(t, s.UpdateWorkerGitState(ctx, w.ID, "/tmp/wt/fixer", "swarm/task/fixer", "aaaa", "bbbb"), "UpdateWorkerGitState")
	testutil.NoError(t, s.UpdateWorkerSession(ctx, w.ID, "sess-123", "codex", protocol.AgentCodex, ""), "UpdateWorkerSession")
	if _, c1, err := s.AppendVerificationReport(ctx, w.ID, protocol.BoardPost{
		TaskID: task.ID, AuthorID: "verifier", Kind: protocol.PostVerifyFail, Body: "fail 1", RefSHA: "bbbb",
	}, nil); err != nil || c1 != 1 {
		t.Fatalf("expected rework_count=1, got %d (%v)", c1, err)
	}
	if _, c2, err := s.AppendVerificationReport(ctx, w.ID, protocol.BoardPost{
		TaskID: task.ID, AuthorID: "verifier", Kind: protocol.PostVerifyFail, Body: "fail 2", RefSHA: "bbbb",
	}, nil); err != nil || c2 != 2 {
		t.Fatalf("expected rework_count=2, got %d (%v)", c2, err)
	}

	gotW, err := s.GetWorkerByName(ctx, task.ID, "fixer")
	testutil.NoError(t, err, "GetWorkerByName")
	if gotW.HeadSHA != "bbbb" || gotW.NativeSessionID != "sess-123" || gotW.ProfileID != "codex" || gotW.ReworkCount != 2 {
		t.Fatalf("unexpected worker state: %+v", gotW)
	}

	ptySess, err := s.CreatePTYSession(ctx, protocol.PTYSession{
		WorkspaceID: ws1.ID,
		TaskID:      task.ID,
		Command:     "agy",
		Cwd:         ws1.RootPath,
		Cols:        120,
		Rows:        40,
	})
	testutil.NoError(t, err, "CreatePTYSession")
	testutil.NoError(t, s.UpdatePTYSessionSize(ctx, ptySess.ID, 140, 45), "UpdatePTYSessionSize")
	testutil.NoError(t, s.UpdatePTYSessionStatus(ctx, ptySess.ID, protocol.PTYExited), "UpdatePTYSessionStatus")
}

func TestBoardCursorsPreventDuplicateWakeup(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	ws := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, ws.ID, "Cursor test", "Verify unread and unprocessed cursors")

	p1, err := s.AppendBoardPost(ctx, protocol.BoardPost{
		TaskID:     task.ID,
		AuthorID:   protocol.MemberLead,
		Kind:       protocol.PostBrief,
		Recipients: []string{"fixer"},
		Body:       "Fix the bug",
	})
	if err != nil || p1.Seq != 1 {
		t.Fatalf("expected seq=1, got %+v (%v)", p1, err)
	}
	p2, err := s.AppendBoardPost(ctx, protocol.BoardPost{
		TaskID:     task.ID,
		AuthorID:   "fixer",
		Kind:       protocol.PostSubmitVerify,
		Recipients: []string{"verifier"},
		RefSHA:     "deadbeef",
		Body:       "Ready for verification",
	})
	if err != nil || p2.Seq != 2 {
		t.Fatalf("expected seq=2, got %+v (%v)", p2, err)
	}
	p3, err := s.AppendBoardPost(ctx, protocol.BoardPost{
		TaskID:     task.ID,
		AuthorID:   protocol.MemberLead,
		Kind:       protocol.PostProgress,
		Recipients: []string{protocol.MemberAll},
		Body:       "Heads up everyone",
	})
	if err != nil || p3.Seq != 3 {
		t.Fatalf("expected seq=3, got %+v (%v)", p3, err)
	}

	// Fixer should see p1 (addressed to fixer) and p3 (@all), but NOT p2 (authored by fixer for verifier).
	addressed, err := s.ListUnprocessedAddressedPosts(ctx, task.ID, "fixer")
	testutil.NoError(t, err, "ListUnprocessedAddressedPosts")
	if len(addressed) != 2 || addressed[0].Seq != 1 || addressed[1].Seq != 3 {
		t.Fatalf("expected seqs [1, 3] for fixer, got %+v", addressed)
	}

	// Marking read up to 3 leaves unprocessed at 0.
	cur, err := s.MarkRead(ctx, task.ID, "fixer", 3)
	if err != nil || cur.LastReadSeq != 3 || cur.LastProcessedSeq != 0 {
		t.Fatalf("unexpected cursor after MarkRead: %+v (%v)", cur, err)
	}
	unread, err := s.ListUnreadPosts(ctx, task.ID, "fixer")
	if err != nil || len(unread) != 0 {
		t.Fatalf("expected 0 unread after MarkRead(3), got %d (%v)", len(unread), err)
	}
	// Still unprocessed until MarkProcessed!
	addressed, err = s.ListUnprocessedAddressedPosts(ctx, task.ID, "fixer")
	if err != nil || len(addressed) != 2 {
		t.Fatalf("expected 2 unprocessed before MarkProcessed, got %d (%v)", len(addressed), err)
	}

	// Advance processed cursor to 3, then ensure trying to move backwards to 1 is a no-op.
	cur, err = s.MarkProcessed(ctx, task.ID, "fixer", 3)
	if err != nil || cur.LastProcessedSeq != 3 || cur.LastReadSeq != 3 {
		t.Fatalf("unexpected cursor after MarkProcessed(3): %+v (%v)", cur, err)
	}
	curBack, err := s.MarkProcessed(ctx, task.ID, "fixer", 1)
	if err != nil || curBack.LastProcessedSeq != 3 {
		t.Fatalf("cursor must never regress, got %+v (%v)", curBack, err)
	}
	addressed, err = s.ListUnprocessedAddressedPosts(ctx, task.ID, "fixer")
	if err != nil || len(addressed) != 0 {
		t.Fatalf("expected 0 unprocessed after MarkProcessed(3), got %d (%v)", len(addressed), err)
	}

	// New post #4 for fixer wakes fixer with ONLY #4.
	p4, err := s.AppendBoardPost(ctx, protocol.BoardPost{
		TaskID:     task.ID,
		AuthorID:   "verifier",
		Kind:       protocol.PostVerifyFail,
		Recipients: []string{"@fixer"},
		RefSHA:     "deadbeef",
		Body:       "Empty orders still emit extra newline",
	})
	if err != nil || p4.Seq != 4 {
		t.Fatalf("expected seq=4, got %+v (%v)", p4, err)
	}
	addressed, err = s.ListUnprocessedAddressedPosts(ctx, task.ID, "fixer")
	if err != nil || len(addressed) != 1 || addressed[0].Seq != 4 {
		t.Fatalf("expected only seq=4 for fixer, got %+v (%v)", addressed, err)
	}
}

func TestPermissionAuditCRUDAndDoubleResolveConflict(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	ws := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, ws.ID, "Perm audit", "Check permission audit lifecycle")
	worker := createTestWorker(t, ctx, s, task.ID, "fixer", protocol.RoleFixer)

	// 0) Resolved permission without valid decided_by must be rejected.
	if _, err := s.CreatePermissionRequest(ctx, protocol.PermissionRequest{
		TaskID:        task.ID,
		WorkerID:      worker.ID,
		ToolName:      "shell",
		CommandOrPath: "go test ./...",
		Decision:      protocol.DecisionAllow,
	}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument when resolved permission lacks decided_by, got %v", err)
	}

	// 1) Auto-allowed audit record.
	autoPerm, err := s.CreatePermissionRequest(ctx, protocol.PermissionRequest{
		TaskID:        task.ID,
		WorkerID:      worker.ID,
		ToolName:      "shell",
		CommandOrPath: "go test ./...",
		RawParams:     json.RawMessage(`{"command":"go test ./..."}`),
		MatchedRule:   "baseline:local-test",
		Decision:      protocol.DecisionAllow,
		DecidedBy:     protocol.DecidedByPolicyAuto,
	})
	testutil.NoError(t, err, "CreatePermissionRequest auto")
	if autoPerm.ResolvedAt == nil {
		t.Fatal("expected resolved_at populated for immediately resolved audit entry")
	}

	// 2) Pending ask record resolved by lead_delegated.
	pendingPerm, err := s.CreatePermissionRequest(ctx, protocol.PermissionRequest{
		TaskID:        task.ID,
		WorkerID:      worker.ID,
		ToolName:      "shell",
		CommandOrPath: "git push origin feature",
		RawParams:     json.RawMessage(`{"command":"git push origin feature"}`),
		MatchedRule:   "baseline:git-push",
		Decision:      protocol.DecisionPending,
	})
	testutil.NoError(t, err, "CreatePermissionRequest pending")
	if pendingPerm.ResolvedAt != nil {
		t.Fatal("expected nil resolved_at for pending permission")
	}

	pendingList, err := s.ListPermissionRequests(ctx, task.ID, protocol.DecisionPending)
	if err != nil || len(pendingList) != 1 || pendingList[0].ID != pendingPerm.ID {
		t.Fatalf("expected 1 pending permission, got %+v (%v)", pendingList, err)
	}

	resolved, err := s.ResolvePermissionRequest(ctx, pendingPerm.ID, protocol.DecisionAllow, protocol.DecidedByLeadDelegated, "approved by lead")
	testutil.NoError(t, err, "ResolvePermissionRequest")
	if resolved.Decision != protocol.DecisionAllow || resolved.DecidedBy != protocol.DecidedByLeadDelegated || resolved.ResolvedAt == nil {
		t.Fatalf("unexpected resolved record: %+v", resolved)
	}

	// Resolving again must fail with ErrConflict.
	if _, err := s.ResolvePermissionRequest(ctx, pendingPerm.ID, protocol.DecisionDeny, protocol.DecidedByUser, "too late"); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict on double resolve, got %v", err)
	}

	allAudit, err := s.ListPermissionRequests(ctx, task.ID, "")
	if err != nil || len(allAudit) != 2 {
		t.Fatalf("expected 2 audit records total, got %d (%v)", len(allAudit), err)
	}
}

func TestConcurrentBoardAppendsAndPermissionResolutions(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	ws := createTestWorkspace(t, ctx, s)
	taskA := createTestTask(t, ctx, s, ws.ID, "Task A", "Concurrent writers")
	taskB := createTestTask(t, ctx, s, ws.ID, "Task B", "Independent seq space")
	workerA := createTestWorker(t, ctx, s, taskA.ID, "w1", protocol.RoleFixer)

	// 1) Concurrent board appends across both tasks + concurrent cursor updates.
	const writers = 8
	const postsPerWriter = 10
	var wg sync.WaitGroup
	errCh := make(chan error, writers*postsPerWriter*2)

	for g := 0; g < writers; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			taskID := taskA.ID
			if gid%2 == 1 {
				taskID = taskB.ID
			}
			for i := 0; i < postsPerWriter; i++ {
				p, err := s.AppendBoardPost(ctx, protocol.BoardPost{
					TaskID:     taskID,
					AuthorID:   fmt.Sprintf("worker-%d", gid),
					Kind:       protocol.PostProgress,
					Recipients: []string{protocol.MemberLead},
					Body:       fmt.Sprintf("msg %d-%d", gid, i),
				})
				if err != nil {
					errCh <- fmt.Errorf("append %d-%d: %w", gid, i, err)
					return
				}
				if _, err := s.MarkRead(ctx, taskID, protocol.MemberLead, p.Seq); err != nil {
					errCh <- fmt.Errorf("mark read %d-%d: %w", gid, i, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Each task received 4 writers * 10 posts = 40 strictly contiguous seqs 1..40.
	for _, tid := range []string{taskA.ID, taskB.ID} {
		posts, err := s.ListBoardPosts(ctx, tid, 0, 0)
		if err != nil {
			t.Fatalf("ListBoardPosts(%s): %v", tid, err)
		}
		if len(posts) != 40 {
			t.Fatalf("task %s: expected 40 posts, got %d", tid, len(posts))
		}
		for i, p := range posts {
			want := int64(i + 1)
			if p.Seq != want {
				t.Fatalf("task %s: expected contiguous seq %d at index %d, got %d", tid, want, i, p.Seq)
			}
		}
		cur, err := s.GetMemberCursor(ctx, tid, protocol.MemberLead)
		if err != nil || cur.LastReadSeq != 40 {
			t.Fatalf("task %s: expected lead last_read_seq=40, got %+v (%v)", tid, cur, err)
		}
	}

	// 2) Concurrent resolution race on the same pending permission: exactly ONE winner.
	perm, err := s.CreatePermissionRequest(ctx, protocol.PermissionRequest{
		TaskID:        taskA.ID,
		WorkerID:      workerA.ID,
		ToolName:      "shell",
		CommandOrPath: "git push origin feat",
		Decision:      protocol.DecisionPending,
	})
	testutil.NoError(t, err, "CreatePermissionRequest")

	var winners int32
	var conflicts int32
	const racers = 8
	var rwg sync.WaitGroup
	for i := 0; i < racers; i++ {
		rwg.Add(1)
		go func(idx int) {
			defer rwg.Done()
			by := protocol.DecidedByUser
			if idx%2 == 0 {
				by = protocol.DecidedByLeadDelegated
			}
			_, err := s.ResolvePermissionRequest(ctx, perm.ID, protocol.DecisionAllow, by, "race")
			if err == nil {
				atomic.AddInt32(&winners, 1)
			} else if protocol.IsCode(err, protocol.ErrConflict) {
				atomic.AddInt32(&conflicts, 1)
			} else {
				t.Errorf("unexpected error in resolve race: %v", err)
			}
		}(i)
	}
	rwg.Wait()
	if winners != 1 || conflicts != racers-1 {
		t.Fatalf("expected 1 winner and %d conflicts, got winners=%d conflicts=%d", racers-1, winners, conflicts)
	}
}

func TestStoreV4LastActivityMemberCursorsBySeqsAndReservedNames(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	ws := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, ws.ID, "Store v4 features", "Test last_activity_at, ListMemberCursors, ListBoardPostsBySeqs, reserved names")

	// Reserved names must be rejected at store boundary while singular role names succeed.
	for _, reserved := range []string{"lead", "LEAD", "all", "user", "monitor", "verifiers", "fixers", "generals"} {
		if _, err := s.CreateWorker(ctx, protocol.Worker{
			TaskID: task.ID, Name: reserved, Role: protocol.RoleGeneral, ProfileID: "self", Driver: protocol.AgentAntigravity,
		}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument for reserved name %q, got %v", reserved, err)
		}
	}
	wFixer := createTestWorker(t, ctx, s, task.ID, "fixer", protocol.RoleFixer)
	wVerifier := createTestWorker(t, ctx, s, task.ID, "verifier", protocol.RoleVerifier)
	if wFixer.LastActivityAt != nil || wVerifier.LastActivityAt != nil {
		t.Fatalf("expected nil initial LastActivityAt, got %+v / %+v", wFixer.LastActivityAt, wVerifier.LastActivityAt)
	}

	// UpdateWorkerLastActivity persists timestamp without clobbering status/updated_at.
	actAt := time.Date(2026, 11, 23, 12, 30, 0, 123456000, time.UTC)
	testutil.NoError(t, s.UpdateWorkerLastActivity(ctx, wFixer.ID, actAt), "UpdateWorkerLastActivity")
	if err := s.UpdateWorkerLastActivity(ctx, "wrk_missing", actAt); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing worker, got %v", err)
	}
	if err := s.UpdateWorkerLastActivity(ctx, "", actAt); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for empty worker_id, got %v", err)
	}
	gotFixer, err := s.GetWorkerByName(ctx, task.ID, "fixer")
	if err != nil || gotFixer.LastActivityAt == nil || !gotFixer.LastActivityAt.Equal(actAt) {
		t.Fatalf("expected LastActivityAt=%v, got %+v (%v)", actAt, gotFixer, err)
	}

	// ListMemberCursors returns all cursors ordered by member_id ASC.
	if _, err := s.MarkRead(ctx, task.ID, "verifier", 2); err != nil {
		t.Fatalf("MarkRead verifier: %v", err)
	}
	if _, err := s.MarkProcessed(ctx, task.ID, "fixer", 3); err != nil {
		t.Fatalf("MarkProcessed fixer: %v", err)
	}
	cursors, err := s.ListMemberCursors(ctx, task.ID)
	if err != nil || len(cursors) != 2 || cursors[0].MemberID != "fixer" || cursors[1].MemberID != "verifier" {
		t.Fatalf("unexpected ListMemberCursors: %+v (%v)", cursors, err)
	}
	if cursors[0].LastProcessedSeq != 3 || cursors[1].LastReadSeq != 2 || cursors[1].LastProcessedSeq != 0 {
		t.Fatalf("unexpected cursor values: %+v", cursors)
	}

	// ListBoardPostsBySeqs validates inputs, deduplicates, and returns posts sorted by seq ASC.
	for i := 1; i <= 4; i++ {
		if _, err := s.AppendBoardPost(ctx, protocol.BoardPost{
			TaskID: task.ID, AuthorID: "fixer", Kind: protocol.PostProgress, Body: fmt.Sprintf("post-%d", i),
		}); err != nil {
			t.Fatalf("AppendBoardPost %d: %v", i, err)
		}
	}
	for _, invalid := range [][]int64{nil, {}, {1, 0}, {-3}} {
		if _, err := s.ListBoardPostsBySeqs(ctx, task.ID, invalid); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument for seqs=%v, got %v", invalid, err)
		}
	}
	bySeqs, err := s.ListBoardPostsBySeqs(ctx, task.ID, []int64{4, 1, 4, 99, 2})
	testutil.NoError(t, err, "ListBoardPostsBySeqs")
	if len(bySeqs) != 3 || bySeqs[0].Seq != 1 || bySeqs[1].Seq != 2 || bySeqs[2].Seq != 4 {
		t.Fatalf("expected seqs [1, 2, 4] in ASC order, got %+v", bySeqs)
	}
}

func TestTaskSessionBindingCRUDAndCascade(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	ws := createTestWorkspace(t, ctx, s)
	task, err := s.CreateTask(ctx, protocol.Task{
		WorkspaceID: ws.ID,
		Title:       "Shell window",
		LeadAgent:   "shell",
	})
	testutil.NoError(t, err, "CreateTask")

	// Initially absent.
	got, err := s.GetTaskSessionBinding(ctx, task.ID)
	if err != nil || got != nil {
		t.Fatalf("expected nil binding initially, got %+v (%v)", got, err)
	}

	// Missing required fields fail explicitly.
	if _, err := s.UpsertTaskSessionBinding(ctx, protocol.SessionBinding{TaskID: task.ID}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for missing provider, got %v", err)
	}
	if _, err := s.UpsertTaskSessionBinding(ctx, protocol.SessionBinding{TaskID: "task_missing", Provider: "mycli"}); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown task, got %v", err)
	}

	// Upsert with arbitrary provider & resume argv.
	first, err := s.UpsertTaskSessionBinding(ctx, protocol.SessionBinding{
		TaskID:            task.ID,
		PTYSessionID:      "pty_1",
		Provider:          "mycli",
		ExternalSessionID: "sess-a",
		Cwd:               ws.RootPath,
		ResumeArgv:        []string{"mycli", "continue", "sess-a"},
	})
	testutil.NoError(t, err, "UpsertTaskSessionBinding first")
	if first.Provider != "mycli" || first.ExternalSessionID != "sess-a" || len(first.ResumeArgv) != 3 {
		t.Fatalf("unexpected first binding: %+v", first)
	}

	// Replace with another provider (same shell switching CLIs).
	if _, err := s.UpsertTaskSessionBinding(ctx, protocol.SessionBinding{
		TaskID:            task.ID,
		PTYSessionID:      "pty_1",
		Provider:          "claude",
		ExternalSessionID: "sess-b",
		Cwd:               ws.RootPath,
		ResumeArgv:        []string{"claude", "--resume", "sess-b"},
	}); err != nil {
		t.Fatalf("UpsertTaskSessionBinding second: %v", err)
	}
	got, err = s.GetTaskSessionBinding(ctx, task.ID)
	if err != nil || got == nil || got.Provider != "claude" || got.ExternalSessionID != "sess-b" || len(got.ResumeArgv) != 3 || got.ResumeArgv[2] != "sess-b" {
		t.Fatalf("expected replaced binding, got %+v (%v)", got, err)
	}

	// Delete clears binding and is idempotent.
	testutil.NoError(t, s.DeleteTaskSessionBinding(ctx, task.ID), "DeleteTaskSessionBinding")
	if err := s.DeleteTaskSessionBinding(ctx, task.ID); err != nil {
		t.Fatalf("second DeleteTaskSessionBinding should be idempotent, got %v", err)
	}
	got, err = s.GetTaskSessionBinding(ctx, task.ID)
	if err != nil || got != nil {
		t.Fatalf("expected nil after delete, got %+v (%v)", got, err)
	}
	if err := s.DeleteTaskSessionBinding(ctx, "task_missing"); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("expected ErrNotFound deleting binding on unknown task, got %v", err)
	}
}

func TestManagedTaskSessionBindingHonorsOwnerAndManualOverride(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	ws := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, ws.ID, "Recovery owner", "Track the current PTY")
	for _, id := range []string{"old", "current"} {
		_, err := s.CreatePTYSession(ctx, protocol.PTYSession{ID: id, TaskID: task.ID, WorkspaceID: ws.ID, Command: "/bin/sh"})
		testutil.NoError(t, err, "CreatePTYSession", id)
	}
	record := func(ptyID, sessionID string, wantChange bool) {
		t.Helper()
		changed, err := s.RecordManagedBinding(ctx, protocol.SessionBinding{
			TaskID: task.ID, PTYSessionID: ptyID, Provider: "codex", ExternalSessionID: sessionID,
			ResumeArgv: []string{"codex", "resume", sessionID},
		})
		if err != nil || changed != wantChange {
			t.Fatalf("RecordManagedBinding(%q, %q) = %t, %v; want %t", ptyID, sessionID, changed, err, wantChange)
		}
	}
	record("old", "session-1", true)
	record("current", "session-2", false)
	testutil.NoError(t, s.ChangeLeadOwner(ctx, task.ID, "", "pty:current"), "ChangeLeadOwner")
	record("current", "session-2", true)
	managed, err := s.GetTaskSessionBinding(ctx, task.ID)
	if err != nil || managed == nil || managed.PTYSessionID != "current" || managed.ExternalSessionID != "session-2" {
		t.Fatalf("managed binding = %+v, %v", managed, err)
	}

	_, err = s.UpsertTaskSessionBinding(ctx, protocol.SessionBinding{
		TaskID: task.ID, PTYSessionID: "current", Provider: "codex", ExternalSessionID: "manual", Cwd: ws.RootPath,
	})
	testutil.NoError(t, err, "UpsertTaskSessionBinding")
	record("current", "session-3", false)
	binding, err := s.GetTaskSessionBinding(ctx, task.ID)
	if err != nil || binding == nil || binding.ExternalSessionID != "manual" || binding.Cwd != ws.RootPath {
		t.Fatalf("manual binding = %+v, %v", binding, err)
	}
}

func TestMigrationV10PreservesForeignKeysAndAllowsSameNameAcrossRounds(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-v9.db")

	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)")
	testutil.NoError(t, err, "sql.Open raw")
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	now := formatTime(time.Now().UTC())
	for _, m := range migrations {
		if m.version >= 10 {
			continue
		}
		if _, err := rawDB.ExecContext(ctx, m.sql); err != nil {
			t.Fatalf("apply legacy migration %d (%s): %v", m.version, m.name, err)
		}
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)`, m.version, m.name, now); err != nil {
			t.Fatalf("record legacy migration %d: %v", m.version, err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO workspaces(id, root_path, created_at) VALUES ('ws_1', '/tmp/ws1', ?)`, now); err != nil {
		t.Fatalf("insert ws: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO tasks(id, workspace_id, title, goal, conventions_json, allowed_profiles_json, lead_agent, lead_profile, lead_approval_mode, allow_lead_merge, status, active_worktree_mode, rework_limit, created_at, updated_at) VALUES ('task_1', 'ws_1', 'Round 1', 'goal 1', '[]', '[]', 'codex', 'self', 'manual', 0, 'completed', 'auto', 3, ?, ?)`, now, now); err != nil {
		t.Fatalf("insert task: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO workers(id, task_id, name, role, profile_id, driver, status, rework_count, updated_at) VALUES ('wrk_1', 'task_1', 'fixer', 'fixer', 'self', 'codex', 'stopped', 1, ?)`, now); err != nil {
		t.Fatalf("insert worker: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO board_posts(id, task_id, seq, author_id, kind, body, created_at) VALUES ('post_1', 'task_1', 1, 'fixer', 'progress', 'round 1 post', ?)`, now); err != nil {
		t.Fatalf("insert board post: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO permission_requests(id, task_id, worker_id, tool_name, command_or_path, decision, created_at) VALUES ('perm_1', 'task_1', 'wrk_1', 'exec', 'go test', 'allow', ?)`, now); err != nil {
		t.Fatalf("insert perm: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO waiting_merges(task_id, worker_id, worker_name, branch_name, reason, updated_at) VALUES ('task_1', 'wrk_1', 'fixer', 'swarm/t1/fixer', 'unauthorized', ?)`, now); err != nil {
		t.Fatalf("insert waiting_merge: %v", err)
	}
	_ = rawDB.Close()

	s, err := Open(ctx, dbPath)
	testutil.NoError(t, err, "Open (v9->v10 migration)")
	defer s.Close()

	if fkRows, err := s.db.QueryContext(ctx, "PRAGMA foreign_key_check;"); err != nil {
		t.Fatalf("foreign_key_check: %v", err)
	} else {
		defer fkRows.Close()
		if fkRows.Next() {
			t.Fatal("expected zero foreign_key_check violations after v10 migration")
		}
	}

	task, err := s.GetTask(ctx, "task_1")
	if err != nil || task.Round != 1 || task.Status != protocol.TaskCompleted {
		t.Fatalf("expected migrated task at round 1 completed, got %+v (%v)", task, err)
	}
	w1, err := s.GetWorker(ctx, "wrk_1")
	if err != nil || w1.Round != 1 {
		t.Fatalf("expected migrated worker at round 1, got %+v (%v)", w1, err)
	}
	perms, err := s.ListPermissionRequests(ctx, "task_1", "")
	if err != nil || len(perms) != 1 || perms[0].ID != "perm_1" {
		t.Fatalf("expected child permission_requests preserved, got %+v (%v)", perms, err)
	}
	merges, err := s.ListWaitingMerges(ctx, "task_1")
	if err != nil || len(merges) != 1 || merges[0].WorkerID != "wrk_1" {
		t.Fatalf("expected child waiting_merges preserved, got %+v (%v)", merges, err)
	}

	// Reopening completed task bumps round to 2 and allows same-name @fixer without collision.
	reopened, err := s.ReopenTask(ctx, "task_1", protocol.ReopenTaskRequest{Goal: "goal 2"})
	if err != nil || reopened.Status != protocol.TaskActive || reopened.Round != 2 || reopened.Goal != "goal 2" {
		t.Fatalf("unexpected reopened task: %+v (%v)", reopened, err)
	}
	w2, err := s.CreateWorker(ctx, protocol.Worker{
		TaskID:    "task_1",
		Name:      "fixer",
		Role:      protocol.RoleFixer,
		ProfileID: "self",
		Driver:    protocol.AgentCodex,
	})
	if err != nil || w2.Round != 2 || w2.ID == w1.ID {
		t.Fatalf("expected new round-2 fixer, got %+v (%v)", w2, err)
	}
	if _, err := s.CreateWorker(ctx, protocol.Worker{
		TaskID:    "task_1",
		Name:      "fixer",
		Role:      protocol.RoleFixer,
		ProfileID: "self",
		Driver:    protocol.AgentCodex,
	}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict for duplicate same-round name, got %v", err)
	}
	byName, err := s.GetWorkerByName(ctx, "task_1", "fixer")
	if err != nil || byName.ID != w2.ID {
		t.Fatalf("expected GetWorkerByName to resolve latest-round worker %s, got %+v (%v)", w2.ID, byName, err)
	}
}

func TestMigrationV11BackfillsAgentTabsAndPreservesFKs(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-v10.db")

	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)")
	testutil.NoError(t, err, "sql.Open raw")
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	now := formatTime(time.Now().UTC())
	for _, m := range migrations {
		if m.version >= 11 {
			continue
		}
		if _, err := rawDB.ExecContext(ctx, m.sql); err != nil {
			t.Fatalf("apply legacy migration %d (%s): %v", m.version, m.name, err)
		}
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)`, m.version, m.name, now); err != nil {
			t.Fatalf("record legacy migration %d: %v", m.version, err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO workspaces(id, root_path, created_at) VALUES ('ws_1', '/tmp/ws1', ?)`, now); err != nil {
		t.Fatalf("insert ws: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO tasks(id, workspace_id, title, goal, conventions_json, allowed_profiles_json, lead_agent, lead_profile, lead_approval_mode, allow_lead_merge, status, active_worktree_mode, rework_limit, round, created_at, updated_at) VALUES ('task_live', 'ws_1', 'Live Session', 'goal 1', '[]', '[]', 'codex', 'self', 'manual', 0, 'active', 'auto', 3, 1, ?, ?)`, now, now); err != nil {
		t.Fatalf("insert task_live: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO tasks(id, workspace_id, title, goal, conventions_json, allowed_profiles_json, lead_agent, lead_profile, lead_approval_mode, allow_lead_merge, status, active_worktree_mode, rework_limit, round, archived, created_at, updated_at) VALUES ('task_arch', 'ws_1', 'Archived Session', '', '[]', '[]', 'codex', 'self', 'manual', 0, 'completed', 'auto', 3, 1, 1, ?, ?)`, now, now); err != nil {
		t.Fatalf("insert task_arch: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO task_session_bindings(task_id, pty_session_id, provider, external_session_id, cwd, resume_argv_json, updated_at) VALUES ('task_live', 'pty_1', 'codex', 'ext-42', '/tmp/ws1', '["codex","resume","ext-42"]', ?)`, now); err != nil {
		t.Fatalf("insert binding live: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO task_session_bindings(task_id, pty_session_id, provider, external_session_id, cwd, resume_argv_json, updated_at) VALUES ('task_arch', 'pty_old', 'codex', 'ext-old', '/tmp/ws1', '["codex","resume","ext-old"]', ?)`, now); err != nil {
		t.Fatalf("insert binding arch: %v", err)
	}
	_ = rawDB.Close()

	s, err := Open(ctx, dbPath)
	testutil.NoError(t, err, "Open (v10->v11 migration)")
	defer s.Close()

	if fkRows, err := s.db.QueryContext(ctx, "PRAGMA foreign_key_check;"); err != nil {
		t.Fatalf("foreign_key_check: %v", err)
	} else {
		defer fkRows.Close()
		if fkRows.Next() {
			t.Fatal("expected zero foreign_key_check violations after v11 migration")
		}
	}

	tabs, err := s.ListAgentTabs(ctx, "ws_1", false)
	testutil.NoError(t, err, "ListAgentTabs")
	if len(tabs) != 1 || tabs[0].ActiveTaskID != "task_live" || tabs[0].Provider != "codex" || tabs[0].ExternalSessionID != "ext-42" {
		t.Fatalf("expected non-archived bound task backfilled as AgentTab, got %+v", tabs)
	}
}
