package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/a1yamino/swarx/internal/protocol"
)

// ListTasksAndWorkspaces reads the sidebar's projects and conversations from
// the same snapshot, including projects that have no remaining conversations.
func (s *Store) ListTasksAndWorkspaces(ctx context.Context) ([]protocol.Task, []protocol.Workspace, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	tasks, err := listTasks(ctx, tx, TaskFilter{})
	if err != nil {
		return nil, nil, err
	}
	if tasks == nil {
		tasks = []protocol.Task{}
	}
	workspaces, err := listWorkspaces(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return tasks, workspaces, nil
}

func listWorkspaces(ctx context.Context, db rowQuerier) ([]protocol.Workspace, error) {
	rows, err := db.QueryContext(ctx, "SELECT id, root_path, created_at FROM workspaces ORDER BY created_at DESC, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var workspaces []protocol.Workspace
	for rows.Next() {
		var ws protocol.Workspace
		var createdRaw string
		if err := rows.Scan(&ws.ID, &ws.RootPath, &createdRaw); err != nil {
			return nil, err
		}
		if ws.CreatedAt, err = parseTime(createdRaw); err != nil {
			return nil, err
		}
		workspaces = append(workspaces, ws)
	}
	return workspaces, rows.Err()
}

// SetTaskArchived changes only the display flag, keeping the task's activity
// time and lifecycle intact.
func (s *Store) SetTaskArchived(ctx context.Context, taskID string, archived bool) error {
	return s.execTaskUpdate(ctx, taskID, "UPDATE tasks SET archived = ? WHERE id = ?", archived, taskID)
}

// TaskDeletionState is read inside the same write transaction as the delete.
type TaskDeletionState struct {
	ID                string
	Title             string
	Status            protocol.TaskStatus
	Workers           []protocol.Worker
	Posts             []protocol.BoardPost
	PendingPermission bool
	WaitingMerge      bool
}

func (s *Store) DeleteTask(ctx context.Context, taskID string, check func(TaskDeletionState) error) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var task TaskDeletionState
		err := conn.QueryRowContext(ctx, "SELECT id, title, status FROM tasks WHERE id = ?", taskID).
			Scan(&task.ID, &task.Title, &task.Status)
		if errors.Is(err, sql.ErrNoRows) {
			return protocol.NewError(protocol.ErrNotFound, "对话已不存在，请刷新列表")
		}
		if err != nil {
			return err
		}
		if err := checkTaskDeletion(ctx, conn, task, check); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "DELETE FROM pty_sessions WHERE task_id = ?", taskID); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, "DELETE FROM tasks WHERE id = ?", taskID)
		return err
	})
}

// DeleteWorkspace validates every conversation before deleting the workspace
// and its records. The workspace directory and native sessions live outside
// SQLite.
func (s *Store) DeleteWorkspace(ctx context.Context, workspaceID string, check func(TaskDeletionState) error) ([]string, error) {
	var ids []string
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		ids = nil
		var exists bool
		err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workspaces WHERE id = ?)", workspaceID).Scan(&exists)
		if err != nil {
			return err
		}
		if !exists {
			return protocol.NewError(protocol.ErrNotFound, "项目已不存在，请刷新列表")
		}
		tasks, err := workspaceDeletionTasks(ctx, conn, workspaceID)
		if err != nil {
			return err
		}
		for _, task := range tasks {
			if err := checkTaskDeletion(ctx, conn, task, check); err != nil {
				return err
			}
			ids = append(ids, task.ID)
		}
		if _, err := conn.ExecContext(ctx, "DELETE FROM pty_sessions WHERE task_id IN (SELECT id FROM tasks WHERE workspace_id = ?)", workspaceID); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, "DELETE FROM workspaces WHERE id = ?", workspaceID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

func workspaceDeletionTasks(ctx context.Context, conn *sql.Conn, workspaceID string) ([]TaskDeletionState, error) {
	rows, err := conn.QueryContext(ctx, "SELECT id, title, status FROM tasks WHERE workspace_id = ? ORDER BY created_at, id", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tasks []TaskDeletionState
	for rows.Next() {
		var task TaskDeletionState
		if err := rows.Scan(&task.ID, &task.Title, &task.Status); err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func checkTaskDeletion(ctx context.Context, conn *sql.Conn, task TaskDeletionState, check func(TaskDeletionState) error) error {
	workers, err := listWorkers(ctx, conn, task.ID)
	if err != nil {
		return err
	}
	task.Workers = workers
	if !task.Status.Terminal() {
		task.Posts, err = listBoardPosts(ctx, conn, task.ID, 0, 0)
		if err != nil {
			return err
		}
		err = conn.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM permission_requests WHERE task_id = ? AND decision = ?),
			EXISTS(SELECT 1 FROM waiting_merges WHERE task_id = ?)`,
			task.ID, protocol.DecisionPending, task.ID).Scan(&task.PendingPermission, &task.WaitingMerge)
		if err != nil {
			return err
		}
	}
	return check(task)
}
