package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

const agentTabSelect = `
SELECT tab.id, tab.workspace_id, tab.title, tab.provider, tab.cwd, tab.pty_session_id,
	tab.external_session_id, tab.resume_argv_json, tab.active_task_id, tab.pinned, tab.archived,
	tab.keep_after_loss, tab.recovery_pty_id, COALESCE(pty.status, ''), pty.exit_code, tab.created_at, tab.updated_at
FROM agent_tabs AS tab LEFT JOIN pty_sessions AS pty ON pty.id = tab.pty_session_id`

func (s *Store) CreateAgentTab(ctx context.Context, tab protocol.AgentTab) (protocol.AgentTab, error) {
	if strings.TrimSpace(tab.WorkspaceID) == "" {
		return protocol.AgentTab{}, protocol.NewError(protocol.ErrInvalidArgument, "tab workspace_id is required")
	}
	if tab.ID == "" {
		tab.ID = generateID("tab")
	}
	tab.Title = strings.TrimSpace(tab.Title)
	if tab.Title == "" {
		if strings.TrimSpace(tab.Provider) != "" {
			tab.Title = strings.TrimSpace(tab.Provider)
		} else {
			tab.Title = "终端会话"
		}
	}
	tab.Provider = strings.TrimSpace(tab.Provider)
	tab.Cwd = strings.TrimSpace(tab.Cwd)
	now := time.Now().UTC()
	if tab.CreatedAt.IsZero() {
		tab.CreatedAt = now
	}
	if tab.UpdatedAt.IsZero() {
		tab.UpdatedAt = tab.CreatedAt
	}
	argvJSON, err := marshalStringSlice(tab.ResumeArgv)
	if err != nil {
		return protocol.AgentTab{}, err
	}
	var activeTaskID sql.NullString
	if strings.TrimSpace(tab.ActiveTaskID) != "" {
		activeTaskID = sql.NullString{String: strings.TrimSpace(tab.ActiveTaskID), Valid: true}
	}

	err = s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
INSERT INTO agent_tabs(
	id, workspace_id, title, provider, cwd, pty_session_id,
	external_session_id, resume_argv_json, active_task_id, pinned, archived, keep_after_loss, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			tab.ID, tab.WorkspaceID, tab.Title, tab.Provider, tab.Cwd, tab.PTYSessionID,
			tab.ExternalSessionID, argvJSON, activeTaskID, boolToInt(tab.Pinned), boolToInt(tab.Archived),
			boolToInt(tab.KeepAfterLoss), formatTime(tab.CreatedAt), formatTime(tab.UpdatedAt),
		)
		return err
	})
	if err != nil {
		if isSQLiteConstraint(err) {
			return protocol.AgentTab{}, protocol.WrapError(protocol.ErrInvalidArgument, "create agent tab constraint failed", err)
		}
		return protocol.AgentTab{}, err
	}
	return s.GetAgentTab(ctx, tab.ID)
}

func (s *Store) GetAgentTab(ctx context.Context, id string) (protocol.AgentTab, error) {
	row := s.db.QueryRowContext(ctx, agentTabSelect+` WHERE tab.id = ?`, id)
	tab, err := scanAgentTab(row)
	if err != nil {
		return protocol.AgentTab{}, mapNotFound(err, "agent_tab", id)
	}
	return tab, nil
}

func (s *Store) GetAgentTabByPTYSession(ctx context.Context, ptySessionID string) (protocol.AgentTab, error) {
	row := s.db.QueryRowContext(ctx, agentTabSelect+` WHERE tab.pty_session_id = ? ORDER BY tab.updated_at DESC, tab.id LIMIT 1`, ptySessionID)
	tab, err := scanAgentTab(row)
	if err != nil {
		return protocol.AgentTab{}, mapNotFound(err, "agent_tab", ptySessionID)
	}
	return tab, nil
}

func (s *Store) ListAgentTabs(ctx context.Context, workspaceID string, includeArchived bool) ([]protocol.AgentTab, error) {
	var conds []string
	var args []any
	if strings.TrimSpace(workspaceID) != "" {
		conds = append(conds, "tab.workspace_id = ?")
		args = append(args, strings.TrimSpace(workspaceID))
	}
	if !includeArchived {
		conds = append(conds, "tab.archived = 0")
	}
	q := agentTabSelect
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY tab.pinned DESC, tab.updated_at DESC, tab.created_at DESC"
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []protocol.AgentTab
	for rows.Next() {
		tab, err := scanAgentTab(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, tab)
	}
	return out, rows.Err()
}

func (s *Store) UpdateAgentTab(ctx context.Context, id string, req protocol.UpdateAgentTabRequest) (protocol.AgentTab, error) {
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		sets := []string{"updated_at = ?"}
		args := []any{formatTime(time.Now().UTC())}
		if req.Title != nil {
			trimmed := strings.TrimSpace(*req.Title)
			if trimmed == "" {
				return protocol.NewError(protocol.ErrInvalidArgument, "tab title must not be empty")
			}
			sets = append(sets, "title = ?")
			args = append(args, trimmed)
		}
		if req.PTYSessionID != nil {
			id := strings.TrimSpace(*req.PTYSessionID)
			sets = append(sets, "pty_session_id = ?", "recovery_pty_id = CASE WHEN pty_session_id = ? THEN recovery_pty_id ELSE '' END", "recovery_task_id = CASE WHEN pty_session_id = ? THEN recovery_task_id ELSE '' END")
			args = append(args, id, id, id)
		}
		if req.ActiveTaskID != nil {
			tid := strings.TrimSpace(*req.ActiveTaskID)
			if tid == "" {
				sets = append(sets, "active_task_id = NULL")
			} else {
				sets = append(sets, "active_task_id = ?")
				args = append(args, tid)
			}
		}
		if req.Pinned != nil {
			sets = append(sets, "pinned = ?")
			args = append(args, boolToInt(*req.Pinned))
		}
		if req.Archived != nil {
			sets = append(sets, "archived = ?")
			args = append(args, boolToInt(*req.Archived))
		}
		if req.KeepAfterLoss != nil {
			sets = append(sets, "keep_after_loss = ?")
			args = append(args, boolToInt(*req.KeepAfterLoss))
		}
		args = append(args, id)
		res, err := conn.ExecContext(ctx, "UPDATE agent_tabs SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return protocol.Errorf(protocol.ErrNotFound, "agent_tab %q not found", id)
		}
		return nil
	})
	if err != nil {
		return protocol.AgentTab{}, err
	}
	return s.GetAgentTab(ctx, id)
}

// SetStartedTabPTY adopts a real launch. A picked history entry only becomes
// eligible for automatic recovery when the holder confirms it actually ran.
func (s *Store) SetStartedTabPTY(ctx context.Context, tabID string, meta protocol.PTYSession) (protocol.AgentTab, error) {
	if meta.ID == "" || meta.TabID != tabID {
		return protocol.AgentTab{}, protocol.NewError(protocol.ErrInvalidArgument, "PTY does not belong to this tab")
	}
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		tab, err := scanAgentTab(conn.QueryRowContext(ctx, agentTabSelect+" WHERE tab.id = ?", tabID))
		if err != nil {
			return mapNotFound(err, "agent_tab", tabID)
		}
		if meta.ID == tab.PTYSessionID {
			return nil
		}
		var proof string
		argv := meta.NativeResumeArgv
		if id := protocol.NativeResumeID(argv); id != "" && id == tab.ExternalSessionID && slices.Equal(tab.ResumeArgv, argv) {
			proof = meta.ID
		}
		_, err = conn.ExecContext(ctx, `UPDATE agent_tabs SET pty_session_id=?, recovery_pty_id=?, recovery_task_id='',updated_at=? WHERE id=?`, meta.ID, proof, formatTime(time.Now().UTC()), tabID)
		return err
	})
	if err != nil {
		return protocol.AgentTab{}, err
	}
	return s.GetAgentTab(ctx, tabID)
}

// SetTabPTY installs a cold replacement for the observed lost instance while
// the tab is still configured to recover. It does not change task ownership.
func (s *Store) SetTabPTY(ctx context.Context, tabID, expectedOldID, newID string) error {
	if expectedOldID == "" || newID == "" || expectedOldID == newID {
		return protocol.NewError(protocol.ErrInvalidArgument, "cold recovery needs distinct old and new PTY ids")
	}
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
UPDATE agent_tabs SET pty_session_id = ?,
	recovery_pty_id = CASE WHEN recovery_pty_id = pty_session_id THEN ? ELSE '' END, updated_at = ?
WHERE id = ? AND pty_session_id = ? AND keep_after_loss = 1
	AND EXISTS (
		SELECT 1 FROM pty_sessions AS previous
		JOIN pty_sessions AS replacement ON replacement.id = ? AND replacement.workspace_id = previous.workspace_id
		WHERE previous.id = agent_tabs.pty_session_id AND previous.status = ?
	)`, newID, newID, formatTime(time.Now().UTC()), tabID, expectedOldID, newID, protocol.PTYLost)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 1 {
			return err
		}
		var exists int
		if err := conn.QueryRowContext(ctx, "SELECT 1 FROM agent_tabs WHERE id = ?", tabID).Scan(&exists); err != nil {
			return mapNotFound(err, "agent_tab", tabID)
		}
		return protocol.Errorf(protocol.ErrConflict, "tab %q no longer matches the eligible cold recovery", tabID)
	})
}

func (s *Store) BindAgentTabTask(ctx context.Context, tabID, taskID string) (protocol.AgentTab, error) {
	tid := strings.TrimSpace(taskID)
	return s.UpdateAgentTab(ctx, tabID, protocol.UpdateAgentTabRequest{ActiveTaskID: &tid})
}

func (s *Store) UpdateAgentTabSession(ctx context.Context, tabID string, req protocol.BindTabSessionRequest) (protocol.AgentTab, bool, error) {
	unbound := false
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var (
			existingExt       string
			existingTaskID    sql.NullString
			existingProv      string
			existingPTY       string
			existingCwd       string
			existingArgv      string
			proof, sourceTask string
		)
		err := conn.QueryRowContext(
			ctx,
			`SELECT external_session_id, active_task_id, provider, pty_session_id, cwd, resume_argv_json, recovery_pty_id, recovery_task_id FROM agent_tabs WHERE id = ?`,
			tabID,
		).Scan(&existingExt, &existingTaskID, &existingProv, &existingPTY, &existingCwd, &existingArgv, &proof, &sourceTask)
		if err != nil {
			return mapNotFound(err, "agent_tab", tabID)
		}

		nextProv := strings.TrimSpace(req.Provider)
		if nextProv == "" {
			nextProv = existingProv
		}
		nextPTY := strings.TrimSpace(req.PTYSessionID)
		if nextPTY != "" && nextPTY != existingPTY {
			return protocol.NewError(protocol.ErrConflict, "session report is from another PTY instance")
		}
		nextPTY = existingPTY
		nextExt := strings.TrimSpace(req.ExternalSessionID)
		if nextExt == "" {
			nextExt = existingExt
		}
		nextCwd := strings.TrimSpace(req.Cwd)
		if nextCwd == "" {
			nextCwd = existingCwd
		}
		nextArgvJSON := existingArgv
		if len(req.ResumeArgv) > 0 {
			nextArgvJSON, err = marshalStringSlice(req.ResumeArgv)
			if err != nil {
				return err
			}
		}

		sameInstance := req.PTYSessionID == "" || (proof != "" && proof == existingPTY)
		changedID := nextExt != existingExt
		if changedID && len(req.ResumeArgv) == 0 {
			nextArgvJSON = "[]"
		}
		if changedID || nextArgvJSON != existingArgv || nextProv != existingProv {
			proof, sourceTask = "", ""
		}
		if req.PTYSessionID != "" && req.ExternalSessionID != "" && len(req.ResumeArgv) > 0 {
			// A late hook from an exited process cannot grant automatic recovery.
			var running bool
			if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pty_sessions WHERE id=? AND status='running')", nextPTY).Scan(&running); err != nil {
				return err
			}
			if !running {
				return protocol.NewError(protocol.ErrConflict, "session report requires a live PTY instance")
			}
			proof = nextPTY
			if err := conn.QueryRowContext(ctx, `SELECT COALESCE((SELECT task_id FROM task_session_bindings WHERE task_id=? AND pty_session_id=? AND external_session_id=?),?)`, existingTaskID, nextPTY, nextExt, sourceTask).Scan(&sourceTask); err != nil {
				return err
			}
		}

		nextTaskID := existingTaskID
		if sameInstance && existingExt != "" && changedID && existingTaskID.Valid {
			nextTaskID = sql.NullString{}
			unbound = true
		}

		_, err = conn.ExecContext(ctx, `
UPDATE agent_tabs SET
	provider = ?, pty_session_id = ?, external_session_id = ?, cwd = ?,
	resume_argv_json = ?, active_task_id = ?,recovery_pty_id=?,recovery_task_id=?, updated_at = ?
WHERE id = ?`,
			nextProv, nextPTY, nextExt, nextCwd, nextArgvJSON, nextTaskID, proof, sourceTask, formatTime(time.Now().UTC()), tabID,
		)
		return err
	})
	if err != nil {
		return protocol.AgentTab{}, false, err
	}
	tab, err := s.GetAgentTab(ctx, tabID)
	return tab, unbound, err
}

// syncTaskBindingTab applies only to the current instance that supplied this
// task binding. A late report never moves the tab's PTY pointer.
func syncTaskBindingTab(ctx context.Context, conn *sql.Conn, tabID string, b protocol.SessionBinding) error {
	if b.PTYSessionID == "" || b.ExternalSessionID == "" || len(b.ResumeArgv) == 0 {
		return nil
	}
	argv, err := marshalStringSlice(b.ResumeArgv)
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `UPDATE agent_tabs SET external_session_id=?, resume_argv_json=?,
		provider=?, cwd=CASE WHEN ?='' THEN cwd ELSE ? END, recovery_pty_id=pty_session_id, recovery_task_id=?, updated_at=?
		WHERE (?='' OR id=?) AND pty_session_id=? AND (active_task_id IS NULL OR active_task_id=?)
		AND (external_session_id='' OR external_session_id=? OR recovery_pty_id='')
		AND EXISTS (SELECT 1 FROM pty_sessions WHERE id=agent_tabs.pty_session_id AND status='running' AND task_id=?)
		AND EXISTS (SELECT 1 FROM task_session_bindings WHERE task_id=? AND pty_session_id=?
			AND external_session_id=? AND provider=? AND resume_argv_json=?)`,
		b.ExternalSessionID, argv, b.Provider, b.Cwd, b.Cwd, b.TaskID, formatTime(time.Now().UTC()), tabID, tabID, b.PTYSessionID, b.TaskID,
		b.ExternalSessionID, b.TaskID, b.TaskID, b.PTYSessionID, b.ExternalSessionID, b.Provider, argv)
	return err
}

func (s *Store) SyncManagedTab(ctx context.Context, tabID string, b protocol.SessionBinding) (protocol.AgentTab, error) {
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error { return syncTaskBindingTab(ctx, conn, tabID, b) })
	if err != nil {
		return protocol.AgentTab{}, err
	}
	if tabID == "" {
		return s.GetAgentTabByPTYSession(ctx, b.PTYSessionID)
	}
	return s.GetAgentTab(ctx, tabID)
}

func (s *Store) DeleteAgentTab(ctx context.Context, id string) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, "DELETE FROM agent_tabs WHERE id = ?", id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return protocol.Errorf(protocol.ErrNotFound, "agent_tab %q not found", id)
		}
		return nil
	})
}

func scanAgentTab(sc scanner) (protocol.AgentTab, error) {
	var tab protocol.AgentTab
	var argvRaw, createdRaw, updatedRaw string
	var activeTask sql.NullString
	var pinned, archived, keepAfterLoss int
	if err := sc.Scan(
		&tab.ID, &tab.WorkspaceID, &tab.Title, &tab.Provider, &tab.Cwd,
		&tab.PTYSessionID, &tab.ExternalSessionID, &argvRaw, &activeTask,
		&pinned, &archived, &keepAfterLoss, &tab.RecoveryPTYID, &tab.TerminalStatus, &tab.ExitCode, &createdRaw, &updatedRaw,
	); err != nil {
		return protocol.AgentTab{}, err
	}
	if activeTask.Valid {
		tab.ActiveTaskID = activeTask.String
	}
	tab.Pinned = pinned != 0
	tab.Archived = archived != 0
	tab.KeepAfterLoss = keepAfterLoss != 0
	if strings.TrimSpace(argvRaw) != "" {
		_ = json.Unmarshal([]byte(argvRaw), &tab.ResumeArgv)
	}
	var err error
	if tab.CreatedAt, err = parseTime(createdRaw); err != nil {
		return protocol.AgentTab{}, err
	}
	if tab.UpdatedAt, err = parseTime(updatedRaw); err != nil {
		return protocol.AgentTab{}, err
	}
	return tab, nil
}
