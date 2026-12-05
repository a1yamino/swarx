package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestTerminalRetentionMigratesLegacyPTYAndNativeBinding(t *testing.T) {
	t.Run("before independent host", func(t *testing.T) {
		testTerminalRetentionMigration(t, 14)
	})
	t.Run("prior opt-in schema", func(t *testing.T) {
		testTerminalRetentionMigration(t, 17)
	})
}

func testTerminalRetentionMigration(t *testing.T, version int) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	if _, err := legacy.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	const now = "2026-12-03T08:00:00Z"
	for _, m := range migrations {
		if m.version > version {
			break
		}
		if _, err := legacy.ExecContext(ctx, m.sql); err != nil {
			t.Fatalf("apply v%d schema: %v", m.version, err)
		}
		if _, err := legacy.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?, ?, ?)`, m.version, m.name, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := legacy.ExecContext(ctx, `
INSERT INTO workspaces(id, root_path, project_path, created_at) VALUES ('ws', '/repo', '/repo', '2026-12-03T08:00:00Z');
INSERT INTO tasks(id, workspace_id, title, goal, lead_agent, lead_profile, lead_owner, created_at, updated_at)
VALUES ('task', 'ws', 'Task', 'Goal', 'codex', '', 'pty:pty-old', '2026-12-03T08:00:00Z', '2026-12-03T08:00:00Z');
INSERT INTO pty_sessions(id, workspace_id, task_id, command, cwd, status, created_at)
VALUES ('pty-old', 'ws', 'task', '/bin/sh /repo/run.sh', '/repo', 'running', '2026-12-03T08:00:01Z'),
	('pty-ended', 'ws', NULL, '/bin/sh', '/repo', 'exited', '2026-12-03T08:00:02Z');
INSERT INTO agent_tabs(id, workspace_id, title, pty_session_id, external_session_id, active_task_id, pinned, created_at, updated_at)
VALUES ('tab-old', 'ws', 'Tab', 'pty-old', 'native', 'task', 1, '2026-12-03T08:00:00Z', '2026-12-03T08:00:00Z'),
	('tab-native', 'ws', 'Native history', 'pty-missing', 'history', NULL, 0, '2026-12-03T08:00:00Z', '2026-12-03T08:00:00Z'),
	('tab-ended', 'ws', 'Ended', 'pty-ended', '', NULL, 0, '2026-12-03T08:00:00Z', '2026-12-03T08:00:00Z');
`); err != nil {
		t.Fatal(err)
	}
	if version == 17 {
		if _, err := legacy.ExecContext(ctx, `
UPDATE pty_sessions SET status = 'lost', last_local_cwd = '/repo/subdir' WHERE id = 'pty-old';
UPDATE agent_tabs SET keep_after_loss = 0 WHERE id = 'tab-old';
UPDATE agent_tabs SET keep_after_loss = 1 WHERE id = 'tab-ended';
`); err != nil {
			t.Fatal(err)
		}
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	tab, err := store.GetAgentTab(ctx, "tab-old")
	if err != nil || !tab.KeepAfterLoss || tab.TerminalStatus != protocol.PTYLost || tab.ExitCode != nil ||
		tab.ActiveTaskID != "task" || tab.ExternalSessionID != "native" || tab.RecoveryPTYID != "" || !tab.Pinned {
		t.Fatalf("migrated running terminal = %+v, %v", tab, err)
	}
	history, err := store.GetAgentTab(ctx, "tab-native")
	if err != nil || !history.KeepAfterLoss || history.TerminalStatus != "" || history.ExitCode != nil || history.ExternalSessionID != "history" {
		t.Fatalf("migrated native history = %+v, %v", history, err)
	}
	ended, err := store.GetAgentTab(ctx, "tab-ended")
	if err != nil || ended.TerminalStatus != protocol.PTYExited || ended.ExitCode != nil {
		t.Fatalf("migrated exited terminal = %+v, %v", ended, err)
	}
	tracked, err := store.ListTrackedPTYs(ctx)
	if err != nil || len(tracked) != 1 || tracked[0].ID != "pty-old" || tracked[0].Status != protocol.PTYLost ||
		tracked[0].TaskID != "task" || tracked[0].TabID != "tab-old" || tracked[0].Command != "/bin/sh /repo/run.sh" {
		t.Fatalf("tracked PTYs after migration = %+v, %v", tracked, err)
	}
	if version == 17 && tracked[0].LastLocalCwd != "/repo/subdir" {
		t.Fatalf("migration changed terminal directory = %q", tracked[0].LastLocalCwd)
	}
	replacement, err := store.CreatePTYSession(ctx, protocol.PTYSession{WorkspaceID: tab.WorkspaceID, Cwd: "/repo", Command: "/bin/sh"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetTabPTY(ctx, tab.ID, tab.PTYSessionID, replacement.ID); err != nil {
		t.Fatalf("replace migrated lost terminal = %v", err)
	}
	if err := store.SetTabPTY(ctx, ended.ID, ended.PTYSessionID, replacement.ID); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("replace migrated exited terminal = %v", err)
	}
}

func TestTerminalRetentionPersistsCurrentInstanceExit(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t)
	ws, err := store.EnsureWorkspace(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	oldPTY, err := store.CreatePTYSession(ctx, protocol.PTYSession{WorkspaceID: ws.ID, Command: "/bin/sh", CreatedAt: start, Cols: 92, Rows: 40})
	if err != nil {
		t.Fatal(err)
	}
	tab, err := store.CreateAgentTab(ctx, protocol.AgentTab{WorkspaceID: ws.ID, PTYSessionID: oldPTY.ID})
	if err != nil || !tab.KeepAfterLoss || tab.TerminalStatus != protocol.PTYRunning {
		t.Fatalf("new tab = %+v, %v", tab, err)
	}
	on, off := true, false
	for _, req := range []protocol.UpdateAgentTabRequest{{KeepAfterLoss: &on}, {Pinned: &on}, {Archived: &on}} {
		tab, err = store.UpdateAgentTab(ctx, tab.ID, req)
		if err != nil || !tab.KeepAfterLoss || tab.TerminalStatus != protocol.PTYRunning || tab.PTYSessionID != oldPTY.ID {
			t.Fatalf("update retention/metadata = %+v, %v", tab, err)
		}
	}
	tab, err = store.UpdateAgentTab(ctx, tab.ID, protocol.UpdateAgentTabRequest{KeepAfterLoss: &off, Pinned: &off})
	if err != nil || !tab.KeepAfterLoss || tab.Pinned || tab.PTYSessionID != oldPTY.ID || tab.TerminalStatus != protocol.PTYRunning {
		t.Fatalf("legacy retention request and metadata update = %+v, %v", tab, err)
	}
	newPTY, err := store.CreatePTYSession(ctx, protocol.PTYSession{WorkspaceID: ws.ID, Command: "/bin/sh", Cwd: ws.RootPath, CreatedAt: start.Add(time.Nanosecond)})
	if err != nil {
		t.Fatal(err)
	}
	tab, err = store.UpdateAgentTab(ctx, tab.ID, protocol.UpdateAgentTabRequest{PTYSessionID: &newPTY.ID})
	if err != nil || tab.PTYSessionID != newPTY.ID || tab.TerminalStatus != protocol.PTYRunning || tab.ExitCode != nil {
		t.Fatalf("bind new PTY = %+v, %v", tab, err)
	}
	code := 7
	if err := store.RecordTerminalState(ctx, protocol.PTYSession{ID: oldPTY.ID, TabID: tab.ID, Status: protocol.PTYExited, Activity: &protocol.PTYActivity{ExitCode: &code}}); err != nil {
		t.Fatal(err)
	}
	tab, err = store.GetAgentTab(ctx, tab.ID)
	if err != nil || tab.PTYSessionID != newPTY.ID || tab.TerminalStatus != protocol.PTYRunning || tab.ExitCode != nil {
		t.Fatalf("old PTY exit changed current tab = %+v, %v", tab, err)
	}
	lastCwd := filepath.Join(ws.RootPath, "next directory")
	for _, meta := range []protocol.PTYSession{
		{ID: newPTY.ID, Status: protocol.PTYRunning, LastLocalCwd: lastCwd},
		{ID: newPTY.ID, Status: protocol.PTYLost},
		{ID: newPTY.ID, Status: protocol.PTYRunning},
		{ID: newPTY.ID, Status: protocol.PTYExited},
		{ID: newPTY.ID, Status: protocol.PTYExited, Activity: &protocol.PTYActivity{ExitCode: &code}},
		{ID: newPTY.ID, Status: protocol.PTYExited},
		{ID: newPTY.ID, Status: protocol.PTYLost},
	} {
		if err := store.RecordTerminalState(ctx, meta); err != nil {
			t.Fatalf("record %s: %v", meta.Status, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(ctx, store.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	got, err := store.GetPTYSession(ctx, newPTY.ID)
	if err != nil || got.Status != protocol.PTYExited || got.Activity == nil || got.Activity.ExitCode == nil || *got.Activity.ExitCode != 7 ||
		got.TabID != tab.ID || got.Cwd != ws.RootPath || got.LastLocalCwd != lastCwd {
		t.Fatalf("durable new PTY state = %+v, %v", got, err)
	}
	tab, err = store.GetAgentTabByPTYSession(ctx, newPTY.ID)
	if err != nil || tab.TerminalStatus != protocol.PTYExited || tab.ExitCode == nil || *tab.ExitCode != 7 || !tab.KeepAfterLoss {
		t.Fatalf("durable tab state = %+v, %v", tab, err)
	}
	if err := store.SetTabPTY(ctx, tab.ID, newPTY.ID, oldPTY.ID); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("replace ended instance = %v", err)
	}
	recent, err := store.ListRecentPTYs(ctx, "", "", 1)
	if err != nil || len(recent) != 1 || recent[0].ID != newPTY.ID || recent[0].TabID != tab.ID {
		t.Fatalf("recent (limit 1) = %+v, %v", recent, err)
	}
	recent, err = store.ListRecentPTYs(ctx, "", "", 0)
	if err != nil || len(recent) != 2 || recent[1].ID != oldPTY.ID || recent[1].TabID != "" {
		t.Fatalf("recent (no limit) = %+v, %v", recent, err)
	}
}

func TestTerminalRetentionColdReplacementCAS(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t)
	ws, err := store.EnsureWorkspace(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(ctx, protocol.Task{WorkspaceID: ws.ID, Title: "Task", Goal: "Goal", LeadAgent: protocol.AgentCodex})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"old", "first", "second"} {
		if _, err := store.CreatePTYSession(ctx, protocol.PTYSession{ID: id, WorkspaceID: ws.ID, TaskID: task.ID, Command: "/bin/sh"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.ChangeLeadOwner(ctx, task.ID, "", "pty:old"); err != nil {
		t.Fatal(err)
	}
	tab, err := store.CreateAgentTab(ctx, protocol.AgentTab{WorkspaceID: ws.ID, PTYSessionID: "old", ActiveTaskID: task.ID, Archived: true})
	if err != nil || !tab.KeepAfterLoss {
		t.Fatalf("new retained tab = %+v, %v", tab, err)
	}
	if err := store.SetTabPTY(ctx, tab.ID, "old", "first"); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("replace a running instance = %v", err)
	}
	if err := store.RecordTerminalState(ctx, protocol.PTYSession{ID: "old", Status: protocol.PTYLost}); err != nil {
		t.Fatal(err)
	}
	off := false
	if _, err := store.UpdateAgentTab(ctx, tab.ID, protocol.UpdateAgentTabRequest{KeepAfterLoss: &off}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTabPTY(ctx, tab.ID, "old", "unregistered"); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("bind unregistered replacement = %v", err)
	}
	if err := store.RecordTerminalState(ctx, protocol.PTYSession{ID: "old", Status: protocol.PTYRunning}); err != nil {
		t.Fatal(err)
	}
	type attempt struct {
		id  string
		err error
	}
	begin := make(chan struct{})
	results := make(chan attempt, 2)
	for _, next := range []string{"first", "second"} {
		go func() {
			<-begin
			results <- attempt{next, store.SetTabPTY(ctx, tab.ID, "old", next)}
		}()
	}
	close(begin)
	first, second := <-results, <-results
	if first.err != nil {
		first, second = second, first
	}
	if first.err != nil || !protocol.IsCode(second.err, protocol.ErrConflict) {
		t.Fatalf("expected one successful CAS, got %v and %v", first, second)
	}
	got, err := store.GetAgentTab(ctx, tab.ID)
	if err != nil || got.PTYSessionID != first.id || got.TerminalStatus != protocol.PTYRunning || got.ActiveTaskID != task.ID || !got.KeepAfterLoss || !got.Archived {
		t.Fatalf("tab after CAS = %+v, %v", got, err)
	}
	taskAfter, err := store.GetTask(ctx, task.ID)
	if err != nil || taskAfter.LeadOwner != "pty:old" {
		t.Fatalf("task ownership after CAS = %q, %v", taskAfter.LeadOwner, err)
	}
}
