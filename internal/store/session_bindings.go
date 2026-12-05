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

// RecordManagedBinding initializes a recovery binding, or replaces a previous
// automatic binding when the reporting PTY owns this task. Explicit bindings
// and bindings created before automatic tracking stay under user control.
func (s *Store) RecordManagedBinding(ctx context.Context, binding protocol.SessionBinding) (bool, error) {
	argv := encodeStringSlice(binding.ResumeArgv)
	owner := "pty:" + binding.PTYSessionID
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
