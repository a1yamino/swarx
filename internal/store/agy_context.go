package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

func (s *Store) HasAGYActivityContext(ctx context.Context, ptyID string) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pty_sessions WHERE id=? AND agy_context_revision>0)`, ptyID).Scan(&found)
	return found, err
}

// ApplyAGYActivityContext changes the current tab and PTY association while
// preserving bindings for inactive conversations.
func (s *Store) ApplyAGYActivityContext(ctx context.Context, meta protocol.PTYSession) (protocol.AgentTab, string, bool, error) {
	ev := meta.Activity.AGYContext
	var tab protocol.AgentTab
	var taskID sql.NullString
	var revision uint64
	var priorPID int
	const terminalContext = `SELECT agy_context_revision, agy_context_pid, task_id FROM pty_sessions WHERE id=? AND status='running'`
	if err := s.db.QueryRowContext(ctx, terminalContext, meta.ID).Scan(&revision, &priorPID, &taskID); err != nil {
		return tab, "", false, mapNotFound(err, "pty_session", meta.ID)
	}
	if ev.Revision < revision {
		return tab, taskID.String, false, nil
	}
	if ev.Revision == revision {
		selected, err := resolveAGYContextTask(ctx, s.db, taskID.String, ev.ConversationID)
		if err != nil || selected == taskID.String {
			return tab, taskID.String, false, err
		}
	}

	var createdBinding bool
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		if err := conn.QueryRowContext(ctx, terminalContext, meta.ID).Scan(&revision, &priorPID, &taskID); err != nil {
			return mapNotFound(err, "pty_session", meta.ID)
		}
		if ev.Revision < revision {
			return nil
		}
		var row *sql.Row
		if meta.TabID == "" {
			row = conn.QueryRowContext(ctx, agentTabSelect+" WHERE tab.pty_session_id=?"+latestAgentTabOrder, meta.ID)
		} else {
			row = conn.QueryRowContext(ctx, agentTabByID+" AND tab.pty_session_id=?", meta.TabID, meta.ID)
		}
		current, err := scanAgentTab(row)
		if err == sql.ErrNoRows && meta.TabID == "" {
			current = protocol.AgentTab{Cwd: meta.Cwd, ActiveTaskID: taskID.String}
		} else if err != nil {
			return mapNotFound(err, "agent_tab", meta.TabID)
		}

		id := ev.ConversationID
		if ev.Revision == revision {
			selected, err := resolveAGYContextTask(ctx, conn, taskID.String, id)
			if err != nil || selected == taskID.String {
				return err
			}
			// A manual bind or clear changes task selection without changing
			// live identity. In particular it does not restore recovery proof.
			taskID = sql.NullString{String: selected, Valid: selected != ""}
			_, err = conn.ExecContext(ctx, `UPDATE pty_sessions SET task_id=? WHERE id=?`, taskID, meta.ID)
			if err != nil || current.ID == "" {
				return err
			}
			_, err = conn.ExecContext(ctx, `UPDATE agent_tabs SET active_task_id=?, updated_at=? WHERE id=?`,
				taskID, formatTime(time.Now().UTC()), current.ID)
			if err != nil {
				return err
			}
			tab, err = scanAgentTab(conn.QueryRowContext(ctx, agentTabByID, current.ID))
			return err
		}
		resuming := protocol.NativeResumeID(meta.NativeResumeArgv)
		awaitingImport := meta.Recovery != nil && meta.Recovery.State == "awaiting_import"
		// A blank frame can precede history on launch. Keep its cold recovery
		// target eligible while the live chat reports no conversation.
		if id == "" && (awaitingImport || (revision == 0 && resuming != "" && resuming == current.ExternalSessionID)) {
			taskID = sql.NullString{}
			_, err := conn.ExecContext(ctx, `UPDATE pty_sessions SET agy_context_revision=?, agy_context_pid=?, task_id=NULL WHERE id=?`, ev.Revision, ev.PID, meta.ID)
			return err
		}

		var argv []string
		var recoveryPTY, recoveryTask, nextTaskID string
		now := formatTime(time.Now().UTC())
		if id != "" {
			argv = agyContextResumeArgv(*ev)
			recoveryPTY = meta.ID
			nextTaskID, err = resolveAGYContextTask(ctx, conn, current.ActiveTaskID, id)
			if err != nil {
				return err
			}
			if nextTaskID == "" && current.ActiveTaskID != "" && current.ExternalSessionID == "" && (priorPID == 0 || priorPID == ev.PID) {
				// An unnamed chat's task can adopt its first ID if it has
				// never been bound to a different conversation.
				res, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO task_session_bindings(`+taskSessionBindingColumns+`, managed)
SELECT id, ?, ?, ?, ?, ?, ?, 1 FROM tasks WHERE id=? AND lead_owner IN ('', ?)`,
					meta.ID, protocol.AgentAntigravity, id, current.Cwd, encodeStringSlice(argv), now, current.ActiveTaskID, "pty:"+meta.ID)
				if err != nil {
					return err
				}
				n, err := res.RowsAffected()
				if err != nil {
					return err
				}
				if n > 0 {
					nextTaskID, createdBinding = current.ActiveTaskID, true
				}
			}
			recoveryTask = nextTaskID
		} else if current.ActiveTaskID != "" && current.ExternalSessionID == "" && (priorPID == 0 || priorPID == ev.PID) {
			nextTaskID, err = resolveAGYContextTask(ctx, conn, current.ActiveTaskID, id)
			if err != nil {
				return err
			}
		}

		taskID = sql.NullString{String: nextTaskID, Valid: nextTaskID != ""}
		_, err = conn.ExecContext(ctx, `UPDATE pty_sessions SET agy_context_revision=?, agy_context_pid=?, task_id=? WHERE id=?`,
			ev.Revision, ev.PID, taskID, meta.ID)
		if err != nil || current.ID == "" {
			return err
		}
		_, err = conn.ExecContext(ctx, `UPDATE agent_tabs SET provider=?, external_session_id=?, resume_argv_json=?,
active_task_id=?, recovery_pty_id=?, recovery_task_id=?, updated_at=? WHERE id=?`,
			protocol.AgentAntigravity, id, encodeStringSlice(argv), taskID, recoveryPTY, recoveryTask, now, current.ID)
		if err != nil {
			return err
		}
		tab, err = scanAgentTab(conn.QueryRowContext(ctx, agentTabByID, current.ID))
		return err
	})
	return tab, taskID.String, createdBinding, err
}

func resolveAGYContextTask(ctx context.Context, db sessionBindingReader, currentTaskID, conversationID string) (string, error) {
	if conversationID == "" {
		if currentTaskID == "" {
			return "", nil
		}
		var bound bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_session_bindings WHERE task_id=?)`, currentTaskID).Scan(&bound)
		if err != nil || bound {
			return "", err
		}
		return currentTaskID, nil
	}
	matches, err := taskMatchesSession(ctx, db, currentTaskID, protocol.AgentAntigravity, conversationID)
	if err != nil || matches {
		return currentTaskID, err
	}
	return findTaskIDBySession(ctx, db, protocol.AgentAntigravity, conversationID)
}

func agyContextResumeArgv(ev protocol.AGYActivityContext) []string {
	if ev.ConversationID == "" {
		return nil
	}
	argv := []string{"agy", "--conversation", ev.ConversationID}
	if ev.SkipPermissions {
		argv = append(argv, "--dangerously-skip-permissions")
	}
	return argv
}

// BindAGYContextTask attaches a newly created task to the context that was
// checked by the create route. Its native binding should survive tab switches.
func (s *Store) BindAGYContextTask(ctx context.Context, meta protocol.PTYSession, taskID string) (protocol.AgentTab, error) {
	ev := meta.Activity.AGYContext
	argv := encodeStringSlice(agyContextResumeArgv(*ev))
	var tab protocol.AgentTab
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		err := execExisting(ctx, conn, "pty_session", meta.ID, `UPDATE pty_sessions SET task_id=?
WHERE id=? AND status='running' AND agy_context_revision=?`, taskID, meta.ID, ev.Revision)
		if err != nil {
			return err
		}
		now := formatTime(time.Now().UTC())
		var recoveryPTY, recoveryTask string
		if ev.ConversationID != "" {
			_, err = conn.ExecContext(ctx, `INSERT OR IGNORE INTO task_session_bindings(`+taskSessionBindingColumns+`, managed)
VALUES (?, ?, ?, ?, ?, ?, ?, 1)`,
				taskID, meta.ID, protocol.AgentAntigravity, ev.ConversationID, meta.Cwd, argv, now)
			if err != nil {
				return err
			}
			recoveryPTY, recoveryTask = meta.ID, taskID
		}
		tabID := meta.TabID
		if tabID == "" {
			err := conn.QueryRowContext(ctx, `SELECT tab.id FROM agent_tabs AS tab WHERE tab.pty_session_id=?`+latestAgentTabOrder, meta.ID).Scan(&tabID)
			if err == sql.ErrNoRows {
				return nil
			}
			if err != nil {
				return err
			}
		}
		err = execExisting(ctx, conn, "agent_tab", tabID, `UPDATE agent_tabs SET provider=?, external_session_id=?, resume_argv_json=?,
active_task_id=?, recovery_pty_id=?, recovery_task_id=?, updated_at=? WHERE id=? AND pty_session_id=?`,
			protocol.AgentAntigravity, ev.ConversationID, argv, taskID, recoveryPTY, recoveryTask, now, tabID, meta.ID)
		if err != nil {
			return err
		}
		tab, err = scanAgentTab(conn.QueryRowContext(ctx, agentTabByID, tabID))
		return err
	})
	return tab, err
}
