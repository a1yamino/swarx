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
	testutil.NoError(t, err, "Open")
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func seedDBAtVersion(t *testing.T, dbPath string, maxVersion int, extraSQL string, args ...any) {
	t.Helper()
	ctx := t.Context()
	raw, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)")
	testutil.NoError(t, err, "sql.Open raw")
	defer func() { testutil.NoError(t, raw.Close(), "close raw db") }()
	_, err = raw.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL)`)
	testutil.NoError(t, err, "create schema_migrations")
	const appliedAt = "2026-01-01T00:00:00Z"
	for _, m := range migrations {
		if m.version > maxVersion {
			break
		}
		if _, err := raw.ExecContext(ctx, m.sql); err != nil {
			t.Fatalf("apply v%d (%s): %v", m.version, m.name, err)
		}
		_, err = raw.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)`, m.version, m.name, appliedAt)
		testutil.NoError(t, err, "record migration")
	}
	if extraSQL != "" {
		if _, err := raw.ExecContext(ctx, extraSQL, args...); err != nil {
			t.Fatalf("seed v%d fixture: %v", maxVersion, err)
		}
	}
}

func assertSchemaVersionAndFKs(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	var v int
	testutil.NoError(t, s.DB().QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&v), "schema version")
	if want := migrations[len(migrations)-1].version; v != want {
		t.Fatalf("schema version = %d, want %d", v, want)
	}
	fkRows, err := s.DB().QueryContext(ctx, "PRAGMA foreign_key_check;")
	testutil.NoError(t, err, "foreign_key_check")
	defer fkRows.Close()
	if fkRows.Next() {
		t.Fatal("expected zero foreign_key_check violations")
	}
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
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "nested", "state.db")

	s, err := Open(ctx, dbPath)
	testutil.NoError(t, err, "Open")
	var mode string
	testutil.NoError(t, s.DB().QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&mode), "journal_mode")
	if strings.ToLower(mode) != "wal" {
		t.Fatalf("expected WAL journal_mode, got %q", mode)
	}
	var fk int
	testutil.NoError(t, s.DB().QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&fk), "foreign_keys")
	if fk != 1 {
		t.Fatalf("expected foreign_keys=ON, got %d", fk)
	}
	assertSchemaVersionAndFKs(t, s)

	for _, tbl := range []string{
		"workspaces", "tasks", "workers", "board_posts", "member_cursors",
		"permission_requests", "pty_sessions", "waiting_merges", "task_session_bindings", "model_catalogs", "agent_tabs",
	} {
		var name string
		if err := s.DB().QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name=?", tbl).Scan(&name); err != nil {
			t.Fatalf("expected table %q to exist: %v", tbl, err)
		}
	}

	if _, err := s.CreateTask(ctx, protocol.Task{
		WorkspaceID: "ws_missing", Title: "orphan", Goal: "should fail FK", LeadAgent: protocol.AgentAntigravity,
	}); err == nil {
		t.Fatal("expected foreign key violation for nonexistent workspace_id")
	}
	testutil.NoError(t, s.Close(), "close")

	// Re-open to verify idempotent migrations.
	s2, err := Open(ctx, dbPath)
	testutil.NoError(t, err, "re-open")
	defer s2.Close()
	assertSchemaVersionAndFKs(t, s2)
}

func TestForegroundModelMigrationPreservesLegacyWorker(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "v1.db")
	seedDBAtVersion(t, dbPath, 1, `
INSERT INTO workspaces VALUES ('ws-1', '/legacy', '2026-01-01T00:00:00Z');
INSERT INTO tasks (id, workspace_id, title, goal, lead_agent, lead_profile, created_at, updated_at)
VALUES ('task-1', 'ws-1', 'Existing task', 'Existing goal', 'codex', '', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
INSERT INTO workers (id, task_id, name, role, profile_id, driver, native_session_id, worktree_path, updated_at)
VALUES ('worker-1', 'task-1', 'Existing worker', 'general', 'self', 'codex', 'session-1', '/legacy', '2026-01-01T00:00:00Z');
`)

	s, err := Open(ctx, dbPath)
	testutil.NoError(t, err, "migrate v1")
	defer s.Close()
	assertSchemaVersionAndFKs(t, s)

	worker, err := s.GetWorker(ctx, "worker-1")
	if err != nil || worker.NativeSessionID != "session-1" || worker.ForegroundModel != "" || worker.VerifiedSHA != "" ||
		worker.AssignedVerifier != "" || worker.LastActivityAt != nil || worker.WorktreePath != "/legacy" ||
		worker.WorktreeScope != protocol.WorktreeShared || worker.WorktreeRequested != "" || worker.WorktreeMode != "" ||
		worker.WorktreeReason != "" || worker.TaskRootGitKind != "" || worker.TaskRootBranch != "" {
		t.Fatalf("unexpected migrated legacy worker: %+v (%v)", worker, err)
	}
	task, err := s.GetTask(ctx, "task-1")
	if err != nil || task.LeadWaitSeq != 0 || task.Archived {
		t.Fatalf("unexpected migrated legacy task: %+v (%v)", task, err)
	}
}

func TestMigrationV3RecoveryStateAndWaitingMergesCRUD(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	ws := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, ws.ID, "Recovery state test", "Verify v3 columns and waiting_merges")

	// UpdateTaskLeadWaitSeq must be strictly monotonic.
	testutil.NoError(t, s.UpdateTaskLeadWaitSeq(ctx, task.ID, 5))
	testutil.NoError(t, s.UpdateTaskLeadWaitSeq(ctx, task.ID, 3))
	if got, err := s.GetTask(ctx, task.ID); err != nil || got.LeadWaitSeq != 5 {
		t.Fatalf("expected lead_wait_seq=5, got %+v (%v)", got, err)
	}
	testutil.NoError(t, s.UpdateTaskLeadWaitSeq(ctx, task.ID, 9))
	if got, err := s.GetTask(ctx, task.ID); err != nil || got.LeadWaitSeq != 9 {
		t.Fatalf("expected lead_wait_seq=9, got %+v (%v)", got, err)
	}

	w1, err := s.CreateWorker(ctx, protocol.Worker{
		TaskID: task.ID, Name: "fixer-1", Role: protocol.RoleFixer, ProfileID: "self",
		Driver: protocol.AgentAntigravity, AssignedVerifier: "verifier-1", Status: protocol.WorkerIdle,
	})
	testutil.NoError(t, err)
	w2 := createTestWorker(t, ctx, s, task.ID, "fixer-2", protocol.RoleFixer)

	for i := 1; i <= 2; i++ {
		if _, c, err := s.AppendVerificationReport(ctx, w1.ID, protocol.BoardPost{
			TaskID: task.ID, AuthorID: "verifier-1", Kind: protocol.PostVerifyFail, Body: fmt.Sprintf("fail %d", i), RefSHA: fmt.Sprintf("sha%d", i),
		}, nil); err != nil || c != i {
			t.Fatalf("fail %d: count=%d err=%v", i, c, err)
		}
	}
	if _, _, err := s.AppendVerificationReport(ctx, w1.ID, protocol.BoardPost{
		TaskID: task.ID, AuthorID: "verifier-1", Kind: protocol.PostVerifyPass, Body: "pass", RefSHA: "abc123def",
	}, nil); err != nil {
		t.Fatalf("pass: %v", err)
	}
	if got, err := s.GetWorker(ctx, w1.ID); err != nil || got.VerifiedSHA != "abc123def" || got.AssignedVerifier != "verifier-1" || got.ReworkCount != 0 {
		t.Fatalf("unexpected worker after verification reports: %+v (%v)", got, err)
	}

	// Waiting merges CRUD: insert, upsert update, delete single, delete task.
	testutil.NoError(t, s.UpsertWaitingMerge(ctx, task.ID, protocol.MergeConflictInfo{
		WorkerID: w1.ID, WorkerName: w1.Name, BranchName: "swarm/t/fixer-1", BaseSHA: "base1", HeadSHA: "head1", Reason: "unauthorized",
	}))
	testutil.NoError(t, s.UpsertWaitingMerge(ctx, task.ID, protocol.MergeConflictInfo{
		WorkerID: w1.ID, WorkerName: w1.Name, BranchName: "swarm/t/fixer-1", BaseSHA: "base1", HeadSHA: "head1",
		Reason: "merge_conflict", ConflictedFiles: []string{"a.go", "b.go"}, Message: "conflict",
	}))
	testutil.NoError(t, s.UpsertWaitingMerge(ctx, task.ID, protocol.MergeConflictInfo{
		WorkerID: w2.ID, WorkerName: w2.Name, BranchName: "swarm/t/fixer-2", Reason: "dirty_worktree",
	}))

	list, err := s.ListWaitingMerges(ctx, task.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("expected 2 waiting_merges, got %+v (%v)", list, err)
	}
	byWorker := map[string]protocol.MergeConflictInfo{list[0].WorkerID: list[0], list[1].WorkerID: list[1]}
	if got := byWorker[w1.ID]; got.Reason != "merge_conflict" || len(got.ConflictedFiles) != 2 {
		t.Fatalf("expected updated w1 merge conflict, got %+v", got)
	}
	if got := byWorker[w2.ID]; got.Reason != "dirty_worktree" {
		t.Fatalf("expected w2 dirty_worktree, got %+v", got)
	}
	testutil.NoError(t, s.DeleteWaitingMerge(ctx, task.ID, w1.ID))
	if list, err = s.ListWaitingMerges(ctx, task.ID); err != nil || len(list) != 1 || list[0].WorkerID != w2.ID {
		t.Fatalf("expected only w2 remaining, got %+v (%v)", list, err)
	}
	testutil.NoError(t, s.DeleteTaskWaitingMerges(ctx, task.ID))
	if list, err = s.ListWaitingMerges(ctx, task.ID); err != nil || len(list) != 0 {
		t.Fatalf("expected 0 waiting_merges, got %+v (%v)", list, err)
	}
}

func TestWorkspacesTasksWorkersAndPTYCRUD(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	repoDir := t.TempDir()
	ws1, err := s.EnsureWorkspace(ctx, repoDir)
	testutil.NoError(t, err)
	ws2, err := s.EnsureWorkspace(ctx, repoDir)
	testutil.NoError(t, err)
	if ws1.ID != ws2.ID {
		t.Fatalf("expected EnsureWorkspace idempotent, got %s vs %s", ws1.ID, ws2.ID)
	}

	task, err := s.CreateTask(ctx, protocol.Task{
		WorkspaceID: ws1.ID, Title: "Fix CSV export", Goal: "Fix escaping",
		Conventions: []string{"no API changes", "CGO_ENABLED=0"}, AllowedProfiles: []string{"self", "codex"},
		LeadAgent: protocol.AgentAntigravity, LeadProfile: "self",
		LeadApprovalMode: protocol.ApprovalManual, ActiveWorktreeMode: protocol.WorktreeOn,
	})
	testutil.NoError(t, err)
	if task.ReworkLimit != protocol.DefaultReworkLimit {
		t.Fatalf("expected default rework_limit=3, got %d", task.ReworkLimit)
	}

	testutil.NoError(t, s.UpdateTaskApprovalMode(ctx, task.ID, protocol.ApprovalAlwaysAllow))
	testutil.NoError(t, s.UpdateTaskAllowLeadMerge(ctx, task.ID, true))
	testutil.NoError(t, s.UpdateTaskStatus(ctx, task.ID, protocol.TaskWaitingMerge))
	gotTask, err := s.GetTask(ctx, task.ID)
	testutil.NoError(t, err)
	if gotTask.LeadApprovalMode != protocol.ApprovalAlwaysAllow || !gotTask.AllowLeadMerge ||
		gotTask.Status != protocol.TaskWaitingMerge || len(gotTask.Conventions) != 2 || len(gotTask.AllowedProfiles) != 2 {
		t.Fatalf("unexpected task after updates: %+v", gotTask)
	}

	w, err := s.CreateWorker(ctx, protocol.Worker{
		TaskID: task.ID, Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self",
		Driver: protocol.AgentAntigravity, WorktreePath: "/tmp/wt/fixer", BranchName: "swarm/task/fixer",
		BaseSHA: "aaaa", HeadSHA: "aaaa", Status: protocol.WorkerRunning,
	})
	testutil.NoError(t, err)
	if _, err := s.CreateWorker(ctx, protocol.Worker{
		TaskID: task.ID, Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Driver: protocol.AgentAntigravity,
	}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict for duplicate worker name, got %v", err)
	}

	w.HeadSHA = "bbbb"
	testutil.NoError(t, s.SetWorkerWorkspace(ctx, w))
	testutil.NoError(t, s.UpdateWorkerSession(ctx, w.ID, "sess-123", "codex", protocol.AgentCodex, ""))
	gotW, err := s.GetWorkerByName(ctx, task.ID, "fixer")
	testutil.NoError(t, err)
	if gotW.HeadSHA != "bbbb" || gotW.NativeSessionID != "sess-123" || gotW.ProfileID != "codex" {
		t.Fatalf("unexpected worker state: %+v", gotW)
	}

	ptySess, err := s.CreatePTYSession(ctx, protocol.PTYSession{
		WorkspaceID: ws1.ID, TaskID: task.ID, Command: "agy", Cwd: ws1.RootPath, Cols: 120, Rows: 40,
	})
	testutil.NoError(t, err)
	testutil.NoError(t, s.RecordTerminalState(ctx, protocol.PTYSession{ID: ptySess.ID, Status: protocol.PTYExited, Cols: 140, Rows: 45}))
	gotPTY, err := s.GetPTYSession(ctx, ptySess.ID)
	if err != nil || gotPTY.Status != protocol.PTYExited || gotPTY.Cols != 140 || gotPTY.Rows != 45 {
		t.Fatalf("unexpected pty session: %+v (%v)", gotPTY, err)
	}
}

func TestBoardCursorsPreventDuplicateWakeup(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	ws := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, ws.ID, "Cursor test", "Verify unread and unprocessed cursors")

	posts := []protocol.BoardPost{
		{TaskID: task.ID, AuthorID: protocol.MemberLead, Kind: protocol.PostBrief, Recipients: []string{"fixer"}, Body: "Fix the bug"},
		{TaskID: task.ID, AuthorID: "fixer", Kind: protocol.PostSubmitVerify, Recipients: []string{"verifier"}, RefSHA: "deadbeef", Body: "Ready"},
		{TaskID: task.ID, AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{protocol.MemberAll}, Body: "Heads up"},
	}
	for i, p := range posts {
		got, err := s.AppendBoardPost(ctx, p)
		if err != nil || got.Seq != int64(i+1) {
			t.Fatalf("post %d: got %+v (%v)", i+1, got, err)
		}
	}

	// Fixer sees #1 (addressed) and #3 (@all), not #2 (self-authored).
	addressed, err := s.ListUnprocessedAddressedPosts(ctx, task.ID, "fixer")
	if err != nil || len(addressed) != 2 || addressed[0].Seq != 1 || addressed[1].Seq != 3 {
		t.Fatalf("expected seqs [1, 3], got %+v (%v)", addressed, err)
	}

	// MarkRead leaves unprocessed untouched.
	cur, err := s.MarkRead(ctx, task.ID, "fixer", 3)
	if err != nil || cur.LastReadSeq != 3 || cur.LastProcessedSeq != 0 {
		t.Fatalf("unexpected cursor after MarkRead: %+v (%v)", cur, err)
	}
	if unread, err := s.ListUnreadPosts(ctx, task.ID, "fixer"); err != nil || len(unread) != 0 {
		t.Fatalf("expected 0 unread, got %d (%v)", len(unread), err)
	}
	if addressed, err = s.ListUnprocessedAddressedPosts(ctx, task.ID, "fixer"); err != nil || len(addressed) != 2 {
		t.Fatalf("expected 2 unprocessed before MarkProcessed, got %d (%v)", len(addressed), err)
	}

	// MarkProcessed is monotonic and clears pending wakeups.
	cur, err = s.MarkProcessed(ctx, task.ID, "fixer", 3)
	if err != nil || cur.LastProcessedSeq != 3 || cur.LastReadSeq != 3 {
		t.Fatalf("unexpected cursor after MarkProcessed(3): %+v (%v)", cur, err)
	}
	if curBack, err := s.MarkProcessed(ctx, task.ID, "fixer", 1); err != nil || curBack.LastProcessedSeq != 3 {
		t.Fatalf("cursor must never regress, got %+v (%v)", curBack, err)
	}
	if addressed, err = s.ListUnprocessedAddressedPosts(ctx, task.ID, "fixer"); err != nil || len(addressed) != 0 {
		t.Fatalf("expected 0 unprocessed, got %d (%v)", len(addressed), err)
	}

	// New post #4 wakes fixer with ONLY #4.
	p4, err := s.AppendBoardPost(ctx, protocol.BoardPost{
		TaskID: task.ID, AuthorID: "verifier", Kind: protocol.PostVerifyFail, Recipients: []string{"@fixer"}, RefSHA: "deadbeef", Body: "Extra newline",
	})
	if err != nil || p4.Seq != 4 {
		t.Fatalf("expected seq=4, got %+v (%v)", p4, err)
	}
	if addressed, err = s.ListUnprocessedAddressedPosts(ctx, task.ID, "fixer"); err != nil || len(addressed) != 1 || addressed[0].Seq != 4 {
		t.Fatalf("expected only seq=4, got %+v (%v)", addressed, err)
	}
}

func TestPermissionAuditCRUDAndDoubleResolveConflict(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	ws := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, ws.ID, "Perm audit", "Check permission audit lifecycle")
	worker := createTestWorker(t, ctx, s, task.ID, "fixer", protocol.RoleFixer)

	if _, err := s.CreatePermissionRequest(ctx, protocol.PermissionRequest{
		TaskID: task.ID, WorkerID: worker.ID, ToolName: "shell", CommandOrPath: "go test ./...", Decision: protocol.DecisionAllow,
	}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument when resolved permission lacks decided_by, got %v", err)
	}

	autoPerm, err := s.CreatePermissionRequest(ctx, protocol.PermissionRequest{
		TaskID: task.ID, WorkerID: worker.ID, ToolName: "shell", CommandOrPath: "go test ./...",
		RawParams: json.RawMessage(`{"command":"go test ./..."}`), MatchedRule: "baseline:local-test",
		Decision: protocol.DecisionAllow, DecidedBy: protocol.DecidedByPolicyAuto,
	})
	if err != nil || autoPerm.ResolvedAt == nil {
		t.Fatalf("auto permission = %+v (%v)", autoPerm, err)
	}

	pendingPerm, err := s.CreatePermissionRequest(ctx, protocol.PermissionRequest{
		TaskID: task.ID, WorkerID: worker.ID, ToolName: "shell", CommandOrPath: "git push origin feature",
		RawParams: json.RawMessage(`{"command":"git push origin feature"}`), MatchedRule: "baseline:git-push", Decision: protocol.DecisionPending,
	})
	if err != nil || pendingPerm.ResolvedAt != nil {
		t.Fatalf("pending permission = %+v (%v)", pendingPerm, err)
	}
	if list, err := s.ListPermissionRequests(ctx, task.ID, protocol.DecisionPending); err != nil || len(list) != 1 || list[0].ID != pendingPerm.ID {
		t.Fatalf("expected 1 pending permission, got %+v (%v)", list, err)
	}

	resolved, err := s.ResolvePermissionRequest(ctx, pendingPerm.ID, protocol.DecisionAllow, protocol.DecidedByLeadDelegated, "approved by lead")
	if err != nil || resolved.Decision != protocol.DecisionAllow || resolved.DecidedBy != protocol.DecidedByLeadDelegated || resolved.ResolvedAt == nil {
		t.Fatalf("unexpected resolved record: %+v (%v)", resolved, err)
	}
	if _, err := s.ResolvePermissionRequest(ctx, pendingPerm.ID, protocol.DecisionDeny, protocol.DecidedByUser, "too late"); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict on double resolve, got %v", err)
	}
	if all, err := s.ListPermissionRequests(ctx, task.ID, ""); err != nil || len(all) != 2 {
		t.Fatalf("expected 2 audit records total, got %d (%v)", len(all), err)
	}
}

func TestConcurrentBoardAppendsAndPermissionResolutions(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	ws := createTestWorkspace(t, ctx, s)
	taskA := createTestTask(t, ctx, s, ws.ID, "Task A", "Concurrent writers")
	taskB := createTestTask(t, ctx, s, ws.ID, "Task B", "Independent seq space")
	workerA := createTestWorker(t, ctx, s, taskA.ID, "w1", protocol.RoleFixer)

	const writers, postsPerWriter = 8, 10
	var wg sync.WaitGroup
	errCh := make(chan error, writers*postsPerWriter*2)
	for g := range writers {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			taskID := taskA.ID
			if gid%2 == 1 {
				taskID = taskB.ID
			}
			for i := range postsPerWriter {
				p, err := s.AppendBoardPost(ctx, protocol.BoardPost{
					TaskID: taskID, AuthorID: fmt.Sprintf("worker-%d", gid), Kind: protocol.PostProgress,
					Recipients: []string{protocol.MemberLead}, Body: fmt.Sprintf("msg %d-%d", gid, i),
				})
				if err != nil {
					errCh <- err
					return
				}
				if _, err := s.MarkRead(ctx, taskID, protocol.MemberLead, p.Seq); err != nil {
					errCh <- err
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

	for _, tid := range []string{taskA.ID, taskB.ID} {
		posts, err := s.ListBoardPosts(ctx, tid, 0, 0)
		testutil.NoError(t, err)
		if len(posts) != 40 {
			t.Fatalf("task %s: expected 40 posts, got %d", tid, len(posts))
		}
		for i, p := range posts {
			if p.Seq != int64(i+1) {
				t.Fatalf("task %s: expected contiguous seq %d, got %d", tid, i+1, p.Seq)
			}
		}
		if cur, err := s.GetMemberCursor(ctx, tid, protocol.MemberLead); err != nil || cur.LastReadSeq != 40 {
			t.Fatalf("task %s: expected lead last_read_seq=40, got %+v (%v)", tid, cur, err)
		}
	}

	perm, err := s.CreatePermissionRequest(ctx, protocol.PermissionRequest{
		TaskID: taskA.ID, WorkerID: workerA.ID, ToolName: "shell", CommandOrPath: "git push origin feat", Decision: protocol.DecisionPending,
	})
	testutil.NoError(t, err)

	var winners, conflicts int32
	const racers = 8
	var rwg sync.WaitGroup
	for i := range racers {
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
	ctx := t.Context()
	s := openTestStore(t)
	ws := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, ws.ID, "Store v4", "v4 invariants")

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
		t.Fatalf("expected nil initial LastActivityAt")
	}

	actAt := time.Date(2026, 11, 23, 12, 30, 0, 123456000, time.UTC)
	testutil.NoError(t, s.UpdateWorkerLastActivity(ctx, wFixer.ID, actAt))
	if err := s.UpdateWorkerLastActivity(ctx, "wrk_missing", actAt); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if err := s.UpdateWorkerLastActivity(ctx, "", actAt); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument, got %v", err)
	}
	if got, err := s.GetWorkerByName(ctx, task.ID, "fixer"); err != nil || got.LastActivityAt == nil || !got.LastActivityAt.Equal(actAt) {
		t.Fatalf("expected LastActivityAt=%v, got %+v (%v)", actAt, got, err)
	}

	_, err := s.MarkRead(ctx, task.ID, "verifier", 2)
	testutil.NoError(t, err)
	_, err = s.MarkProcessed(ctx, task.ID, "fixer", 3)
	testutil.NoError(t, err)
	cursors, err := s.ListMemberCursors(ctx, task.ID)
	if err != nil || len(cursors) != 2 || cursors[0].MemberID != "fixer" || cursors[0].LastProcessedSeq != 3 ||
		cursors[1].MemberID != "verifier" || cursors[1].LastReadSeq != 2 || cursors[1].LastProcessedSeq != 0 {
		t.Fatalf("unexpected ListMemberCursors: %+v (%v)", cursors, err)
	}

	for i := 1; i <= 4; i++ {
		_, err := s.AppendBoardPost(ctx, protocol.BoardPost{
			TaskID: task.ID, AuthorID: "fixer", Kind: protocol.PostProgress, Body: fmt.Sprintf("post-%d", i),
		})
		testutil.NoError(t, err)
	}
	for _, invalid := range [][]int64{nil, {}, {1, 0}, {-3}} {
		if _, err := s.ListBoardPostsBySeqs(ctx, task.ID, invalid); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument for seqs=%v, got %v", invalid, err)
		}
	}
	bySeqs, err := s.ListBoardPostsBySeqs(ctx, task.ID, []int64{4, 1, 4, 99, 2})
	if err != nil || len(bySeqs) != 3 || bySeqs[0].Seq != 1 || bySeqs[1].Seq != 2 || bySeqs[2].Seq != 4 {
		t.Fatalf("expected seqs [1, 2, 4], got %+v (%v)", bySeqs, err)
	}
}

func TestTaskSessionBindingCRUDAndManagedOwner(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	ws := createTestWorkspace(t, ctx, s)
	task := createTestTask(t, ctx, s, ws.ID, "Shell window", "Track session binding")

	if got, err := s.GetTaskSessionBinding(ctx, task.ID); err != nil || got != nil {
		t.Fatalf("expected nil binding initially, got %+v (%v)", got, err)
	}
	if _, err := s.UpsertTaskSessionBinding(ctx, protocol.SessionBinding{TaskID: task.ID}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for missing provider, got %v", err)
	}
	if _, err := s.UpsertTaskSessionBinding(ctx, protocol.SessionBinding{TaskID: "task_missing", Provider: "mycli"}); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown task, got %v", err)
	}

	// Managed bindings honor task lead_owner and yield to explicit manual override.
	for _, id := range []string{"old", "current"} {
		_, err := s.CreatePTYSession(ctx, protocol.PTYSession{ID: id, TaskID: task.ID, WorkspaceID: ws.ID, Command: "/bin/sh"})
		testutil.NoError(t, err)
	}
	recordManaged := func(ptyID, sessionID string, wantChange bool) {
		t.Helper()
		changed, err := s.RecordManagedBinding(ctx, protocol.SessionBinding{
			TaskID: task.ID, PTYSessionID: ptyID, Provider: "codex", ExternalSessionID: sessionID,
			ResumeArgv: []string{"codex", "resume", sessionID},
		})
		if err != nil || changed != wantChange {
			t.Fatalf("RecordManagedBinding(%q, %q) = %t, %v; want %t", ptyID, sessionID, changed, err, wantChange)
		}
	}
	recordManaged("old", "session-1", true)
	recordManaged("current", "session-2", false)
	testutil.NoError(t, s.ChangeLeadOwner(ctx, task.ID, "", "pty:current"))
	recordManaged("current", "session-2", true)
	if got, err := s.GetTaskSessionBinding(ctx, task.ID); err != nil || got == nil || got.PTYSessionID != "current" || got.ExternalSessionID != "session-2" {
		t.Fatalf("managed binding = %+v (%v)", got, err)
	}

	// Explicit Upsert replaces provider/argv and prevents subsequent managed overwrite.
	_, err := s.UpsertTaskSessionBinding(ctx, protocol.SessionBinding{
		TaskID: task.ID, PTYSessionID: "current", Provider: "claude", ExternalSessionID: "sess-b",
		Cwd: ws.RootPath, ResumeArgv: []string{"claude", "--resume", "sess-b"},
	})
	testutil.NoError(t, err)
	recordManaged("current", "session-3", false)
	got, err := s.GetTaskSessionBinding(ctx, task.ID)
	if err != nil || got == nil || got.Provider != "claude" || got.ExternalSessionID != "sess-b" || len(got.ResumeArgv) != 3 || got.Cwd != ws.RootPath {
		t.Fatalf("manual binding = %+v (%v)", got, err)
	}

	// Delete is idempotent and rejects unknown tasks.
	testutil.NoError(t, s.DeleteTaskSessionBinding(ctx, task.ID))
	testutil.NoError(t, s.DeleteTaskSessionBinding(ctx, task.ID))
	if got, err = s.GetTaskSessionBinding(ctx, task.ID); err != nil || got != nil {
		t.Fatalf("expected nil after delete, got %+v (%v)", got, err)
	}
	if err := s.DeleteTaskSessionBinding(ctx, "task_missing"); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestMigrationV10PreservesForeignKeysAndAllowsSameNameAcrossRounds(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "legacy-v9.db")
	seedDBAtVersion(t, dbPath, 9, `
INSERT INTO workspaces(id, root_path, created_at) VALUES ('ws_1', '/tmp/ws1', '2026-01-01T00:00:00Z');
INSERT INTO tasks(id, workspace_id, title, goal, conventions_json, allowed_profiles_json, lead_agent, lead_profile, lead_approval_mode, allow_lead_merge, status, active_worktree_mode, rework_limit, created_at, updated_at)
VALUES ('task_1', 'ws_1', 'Round 1', 'goal 1', '[]', '[]', 'codex', 'self', 'manual', 0, 'completed', 'auto', 3, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
INSERT INTO workers(id, task_id, name, role, profile_id, driver, status, rework_count, updated_at)
VALUES ('wrk_1', 'task_1', 'fixer', 'fixer', 'self', 'codex', 'stopped', 1, '2026-01-01T00:00:00Z');
INSERT INTO board_posts(id, task_id, seq, author_id, kind, body, created_at)
VALUES ('post_1', 'task_1', 1, 'fixer', 'progress', 'round 1 post', '2026-01-01T00:00:00Z');
INSERT INTO permission_requests(id, task_id, worker_id, tool_name, command_or_path, decision, created_at)
VALUES ('perm_1', 'task_1', 'wrk_1', 'exec', 'go test', 'allow', '2026-01-01T00:00:00Z');
INSERT INTO waiting_merges(task_id, worker_id, worker_name, branch_name, reason, updated_at)
VALUES ('task_1', 'wrk_1', 'fixer', 'swarm/t1/fixer', 'unauthorized', '2026-01-01T00:00:00Z');
`)

	s, err := Open(ctx, dbPath)
	testutil.NoError(t, err, "Open v9->latest")
	defer s.Close()
	assertSchemaVersionAndFKs(t, s)

	task, err := s.GetTask(ctx, "task_1")
	if err != nil || task.Round != 1 || task.Status != protocol.TaskCompleted {
		t.Fatalf("migrated task = %+v (%v)", task, err)
	}
	w1, err := s.GetWorker(ctx, "wrk_1")
	if err != nil || w1.Round != 1 {
		t.Fatalf("migrated worker = %+v (%v)", w1, err)
	}
	if perms, err := s.ListPermissionRequests(ctx, "task_1", ""); err != nil || len(perms) != 1 || perms[0].ID != "perm_1" {
		t.Fatalf("migrated permissions = %+v (%v)", perms, err)
	}
	if merges, err := s.ListWaitingMerges(ctx, "task_1"); err != nil || len(merges) != 1 || merges[0].WorkerID != "wrk_1" {
		t.Fatalf("migrated waiting_merges = %+v (%v)", merges, err)
	}

	reopened, err := s.ReopenTask(ctx, "task_1", protocol.ReopenTaskRequest{Goal: "goal 2"})
	if err != nil || reopened.Status != protocol.TaskActive || reopened.Round != 2 || reopened.Goal != "goal 2" {
		t.Fatalf("reopened task = %+v (%v)", reopened, err)
	}
	w2 := createTestWorker(t, ctx, s, "task_1", "fixer", protocol.RoleFixer)
	if w2.Round != 2 || w2.ID == w1.ID {
		t.Fatalf("expected new round-2 fixer, got %+v", w2)
	}
	if _, err := s.CreateWorker(ctx, protocol.Worker{
		TaskID: "task_1", Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Driver: protocol.AgentCodex,
	}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict for duplicate same-round name, got %v", err)
	}
	if byName, err := s.GetWorkerByName(ctx, "task_1", "fixer"); err != nil || byName.ID != w2.ID {
		t.Fatalf("expected latest-round worker %s, got %+v (%v)", w2.ID, byName, err)
	}
}

func TestMigrationV11BackfillsAgentTabsAndPreservesFKs(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "legacy-v10.db")
	seedDBAtVersion(t, dbPath, 10, `
INSERT INTO workspaces(id, root_path, created_at) VALUES ('ws_1', '/tmp/ws1', '2026-01-01T00:00:00Z');
INSERT INTO tasks(id, workspace_id, title, goal, conventions_json, allowed_profiles_json, lead_agent, lead_profile, lead_approval_mode, allow_lead_merge, status, active_worktree_mode, rework_limit, round, created_at, updated_at)
VALUES ('task_live', 'ws_1', 'Live Session', 'goal 1', '[]', '[]', 'codex', 'self', 'manual', 0, 'active', 'auto', 3, 1, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
INSERT INTO tasks(id, workspace_id, title, goal, conventions_json, allowed_profiles_json, lead_agent, lead_profile, lead_approval_mode, allow_lead_merge, status, active_worktree_mode, rework_limit, round, archived, created_at, updated_at)
VALUES ('task_arch', 'ws_1', 'Archived Session', '', '[]', '[]', 'codex', 'self', 'manual', 0, 'completed', 'auto', 3, 1, 1, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
INSERT INTO task_session_bindings(task_id, pty_session_id, provider, external_session_id, cwd, resume_argv_json, updated_at)
VALUES ('task_live', 'pty_1', 'codex', 'ext-42', '/tmp/ws1', '["codex","resume","ext-42"]', '2026-01-01T00:00:00Z'),
       ('task_arch', 'pty_old', 'codex', 'ext-old', '/tmp/ws1', '["codex","resume","ext-old"]', '2026-01-01T00:00:00Z');
`)

	s, err := Open(ctx, dbPath)
	testutil.NoError(t, err, "Open v10->latest")
	defer s.Close()
	assertSchemaVersionAndFKs(t, s)

	tabs, err := s.ListAgentTabs(ctx, "ws_1", false)
	testutil.NoError(t, err)
	if len(tabs) != 1 || tabs[0].ActiveTaskID != "task_live" || tabs[0].Provider != "codex" || tabs[0].ExternalSessionID != "ext-42" {
		t.Fatalf("expected non-archived bound task backfilled as AgentTab, got %+v", tabs)
	}
}
