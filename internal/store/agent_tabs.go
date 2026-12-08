package store

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

const agentTabSelect = `
SELECT tab.id, tab.workspace_id, COALESCE(NULLIF(tab.custom_title, ''), tab.title), tab.provider, tab.cwd, tab.pty_session_id,
	tab.external_session_id, tab.resume_argv_json, tab.active_task_id, tab.pinned, tab.archived,
	tab.recovery_pty_id, COALESCE(pty.status, ''), pty.exit_code, tab.created_at, tab.updated_at, tab.custom_title,
	CASE WHEN tab.custom_title != '' THEN tab.title ELSE '' END
FROM agent_tabs AS tab LEFT JOIN pty_sessions AS pty ON pty.id = tab.pty_session_id`

const agentTabByID = agentTabSelect + " WHERE tab.id = ?"
const latestAgentTabOrder = " ORDER BY tab.updated_at DESC, tab.id LIMIT 1"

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
	tab.CustomTitle = strings.TrimSpace(tab.CustomTitle)
	tab.Provider = strings.TrimSpace(tab.Provider)
	tab.Cwd = strings.TrimSpace(tab.Cwd)
	tab.ExternalSessionID = strings.TrimSpace(tab.ExternalSessionID)
	tab.ActiveTaskID = strings.TrimSpace(tab.ActiveTaskID)
	now := time.Now().UTC()
	if tab.CreatedAt.IsZero() {
		tab.CreatedAt = now
	}
	if tab.UpdatedAt.IsZero() {
		tab.UpdatedAt = tab.CreatedAt
	}
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		if tab.ActiveTaskID == "" && tab.ExternalSessionID != "" {
			if foundTaskID, err := findTaskIDBySession(ctx, conn, tab.Provider, tab.ExternalSessionID); err == nil && foundTaskID != "" {
				tab.ActiveTaskID = foundTaskID
			}
		}
		_, err := conn.ExecContext(ctx, `
INSERT INTO agent_tabs(
	id, workspace_id, title, provider, cwd, pty_session_id,
	external_session_id, resume_argv_json, active_task_id, pinned, archived, created_at, updated_at, custom_title
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			tab.ID, tab.WorkspaceID, tab.Title, tab.Provider, tab.Cwd, tab.PTYSessionID,
			tab.ExternalSessionID, encodeStringSlice(tab.ResumeArgv), nullIfEmpty(tab.ActiveTaskID),
			tab.Pinned, tab.Archived, formatTime(tab.CreatedAt), formatTime(tab.UpdatedAt), tab.CustomTitle)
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
	row := s.db.QueryRowContext(ctx, agentTabByID, id)
	return scanExisting(row, scanAgentTab, "agent_tab", id)
}

func (s *Store) GetAgentTabByPTYSession(ctx context.Context, ptySessionID string) (protocol.AgentTab, error) {
	row := s.db.QueryRowContext(ctx, agentTabSelect+" WHERE tab.pty_session_id = ?"+latestAgentTabOrder, ptySessionID)
	return scanExisting(row, scanAgentTab, "agent_tab", ptySessionID)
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
	return queryRows(ctx, s.db, scanAgentTab, q, args...)
}

func (s *Store) UpdateAgentTab(ctx context.Context, id string, req protocol.UpdateAgentTabRequest) (protocol.AgentTab, error) {
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		sets := []string{"updated_at = ?"}
		args := []any{formatTime(time.Now().UTC())}
		if req.CustomTitle != nil {
			sets = append(sets, "custom_title = ?")
			args = append(args, strings.TrimSpace(*req.CustomTitle))
		} else if req.Title != nil {
			trimmed := strings.TrimSpace(*req.Title)
			if trimmed == "" {
				return protocol.NewError(protocol.ErrInvalidArgument, "tab title must not be empty")
			}
			sets = append(sets, "custom_title = ?")
			args = append(args, trimmed)
		}
		if req.PTYSessionID != nil {
			id := strings.TrimSpace(*req.PTYSessionID)
			sets = append(sets, "pty_session_id = ?", "recovery_pty_id = CASE WHEN pty_session_id = ? THEN recovery_pty_id ELSE '' END", "recovery_task_id = CASE WHEN pty_session_id = ? THEN recovery_task_id ELSE '' END")
			args = append(args, id, id, id)
		}
		if req.ActiveTaskID != nil {
			sets = append(sets, "active_task_id = ?")
			args = append(args, nullIfEmpty(strings.TrimSpace(*req.ActiveTaskID)))
		}
		if req.Pinned != nil {
			sets = append(sets, "pinned = ?")
			args = append(args, *req.Pinned)
		}
		if req.Archived != nil {
			sets = append(sets, "archived = ?")
			args = append(args, *req.Archived)
		}
		args = append(args, id)
		return execExisting(ctx, conn, "agent_tab", id, "UPDATE agent_tabs SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...)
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
		row := conn.QueryRowContext(ctx, agentTabByID, tabID)
		tab, err := scanExisting(row, scanAgentTab, "agent_tab", tabID)
		if err != nil {
			return err
		}
		if meta.ID == tab.PTYSessionID {
			return nil
		}
		var proof string
		argv := meta.NativeResumeArgv
		resumeID := protocol.NativeResumeID(argv)
		if resumeID != "" && resumeID == tab.ExternalSessionID && slices.Equal(tab.ResumeArgv, argv) {
			proof = meta.ID
		}
		activeTask := tab.ActiveTaskID
		if activeTask == "" && resumeID != "" {
			if foundTaskID, err := findTaskIDBySession(ctx, conn, tab.Provider, resumeID); err == nil && foundTaskID != "" {
				activeTask = foundTaskID
			}
		}
		_, err = conn.ExecContext(ctx, `UPDATE agent_tabs SET pty_session_id=?, active_task_id=?, recovery_pty_id=?, recovery_task_id='',updated_at=? WHERE id=?`,
			meta.ID, nullIfEmpty(activeTask), proof, formatTime(time.Now().UTC()), tabID)
		return err
	})
	if err != nil {
		return protocol.AgentTab{}, err
	}
	return s.GetAgentTab(ctx, tabID)
}

// SetTabPTY installs a cold replacement while the observed instance is still
// lost and selected by the tab. Task ownership stays with the original instance.
func (s *Store) SetTabPTY(ctx context.Context, tabID, expectedOldID, newID string) error {
	if expectedOldID == "" || newID == "" || expectedOldID == newID {
		return protocol.NewError(protocol.ErrInvalidArgument, "cold recovery needs distinct old and new PTY ids")
	}
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
UPDATE agent_tabs SET pty_session_id = ?,
	recovery_pty_id = CASE WHEN recovery_pty_id = pty_session_id THEN ? ELSE '' END, updated_at = ?
WHERE id = ? AND pty_session_id = ?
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
		if req.PTYSessionID != "" && canonicalSessionProvider(nextProv) == protocol.AgentAntigravity {
			var reported bool
			if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pty_sessions WHERE id=? AND agy_context_revision>0)`, nextPTY).Scan(&reported); err != nil {
				return err
			}
			if reported {
				return protocol.NewError(protocol.ErrConflict, "AGY session updates require a live active conversation report")
			}
		}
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
			nextArgvJSON = encodeStringSlice(req.ResumeArgv)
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
		if nextExt != "" {
			keepExisting := false
			if existingTaskID.Valid && existingTaskID.String != "" {
				if matched, err := taskMatchesSession(ctx, conn, existingTaskID.String, nextProv, nextExt); err == nil && matched {
					keepExisting = true
				}
			}
			if !keepExisting {
				if foundTaskID, err := findTaskIDBySession(ctx, conn, nextProv, nextExt); err == nil && foundTaskID != "" {
					if !existingTaskID.Valid || existingTaskID.String != foundTaskID {
						nextTaskID = sql.NullString{String: foundTaskID, Valid: true}
						unbound = true
					}
				} else if sameInstance && existingExt != "" && changedID && existingTaskID.Valid {
					nextTaskID = sql.NullString{}
					unbound = true
				}
			}
		} else if sameInstance && existingExt != "" && changedID && existingTaskID.Valid {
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
func syncTaskBindingTab(ctx context.Context, conn *sql.Conn, tabID string, b protocol.SessionBinding, argv string) error {
	if b.PTYSessionID == "" || b.ExternalSessionID == "" || len(b.ResumeArgv) == 0 {
		return nil
	}
	_, err := conn.ExecContext(ctx, `UPDATE agent_tabs SET external_session_id=?, resume_argv_json=?,
		provider=?, cwd=CASE WHEN ?='' THEN cwd ELSE ? END, recovery_pty_id=pty_session_id, recovery_task_id=?, updated_at=?
		WHERE (?='' OR id=?) AND pty_session_id=? AND (active_task_id IS NULL OR active_task_id=?)
		AND (external_session_id='' OR external_session_id=? OR recovery_pty_id='')
		AND EXISTS (SELECT 1 FROM pty_sessions WHERE id=agent_tabs.pty_session_id AND status='running' AND task_id=?
			AND (agy_context_revision=0 OR agent_tabs.external_session_id=?))
		AND EXISTS (SELECT 1 FROM task_session_bindings WHERE task_id=? AND pty_session_id=?
			AND external_session_id=? AND provider=? AND resume_argv_json=?)`,
		b.ExternalSessionID, argv, b.Provider, b.Cwd, b.Cwd, b.TaskID, formatTime(time.Now().UTC()), tabID, tabID, b.PTYSessionID, b.TaskID,
		b.ExternalSessionID, b.TaskID, b.ExternalSessionID, b.TaskID, b.PTYSessionID, b.ExternalSessionID, b.Provider, argv)
	return err
}

func (s *Store) SyncManagedTab(ctx context.Context, tabID string, b protocol.SessionBinding) (protocol.AgentTab, error) {
	argv := encodeStringSlice(b.ResumeArgv)
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		return syncTaskBindingTab(ctx, conn, tabID, b, argv)
	})
	if err != nil {
		return protocol.AgentTab{}, err
	}
	if tabID == "" {
		return s.GetAgentTabByPTYSession(ctx, b.PTYSessionID)
	}
	return s.GetAgentTab(ctx, tabID)
}

func (s *Store) DeleteAgentTab(ctx context.Context, id string) error {
	return s.execExistingWrite(ctx, "agent_tab", id, "DELETE FROM agent_tabs WHERE id = ?", id)
}

func scanAgentTab(sc scanner) (protocol.AgentTab, error) {
	var tab protocol.AgentTab
	var argvRaw, createdRaw, updatedRaw string
	var activeTask sql.NullString
	if err := sc.Scan(
		&tab.ID, &tab.WorkspaceID, &tab.Title, &tab.Provider, &tab.Cwd,
		&tab.PTYSessionID, &tab.ExternalSessionID, &argvRaw, &activeTask,
		&tab.Pinned, &tab.Archived, &tab.RecoveryPTYID, &tab.TerminalStatus, &tab.ExitCode, &createdRaw, &updatedRaw, &tab.CustomTitle, &tab.BaseTitle,
	); err != nil {
		return protocol.AgentTab{}, err
	}
	tab.ActiveTaskID = activeTask.String
	tab.KeepAfterLoss = true
	tab.ResumeArgv, _ = unmarshalStringSlice(argvRaw)
	var err error
	if tab.CreatedAt, err = parseTime(createdRaw); err != nil {
		return protocol.AgentTab{}, err
	}
	if tab.UpdatedAt, err = parseTime(updatedRaw); err != nil {
		return protocol.AgentTab{}, err
	}
	return tab, nil
}
