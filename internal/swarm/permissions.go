package swarm

import (
	"cmp"
	"context"
	"crypto/subtle"
	"strings"
	"time"

	"github.com/stillpluto/swarx/internal/policy"
	"github.com/stillpluto/swarx/internal/protocol"
)

// EvaluateWorkerPermission runs the deterministic policy engine + task approval
// mode for a background worker's tool request, records the audit entry in
// permission_requests, and blocks ONLY this worker when verdict is pending ask
// (without blocking concurrent workers).
//
// Invariant: Hard `deny` verdicts are NEVER bypassed by `always_allow`.
func (c *Coordinator) EvaluateWorkerPermission(
	ctx context.Context,
	taskID string,
	workerID string,
	prompt PermissionPrompt,
) (protocol.PermissionRequest, error) {
	task, ws, err := c.loadTaskWorkspace(ctx, taskID)
	if err != nil {
		return protocol.PermissionRequest{}, err
	}
	worker, err := c.store.GetWorker(ctx, workerID)
	if err != nil {
		return protocol.PermissionRequest{}, err
	}
	if worker.TaskID != taskID {
		return protocol.PermissionRequest{}, protocol.Errorf(protocol.ErrInvalidArgument, "worker %q does not belong to task %q", workerID, taskID)
	}

	eng, err := c.policyForRepo(ws.RootPath)
	if err != nil {
		return protocol.PermissionRequest{}, err
	}

	cwd := cmp.Or(prompt.Cwd, worker.WorktreePath, ws.RootPath)
	cmdOrPath := cmp.Or(strings.TrimSpace(prompt.CommandOrPath), strings.TrimSpace(prompt.Command), strings.TrimSpace(prompt.Path), strings.Join(prompt.Paths, ", "), prompt.ToolName)
	toolName := cmp.Or(strings.TrimSpace(prompt.ToolName), string(prompt.Action), "unknown")

	policyReq := policy.Request{
		ToolName:                  toolName,
		Action:                    prompt.Action,
		Command:                   prompt.Command,
		Path:                      prompt.Path,
		Paths:                     prompt.Paths,
		Cwd:                       cwd,
		WorkspaceRoot:             ws.RootPath,
		WorktreePath:              worker.WorktreePath,
		DefaultUserApprovalReason: prompt.DefaultUserApprovalReason,
	}

	ev := eng.EvaluateWithMode(policyReq, task.LeadApprovalMode)
	if prompt.UserApprovalReason != "" && ev.Decision != protocol.DecisionDeny &&
		!(ev.RuleSource == "global" && ev.Verdict == protocol.VerdictAllow) {
		ev.Decision = protocol.DecisionPending
		ev.DecidedBy = ""
		ev.NonDelegable = true
		ev.MatchedRule = "runtime:user-approval-required"
		ev.Reason = prompt.UserApprovalReason
	}
	c.touchWorkerActivity(taskID, workerID, time.Now().UTC(), true)

	permRecord := protocol.PermissionRequest{
		TaskID:        taskID,
		WorkerID:      workerID,
		ToolName:      toolName,
		CommandOrPath: cmdOrPath,
		RawParams:     prompt.RawParams,
		MatchedRule:   ev.MatchedRule,
		Decision:      ev.Decision,
		DecidedBy:     ev.DecidedBy,
		NonDelegable:  ev.NonDelegable,
		Reason:        ev.Reason,
	}

	created, err := c.store.CreatePermissionRequest(ctx, permRecord)
	if err != nil {
		return protocol.PermissionRequest{}, err
	}

	c.events.PublishStream(protocol.StreamPermissionUpdated, taskID, created)

	// Immediately resolved (policy_auto allow/deny, or always_allow for delegable ask).
	if created.Decision.Resolved() {
		return created, nil
	}

	// Pending `ask`: register per-permission waiter channel and block ONLY this worker.
	waitCh := make(chan protocol.PermissionRequest, 1)
	c.mu.Lock()
	c.pendingPerms[created.ID] = waitCh
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.pendingPerms, created.ID)
		c.mu.Unlock()
	}()

	// Re-check task mode in case always_allow was enabled concurrently between
	// EvaluateWithMode and registering waitCh.
	if !created.NonDelegable {
		if freshTask, gerr := c.store.GetTask(ctx, taskID); gerr == nil && freshTask.LeadApprovalMode == protocol.ApprovalAlwaysAllow {
			resolved, rerr := c.store.ResolvePermissionRequest(ctx, created.ID, protocol.DecisionAllow, protocol.DecidedByAlwaysAllow, "auto-approved by always_allow mode")
			if rerr == nil {
				c.events.PublishStream(protocol.StreamPermissionUpdated, taskID, resolved)
				return resolved, nil
			}
			if protocol.IsCode(rerr, protocol.ErrConflict) {
				if already, aerr := c.store.GetPermissionRequest(ctx, created.ID); aerr == nil && already.Decision.Resolved() {
					return already, nil
				}
			}
		}
	}

	_ = c.setWorkerStatus(ctx, taskID, workerID, protocol.WorkerWaitingPermission, "")
	if task.Status == protocol.TaskActive {
		_ = c.setTaskStatus(ctx, taskID, protocol.TaskWaitingConfirmation)
	}

	waitEvent := permissionWaitEvent(created, worker.Name)
	waitEvent.Timestamp = time.Now().UTC()
	c.publishWaitEvent(ctx, waitEvent)

	select {
	case resolved := <-waitCh:
		c.touchWorkerActivity(taskID, workerID, time.Now().UTC(), true)
		// Restore worker status to running if it wasn't stopped externally.
		if w, werr := c.store.GetWorker(context.Background(), workerID); werr == nil && w.Status == protocol.WorkerWaitingPermission {
			_ = c.setWorkerStatus(context.Background(), taskID, workerID, protocol.WorkerRunning, "")
		}
		c.maybeRestoreTaskActive(context.Background(), taskID)
		return resolved, nil
	case <-c.monitorStop:
		return protocol.PermissionRequest{}, context.Canceled
	case <-ctx.Done():
		return protocol.PermissionRequest{}, ctx.Err()
	}
}

// ListPermissions lists permission requests (all audit entries or pending only)
// along with the task's active ApprovalMode.
func (c *Coordinator) ListPermissions(ctx context.Context, taskID string, pendingOnly bool) (protocol.ListPermissionsResponse, error) {
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.ListPermissionsResponse{}, err
	}
	var filter protocol.Decision
	if pendingOnly {
		filter = protocol.DecisionPending
	}
	perms, err := c.store.ListPermissionRequests(ctx, taskID, filter)
	if err != nil {
		return protocol.ListPermissionsResponse{}, err
	}
	return protocol.ListPermissionsResponse{
		TaskID:      taskID,
		Mode:        task.LeadApprovalMode,
		Permissions: perms,
	}, nil
}

// ApprovePermission resolves a pending permission request after verifying the
// caller's authorization against the task's ApprovalMode and NonDelegable flag.
func (c *Coordinator) ApprovePermission(
	ctx context.Context,
	taskID string,
	permID string,
	req protocol.ApprovePermissionRequest,
) (protocol.ApprovePermissionResponse, error) {
	if !req.Decision.Resolved() {
		return protocol.ApprovePermissionResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "decision must be 'allow' or 'deny', got %q", req.Decision)
	}
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.ApprovePermissionResponse{}, err
	}
	perm, err := c.store.GetPermissionRequest(ctx, permID)
	if err != nil {
		return protocol.ApprovePermissionResponse{}, err
	}
	if perm.TaskID != taskID {
		return protocol.ApprovePermissionResponse{}, protocol.Errorf(protocol.ErrNotFound, "permission %q not found in task %q", permID, taskID)
	}

	actor := "user"
	switch req.DecidedBy {
	case "", protocol.DecidedByUser:
		actor = "user"
	case protocol.DecidedByLeadDelegated:
		actor = "lead"
	case protocol.DecidedByAlwaysAllow:
		// Manual API callers cannot spoof always_allow; treat as lead if requested.
		actor = "lead"
	default:
		return protocol.ApprovePermissionResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid decided_by %q for manual approval", req.DecidedBy)
	}

	decidedBy, err := policy.CanResolvePending(actor, task.LeadApprovalMode, perm.NonDelegable)
	if err != nil {
		return protocol.ApprovePermissionResponse{}, err
	}

	resolved, err := c.store.ResolvePermissionRequest(ctx, permID, req.Decision, decidedBy, req.Reason)
	if err != nil {
		return protocol.ApprovePermissionResponse{}, err
	}

	c.touchTaskActivity(taskID)
	c.resolveAndPublishPermission(ctx, taskID, resolved)
	c.maybeRestoreTaskActive(ctx, taskID)

	return protocol.ApprovePermissionResponse{Permission: resolved}, nil
}

// SetApprovalMode dynamically toggles a task's lead_approval_mode (`manual`,
// `lead_delegated`, or `always_allow`). When switching into `always_allow`,
// all pending delegable requests are immediately resolved with
// decided_by="always_allow" and their blocked workers resume. Hard-denied and
// non-delegable requests are NEVER bypassed.
func (c *Coordinator) SetApprovalMode(
	ctx context.Context,
	taskID string,
	req protocol.SetApprovalModeRequest,
) (protocol.SetApprovalModeResponse, error) {
	if !req.Mode.Valid() {
		return protocol.SetApprovalModeResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid approval mode %q", req.Mode)
	}
	if strings.ToLower(strings.TrimSpace(req.UpdatedBy)) != protocol.MemberUser {
		return protocol.SetApprovalModeResponse{}, protocol.NewError(protocol.ErrForbidden, "only the user may change approval mode")
	}
	if _, err := c.store.GetTask(ctx, taskID); err != nil {
		return protocol.SetApprovalModeResponse{}, err
	}
	if err := c.store.UpdateTaskApprovalMode(ctx, taskID, req.Mode); err != nil {
		return protocol.SetApprovalModeResponse{}, err
	}

	var autoResolved []protocol.PermissionRequest
	if req.Mode == protocol.ApprovalAlwaysAllow {
		pending, err := c.store.ListPermissionRequests(ctx, taskID, protocol.DecisionPending)
		if err != nil {
			return protocol.SetApprovalModeResponse{}, err
		}
		for _, p := range pending {
			if p.NonDelegable {
				continue
			}
			resolved, rerr := c.store.ResolvePermissionRequest(
				ctx,
				p.ID,
				protocol.DecisionAllow,
				protocol.DecidedByAlwaysAllow,
				"auto-approved after switching task to always_allow mode",
			)
			if rerr != nil {
				// Ignore conflict if resolved concurrently.
				if protocol.IsCode(rerr, protocol.ErrConflict) {
					continue
				}
				return protocol.SetApprovalModeResponse{}, rerr
			}
			autoResolved = append(autoResolved, resolved)
			c.resolveAndPublishPermission(ctx, taskID, resolved)
		}
		c.maybeRestoreTaskActive(ctx, taskID)
	}

	c.touchTaskActivity(taskID)
	updatedTask, err := c.publishTaskUpdated(ctx, taskID)
	if err != nil {
		return protocol.SetApprovalModeResponse{}, err
	}

	return protocol.SetApprovalModeResponse{
		Task:         updatedTask,
		AutoResolved: autoResolved,
	}, nil
}

func (c *Coordinator) resolveAndPublishPermission(ctx context.Context, taskID string, resolved protocol.PermissionRequest) {
	delivered := c.deliverPermissionResolution(resolved)
	c.events.PublishStream(protocol.StreamPermissionUpdated, taskID, resolved)
	if !delivered && resolved.Decision == protocol.DecisionAllow {
		if w, err := c.store.GetWorker(ctx, resolved.WorkerID); err == nil && w.Status == protocol.WorkerStopped {
			c.reviveWorkerAsync(taskID, w.ID, "permission_approved")
		}
	}
}

func (c *Coordinator) deliverPermissionResolution(resolved protocol.PermissionRequest) bool {
	c.mu.Lock()
	ch, ok := c.pendingPerms[resolved.ID]
	c.mu.Unlock()
	if ok {
		select {
		case ch <- resolved:
		default:
		}
		return true
	}
	return false
}

func (c *Coordinator) policyForRepo(repoRoot string) (*policy.Engine, error) {
	return policy.Load(policy.LoadOptions{
		GlobalPath:    c.cfg.GlobalPolicyPath,
		DisableGlobal: c.cfg.DisableGlobalConfig,
		RepoRoot:      repoRoot,
		HomeDir:       c.cfg.HomeDir,
	})
}

// GetPolicyDefaults returns the effective default approval mode and lead merge
// authorization resolved for workspacePath (repo > global > baseline).
func (c *Coordinator) GetPolicyDefaults(_ context.Context, workspacePath string) (protocol.PolicyDefaultsResponse, error) {
	ws := strings.TrimSpace(workspacePath)
	eng, err := c.policyForRepo(ws)
	if err != nil {
		return protocol.PolicyDefaultsResponse{}, err
	}
	defs := eng.EffectiveDefaults()
	return protocol.PolicyDefaultsResponse{
		WorkspacePath:        ws,
		ApprovalMode:         defs.ApprovalMode,
		ApprovalModeSource:   defs.ApprovalModeSource,
		AllowLeadMerge:       defs.AllowLeadMerge,
		AllowLeadMergeSource: defs.AllowLeadMergeSource,
	}, nil
}

// ValidateWorkerToken checks whether token matches the issued secret for
// workerID (used by daemon middleware to isolate restricted worker requests).
func (c *Coordinator) ValidateWorkerToken(workerID, token string) bool {
	if workerID == "" || token == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	expected, ok := c.workerTokens[workerID]
	if !ok || expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(token)) == 1
}

// WorkerToken returns the issued secret token for workerID (intended for
// daemon wiring and testing).
func (c *Coordinator) WorkerToken(workerID string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	tok, ok := c.workerTokens[workerID]
	return tok, ok && tok != ""
}
