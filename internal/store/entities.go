package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

// --- Workspaces ---

// EnsureWorkspace returns the existing workspace for rootPath or creates a new
// one atomically.
func (s *Store) EnsureWorkspace(ctx context.Context, rootPath string) (protocol.Workspace, error) {
	rootPath = strings.TrimSpace(rootPath)
	if rootPath == "" {
		return protocol.Workspace{}, protocol.NewError(protocol.ErrInvalidArgument, "workspace root_path must not be empty")
	}
	clean := filepath.Clean(rootPath)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}

	var ws protocol.Workspace
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, "SELECT id, root_path, created_at FROM workspaces WHERE root_path = ?", clean)
		var createdRaw string
		err := row.Scan(&ws.ID, &ws.RootPath, &createdRaw)
		if err == nil {
			ws.CreatedAt, err = parseTime(createdRaw)
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		now := time.Now().UTC()
		ws = protocol.Workspace{
			ID:        generateID("ws"),
			RootPath:  clean,
			CreatedAt: now,
		}
		_, err = conn.ExecContext(ctx,
			"INSERT INTO workspaces(id, root_path, created_at) VALUES (?, ?, ?)",
			ws.ID, ws.RootPath, formatTime(ws.CreatedAt),
		)
		return err
	})
	return ws, err
}

func (s *Store) GetWorkspace(ctx context.Context, id string) (protocol.Workspace, error) {
	var ws protocol.Workspace
	var createdRaw string
	err := s.db.QueryRowContext(ctx, "SELECT id, root_path, created_at FROM workspaces WHERE id = ?", id).
		Scan(&ws.ID, &ws.RootPath, &createdRaw)
	if err != nil {
		return protocol.Workspace{}, mapNotFound(err, "workspace", id)
	}
	ws.CreatedAt, err = parseTime(createdRaw)
	return ws, err
}

func (s *Store) GetWorkspaceByPath(ctx context.Context, rootPath string) (protocol.Workspace, error) {
	clean := filepath.Clean(strings.TrimSpace(rootPath))
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	var ws protocol.Workspace
	var createdRaw string
	err := s.db.QueryRowContext(ctx, "SELECT id, root_path, created_at FROM workspaces WHERE root_path = ?", clean).
		Scan(&ws.ID, &ws.RootPath, &createdRaw)
	if err != nil {
		return protocol.Workspace{}, mapNotFound(err, "workspace", clean)
	}
	ws.CreatedAt, err = parseTime(createdRaw)
	return ws, err
}

func (s *Store) ListWorkspaces(ctx context.Context) ([]protocol.Workspace, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, root_path, created_at FROM workspaces ORDER BY created_at DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []protocol.Workspace
	for rows.Next() {
		var ws protocol.Workspace
		var createdRaw string
		if err := rows.Scan(&ws.ID, &ws.RootPath, &createdRaw); err != nil {
			return nil, err
		}
		if ws.CreatedAt, err = parseTime(createdRaw); err != nil {
			return nil, err
		}
		out = append(out, ws)
	}
	return out, rows.Err()
}

// --- Tasks ---

// TaskFilter filters ListTasks results.
type TaskFilter struct {
	WorkspaceID string
	Status      protocol.TaskStatus
	Limit       int
}

func (s *Store) CreateTask(ctx context.Context, task protocol.Task) (protocol.Task, error) {
	if strings.TrimSpace(task.WorkspaceID) == "" {
		return protocol.Task{}, protocol.NewError(protocol.ErrInvalidArgument, "task workspace_id is required")
	}
	if strings.TrimSpace(task.Title) == "" {
		return protocol.Task{}, protocol.NewError(protocol.ErrInvalidArgument, "task title is required")
	}
	if strings.TrimSpace(task.LeadAgent) == "" {
		return protocol.Task{}, protocol.NewError(protocol.ErrInvalidArgument, "task lead_agent is required")
	}
	if task.ID == "" {
		task.ID = generateID("task")
	}
	if task.LeadProfile == "" {
		task.LeadProfile = "self"
	}
	if task.LeadApprovalMode == "" {
		task.LeadApprovalMode = protocol.ApprovalManual
	}
	if !task.LeadApprovalMode.Valid() {
		return protocol.Task{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid lead_approval_mode %q", task.LeadApprovalMode)
	}
	if task.Status == "" {
		task.Status = protocol.TaskActive
	}
	if !task.Status.Valid() {
		return protocol.Task{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid task status %q", task.Status)
	}
	if task.ActiveWorktreeMode == "" {
		task.ActiveWorktreeMode = protocol.WorktreeAuto
	}
	if !task.ActiveWorktreeMode.Valid() {
		return protocol.Task{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid active_worktree_mode %q", task.ActiveWorktreeMode)
	}
	if task.ReworkLimit <= 0 {
		task.ReworkLimit = protocol.DefaultReworkLimit
	}

	now := time.Now().UTC()
	if task.CreatedAt.IsZero() {
		task.CreatedAt = now
	}
	task.UpdatedAt = task.CreatedAt

	convJSON, err := marshalStringSlice(task.Conventions)
	if err != nil {
		return protocol.Task{}, err
	}
	allowJSON, err := marshalStringSlice(task.AllowedProfiles)
	if err != nil {
		return protocol.Task{}, err
	}

	err = s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
INSERT INTO tasks(
	id, workspace_id, title, goal, conventions_json, allowed_profiles_json,
	lead_agent, lead_profile, lead_approval_mode, allow_lead_merge,
	status, active_worktree_mode, rework_limit, lead_wait_seq, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			task.ID, task.WorkspaceID, task.Title, task.Goal, convJSON, allowJSON,
			task.LeadAgent, task.LeadProfile, string(task.LeadApprovalMode), boolToInt(task.AllowLeadMerge),
			string(task.Status), string(task.ActiveWorktreeMode), task.ReworkLimit, task.LeadWaitSeq,
			formatTime(task.CreatedAt), formatTime(task.UpdatedAt),
		)
		return err
	})
	if err != nil {
		return protocol.Task{}, err
	}
	return task, nil
}

func (s *Store) GetTask(ctx context.Context, id string) (protocol.Task, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, workspace_id, title, goal, conventions_json, allowed_profiles_json,
       lead_agent, lead_profile, lead_approval_mode, allow_lead_merge,
       status, active_worktree_mode, rework_limit, lead_wait_seq, created_at, updated_at
FROM tasks WHERE id = ?`, id)
	task, err := scanTask(row)
	if err != nil {
		return protocol.Task{}, mapNotFound(err, "task", id)
	}
	return task, nil
}

func (s *Store) ListTasks(ctx context.Context, filter TaskFilter) ([]protocol.Task, error) {
	var conds []string
	var args []any
	if filter.WorkspaceID != "" {
		conds = append(conds, "workspace_id = ?")
		args = append(args, filter.WorkspaceID)
	}
	if filter.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, string(filter.Status))
	}

	q := `SELECT id, workspace_id, title, goal, conventions_json, allowed_profiles_json,
	             lead_agent, lead_profile, lead_approval_mode, allow_lead_merge,
	             status, active_worktree_mode, rework_limit, lead_wait_seq, created_at, updated_at
	      FROM tasks`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY created_at DESC"
	if filter.Limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", filter.Limit)
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []protocol.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) UpdateTaskStatus(ctx context.Context, taskID string, status protocol.TaskStatus) error {
	if !status.Valid() {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid task status %q", status)
	}
	return s.execTaskUpdate(ctx, taskID, "UPDATE tasks SET status = ?, updated_at = ? WHERE id = ?", string(status), formatTime(time.Now().UTC()), taskID)
}

// UpdateTaskTitle updates a task's display title.
func (s *Store) UpdateTaskTitle(ctx context.Context, taskID, title string) error {
	trimmed := strings.TrimSpace(title)
	if trimmed == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "task title must not be empty")
	}
	return s.execTaskUpdate(ctx, taskID, "UPDATE tasks SET title = ?, updated_at = ? WHERE id = ?", trimmed, formatTime(time.Now().UTC()), taskID)
}

func (s *Store) UpdateTaskApprovalMode(ctx context.Context, taskID string, mode protocol.ApprovalMode) error {
	if !mode.Valid() {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid lead_approval_mode %q", mode)
	}
	return s.execTaskUpdate(ctx, taskID, "UPDATE tasks SET lead_approval_mode = ?, updated_at = ? WHERE id = ?", string(mode), formatTime(time.Now().UTC()), taskID)
}

func (s *Store) UpdateTaskAllowLeadMerge(ctx context.Context, taskID string, allow bool) error {
	return s.execTaskUpdate(ctx, taskID, "UPDATE tasks SET allow_lead_merge = ?, updated_at = ? WHERE id = ?", boolToInt(allow), formatTime(time.Now().UTC()), taskID)
}

func (s *Store) UpdateTaskAllowedProfiles(ctx context.Context, taskID string, profiles []string) error {
	raw, err := marshalStringSlice(profiles)
	if err != nil {
		return err
	}
	return s.execTaskUpdate(ctx, taskID, "UPDATE tasks SET allowed_profiles_json = ?, updated_at = ? WHERE id = ?", raw, formatTime(time.Now().UTC()), taskID)
}

// UpdateTaskLeadWaitSeq monotonically advances lead_wait_seq for a task.
func (s *Store) UpdateTaskLeadWaitSeq(ctx context.Context, taskID string, seq int64) error {
	if seq < 0 {
		return nil
	}
	return s.execTaskUpdate(ctx, taskID, "UPDATE tasks SET lead_wait_seq = MAX(lead_wait_seq, ?) WHERE id = ?", seq, taskID)
}

// UpdateTaskOnReuse updates an existing placeholder task in-place while
// preserving its task ID and attached PTY session binding.
func (s *Store) UpdateTaskOnReuse(ctx context.Context, task protocol.Task) error {
	if strings.TrimSpace(task.WorkspaceID) == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "task workspace_id is required")
	}
	if strings.TrimSpace(task.Title) == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "task title is required")
	}
	if strings.TrimSpace(task.LeadAgent) == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "task lead_agent is required")
	}
	if task.LeadProfile == "" {
		task.LeadProfile = "self"
	}
	if task.LeadApprovalMode == "" {
		task.LeadApprovalMode = protocol.ApprovalManual
	}
	if !task.LeadApprovalMode.Valid() {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid lead_approval_mode %q", task.LeadApprovalMode)
	}
	if task.Status == "" {
		task.Status = protocol.TaskActive
	}
	if !task.Status.Valid() {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid task status %q", task.Status)
	}
	if task.ActiveWorktreeMode == "" {
		task.ActiveWorktreeMode = protocol.WorktreeAuto
	}
	if !task.ActiveWorktreeMode.Valid() {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid active_worktree_mode %q", task.ActiveWorktreeMode)
	}
	if task.ReworkLimit <= 0 {
		task.ReworkLimit = protocol.DefaultReworkLimit
	}
	convJSON, err := marshalStringSlice(task.Conventions)
	if err != nil {
		return err
	}
	allowJSON, err := marshalStringSlice(task.AllowedProfiles)
	if err != nil {
		return err
	}
	updatedAt := task.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	return s.execTaskUpdate(ctx, task.ID, `
UPDATE tasks SET
	workspace_id = ?, title = ?, goal = ?, conventions_json = ?, allowed_profiles_json = ?,
	lead_agent = ?, lead_profile = ?, lead_approval_mode = ?, allow_lead_merge = ?,
	status = ?, active_worktree_mode = ?, rework_limit = ?, updated_at = ?
WHERE id = ?`,
		task.WorkspaceID, task.Title, task.Goal, convJSON, allowJSON,
		task.LeadAgent, task.LeadProfile, string(task.LeadApprovalMode), boolToInt(task.AllowLeadMerge),
		string(task.Status), string(task.ActiveWorktreeMode), task.ReworkLimit, formatTime(updatedAt),
		task.ID,
	)
}

func (s *Store) execTaskUpdate(ctx context.Context, taskID, query string, args ...any) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return protocol.Errorf(protocol.ErrNotFound, "task %q not found", taskID)
		}
		return nil
	})
}

type scanner interface {
	Scan(dest ...any) error
}

func scanTask(sc scanner) (protocol.Task, error) {
	var t protocol.Task
	var convRaw, allowRaw, modeRaw, statusRaw, wtRaw, createdRaw, updatedRaw string
	var allowMerge int
	if err := sc.Scan(
		&t.ID, &t.WorkspaceID, &t.Title, &t.Goal, &convRaw, &allowRaw,
		&t.LeadAgent, &t.LeadProfile, &modeRaw, &allowMerge,
		&statusRaw, &wtRaw, &t.ReworkLimit, &t.LeadWaitSeq, &createdRaw, &updatedRaw,
	); err != nil {
		return protocol.Task{}, err
	}
	t.LeadApprovalMode = protocol.ApprovalMode(modeRaw)
	t.AllowLeadMerge = allowMerge != 0
	t.Status = protocol.TaskStatus(statusRaw)
	t.ActiveWorktreeMode = protocol.WorktreeMode(wtRaw)
	var err error
	if t.Conventions, err = unmarshalStringSlice(convRaw); err != nil {
		return protocol.Task{}, err
	}
	if t.AllowedProfiles, err = unmarshalStringSlice(allowRaw); err != nil {
		return protocol.Task{}, err
	}
	if t.CreatedAt, err = parseTime(createdRaw); err != nil {
		return protocol.Task{}, err
	}
	if t.UpdatedAt, err = parseTime(updatedRaw); err != nil {
		return protocol.Task{}, err
	}
	return t, nil
}

// --- Workers ---

func (s *Store) CreateWorker(ctx context.Context, w protocol.Worker) (protocol.Worker, error) {
	if strings.TrimSpace(w.TaskID) == "" {
		return protocol.Worker{}, protocol.NewError(protocol.ErrInvalidArgument, "worker task_id is required")
	}
	if strings.TrimSpace(w.Name) == "" {
		return protocol.Worker{}, protocol.NewError(protocol.ErrInvalidArgument, "worker name is required")
	}
	if w.Role == "" {
		w.Role = protocol.RoleGeneral
	}
	if !w.Role.Valid() {
		return protocol.Worker{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid worker role %q", w.Role)
	}
	if w.Status == "" {
		w.Status = protocol.WorkerStarting
	}
	if !w.Status.Valid() {
		return protocol.Worker{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid worker status %q", w.Status)
	}
	if w.ID == "" {
		w.ID = generateID("wrk")
	}
	if w.UpdatedAt.IsZero() {
		w.UpdatedAt = time.Now().UTC()
	}

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
INSERT INTO workers(
	id, task_id, name, role, profile_id, driver, foreground_model, native_session_id,
	worktree_path, branch_name, base_sha, head_sha, verified_sha, assigned_verifier,
	status, rework_count, last_error, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			w.ID, w.TaskID, w.Name, string(w.Role), w.ProfileID, w.Driver, w.ForegroundModel, w.NativeSessionID,
			w.WorktreePath, w.BranchName, w.BaseSHA, w.HeadSHA, w.VerifiedSHA, w.AssignedVerifier,
			string(w.Status), w.ReworkCount, w.LastError, formatTime(w.UpdatedAt),
		)
		if isSQLiteConstraint(err) && strings.Contains(strings.ToLower(err.Error()), "unique") {
			return protocol.Errorf(protocol.ErrConflict, "worker %q already exists in task %q", w.Name, w.TaskID)
		}
		return err
	})
	if err != nil {
		return protocol.Worker{}, err
	}
	return w, nil
}

func (s *Store) GetWorker(ctx context.Context, id string) (protocol.Worker, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, task_id, name, role, profile_id, driver, foreground_model, native_session_id,
       worktree_path, branch_name, base_sha, head_sha, verified_sha, assigned_verifier,
       status, rework_count, last_error, updated_at
FROM workers WHERE id = ?`, id)
	w, err := scanWorker(row)
	if err != nil {
		return protocol.Worker{}, mapNotFound(err, "worker", id)
	}
	return w, nil
}

func (s *Store) GetWorkerByName(ctx context.Context, taskID, name string) (protocol.Worker, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, task_id, name, role, profile_id, driver, foreground_model, native_session_id,
       worktree_path, branch_name, base_sha, head_sha, verified_sha, assigned_verifier,
       status, rework_count, last_error, updated_at
FROM workers WHERE task_id = ? AND name = ?`, taskID, name)
	w, err := scanWorker(row)
	if err != nil {
		return protocol.Worker{}, mapNotFound(err, "worker", name)
	}
	return w, nil
}

func (s *Store) ListWorkers(ctx context.Context, taskID string) ([]protocol.Worker, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, task_id, name, role, profile_id, driver, foreground_model, native_session_id,
       worktree_path, branch_name, base_sha, head_sha, verified_sha, assigned_verifier,
       status, rework_count, last_error, updated_at
FROM workers WHERE task_id = ? ORDER BY name ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []protocol.Worker
	for rows.Next() {
		w, err := scanWorker(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Store) UpdateWorker(ctx context.Context, w protocol.Worker) (protocol.Worker, error) {
	if !w.Status.Valid() {
		return protocol.Worker{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid worker status %q", w.Status)
	}
	if !w.Role.Valid() {
		return protocol.Worker{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid worker role %q", w.Role)
	}
	w.UpdatedAt = time.Now().UTC()
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
UPDATE workers
SET role = ?, profile_id = ?, driver = ?, foreground_model = ?, native_session_id = ?,
    worktree_path = ?, branch_name = ?, base_sha = ?, head_sha = ?, verified_sha = ?, assigned_verifier = ?,
    status = ?, rework_count = ?, last_error = ?, updated_at = ?
WHERE id = ?`,
			string(w.Role), w.ProfileID, w.Driver, w.ForegroundModel, w.NativeSessionID,
			w.WorktreePath, w.BranchName, w.BaseSHA, w.HeadSHA, w.VerifiedSHA, w.AssignedVerifier,
			string(w.Status), w.ReworkCount, w.LastError, formatTime(w.UpdatedAt),
			w.ID,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return protocol.Errorf(protocol.ErrNotFound, "worker %q not found", w.ID)
		}
		return nil
	})
	return w, err
}

func (s *Store) UpdateWorkerStatus(ctx context.Context, workerID string, status protocol.WorkerStatus, lastError string) error {
	if !status.Valid() {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid worker status %q", status)
	}
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx,
			"UPDATE workers SET status = ?, last_error = ?, updated_at = ? WHERE id = ?",
			string(status), lastError, formatTime(time.Now().UTC()), workerID,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return protocol.Errorf(protocol.ErrNotFound, "worker %q not found", workerID)
		}
		return nil
	})
}

func (s *Store) UpdateWorkerSession(ctx context.Context, workerID, nativeSessionID, profileID, driver, foregroundModel string) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx,
			"UPDATE workers SET native_session_id = ?, profile_id = ?, driver = ?, foreground_model = ?, updated_at = ? WHERE id = ?",
			nativeSessionID, profileID, driver, foregroundModel, formatTime(time.Now().UTC()), workerID,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return protocol.Errorf(protocol.ErrNotFound, "worker %q not found", workerID)
		}
		return nil
	})
}

func (s *Store) UpdateWorkerGitState(ctx context.Context, workerID, worktreePath, branchName, baseSHA, headSHA string) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx,
			"UPDATE workers SET worktree_path = ?, branch_name = ?, base_sha = ?, head_sha = ?, updated_at = ? WHERE id = ?",
			worktreePath, branchName, baseSHA, headSHA, formatTime(time.Now().UTC()), workerID,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return protocol.Errorf(protocol.ErrNotFound, "worker %q not found", workerID)
		}
		return nil
	})
}

// UpdateWorkerVerifiedSHA records or clears the last verified commit SHA for workerID.
func (s *Store) UpdateWorkerVerifiedSHA(ctx context.Context, workerID, sha string) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx,
			"UPDATE workers SET verified_sha = ?, updated_at = ? WHERE id = ?",
			strings.TrimSpace(sha), formatTime(time.Now().UTC()), workerID,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return protocol.Errorf(protocol.ErrNotFound, "worker %q not found", workerID)
		}
		return nil
	})
}

// IncrementWorkerRework atomically increments rework_count and returns the new value.
func (s *Store) IncrementWorkerRework(ctx context.Context, workerID string) (int, error) {
	var count int
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx,
			"UPDATE workers SET rework_count = rework_count + 1, updated_at = ? WHERE id = ?",
			formatTime(time.Now().UTC()), workerID,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return protocol.Errorf(protocol.ErrNotFound, "worker %q not found", workerID)
		}
		return conn.QueryRowContext(ctx, "SELECT rework_count FROM workers WHERE id = ?", workerID).Scan(&count)
	})
	return count, err
}

// ResetWorkerRework resets rework_count to 0 after a successful verification pass.
func (s *Store) ResetWorkerRework(ctx context.Context, workerID string) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx,
			"UPDATE workers SET rework_count = 0, updated_at = ? WHERE id = ?",
			formatTime(time.Now().UTC()), workerID,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return protocol.Errorf(protocol.ErrNotFound, "worker %q not found", workerID)
		}
		return nil
	})
}

func scanWorker(sc scanner) (protocol.Worker, error) {
	var w protocol.Worker
	var roleRaw, statusRaw, updatedRaw string
	if err := sc.Scan(
		&w.ID, &w.TaskID, &w.Name, &roleRaw, &w.ProfileID, &w.Driver, &w.ForegroundModel, &w.NativeSessionID,
		&w.WorktreePath, &w.BranchName, &w.BaseSHA, &w.HeadSHA, &w.VerifiedSHA, &w.AssignedVerifier,
		&statusRaw, &w.ReworkCount, &w.LastError, &updatedRaw,
	); err != nil {
		return protocol.Worker{}, err
	}
	w.Role = protocol.WorkerRole(roleRaw)
	w.Status = protocol.WorkerStatus(statusRaw)
	var err error
	if w.UpdatedAt, err = parseTime(updatedRaw); err != nil {
		return protocol.Worker{}, err
	}
	return w, nil
}

// --- PTY Sessions ---

func (s *Store) CreatePTYSession(ctx context.Context, sess protocol.PTYSession) (protocol.PTYSession, error) {
	if strings.TrimSpace(sess.WorkspaceID) == "" {
		return protocol.PTYSession{}, protocol.NewError(protocol.ErrInvalidArgument, "pty workspace_id is required")
	}
	if strings.TrimSpace(sess.Command) == "" {
		return protocol.PTYSession{}, protocol.NewError(protocol.ErrInvalidArgument, "pty command is required")
	}
	if sess.ID == "" {
		sess.ID = generateID("pty")
	}
	if sess.Status == "" {
		sess.Status = protocol.PTYRunning
	}
	if !sess.Status.Valid() {
		return protocol.PTYSession{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid pty status %q", sess.Status)
	}
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = time.Now().UTC()
	}

	var taskID sql.NullString
	if sess.TaskID != "" {
		taskID = sql.NullString{String: sess.TaskID, Valid: true}
	}

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
INSERT INTO pty_sessions(id, workspace_id, task_id, command, cwd, cols, rows, status, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			sess.ID, sess.WorkspaceID, taskID, sess.Command, sess.Cwd, sess.Cols, sess.Rows,
			string(sess.Status), formatTime(sess.CreatedAt),
		)
		return err
	})
	return sess, err
}

func (s *Store) GetPTYSession(ctx context.Context, id string) (protocol.PTYSession, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, workspace_id, task_id, command, cwd, cols, rows, status, created_at
FROM pty_sessions WHERE id = ?`, id)
	sess, err := scanPTYSession(row)
	if err != nil {
		return protocol.PTYSession{}, mapNotFound(err, "pty_session", id)
	}
	return sess, nil
}

func (s *Store) ListPTYSessions(ctx context.Context, workspaceID string, onlyRunning bool) ([]protocol.PTYSession, error) {
	var conds []string
	var args []any
	if workspaceID != "" {
		conds = append(conds, "workspace_id = ?")
		args = append(args, workspaceID)
	}
	if onlyRunning {
		conds = append(conds, "status = ?")
		args = append(args, string(protocol.PTYRunning))
	}
	q := "SELECT id, workspace_id, task_id, command, cwd, cols, rows, status, created_at FROM pty_sessions"
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY created_at DESC"

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []protocol.PTYSession
	for rows.Next() {
		sess, err := scanPTYSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

func (s *Store) UpdatePTYSessionStatus(ctx context.Context, id string, status protocol.PTYStatus) error {
	if !status.Valid() {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid pty status %q", status)
	}
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, "UPDATE pty_sessions SET status = ? WHERE id = ?", string(status), id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return protocol.Errorf(protocol.ErrNotFound, "pty_session %q not found", id)
		}
		return nil
	})
}

func (s *Store) UpdatePTYSessionSize(ctx context.Context, id string, cols, rows int) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, "UPDATE pty_sessions SET cols = ?, rows = ? WHERE id = ?", cols, rows, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return protocol.Errorf(protocol.ErrNotFound, "pty_session %q not found", id)
		}
		return nil
	})
}

func scanPTYSession(sc scanner) (protocol.PTYSession, error) {
	var sess protocol.PTYSession
	var taskID sql.NullString
	var statusRaw, createdRaw string
	if err := sc.Scan(
		&sess.ID, &sess.WorkspaceID, &taskID, &sess.Command, &sess.Cwd,
		&sess.Cols, &sess.Rows, &statusRaw, &createdRaw,
	); err != nil {
		return protocol.PTYSession{}, err
	}
	if taskID.Valid {
		sess.TaskID = taskID.String
	}
	sess.Status = protocol.PTYStatus(statusRaw)
	var err error
	if sess.CreatedAt, err = parseTime(createdRaw); err != nil {
		return protocol.PTYSession{}, err
	}
	return sess, nil
}

// --- JSON Helpers ---

func marshalStringSlice(v []string) (string, error) {
	if len(v) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func unmarshalStringSlice(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" || raw == "null" {
		return nil, nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}
