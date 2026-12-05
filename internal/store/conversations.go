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
	return queryRows(ctx, db, scanWorkspace, "SELECT "+workspaceSelectCols+" FROM workspaces ORDER BY created_at DESC, id")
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
		task, err := scanDeletionTask(conn.QueryRowContext(ctx, "SELECT id, title, status FROM tasks WHERE id = ?", taskID))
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

// DeleteWorkspaces resolves and checks every target in the same transaction
// that deletes the records. Workspace directories live outside SQLite.
func (s *Store) DeleteWorkspaces(ctx context.Context, workspaceID string, wholeProject bool, checkWorkspaces func([]protocol.Workspace) error, checkTask func(TaskDeletionState) error) ([]string, error) {
	var ids []string
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		ids = nil
		workspaces, err := workspaceDeletionTargets(ctx, conn, workspaceID, wholeProject)
		if err != nil {
			return err
		}
		if len(workspaces) == 0 {
			return protocol.NewError(protocol.ErrNotFound, "项目已不存在，请刷新列表")
		}
		if err := checkWorkspaces(workspaces); err != nil {
			return err
		}
		for _, ws := range workspaces {
			tasks, err := workspaceDeletionTasks(ctx, conn, ws.ID)
			if err != nil {
				return err
			}
			for _, task := range tasks {
				if err := checkTaskDeletion(ctx, conn, task, checkTask); err != nil {
					return err
				}
				ids = append(ids, task.ID)
			}
		}
		for _, ws := range workspaces {
			if _, err := conn.ExecContext(ctx, "DELETE FROM pty_sessions WHERE task_id IN (SELECT id FROM tasks WHERE workspace_id = ?)", ws.ID); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, "DELETE FROM workspaces WHERE id = ?", ws.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

func workspaceDeletionTargets(ctx context.Context, conn *sql.Conn, workspaceID string, wholeProject bool) ([]protocol.Workspace, error) {
	query := "SELECT " + workspaceSelectCols + " FROM workspaces WHERE id = ?"
	args := []any{workspaceID}
	if wholeProject {
		query += " OR project_path = (SELECT NULLIF(project_path, '') FROM workspaces WHERE id = ?)"
		args = append(args, workspaceID)
	}
	return queryRows(ctx, conn, scanWorkspace, query+" ORDER BY id", args...)
}

func workspaceDeletionTasks(ctx context.Context, conn *sql.Conn, workspaceID string) ([]TaskDeletionState, error) {
	return queryRows(ctx, conn, scanDeletionTask, "SELECT id, title, status FROM tasks WHERE workspace_id = ? ORDER BY created_at, id", workspaceID)
}

func scanDeletionTask(sc scanner) (TaskDeletionState, error) {
	var task TaskDeletionState
	err := sc.Scan(&task.ID, &task.Title, &task.Status)
	return task, err
}

func checkTaskDeletion(ctx context.Context, conn *sql.Conn, task TaskDeletionState, check func(TaskDeletionState) error) error {
	workers, err := listWorkers(ctx, conn, task.ID)
	if err != nil {
		return err
	}
	task.Workers = workers
	if !task.Status.Closed() {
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
