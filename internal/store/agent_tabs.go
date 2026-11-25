package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

const agentTabSelectCols = `id, workspace_id, title, provider, cwd, pty_session_id, external_session_id, resume_argv_json, active_task_id, pinned, archived, created_at, updated_at`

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
	external_session_id, resume_argv_json, active_task_id, pinned, archived, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			tab.ID, tab.WorkspaceID, tab.Title, tab.Provider, tab.Cwd, tab.PTYSessionID,
			tab.ExternalSessionID, argvJSON, activeTaskID, boolToInt(tab.Pinned), boolToInt(tab.Archived),
			formatTime(tab.CreatedAt), formatTime(tab.UpdatedAt),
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
	row := s.db.QueryRowContext(ctx, `SELECT `+agentTabSelectCols+` FROM agent_tabs WHERE id = ?`, id)
	tab, err := scanAgentTab(row)
	if err != nil {
		return protocol.AgentTab{}, mapNotFound(err, "agent_tab", id)
	}
	return tab, nil
}

func (s *Store) GetAgentTabByPTYSession(ctx context.Context, ptySessionID string) (protocol.AgentTab, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+agentTabSelectCols+` FROM agent_tabs WHERE pty_session_id = ? ORDER BY updated_at DESC LIMIT 1`, ptySessionID)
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
		conds = append(conds, "workspace_id = ?")
		args = append(args, strings.TrimSpace(workspaceID))
	}
	if !includeArchived {
		conds = append(conds, "archived = 0")
	}
	q := `SELECT ` + agentTabSelectCols + ` FROM agent_tabs`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY pinned DESC, updated_at DESC, created_at DESC"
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
			sets = append(sets, "pty_session_id = ?")
			args = append(args, strings.TrimSpace(*req.PTYSessionID))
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

func (s *Store) BindAgentTabTask(ctx context.Context, tabID, taskID string) (protocol.AgentTab, error) {
	tid := strings.TrimSpace(taskID)
	return s.UpdateAgentTab(ctx, tabID, protocol.UpdateAgentTabRequest{ActiveTaskID: &tid})
}

func (s *Store) UpdateAgentTabSession(ctx context.Context, tabID string, req protocol.BindTabSessionRequest) (protocol.AgentTab, bool, error) {
	unbound := false
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var (
			existingExt    string
			existingTaskID sql.NullString
			existingProv   string
			existingPTY    string
			existingCwd    string
			existingArgv   string
		)
		err := conn.QueryRowContext(
			ctx,
			`SELECT external_session_id, active_task_id, provider, pty_session_id, cwd, resume_argv_json FROM agent_tabs WHERE id = ?`,
			tabID,
		).Scan(&existingExt, &existingTaskID, &existingProv, &existingPTY, &existingCwd, &existingArgv)
		if err != nil {
			return mapNotFound(err, "agent_tab", tabID)
		}

		nextProv := strings.TrimSpace(req.Provider)
		if nextProv == "" {
			nextProv = existingProv
		}
		nextPTY := strings.TrimSpace(req.PTYSessionID)
		if nextPTY == "" {
			nextPTY = existingPTY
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
			nextArgvJSON, err = marshalStringSlice(req.ResumeArgv)
			if err != nil {
				return err
			}
		}

		nextTaskID := existingTaskID
		if existingExt != "" && strings.TrimSpace(req.ExternalSessionID) != "" && existingExt != strings.TrimSpace(req.ExternalSessionID) && existingTaskID.Valid && existingTaskID.String != "" {
			nextTaskID = sql.NullString{}
			unbound = true
		}

		_, err = conn.ExecContext(ctx, `
UPDATE agent_tabs SET
	provider = ?, pty_session_id = ?, external_session_id = ?, cwd = ?,
	resume_argv_json = ?, active_task_id = ?, updated_at = ?
WHERE id = ?`,
			nextProv, nextPTY, nextExt, nextCwd, nextArgvJSON, nextTaskID, formatTime(time.Now().UTC()), tabID,
		)
		return err
	})
	if err != nil {
		return protocol.AgentTab{}, false, err
	}
	tab, err := s.GetAgentTab(ctx, tabID)
	return tab, unbound, err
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
	var pinned, archived int
	if err := sc.Scan(
		&tab.ID, &tab.WorkspaceID, &tab.Title, &tab.Provider, &tab.Cwd,
		&tab.PTYSessionID, &tab.ExternalSessionID, &argvRaw, &activeTask,
		&pinned, &archived, &createdRaw, &updatedRaw,
	); err != nil {
		return protocol.AgentTab{}, err
	}
	if activeTask.Valid {
		tab.ActiveTaskID = activeTask.String
	}
	tab.Pinned = pinned != 0
	tab.Archived = archived != 0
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
