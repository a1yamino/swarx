package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

// RecordManagedBinding initializes a recovery binding, or replaces a previous
// automatic binding when the reporting PTY owns this task. Explicit bindings
// and bindings created before automatic tracking stay under user control.
func (s *Store) RecordManagedBinding(ctx context.Context, binding protocol.SessionBinding) (bool, error) {
	argv, err := marshalStringSlice(binding.ResumeArgv)
	if err != nil {
		return false, err
	}
	owner := "pty:" + binding.PTYSessionID
	var changed int64
	err = s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
INSERT INTO task_session_bindings (
	task_id, pty_session_id, provider, external_session_id, cwd, resume_argv_json, updated_at, managed
)
SELECT id, ?, ?, ?, ?, ?, ?, 1 FROM tasks
WHERE id = ? AND lead_owner IN ('', ?)
ON CONFLICT(task_id) DO UPDATE SET
	pty_session_id = excluded.pty_session_id,
	provider = excluded.provider,
	external_session_id = excluded.external_session_id,
	cwd = excluded.cwd,
	resume_argv_json = excluded.resume_argv_json,
	updated_at = excluded.updated_at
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
