package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

const taskSessionBindingColumns = "task_id, pty_session_id, provider, external_session_id, cwd, resume_argv_json, updated_at"

const taskSessionBindingUpdate = `
ON CONFLICT(task_id) DO UPDATE SET
	pty_session_id = excluded.pty_session_id,
	provider = excluded.provider,
	external_session_id = excluded.external_session_id,
	cwd = excluded.cwd,
	resume_argv_json = excluded.resume_argv_json,
	updated_at = excluded.updated_at`

func canonicalSessionProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "antigravity":
		return protocol.AgentAntigravity
	default:
		return strings.ToLower(strings.TrimSpace(provider))
	}
}

// ExternalLeadSessionBinding parses an external lead owner (e.g. codex:<id>,
// agy:<id>, claude:<id>) into a canonical native resume SessionBinding.
func ExternalLeadSessionBinding(source, taskID string) (protocol.SessionBinding, bool) {
	prefix, id, ok := strings.Cut(strings.TrimSpace(source), ":")
	id = strings.TrimSpace(id)
	if !ok || id == "" {
		return protocol.SessionBinding{}, false
	}
	var provider string
	var argv []string
	switch strings.ToLower(strings.TrimSpace(prefix)) {
	case protocol.AgentCodex:
		provider = protocol.AgentCodex
		argv = []string{"codex", "resume", id}
	case protocol.AgentAntigravity, "antigravity":
		provider = protocol.AgentAntigravity
		argv = []string{"agy", "--conversation", id}
	case protocol.AgentClaude:
		provider = protocol.AgentClaude
		argv = []string{"claude", "--resume", id}
	default:
		return protocol.SessionBinding{}, false
	}
	if protocol.NativeResumeID(argv) != id {
		return protocol.SessionBinding{}, false
	}
	return protocol.SessionBinding{
		TaskID:            taskID,
		Provider:          provider,
		ExternalSessionID: id,
		ResumeArgv:        argv,
	}, true
}

func backfillExternalLeadSessionBindings(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `
SELECT t.id, t.lead_owner, COALESCE(w.root_path, ''), t.updated_at
FROM tasks AS t
LEFT JOIN workspaces AS w ON w.id = t.workspace_id
WHERE t.lead_owner != ''
  AND NOT EXISTS (SELECT 1 FROM task_session_bindings AS b WHERE b.task_id = t.id)`)
	if err != nil {
		return err
	}
	type candidate struct {
		binding   protocol.SessionBinding
		updatedAt string
	}
	var pending []candidate
	for rows.Next() {
		var taskID, owner, rootPath, updatedAt string
		if err := rows.Scan(&taskID, &owner, &rootPath, &updatedAt); err != nil {
			rows.Close()
			return err
		}
		b, ok := ExternalLeadSessionBinding(owner, taskID)
		if !ok {
			continue
		}
		if rootPath != "" {
			b.Cwd = filepath.Clean(rootPath)
		}
		pending = append(pending, candidate{binding: b, updatedAt: updatedAt})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, item := range pending {
		ts := item.updatedAt
		if strings.TrimSpace(ts) == "" {
			ts = formatTime(time.Now().UTC())
		}
		if _, err := conn.ExecContext(ctx,
			"INSERT OR IGNORE INTO task_session_bindings("+taskSessionBindingColumns+", managed) VALUES (?, '', ?, ?, ?, ?, ?, 1)",
			item.binding.TaskID, item.binding.Provider, item.binding.ExternalSessionID,
			item.binding.Cwd, encodeStringSlice(item.binding.ResumeArgv), ts,
		); err != nil {
			return err
		}
	}
	return nil
}

type sessionBindingReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func taskMatchesSession(ctx context.Context, conn sessionBindingReader, taskID, provider, externalSessionID string) (bool, error) {
	taskID = strings.TrimSpace(taskID)
	externalSessionID = strings.TrimSpace(externalSessionID)
	if taskID == "" || externalSessionID == "" {
		return false, nil
	}
	var rowProv string
	err := conn.QueryRowContext(ctx,
		`SELECT provider FROM task_session_bindings WHERE task_id = ? AND external_session_id = ?`,
		taskID, externalSessionID,
	).Scan(&rowProv)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	wantProv := canonicalSessionProvider(provider)
	return wantProv == "" || wantProv == "shell" || canonicalSessionProvider(rowProv) == wantProv, nil
}

// RecordManagedBinding initializes a recovery binding, or replaces a previous
// automatic binding when the reporting PTY or external agent session owns this
// task. Explicit bindings and bindings created before automatic tracking stay
// under user control.
func (s *Store) RecordManagedBinding(ctx context.Context, binding protocol.SessionBinding) (bool, error) {
	binding.TaskID = strings.TrimSpace(binding.TaskID)
	binding.PTYSessionID = strings.TrimSpace(binding.PTYSessionID)
	binding.Provider = strings.TrimSpace(binding.Provider)
	binding.ExternalSessionID = strings.TrimSpace(binding.ExternalSessionID)
	binding.Cwd = strings.TrimSpace(binding.Cwd)
	if binding.Cwd != "" {
		binding.Cwd = filepath.Clean(binding.Cwd)
	}
	var owner string
	switch {
	case binding.PTYSessionID != "":
		owner = "pty:" + binding.PTYSessionID
	case canonicalSessionProvider(binding.Provider) != "" && binding.ExternalSessionID != "":
		owner = canonicalSessionProvider(binding.Provider) + ":" + binding.ExternalSessionID
	default:
		return false, nil
	}
	argv := encodeStringSlice(binding.ResumeArgv)
	var changed int64
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, "INSERT INTO task_session_bindings ("+taskSessionBindingColumns+`, managed)
SELECT id, ?, ?, ?, ?, ?, ?, 1 FROM tasks
WHERE id = ? AND lead_owner IN ('', ?)`+taskSessionBindingUpdate+`
WHERE task_session_bindings.managed = 1
	AND (SELECT lead_owner FROM tasks WHERE id = excluded.task_id) = ?
	AND (task_session_bindings.pty_session_id != excluded.pty_session_id
		OR task_session_bindings.provider != excluded.provider
		OR task_session_bindings.external_session_id != excluded.external_session_id)`,
			binding.PTYSessionID, binding.Provider, binding.ExternalSessionID, binding.Cwd, argv,
			formatTime(time.Now().UTC()), binding.TaskID, owner, owner,
		)
		if err != nil {
			return err
		}
		changed, err = res.RowsAffected()
		return err
	})
	return err == nil && changed != 0, err
}

// UpsertTaskSessionBinding stores or replaces the latest external CLI session
// binding recorded for a task.
func (s *Store) UpsertTaskSessionBinding(ctx context.Context, binding protocol.SessionBinding) (protocol.SessionBinding, error) {
	binding.TaskID = strings.TrimSpace(binding.TaskID)
	binding.Provider = strings.TrimSpace(binding.Provider)
	binding.ExternalSessionID = strings.TrimSpace(binding.ExternalSessionID)
	binding.PTYSessionID = strings.TrimSpace(binding.PTYSessionID)
	binding.Cwd = strings.TrimSpace(binding.Cwd)
	if binding.TaskID == "" {
		return protocol.SessionBinding{}, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	if binding.Provider == "" {
		return protocol.SessionBinding{}, protocol.NewError(protocol.ErrInvalidArgument, "provider is required")
	}
	if binding.Cwd != "" {
		binding.Cwd = filepath.Clean(binding.Cwd)
	}
	if binding.UpdatedAt.IsZero() {
		binding.UpdatedAt = time.Now().UTC()
	}

	cleanedArgv := make([]string, 0, len(binding.ResumeArgv))
	for _, arg := range binding.ResumeArgv {
		if arg != "" {
			cleanedArgv = append(cleanedArgv, arg)
		}
	}
	binding.ResumeArgv = cleanedArgv

	argvJSON := encodeStringSlice(binding.ResumeArgv)
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		if err := requireTaskExists(ctx, conn, binding.TaskID); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, "INSERT INTO task_session_bindings("+taskSessionBindingColumns+") VALUES (?, ?, ?, ?, ?, ?, ?)"+
			taskSessionBindingUpdate+", managed = 0",
			binding.TaskID, binding.PTYSessionID, binding.Provider, binding.ExternalSessionID,
			binding.Cwd, argvJSON, formatTime(binding.UpdatedAt),
		)
		if err != nil {
			return err
		}
		// Explicitly replacing a task binding also withdraws its previous
		// automatic target. The displayed history remains available manually.
		_, err = conn.ExecContext(ctx, `UPDATE agent_tabs SET recovery_pty_id='',recovery_task_id=''
			WHERE recovery_task_id=? AND (pty_session_id!=? OR external_session_id!=? OR resume_argv_json!=?)`,
			binding.TaskID, binding.PTYSessionID, binding.ExternalSessionID, argvJSON)
		if err != nil {
			return err
		}
		return syncTaskBindingTab(ctx, conn, "", binding, argvJSON)
	})
	if err != nil {
		return protocol.SessionBinding{}, err
	}
	return binding, nil
}

// GetTaskSessionBinding returns the session binding for a task, or nil when
// none is recorded.
func (s *Store) GetTaskSessionBinding(ctx context.Context, taskID string) (*protocol.SessionBinding, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	var (
		b          protocol.SessionBinding
		argvJSON   string
		updatedRaw string
	)
	err := s.db.QueryRowContext(ctx, "SELECT "+taskSessionBindingColumns+" FROM task_session_bindings WHERE task_id = ?", taskID).Scan(
		&b.TaskID, &b.PTYSessionID, &b.Provider, &b.ExternalSessionID,
		&b.Cwd, &argvJSON, &updatedRaw,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if b.ResumeArgv, err = unmarshalStringSlice(argvJSON); err != nil {
		return nil, err
	}
	if b.UpdatedAt, err = parseTime(updatedRaw); err != nil {
		return nil, err
	}
	return &b, nil
}

// ListTaskSessionBindings returns all persisted task-to-agent-session bindings,
// ordered from most recently updated to oldest.
func (s *Store) ListTaskSessionBindings(ctx context.Context) ([]protocol.SessionBinding, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+taskSessionBindingColumns+" FROM task_session_bindings ORDER BY updated_at DESC, task_id DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.SessionBinding
	for rows.Next() {
		var (
			b          protocol.SessionBinding
			argvJSON   string
			updatedRaw string
		)
		if err := rows.Scan(&b.TaskID, &b.PTYSessionID, &b.Provider, &b.ExternalSessionID, &b.Cwd, &argvJSON, &updatedRaw); err != nil {
			return nil, err
		}
		if b.ResumeArgv, err = unmarshalStringSlice(argvJSON); err != nil {
			return nil, err
		}
		if b.UpdatedAt, err = parseTime(updatedRaw); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// FindTaskIDBySession returns the most recent task ID linked to an external
// foreground agent session, or empty string if none is recorded.
func (s *Store) FindTaskIDBySession(ctx context.Context, provider, externalSessionID string) (string, error) {
	externalSessionID = strings.TrimSpace(externalSessionID)
	if externalSessionID == "" {
		return "", nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	return findTaskIDBySession(ctx, conn, provider, externalSessionID)
}

func findTaskIDBySession(ctx context.Context, conn sessionBindingReader, provider, externalSessionID string) (string, error) {
	externalSessionID = strings.TrimSpace(externalSessionID)
	if externalSessionID == "" {
		return "", nil
	}
	wantProv := canonicalSessionProvider(provider)
	rows, err := conn.QueryContext(ctx,
		`SELECT b.task_id, b.provider FROM task_session_bindings AS b
		JOIN tasks AS t ON t.id = b.task_id
		WHERE b.external_session_id = ?
		ORDER BY b.updated_at DESC, b.task_id DESC`,
		externalSessionID,
	)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var taskID, rowProv string
		if err := rows.Scan(&taskID, &rowProv); err != nil {
			return "", err
		}
		if wantProv == "" || wantProv == "shell" || canonicalSessionProvider(rowProv) == wantProv {
			return taskID, nil
		}
	}
	return "", rows.Err()
}

// DeleteTaskSessionBinding removes any stored session binding for a task.
// Deleting when no binding exists is a no-op as long as the task exists.
func (s *Store) DeleteTaskSessionBinding(ctx context.Context, taskID string) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		if err := requireTaskExists(ctx, conn, taskID); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `UPDATE agent_tabs SET recovery_pty_id='',recovery_task_id=''
			WHERE recovery_task_id=? OR ((active_task_id IS NULL OR active_task_id=?) AND EXISTS(
				SELECT 1 FROM task_session_bindings AS b WHERE b.task_id=? AND b.pty_session_id=agent_tabs.pty_session_id
				AND b.pty_session_id!='' AND b.external_session_id=agent_tabs.external_session_id))`, taskID, taskID, taskID)
		if err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, "DELETE FROM task_session_bindings WHERE task_id = ?", taskID)
		return err
	})
}

func requireTaskExists(ctx context.Context, conn *sql.Conn, taskID string) error {
	var exists int
	err := conn.QueryRowContext(ctx, "SELECT 1 FROM tasks WHERE id = ?", taskID).Scan(&exists)
	return mapNotFound(err, "task", taskID)
}

// UpgradeImportedAGYSession atomically upgrades an agent tab and/or managed
// AGY task session binding when a live PTY imports/forks a foreign conversation
// into a local CLI conversation ID. It preserves active_task_id and refuses to
// overwrite manual (managed = 0) or unrelated bindings.
func (s *Store) UpgradeImportedAGYSession(ctx context.Context, taskID, tabID, ptyID, fromID, toID, cwd string, resumeArgv []string) (*protocol.AgentTab, bool, error) {
	taskID = strings.TrimSpace(taskID)
	tabID = strings.TrimSpace(tabID)
	ptyID = strings.TrimSpace(ptyID)
	fromID = strings.TrimSpace(fromID)
	toID = strings.TrimSpace(toID)
	cwd = strings.TrimSpace(cwd)
	if cwd != "" {
		cwd = filepath.Clean(cwd)
	}
	if ptyID == "" || fromID == "" || toID == "" || fromID == toID || protocol.NativeResumeID(resumeArgv) != toID {
		return nil, false, nil
	}
	argvJSON := encodeStringSlice(resumeArgv)
	now := formatTime(time.Now().UTC())

	var updatedTab *protocol.AgentTab
	var updatedTask bool
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		if tabID != "" {
			res, err := conn.ExecContext(ctx, `
UPDATE agent_tabs
SET provider = ?, external_session_id = ?, resume_argv_json = ?,
	recovery_pty_id = ?, recovery_task_id = COALESCE(NULLIF(active_task_id, ''), ?),
	active_task_id = COALESCE(active_task_id, (SELECT task_id FROM task_session_bindings
		WHERE task_id=? AND lower(provider) IN ('agy', 'antigravity') AND external_session_id=?)),
	updated_at = ?
WHERE id = ? AND pty_session_id = ?
  AND (external_session_id = '' OR external_session_id = ? OR (external_session_id = ? AND active_task_id IS NULL
	AND EXISTS (SELECT 1 FROM task_session_bindings WHERE task_id=? AND lower(provider) IN ('agy', 'antigravity') AND external_session_id=?)))`,
				protocol.AgentAntigravity, toID, argvJSON, ptyID, taskID, taskID, fromID, now, tabID, ptyID, fromID, toID, taskID, fromID,
			)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n > 0 {
				tab, err := scanExisting(conn.QueryRowContext(ctx, agentTabByID, tabID), scanAgentTab, "agent_tab", tabID)
				if err != nil {
					return err
				}
				updatedTab = &tab
				if tab.ActiveTaskID != "" {
					if _, err := conn.ExecContext(ctx, `UPDATE pty_sessions SET task_id=? WHERE id=? AND status='running'`, tab.ActiveTaskID, ptyID); err != nil {
						return err
					}
				}
			}
		}

		effectiveTaskID := taskID
		if effectiveTaskID == "" && updatedTab != nil {
			effectiveTaskID = updatedTab.ActiveTaskID
		}
		if effectiveTaskID != "" {
			res, err := conn.ExecContext(ctx, `
UPDATE task_session_bindings
SET pty_session_id = ?, provider = ?, external_session_id = ?,
	cwd = CASE WHEN ? != '' THEN ? ELSE cwd END,
	resume_argv_json = ?, updated_at = ?
WHERE task_id = ? AND managed = 1
  AND lower(provider) IN ('agy', 'antigravity')
  AND external_session_id = ?`,
				ptyID, protocol.AgentAntigravity, toID, cwd, cwd, argvJSON, now, effectiveTaskID, fromID,
			)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n > 0 {
				updatedTask = true
			}
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return updatedTab, updatedTask, nil
}
