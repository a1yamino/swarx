package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

type migration struct {
	version            int
	name               string
	sql                string
	backfill           func(context.Context, *sql.Conn) error
	disableForeignKeys bool
}

var migrations = []migration{
	{
		version: 1,
		name:    "initial_schema",
		sql: `
CREATE TABLE IF NOT EXISTS workspaces (
	id         TEXT PRIMARY KEY,
	root_path  TEXT NOT NULL UNIQUE,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS tasks (
	id                    TEXT PRIMARY KEY,
	workspace_id          TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	title                 TEXT NOT NULL,
	goal                  TEXT NOT NULL,
	conventions_json      TEXT NOT NULL DEFAULT '[]',
	allowed_profiles_json TEXT NOT NULL DEFAULT '[]',
	lead_agent            TEXT NOT NULL,
	lead_profile          TEXT NOT NULL,
	lead_approval_mode    TEXT NOT NULL DEFAULT 'manual',
	allow_lead_merge      INTEGER NOT NULL DEFAULT 0,
	status                TEXT NOT NULL DEFAULT 'active',
	active_worktree_mode  TEXT NOT NULL DEFAULT 'auto',
	rework_limit          INTEGER NOT NULL DEFAULT 3,
	created_at            TEXT NOT NULL,
	updated_at            TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_tasks_workspace_status
	ON tasks(workspace_id, status, updated_at);

CREATE TABLE IF NOT EXISTS workers (
	id                TEXT PRIMARY KEY,
	task_id           TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	name              TEXT NOT NULL,
	role              TEXT NOT NULL,
	profile_id        TEXT NOT NULL,
	driver            TEXT NOT NULL,
	native_session_id TEXT NOT NULL DEFAULT '',
	worktree_path     TEXT NOT NULL DEFAULT '',
	branch_name       TEXT NOT NULL DEFAULT '',
	base_sha          TEXT NOT NULL DEFAULT '',
	head_sha          TEXT NOT NULL DEFAULT '',
	status            TEXT NOT NULL DEFAULT 'starting',
	rework_count      INTEGER NOT NULL DEFAULT 0,
	last_error        TEXT NOT NULL DEFAULT '',
	updated_at        TEXT NOT NULL,
	UNIQUE(task_id, name)
);

CREATE INDEX IF NOT EXISTS idx_workers_task_status
	ON workers(task_id, status);

CREATE TABLE IF NOT EXISTS board_posts (
	id              TEXT PRIMARY KEY,
	task_id         TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	seq             INTEGER NOT NULL,
	author_id       TEXT NOT NULL,
	kind            TEXT NOT NULL,
	recipients_json TEXT NOT NULL DEFAULT '[]',
	ref_sha         TEXT NOT NULL DEFAULT '',
	body            TEXT NOT NULL,
	metadata_json   TEXT NOT NULL DEFAULT '{}',
	created_at      TEXT NOT NULL,
	UNIQUE(task_id, seq)
);

CREATE INDEX IF NOT EXISTS idx_board_posts_task_seq
	ON board_posts(task_id, seq);

CREATE TABLE IF NOT EXISTS member_cursors (
	task_id            TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	member_id          TEXT NOT NULL,
	last_read_seq      INTEGER NOT NULL DEFAULT 0,
	last_processed_seq INTEGER NOT NULL DEFAULT 0,
	updated_at         TEXT NOT NULL,
	PRIMARY KEY(task_id, member_id)
);

CREATE TABLE IF NOT EXISTS permission_requests (
	id              TEXT PRIMARY KEY,
	task_id         TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	worker_id       TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
	tool_name       TEXT NOT NULL,
	command_or_path TEXT NOT NULL,
	raw_params_json TEXT NOT NULL DEFAULT '{}',
	matched_rule    TEXT NOT NULL DEFAULT '',
	decision        TEXT NOT NULL DEFAULT 'pending',
	decided_by      TEXT NOT NULL DEFAULT '',
	non_delegable   INTEGER NOT NULL DEFAULT 0,
	reason          TEXT NOT NULL DEFAULT '',
	created_at      TEXT NOT NULL,
	resolved_at     TEXT
);

CREATE INDEX IF NOT EXISTS idx_permission_requests_task_decision
	ON permission_requests(task_id, decision, created_at);

CREATE TABLE IF NOT EXISTS pty_sessions (
	id           TEXT PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	task_id      TEXT REFERENCES tasks(id) ON DELETE SET NULL,
	command      TEXT NOT NULL,
	cwd          TEXT NOT NULL,
	cols         INTEGER NOT NULL DEFAULT 0,
	rows         INTEGER NOT NULL DEFAULT 0,
	status       TEXT NOT NULL DEFAULT 'running',
	created_at   TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_pty_sessions_workspace_status
	ON pty_sessions(workspace_id, status, created_at);
`,
	},
	{
		version: 2,
		name:    "worker_foreground_model",
		sql:     `ALTER TABLE workers ADD COLUMN foreground_model TEXT NOT NULL DEFAULT '';`,
	},
	{
		version: 3,
		name:    "swarm_recovery_state",
		sql: `
ALTER TABLE tasks ADD COLUMN lead_wait_seq INTEGER NOT NULL DEFAULT 0;
ALTER TABLE workers ADD COLUMN verified_sha TEXT NOT NULL DEFAULT '';
ALTER TABLE workers ADD COLUMN assigned_verifier TEXT NOT NULL DEFAULT '';
CREATE TABLE IF NOT EXISTS waiting_merges (
	task_id         TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	worker_id       TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
	worker_name     TEXT NOT NULL,
	branch_name     TEXT NOT NULL,
	base_sha        TEXT NOT NULL DEFAULT '',
	head_sha        TEXT NOT NULL DEFAULT '',
	reason          TEXT NOT NULL,
	conflicted_json TEXT NOT NULL DEFAULT '[]',
	message         TEXT NOT NULL DEFAULT '',
	updated_at      TEXT NOT NULL,
	PRIMARY KEY(task_id, worker_id)
);
`,
	},
	{
		version: 4,
		name:    "worker_last_activity",
		sql:     `ALTER TABLE workers ADD COLUMN last_activity_at TEXT NOT NULL DEFAULT '';`,
	},
	{
		version: 5,
		name:    "task_session_bindings",
		sql: `
CREATE TABLE IF NOT EXISTS task_session_bindings (
	task_id             TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
	pty_session_id      TEXT NOT NULL DEFAULT '',
	provider            TEXT NOT NULL,
	external_session_id TEXT NOT NULL DEFAULT '',
	cwd                 TEXT NOT NULL DEFAULT '',
	resume_argv_json    TEXT NOT NULL DEFAULT '[]',
	updated_at          TEXT NOT NULL
);
`,
	},
	{
		version: 6, name: "model_catalog",
		sql: `
ALTER TABLE workers ADD COLUMN model TEXT NOT NULL DEFAULT '';
ALTER TABLE workers ADD COLUMN thinking TEXT NOT NULL DEFAULT '';
CREATE TABLE model_catalogs (
 cwd TEXT NOT NULL,
 agent TEXT NOT NULL,
 catalog_json TEXT NOT NULL,
 PRIMARY KEY (cwd, agent)
);`,
	},
	{version: 7, name: "task_lead_owner", sql: "ALTER TABLE tasks ADD COLUMN lead_owner TEXT NOT NULL DEFAULT '';"},
	{version: 8, name: "managed_task_session_bindings", sql: "ALTER TABLE task_session_bindings ADD COLUMN managed INTEGER NOT NULL DEFAULT 0;"},
	{version: 9, name: "task_archived", sql: "ALTER TABLE tasks ADD COLUMN archived INTEGER NOT NULL DEFAULT 0;"},
	{
		version:            10,
		name:               "task_worker_rounds",
		disableForeignKeys: true,
		sql: `
ALTER TABLE tasks ADD COLUMN round INTEGER NOT NULL DEFAULT 1;
CREATE TABLE workers_v10 (
	id                TEXT PRIMARY KEY,
	task_id           TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	round             INTEGER NOT NULL DEFAULT 1,
	name              TEXT NOT NULL,
	role              TEXT NOT NULL,
	profile_id        TEXT NOT NULL,
	driver            TEXT NOT NULL,
	model             TEXT NOT NULL DEFAULT '',
	thinking          TEXT NOT NULL DEFAULT '',
	foreground_model  TEXT NOT NULL DEFAULT '',
	native_session_id TEXT NOT NULL DEFAULT '',
	worktree_path     TEXT NOT NULL DEFAULT '',
	branch_name       TEXT NOT NULL DEFAULT '',
	base_sha          TEXT NOT NULL DEFAULT '',
	head_sha          TEXT NOT NULL DEFAULT '',
	verified_sha      TEXT NOT NULL DEFAULT '',
	assigned_verifier TEXT NOT NULL DEFAULT '',
	status            TEXT NOT NULL DEFAULT 'starting',
	rework_count      INTEGER NOT NULL DEFAULT 0,
	last_error        TEXT NOT NULL DEFAULT '',
	last_activity_at  TEXT NOT NULL DEFAULT '',
	updated_at        TEXT NOT NULL,
	UNIQUE(task_id, round, name)
);
INSERT INTO workers_v10(
	id, task_id, round, name, role, profile_id, driver, model, thinking,
	foreground_model, native_session_id, worktree_path, branch_name,
	base_sha, head_sha, verified_sha, assigned_verifier,
	status, rework_count, last_error, last_activity_at, updated_at
)
SELECT
	id, task_id, 1, name, role, profile_id, driver, model, thinking,
	foreground_model, native_session_id, worktree_path, branch_name,
	base_sha, head_sha, verified_sha, assigned_verifier,
	status, rework_count, last_error, last_activity_at, updated_at
FROM workers;
DROP TABLE workers;
ALTER TABLE workers_v10 RENAME TO workers;
CREATE INDEX IF NOT EXISTS idx_workers_task_status ON workers(task_id, status);
CREATE INDEX IF NOT EXISTS idx_workers_task_round ON workers(task_id, round, name);
`,
	},
	{
		version: 11,
		name:    "agent_tabs",
		sql: `
CREATE TABLE IF NOT EXISTS agent_tabs (
	id                  TEXT PRIMARY KEY,
	workspace_id        TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	title               TEXT NOT NULL,
	provider            TEXT NOT NULL DEFAULT '',
	cwd                 TEXT NOT NULL DEFAULT '',
	pty_session_id      TEXT NOT NULL DEFAULT '',
	external_session_id TEXT NOT NULL DEFAULT '',
	resume_argv_json    TEXT NOT NULL DEFAULT '[]',
	active_task_id      TEXT REFERENCES tasks(id) ON DELETE SET NULL,
	pinned              INTEGER NOT NULL DEFAULT 0,
	archived            INTEGER NOT NULL DEFAULT 0,
	created_at          TEXT NOT NULL,
	updated_at          TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_agent_tabs_ws ON agent_tabs(workspace_id, archived, updated_at);
INSERT OR IGNORE INTO agent_tabs(
	id, workspace_id, title, provider, cwd, pty_session_id,
	external_session_id, resume_argv_json, active_task_id, pinned, archived, created_at, updated_at
)
SELECT
	'tab_' || lower(hex(randomblob(8))),
	t.workspace_id,
	t.title,
	COALESCE(NULLIF(b.provider, ''), t.lead_agent),
	COALESCE(b.cwd, ''),
	COALESCE(b.pty_session_id, ''),
	COALESCE(b.external_session_id, ''),
	COALESCE(b.resume_argv_json, '[]'),
	t.id,
	0,
	0,
	t.created_at,
	t.updated_at
FROM tasks t
JOIN task_session_bindings b ON b.task_id = t.id
WHERE t.archived = 0;
`,
	},
	{
		version: 12,
		name:    "worker_verification_output_dir",
		sql: `
ALTER TABLE workers ADD COLUMN verification_output_dir TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 13,
		name:    "worker_worktree_selection",
		sql: `
ALTER TABLE workers ADD COLUMN worktree_requested TEXT NOT NULL DEFAULT '';
ALTER TABLE workers ADD COLUMN worktree_mode TEXT NOT NULL DEFAULT '';
ALTER TABLE workers ADD COLUMN worktree_scope TEXT NOT NULL DEFAULT '';
ALTER TABLE workers ADD COLUMN worktree_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE workers ADD COLUMN task_root_git_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE workers ADD COLUMN task_root_branch TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version:  14,
		name:     "workspace_project_path",
		sql:      "ALTER TABLE workspaces ADD COLUMN project_path TEXT NOT NULL DEFAULT '';",
		backfill: backfillWorkspaceProjectPaths,
	},
	{
		version: 15,
		name:    "terminal_retention",
		sql: `
ALTER TABLE agent_tabs ADD COLUMN keep_after_loss INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pty_sessions ADD COLUMN exit_code INTEGER;
CREATE INDEX idx_agent_tabs_pty ON agent_tabs(pty_session_id, updated_at DESC);

-- Pre-retention PTYs were owned by the previous daemon and cannot be reattached.
UPDATE pty_sessions SET status = 'lost' WHERE status = 'running';
`,
	},
	{
		version: 16,
		name:    "instance_native_recovery",
		sql: `
-- Historical argv remains available for manual use. Existing rows contain no
-- evidence tying the displayed history to the currently selected process.
ALTER TABLE agent_tabs ADD COLUMN recovery_pty_id TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_tabs ADD COLUMN recovery_task_id TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 17,
		name:    "terminal_local_working_directory",
		sql:     `ALTER TABLE pty_sessions ADD COLUMN last_local_cwd TEXT NOT NULL DEFAULT '';`,
	},
	{
		version: 18,
		name:    "automatic_terminal_recovery",
		sql:     `ALTER TABLE agent_tabs DROP COLUMN keep_after_loss;`,
	},
	{
		version:  19,
		name:     "task_session_bindings_session_index",
		sql:      `CREATE INDEX IF NOT EXISTS idx_task_session_bindings_session ON task_session_bindings(external_session_id, updated_at DESC);`,
		backfill: backfillExternalLeadSessionBindings,
	},
	{
		version: 20,
		name:    "agy_activity_context",
		sql: `
ALTER TABLE pty_sessions ADD COLUMN agy_context_revision INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pty_sessions ADD COLUMN agy_context_pid INTEGER NOT NULL DEFAULT 0;
`,
	},
	{
		version: 21,
		name:    "custom_agent_tab_title",
		sql:     `ALTER TABLE agent_tabs ADD COLUMN custom_title TEXT NOT NULL DEFAULT '';`,
	},
}

func (s *Store) migrate(ctx context.Context) error {
	const createTable = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version    INTEGER PRIMARY KEY,
	name       TEXT NOT NULL,
	applied_at TEXT NOT NULL
);`
	if _, err := s.db.ExecContext(ctx, createTable); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	for _, m := range migrations {
		var exists int
		err := s.db.QueryRowContext(ctx, "SELECT 1 FROM schema_migrations WHERE version = ?", m.version).Scan(&exists)
		if err == nil {
			continue
		}
		if err != sql.ErrNoRows {
			return fmt.Errorf("check migration %d: %w", m.version, err)
		}

		applyFn := func(conn *sql.Conn) error {
			// Re-check inside write tx in case another process migrated concurrently.
			var again int
			if err := conn.QueryRowContext(ctx, "SELECT 1 FROM schema_migrations WHERE version = ?", m.version).Scan(&again); err == nil {
				return nil
			}
			if _, err := conn.ExecContext(ctx, m.sql); err != nil {
				return fmt.Errorf("apply migration %d (%s): %w", m.version, m.name, err)
			}
			if m.backfill != nil {
				if err := m.backfill(ctx, conn); err != nil {
					return fmt.Errorf("backfill migration %d (%s): %w", m.version, m.name, err)
				}
			}
			if _, err := conn.ExecContext(ctx,
				"INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)",
				m.version, m.name, formatTime(time.Now().UTC()),
			); err != nil {
				return fmt.Errorf("record migration %d: %w", m.version, err)
			}
			return nil
		}

		if m.disableForeignKeys {
			if err := s.applyMigrationWithoutFK(ctx, m.version, applyFn); err != nil {
				return err
			}
			continue
		}
		if err := s.withWriteTx(ctx, applyFn); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) applyMigrationWithoutFK(ctx context.Context, version int, fn func(*sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF;"); err != nil {
		return fmt.Errorf("disable foreign keys for migration %d: %w", version, err)
	}
	txErr := withConnWriteTx(ctx, conn, fn)
	_, fkErr := conn.ExecContext(ctx, "PRAGMA foreign_keys=ON;")
	if txErr != nil {
		return txErr
	}
	if fkErr != nil {
		return fmt.Errorf("re-enable foreign keys after migration %d: %w", version, fkErr)
	}
	rows, err := conn.QueryContext(ctx, "PRAGMA foreign_key_check;")
	if err != nil {
		return fmt.Errorf("foreign_key_check after migration %d: %w", version, err)
	}
	defer rows.Close()
	if rows.Next() {
		return fmt.Errorf("foreign_key_check failed after migration %d", version)
	}
	return rows.Err()
}
