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

const workspaceSelect = "SELECT id, root_path, project_path, created_at FROM workspaces"
const workspaceByPathQuery = workspaceSelect + " WHERE root_path = ?"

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

	ws, err := scanWorkspace(s.db.QueryRowContext(ctx, workspaceByPathQuery, clean))
	if !errors.Is(err, sql.ErrNoRows) {
		return ws, err
	}

	projectPath := resolveWorkspaceProjectPath(ctx, clean)
	err = s.withWriteTx(ctx, func(conn *sql.Conn) error {
		// Another caller may have created this workspace during Git discovery.
		var err error
		ws, err = scanWorkspace(conn.QueryRowContext(ctx, workspaceByPathQuery, clean))
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		ws = protocol.Workspace{
			ID:          generateID("ws"),
			RootPath:    clean,
			ProjectPath: projectPath,
			CreatedAt:   time.Now().UTC(),
		}
		_, err = conn.ExecContext(ctx,
			"INSERT INTO workspaces(id, root_path, project_path, created_at) VALUES (?, ?, ?, ?)",
			ws.ID, ws.RootPath, ws.ProjectPath, formatTime(ws.CreatedAt),
		)
		return err
	})
	return ws, err
}

func (s *Store) GetWorkspace(ctx context.Context, id string) (protocol.Workspace, error) {
	row := s.db.QueryRowContext(ctx, workspaceSelect+" WHERE id = ?", id)
	return scanExisting(row, scanWorkspace, "workspace", id)
}

func (s *Store) GetWorkspaceByPath(ctx context.Context, rootPath string) (protocol.Workspace, error) {
	clean := filepath.Clean(strings.TrimSpace(rootPath))
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	row := s.db.QueryRowContext(ctx, workspaceByPathQuery, clean)
	return scanExisting(row, scanWorkspace, "workspace", clean)
}

func scanWorkspace(sc scanner) (protocol.Workspace, error) {
	var ws protocol.Workspace
	var createdRaw string
	if err := sc.Scan(&ws.ID, &ws.RootPath, &ws.ProjectPath, &createdRaw); err != nil {
		return protocol.Workspace{}, err
	}
	var err error
	ws.CreatedAt, err = parseTime(createdRaw)
	return ws, err
}

// --- Tasks ---

// TaskFilter filters ListTasks results.
type TaskFilter struct {
	WorkspaceID string
	Status      protocol.TaskStatus
	Limit       int
}

func normalizeTask(task *protocol.Task) error {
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
	return nil
}

func (s *Store) CreateTask(ctx context.Context, task protocol.Task) (protocol.Task, error) {
	if err := normalizeTask(&task); err != nil {
		return protocol.Task{}, err
	}
	if task.ID == "" {
		task.ID = generateID("task")
	}
	if task.Round <= 0 {
		task.Round = 1
	}

	now := time.Now().UTC()
	if task.CreatedAt.IsZero() {
		task.CreatedAt = now
	}
	task.UpdatedAt = task.CreatedAt

	err := s.execWrite(ctx, "INSERT INTO tasks("+taskColumns+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		task.ID, task.WorkspaceID, task.Title, task.Goal, encodeStringSlice(task.Conventions), encodeStringSlice(task.AllowedProfiles),
		task.LeadAgent, task.LeadProfile, string(task.LeadApprovalMode), boolToInt(task.AllowLeadMerge),
		string(task.Status), task.Round, string(task.ActiveWorktreeMode), task.ReworkLimit, task.LeadWaitSeq,
		formatTime(task.CreatedAt), formatTime(task.UpdatedAt), task.LeadOwner, task.Archived)
	if err != nil {
		return protocol.Task{}, err
	}
	return task, nil
}

const taskColumns = `id, workspace_id, title, goal, conventions_json, allowed_profiles_json,
       lead_agent, lead_profile, lead_approval_mode, allow_lead_merge,
       status, round, active_worktree_mode, rework_limit, lead_wait_seq, created_at, updated_at, lead_owner, archived`
const taskSelect = "SELECT " + taskColumns + " FROM tasks"

func (s *Store) GetTask(ctx context.Context, id string) (protocol.Task, error) {
	row := s.db.QueryRowContext(ctx, taskSelect+" WHERE id = ?", id)
	return scanExisting(row, scanTask, "task", id)
}

func (s *Store) ListTasks(ctx context.Context, filter TaskFilter) ([]protocol.Task, error) {
	return listTasks(ctx, s.db, filter)
}

func listTasks(ctx context.Context, db rowQuerier, filter TaskFilter) ([]protocol.Task, error) {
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

	q := taskSelect
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY created_at DESC"
	if filter.Limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", filter.Limit)
	}

	return queryRows(ctx, db, scanTask, q, args...)
}

func (s *Store) UpdateTaskStatus(ctx context.Context, taskID string, status protocol.TaskStatus) error {
	if !status.Valid() {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid task status %q", status)
	}
	return s.execExistingWrite(ctx, "task", taskID, "UPDATE tasks SET status = ?, updated_at = ? WHERE id = ?", string(status), formatTime(time.Now().UTC()), taskID)
}

func requireTaskOpen(ctx context.Context, conn *sql.Conn, taskID string) error {
	_, err := requireTaskOpenRound(ctx, conn, taskID)
	return err
}

func requireTaskOpenRound(ctx context.Context, conn *sql.Conn, taskID string) (int, error) {
	status, round, err := taskStatusAndRound(ctx, conn, taskID)
	if err != nil {
		return 0, err
	}
	if status.Closed() {
		return 0, protocol.Errorf(protocol.ErrConflict, "task %q is already %s", taskID, status)
	}
	return round, nil
}

func taskStatusAndRound(ctx context.Context, conn *sql.Conn, taskID string) (protocol.TaskStatus, int, error) {
	var (
		status protocol.TaskStatus
		round  int
	)
	if err := conn.QueryRowContext(ctx, "SELECT status, round FROM tasks WHERE id = ?", taskID).Scan(&status, &round); err != nil {
		return "", 0, mapNotFound(err, "task", taskID)
	}
	return status, max(round, 1), nil
}

// ReopenTask transitions a completed task back to active and increments its
// collaboration round so new members with the same names do not collide with
// prior-round audit records. If the task is already open, it returns the task
// unchanged without bumping the round.
func (s *Store) ReopenTask(ctx context.Context, taskID string, req protocol.ReopenTaskRequest) (protocol.Task, error) {
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		status, round, err := taskStatusAndRound(ctx, conn, taskID)
		if err != nil {
			return err
		}
		if status.Terminal() {
			return protocol.Errorf(protocol.ErrConflict, "cannot reopen %s task %q", status, taskID)
		}
		if status != protocol.TaskCompleted {
			return nil
		}
		sets := []string{"status = ?", "round = ?", "updated_at = ?"}
		args := []any{string(protocol.TaskActive), round + 1, formatTime(time.Now().UTC())}
		if title := strings.TrimSpace(req.Title); title != "" {
			sets = append(sets, "title = ?")
			args = append(args, title)
		}
		if goal := strings.TrimSpace(req.Goal); goal != "" {
			sets = append(sets, "goal = ?")
			args = append(args, goal)
		}
		if len(req.Conventions) > 0 {
			sets = append(sets, "conventions_json = ?")
			args = append(args, encodeStringSlice(req.Conventions))
		}
		args = append(args, taskID)
		_, err = conn.ExecContext(ctx, "UPDATE tasks SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...)
		return err
	})
	if err != nil {
		return protocol.Task{}, err
	}
	return s.GetTask(ctx, taskID)
}

// UpdateTaskTitle updates a task's display title.
func (s *Store) UpdateTaskTitle(ctx context.Context, taskID, title string) error {
	trimmed := strings.TrimSpace(title)
	if trimmed == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "task title must not be empty")
	}
	return s.execExistingWrite(ctx, "task", taskID, "UPDATE tasks SET title = ?, updated_at = ? WHERE id = ?", trimmed, formatTime(time.Now().UTC()), taskID)
}

func (s *Store) UpdateTaskApprovalMode(ctx context.Context, taskID string, mode protocol.ApprovalMode) error {
	if !mode.Valid() {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid lead_approval_mode %q", mode)
	}
	return s.execExistingWrite(ctx, "task", taskID, "UPDATE tasks SET lead_approval_mode = ?, updated_at = ? WHERE id = ?", string(mode), formatTime(time.Now().UTC()), taskID)
}

func (s *Store) UpdateTaskAllowLeadMerge(ctx context.Context, taskID string, allow bool) error {
	return s.execExistingWrite(ctx, "task", taskID, "UPDATE tasks SET allow_lead_merge = ?, updated_at = ? WHERE id = ?", boolToInt(allow), formatTime(time.Now().UTC()), taskID)
}

// UpdateTaskLeadWaitSeq monotonically advances lead_wait_seq for a task.
func (s *Store) UpdateTaskLeadWaitSeq(ctx context.Context, taskID string, seq int64) error {
	if seq < 0 {
		return nil
	}
	return s.execExistingWrite(ctx, "task", taskID, "UPDATE tasks SET lead_wait_seq = MAX(lead_wait_seq, ?) WHERE id = ?", seq, taskID)
}

// UpdateTaskOnReuse updates an existing placeholder or completed task in-place
// while preserving its task ID and attached PTY session binding.
func (s *Store) UpdateTaskOnReuse(ctx context.Context, task protocol.Task) (protocol.Task, error) {
	if err := normalizeTask(&task); err != nil {
		return protocol.Task{}, err
	}
	convJSON := encodeStringSlice(task.Conventions)
	allowJSON := encodeStringSlice(task.AllowedProfiles)
	updatedAt := task.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		existingStatus, existingRound, err := taskStatusAndRound(ctx, conn, task.ID)
		if err != nil {
			return err
		}
		if existingStatus.Terminal() {
			return protocol.Errorf(protocol.ErrConflict, "task %q is already %s", task.ID, existingStatus)
		}
		nextRound := existingRound
		query := `
UPDATE tasks SET
	workspace_id = ?, title = ?, goal = ?, conventions_json = ?, allowed_profiles_json = ?,
	lead_agent = ?, lead_profile = ?, lead_approval_mode = ?, allow_lead_merge = ?,
	status = ?, round = ?, active_worktree_mode = ?, rework_limit = ?, updated_at = ?, lead_owner = ?
WHERE id = ?`
		if existingStatus == protocol.TaskCompleted {
			var activeCount int
			if err := conn.QueryRowContext(
				ctx,
				"SELECT COUNT(*) FROM workers WHERE task_id = ? AND status IN (?, ?, ?, ?)",
				task.ID,
				string(protocol.WorkerStarting),
				string(protocol.WorkerRunning),
				string(protocol.WorkerWaitingPermission),
				string(protocol.WorkerWaitingClarification),
			).Scan(&activeCount); err != nil {
				return err
			}
			if activeCount > 0 {
				return protocol.Errorf(protocol.ErrConflict, "cannot reuse %s: task still has active or blocked members", task.ID)
			}
			nextRound = existingRound + 1
		} else {
			query += " AND NOT EXISTS (SELECT 1 FROM workers WHERE task_id = tasks.id)"
		}
		result, err := conn.ExecContext(ctx, query,
			task.WorkspaceID, task.Title, task.Goal, convJSON, allowJSON,
			task.LeadAgent, task.LeadProfile, string(task.LeadApprovalMode), boolToInt(task.AllowLeadMerge),
			string(task.Status), nextRound, string(task.ActiveWorktreeMode), task.ReworkLimit, formatTime(updatedAt), task.LeadOwner,
			task.ID,
		)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err == nil && n == 0 {
			return protocol.Errorf(protocol.ErrConflict, "cannot reuse %s: task already has members", task.ID)
		}
		return err
	})
	if err != nil {
		return protocol.Task{}, err
	}
	return s.GetTask(ctx, task.ID)
}

func scanTask(sc scanner) (protocol.Task, error) {
	var t protocol.Task
	var convRaw, allowRaw, modeRaw, statusRaw, wtRaw, createdRaw, updatedRaw string
	var allowMerge int
	if err := sc.Scan(
		&t.ID, &t.WorkspaceID, &t.Title, &t.Goal, &convRaw, &allowRaw,
		&t.LeadAgent, &t.LeadProfile, &modeRaw, &allowMerge,
		&statusRaw, &t.Round, &wtRaw, &t.ReworkLimit, &t.LeadWaitSeq, &createdRaw, &updatedRaw, &t.LeadOwner, &t.Archived,
	); err != nil {
		return protocol.Task{}, err
	}
	t.Round = max(t.Round, 1)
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

const workerColumns = `id, task_id, round, name, role, profile_id, driver, model, thinking, foreground_model, native_session_id,
       worktree_path, branch_name, base_sha, head_sha, verified_sha, assigned_verifier, verification_output_dir,
       status, rework_count, last_error, last_activity_at, updated_at,
       worktree_requested, worktree_mode, worktree_scope, worktree_reason, task_root_git_kind, task_root_branch`
const workerSelect = "SELECT " + workerColumns + " FROM workers"

func (s *Store) CreateWorker(ctx context.Context, w protocol.Worker) (protocol.Worker, error) {
	if strings.TrimSpace(w.TaskID) == "" {
		return protocol.Worker{}, protocol.NewError(protocol.ErrInvalidArgument, "worker task_id is required")
	}
	name := strings.TrimSpace(w.Name)
	if name == "" {
		return protocol.Worker{}, protocol.NewError(protocol.ErrInvalidArgument, "worker name is required")
	}
	if protocol.IsReservedMemberName(name) {
		return protocol.Worker{}, protocol.Errorf(protocol.ErrInvalidArgument, "worker name %q is reserved", name)
	}
	w.Name = name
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
	var lastActivityRaw string
	if w.LastActivityAt != nil && !w.LastActivityAt.IsZero() {
		utc := w.LastActivityAt.UTC()
		w.LastActivityAt = &utc
		lastActivityRaw = formatTime(utc)
	} else {
		w.LastActivityAt = nil
	}

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		taskRound, err := requireTaskOpenRound(ctx, conn, w.TaskID)
		if err != nil {
			return err
		}
		if w.Round <= 0 {
			w.Round = taskRound
		}
		_, err = conn.ExecContext(ctx, "INSERT INTO workers("+workerColumns+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			w.ID, w.TaskID, w.Round, w.Name, string(w.Role), w.ProfileID, w.Driver, w.Model, w.Thinking, w.ForegroundModel, w.NativeSessionID,
			w.WorktreePath, w.BranchName, w.BaseSHA, w.HeadSHA, w.VerifiedSHA, w.AssignedVerifier, w.VerificationOutputDir,
			string(w.Status), w.ReworkCount, w.LastError, lastActivityRaw, formatTime(w.UpdatedAt),
			w.WorktreeRequested, w.WorktreeMode, w.WorktreeScope, w.WorktreeReason, w.TaskRootGitKind, w.TaskRootBranch,
		)
		if isSQLiteConstraint(err) && strings.Contains(strings.ToLower(err.Error()), "unique") {
			return protocol.Errorf(protocol.ErrConflict, "worker %q already exists in task %q round %d", w.Name, w.TaskID, w.Round)
		}
		return err
	})
	if err != nil {
		return protocol.Worker{}, err
	}
	return w, nil
}

func (s *Store) GetWorker(ctx context.Context, id string) (protocol.Worker, error) {
	row := s.db.QueryRowContext(ctx, workerSelect+" WHERE id = ?", id)
	return scanExisting(row, scanWorker, "worker", id)
}

func (s *Store) GetWorkerByName(ctx context.Context, taskID, name string) (protocol.Worker, error) {
	row := s.db.QueryRowContext(ctx, workerSelect+" WHERE task_id = ? AND name = ? ORDER BY round DESC LIMIT 1", taskID, name)
	return scanExisting(row, scanWorker, "worker", name)
}

func (s *Store) ListWorkers(ctx context.Context, taskID string) ([]protocol.Worker, error) {
	return listWorkers(ctx, s.db, taskID)
}

func listWorkers(ctx context.Context, db rowQuerier, taskID string) ([]protocol.Worker, error) {
	return queryRows(ctx, db, scanWorker, workerSelect+" WHERE task_id = ? ORDER BY round ASC, name ASC", taskID)
}

func (s *Store) UpdateWorkerStatus(ctx context.Context, workerID string, status protocol.WorkerStatus, lastError string) error {
	if !status.Valid() {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid worker status %q", status)
	}
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var taskID string
		if err := conn.QueryRowContext(ctx, "SELECT task_id FROM workers WHERE id = ?", workerID).Scan(&taskID); err != nil {
			return mapNotFound(err, "worker", workerID)
		}
		if err := requireTaskOpen(ctx, conn, taskID); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, "UPDATE workers SET status = ?, last_error = ?, updated_at = ? WHERE id = ?",
			string(status), lastError, formatTime(time.Now().UTC()), workerID)
		return err
	})
}

func (s *Store) UpdateWorkerSession(ctx context.Context, workerID, nativeSessionID, profileID, driver, foregroundModel string) error {
	return s.execWorkerUpdate(ctx, workerID, "native_session_id = ?, profile_id = ?, driver = ?, foreground_model = ?, model = CASE WHEN ? = '' THEN model ELSE '' END, thinking = CASE WHEN ? = '' THEN thinking ELSE '' END",
		nativeSessionID, profileID, driver, foregroundModel, profileID, profileID,
	)
}

func (s *Store) UpdateWorkerGitState(ctx context.Context, workerID, worktreePath, branchName, baseSHA, headSHA string) error {
	return s.execWorkerUpdate(ctx, workerID, "worktree_path = ?, branch_name = ?, base_sha = ?, head_sha = ?",
		worktreePath, branchName, baseSHA, headSHA,
	)
}

// SetWorkerWorkspace records the prepared directory and its selection together.
func (s *Store) SetWorkerWorkspace(ctx context.Context, worker protocol.Worker) error {
	return s.execWorkerUpdate(ctx, worker.ID, `worktree_path = ?, branch_name = ?, base_sha = ?, head_sha = ?,
                   worktree_scope = ?, worktree_reason = ?, task_root_git_kind = ?, task_root_branch = ?`,
		worker.WorktreePath, worker.BranchName, worker.BaseSHA, worker.HeadSHA,
		worker.WorktreeScope, worker.WorktreeReason, worker.TaskRootGitKind, worker.TaskRootBranch,
	)
}

// UpdateWorkerVerifiedSHA records or clears the last verified commit SHA for workerID.
func (s *Store) UpdateWorkerVerifiedSHA(ctx context.Context, workerID, sha string) error {
	return s.execWorkerUpdate(ctx, workerID, "verified_sha = ?", strings.TrimSpace(sha))
}

// UpdateWorkerRound updates a worker's collaboration round when promoted into
// a newly reopened round.
func (s *Store) UpdateWorkerRound(ctx context.Context, workerID string, round int) error {
	if round <= 0 {
		return nil
	}
	return s.execWorkerUpdate(ctx, workerID, "round = ?", round)
}

// UpdateWorkerLastActivity persists the worker's latest observed runtime activity timestamp.
func (s *Store) UpdateWorkerLastActivity(ctx context.Context, workerID string, at time.Time) error {
	if strings.TrimSpace(workerID) == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "worker_id is required")
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	return s.execExistingWrite(ctx, "worker", workerID, "UPDATE workers SET last_activity_at = ? WHERE id = ?", formatTime(at), workerID)
}

func (s *Store) UpdateWorkerVerificationOutputDir(ctx context.Context, workerID, dir string) error {
	if strings.TrimSpace(workerID) == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "worker_id is required")
	}
	return s.execExistingWrite(ctx, "worker", workerID, "UPDATE workers SET verification_output_dir = ? WHERE id = ?", strings.TrimSpace(dir), workerID)
}

func (s *Store) execWorkerUpdate(ctx context.Context, id, assignments string, args ...any) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		return execExisting(ctx, conn, "worker", id, "UPDATE workers SET "+assignments+", updated_at = ? WHERE id = ?",
			append(args, formatTime(time.Now().UTC()), id)...)
	})
}

func scanWorker(sc scanner) (protocol.Worker, error) {
	var w protocol.Worker
	var roleRaw, statusRaw, lastActivityRaw, updatedRaw string
	if err := sc.Scan(
		&w.ID, &w.TaskID, &w.Round, &w.Name, &roleRaw, &w.ProfileID, &w.Driver, &w.Model, &w.Thinking, &w.ForegroundModel, &w.NativeSessionID,
		&w.WorktreePath, &w.BranchName, &w.BaseSHA, &w.HeadSHA, &w.VerifiedSHA, &w.AssignedVerifier, &w.VerificationOutputDir,
		&statusRaw, &w.ReworkCount, &w.LastError, &lastActivityRaw, &updatedRaw,
		&w.WorktreeRequested, &w.WorktreeMode, &w.WorktreeScope, &w.WorktreeReason, &w.TaskRootGitKind, &w.TaskRootBranch,
	); err != nil {
		return protocol.Worker{}, err
	}
	w.WorktreeScope = w.WorkspaceScope()
	w.Round = max(w.Round, 1)
	w.Role = protocol.WorkerRole(roleRaw)
	w.Status = protocol.WorkerStatus(statusRaw)
	var err error
	if strings.TrimSpace(lastActivityRaw) != "" {
		ts, perr := parseTime(lastActivityRaw)
		if perr != nil {
			return protocol.Worker{}, perr
		}
		w.LastActivityAt = &ts
	}
	if w.UpdatedAt, err = parseTime(updatedRaw); err != nil {
		return protocol.Worker{}, err
	}
	return w, nil
}

// --- PTY Sessions ---

const ptySessionSelect = `
SELECT pty.id, pty.workspace_id, pty.task_id, pty.command, pty.cwd, pty.cols, pty.rows,
	pty.status, pty.created_at, pty.exit_code, pty.last_local_cwd,
	COALESCE((SELECT tab.id FROM agent_tabs AS tab WHERE tab.pty_session_id = pty.id` + latestAgentTabOrder + `), '')
FROM pty_sessions AS pty`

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

	err := s.execWrite(ctx, `
INSERT INTO pty_sessions(id, workspace_id, task_id, command, cwd, cols, rows, status, created_at, exit_code, last_local_cwd)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.ID, sess.WorkspaceID, nullIfEmpty(sess.TaskID), sess.Command, sess.Cwd, sess.Cols, sess.Rows,
		string(sess.Status), formatTime(sess.CreatedAt), terminalExitCode(sess), sess.LastLocalCwd)
	return sess, err
}

func (s *Store) GetPTYSession(ctx context.Context, id string) (protocol.PTYSession, error) {
	row := s.db.QueryRowContext(ctx, ptySessionSelect+` WHERE pty.id = ?`, id)
	return scanExisting(row, scanPTYSession, "pty_session", id)
}

// ListTrackedPTYs returns running or lost instances for reconciliation with
// the terminal host. The host's inventory establishes which processes are alive.
func (s *Store) ListTrackedPTYs(ctx context.Context) ([]protocol.PTYSession, error) {
	return queryRows(ctx, s.db, scanPTYSession, ptySessionSelect+` WHERE pty.status IN (?, ?) ORDER BY RTRIM(pty.created_at, 'Z'), pty.id`,
		protocol.PTYRunning, protocol.PTYLost)
}

// ListRecentPTYs returns exited or lost instances, newest starts first.
// A positive limit caps the result.
func (s *Store) ListRecentPTYs(ctx context.Context, workspaceID, taskID string, limit int) ([]protocol.PTYSession, error) {
	if limit <= 0 {
		limit = -1
	}
	return queryRows(ctx, s.db, scanPTYSession, ptySessionSelect+` WHERE pty.status IN (?1, ?2)
		AND (?3 = '' OR pty.workspace_id = ?3) AND (?4 = '' OR pty.task_id = ?4)
		ORDER BY RTRIM(pty.created_at, 'Z') DESC, pty.id DESC LIMIT ?5`,
		protocol.PTYExited, protocol.PTYLost, workspaceID, taskID, limit)
}

func (s *Store) UpdatePTYSessionStatus(ctx context.Context, id string, status protocol.PTYStatus) error {
	return s.RecordTerminalState(ctx, protocol.PTYSession{ID: id, Status: status})
}

// RecordTerminalState updates a registered instance without modifying its task
// binding. An exit can confirm a loss, and stale snapshots cannot reopen an instance.
func (s *Store) RecordTerminalState(ctx context.Context, meta protocol.PTYSession) error {
	if !meta.Status.Valid() {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid pty status %q", meta.Status)
	}
	var cols, rows any
	if meta.Cols > 0 && meta.Rows > 0 {
		cols, rows = meta.Cols, meta.Rows
	}
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
UPDATE pty_sessions SET
	status = CASE
		WHEN status = 'exited' OR (status = 'lost' AND ?1 = 'running') THEN status
		ELSE ?1
	END,
	exit_code = COALESCE(exit_code, ?2),
	cols = COALESCE(?3, cols), rows = COALESCE(?4, rows),
	last_local_cwd = COALESCE(NULLIF(?5, ''), last_local_cwd)
WHERE id = ?6`, meta.Status, terminalExitCode(meta), cols, rows, meta.LastLocalCwd, meta.ID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n == 0 {
			return protocol.Errorf(protocol.ErrNotFound, "pty_session %q not found", meta.ID)
		}
		return err
	})
}

func terminalExitCode(sess protocol.PTYSession) *int {
	if sess.Status == protocol.PTYExited && sess.Activity != nil {
		return sess.Activity.ExitCode
	}
	return nil
}

func (s *Store) UpdatePTYSessionSize(ctx context.Context, id string, cols, rows int) error {
	return s.execExistingWrite(ctx, "pty_session", id, "UPDATE pty_sessions SET cols = ?, rows = ? WHERE id = ?", cols, rows, id)
}

func (s *Store) UpdatePTYSessionTaskID(ctx context.Context, id, taskID string) error {
	return s.execExistingWrite(ctx, "pty_session", id, "UPDATE pty_sessions SET task_id = ? WHERE id = ?", nullIfEmpty(strings.TrimSpace(taskID)), id)
}

func scanPTYSession(sc scanner) (protocol.PTYSession, error) {
	var sess protocol.PTYSession
	var taskID sql.NullString
	var exitCode *int
	var statusRaw, createdRaw string
	if err := sc.Scan(
		&sess.ID, &sess.WorkspaceID, &taskID, &sess.Command, &sess.Cwd,
		&sess.Cols, &sess.Rows, &statusRaw, &createdRaw, &exitCode, &sess.LastLocalCwd, &sess.TabID,
	); err != nil {
		return protocol.PTYSession{}, err
	}
	sess.TaskID = taskID.String
	sess.Status = protocol.PTYStatus(statusRaw)
	if exitCode != nil {
		sess.Activity = &protocol.PTYActivity{SessionID: sess.ID, TabID: sess.TabID, ExitCode: exitCode}
		if *exitCode == 0 {
			sess.Activity.State = protocol.AgentTabIdle
		} else {
			sess.Activity.State = protocol.AgentTabError
		}
	}
	var err error
	if sess.CreatedAt, err = parseTime(createdRaw); err != nil {
		return protocol.PTYSession{}, err
	}
	return sess, nil
}

// --- JSON Helpers ---

func encodeStringSlice(v []string) string {
	if len(v) == 0 {
		return "[]"
	}
	// String slices always have a JSON representation.
	b, _ := json.Marshal(v)
	return string(b)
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
