package mcp

import (
	"context"
	"encoding/json"
	"os"
	"strings"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func resolveMCPTaskID(taskID string) string {
	if trimmed := strings.TrimSpace(taskID); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(os.Getenv("SWARX_TASK_ID"))
}

// LeadToolNames returns the names exposed by the lead MCP server.
func LeadToolNames() []string {
	s := &Server{tools: make(map[string]registeredTool)}
	s.registerLeadTools()
	names := make([]string, 0, len(s.toolList))
	for _, tool := range s.toolList {
		names = append(names, tool.Name)
	}
	return names
}

func (s *Server) registerLeadTools() {
	s.registerTool(Tool{
		Name:        "swarm_list_profiles",
		Description: "List authorized member presets and runtime ACP model choices for a workspace or task.",
		InputSchema: objectSchema(map[string]any{
			"workspace_path": strProp("Project root directory path."),
			"task_id":        strProp("Optional task ID to apply task-level profile allowlist."),
			"lead_agent":     strProp("Pass the foreground client identifier (e.g. codex or agy) to include self before creating a task. For an existing task, omit to use its lead."),
			"task_allowlist": strArrayProp("Optional profile ID allowlist filter."),
			"refresh":        boolProp("Re-query authorized ACP drivers for model choices."),
			"include_detect": boolProp("Include locally installed unauthorized CLI candidates."),
		}, nil),
	}, s.handleSwarmListProfiles)

	s.registerTool(Tool{
		Name:        "swarm_create_task",
		Description: "Create a new Swarx collaborative task in a workspace. Task approval and merge defaults come strictly from user policy.yaml configuration (never set by foreground LLM).",
		InputSchema: objectSchema(map[string]any{
			"workspace_path":   strProp("Project root directory path (defaults to server working directory)."),
			"reuse_task_id":    strProp("Upgrade an existing open or completed task in place. A failed or cancelled task returns a conflict. Defaults to SWARX_TASK_ID when forwarded."),
			"title":            strProp("Short human-readable task title."),
			"goal":             strProp("Detailed task goal and acceptance criteria."),
			"conventions":      strArrayProp("Project conventions and constraints workers must follow."),
			"allowed_profiles": strArrayProp("Task-scoped profile ID allowlist."),
			"lead_agent":       strProp("Pass the foreground client identifier (e.g. codex or agy) for a new task unless configured on the MCP server. Omit when upgrading a hosted task to keep its lead."),
			"lead_profile":     strProp("Optional foreground lead profile ID."),
			"worktree_mode":    enumProp("Git worktree strategy for workers.", "auto", "on", "off"),
			"rework_limit":     intProp("Maximum consecutive verification failures before escalating to lead (default 3)."),
		}, []string{"title", "goal"}),
	}, s.handleSwarmCreateTask)

	s.registerTool(Tool{
		Name:        "swarm_spawn",
		Description: "Spawn a worker with an allowed profile_id or an agent and exact catalog model ID.",
		InputSchema: objectSchema(map[string]any{
			"task_id":          strProp("Task ID."),
			"name":             strProp("Short unique worker name within the task."),
			"role":             enumProp("Worker role.", "fixer", "verifier", "general"),
			"profile_id":       strProp("Allowlisted profile ID from swarm_list_profiles."),
			"agent":            strProp("Authorized driver for a direct catalog selection."),
			"model":            strProp("Exact catalog model ID. Supply with agent instead of profile_id."),
			"thinking":         strProp("Optional ACP thinking level for a direct catalog selection."),
			"verify_paths":     strArrayProp("Literal project-relative input files or directories, including dependencies, for shared-workspace verification. Omit to verify the whole workspace."),
			"foreground_model": strProp("For synthesized self, pass the model ID from the active foreground turn. Read it locally in the foreground shell with swarx current-model --lead-agent codex (or agy)."),
			"brief":            strProp("Assignment brief stating ownership, boundaries, and acceptance criteria."),
			"worktree":         enumProp("Override worktree mode for this worker. Omit to inherit the task mode.", "auto", "on", "off"),
			"verifier":         strProp("Optional paired verifier worker name for verification routing."),
		}, []string{"task_id", "name", "role", "brief"}),
	}, s.handleSwarmSpawn)

	s.registerTool(Tool{
		Name:        "swarm_wait",
		Description: "Block until the next actionable swarm event (permission_requested, clarification_requested, rework_escalated, merge_conflict, ready_for_lead, board_message, monitor_ping) or timeout heartbeat. When since_seq is omitted, the server deduplicates by the lead cursor and does not replay already-processed events.",
		InputSchema: objectSchema(map[string]any{
			"task_id":         strProp("Task ID."),
			"since_seq":       intProp("Only return events after this board sequence number (omit to let the server resume from the lead cursor without replaying processed events)."),
			"timeout_seconds": intProp("Maximum seconds to wait before returning a heartbeat event."),
		}, []string{"task_id"}),
	}, s.handleSwarmWait)

	s.registerTool(Tool{
		Name:        "swarm_status",
		Description: "Fetch the current task snapshot, including pending permissions and each worker's working directory and recorded worktree decision.",
		InputSchema: objectSchema(map[string]any{
			"task_id": strProp("Task ID."),
		}, []string{"task_id"}),
	}, s.handleSwarmStatus)

	s.registerTool(Tool{
		Name:        "swarm_board",
		Description: "Read append-only message board posts for a task without advancing the lead's read cursor.",
		InputSchema: objectSchema(map[string]any{
			"task_id":   strProp("Task ID."),
			"since_seq": intProp("Only return posts after this board sequence number."),
			"seqs":      intArrayProp("Optional list of specific board sequence numbers to fetch (cannot be combined with since_seq)."),
			"limit":     intProp("Maximum number of posts to return."),
		}, []string{"task_id"}),
	}, s.handleSwarmBoard)

	s.registerTool(Tool{
		Name:        "swarm_inbox",
		Description: "Fetch unread board posts, pending permission requests, and waiting merge conflicts for the lead (or specified member).",
		InputSchema: objectSchema(map[string]any{
			"task_id":   strProp("Task ID."),
			"member_id": strProp("Member ID to fetch inbox for (defaults to 'lead')."),
		}, []string{"task_id"}),
	}, s.handleSwarmInbox)

	s.registerTool(Tool{
		Name:        "swarm_assign",
		Description: "Give one available member in the current task round a new implementation or independent review deliverable. Include the deliverable and acceptance criteria in body. Use swarm_post for coordination or follow-up on existing work.",
		InputSchema: objectSchema(map[string]any{
			"task_id":         strProp("Task ID."),
			"member":          strProp("One available member name or ID in the current task round."),
			"assignment_type": enumProp("Type of deliverable.", "implementation", "review"),
			"body":            strProp("Deliverable and acceptance criteria."),
			"ref_sha":         strProp("Optional Git commit SHA reference for an implementation assignment. Swarx records the current workspace version for a review assignment."),
		}, []string{"task_id", "member", "assignment_type", "body"}),
	}, s.handleSwarmAssign)

	s.registerTool(Tool{
		Name:        "swarm_post",
		Description: "Post to the task board as the foreground lead. Use progress for coordination or follow-up, and swarm_assign to give an existing member a new deliverable.",
		InputSchema: objectSchema(map[string]any{
			"task_id":         strProp("Task ID."),
			"body":            strProp("Message body."),
			"recipients":      strArrayProp("Only recipients control routing and wakeups. An assignment requires one available current worker name or ID. Other posts accept worker names/IDs, lead, user, all, verifiers, fixers or generals. Omit for a board-only note. Body @names are plain text."),
			"kind":            enumProp("Board post kind (defaults to 'progress').", "brief", "progress", "assignment", "clarification", "reply", "escalation", "monitor_ping"),
			"assignment_type": enumProp("Required for an assignment. Choose implementation for a new change or review for independent review.", "implementation", "review"),
			"ref_sha":         strProp("Optional Git commit SHA reference for a message or implementation assignment. Swarx records the current workspace version for a review assignment."),
			"metadata":        map[string]any{"type": "object", "description": "Optional structured metadata."},
		}, []string{"task_id", "body"}),
	}, s.handleSwarmPost)

	s.registerTool(Tool{
		Name:        "swarm_reply",
		Description: "Reply to a worker's clarification question and resume the blocked worker.",
		InputSchema: objectSchema(map[string]any{
			"task_id":      strProp("Task ID."),
			"body":         strProp("Clarification answer."),
			"worker_id":    strProp("Target worker ID."),
			"worker_name":  strProp("Target worker name."),
			"reply_to_seq": intProp("Optional clarification board post sequence number."),
		}, []string{"task_id", "body"}),
	}, s.handleSwarmReply)

	s.registerTool(Tool{
		Name:        "swarm_approve",
		Description: "Resolve a pending delegable permission request as the delegated foreground lead (subject to task lead_approval_mode).",
		InputSchema: objectSchema(map[string]any{
			"task_id":       strProp("Task ID."),
			"permission_id": strProp("Pending permission request ID."),
			"decision":      enumProp("Approval decision.", "allow", "deny"),
			"reason":        strProp("Brief audit reason for the decision."),
		}, []string{"task_id", "permission_id", "decision"}),
	}, s.handleSwarmApprove)

	s.registerTool(Tool{
		Name:        "swarm_merge",
		Description: "Merge a verified worker worktree branch into the main branch/workspace (requires explicit user allow_lead_merge authorization).",
		InputSchema: objectSchema(map[string]any{
			"task_id":       strProp("Task ID."),
			"worker_id":     strProp("Target worker ID."),
			"worker_name":   strProp("Target worker name."),
			"expected_sha":  strProp("Expected verified HEAD commit SHA to guard against drift."),
			"cleanup_after": boolProp("Clean up temporary worktree and branch after confirmed merge."),
		}, []string{"task_id"}),
	}, s.handleSwarmMerge)

	s.registerTool(Tool{
		Name:        "swarm_worker",
		Description: "Manage an existing worker: stop a running/waiting worker, retry a failed/stopped worker, or switch its profile.",
		InputSchema: objectSchema(map[string]any{
			"task_id":    strProp("Task ID."),
			"worker_id":  strProp("Target worker ID or name."),
			"action":     enumProp("Worker management action.", "stop", "retry", "switch_profile"),
			"profile_id": strProp("New allowlisted profile ID (required when action is 'switch_profile')."),
			"reason":     strProp("Optional reason (for 'stop' or 'switch_profile')."),
			"prompt":     strProp("Optional follow-up prompt (for 'retry')."),
		}, []string{"task_id", "worker_id", "action"}),
	}, s.handleSwarmWorker)

	s.registerTool(Tool{
		Name:        "swarm_complete",
		Description: "Complete a task after reviewing persisted board evidence. Without an explicit interruption the daemon rejects active workers or unresolved submissions.",
		InputSchema: objectSchema(map[string]any{
			"task_id":        strProp("Task ID."),
			"summary":        strProp("Final delivery summary."),
			"accept_submits": intArrayProp("Pending submission sequence numbers routed to the lead without a dedicated verifier. Read each post with swarm_board before accepting. Requires reason."),
			"interrupt":      boolProp("Explicitly end the task while members or submissions remain unresolved. Requires reason."),
			"reason":         strProp("Reason for the explicit acceptance or interruption."),
			"cleanup_forced": boolProp("Force clean up remaining temporary worktrees."),
		}, []string{"task_id"}),
	}, s.handleSwarmComplete)

	s.registerTool(Tool{
		Name:        "swarm_reopen",
		Description: "Reopen a completed task for a new collaboration round while preserving prior-round history and isolating same-name workers.",
		InputSchema: objectSchema(map[string]any{
			"task_id":     strProp("Task ID."),
			"reason":      strProp("Optional reason for starting the new collaboration round."),
			"title":       strProp("Optional updated task title for the new round."),
			"goal":        strProp("Optional updated task goal for the new round."),
			"conventions": strArrayProp("Optional updated project conventions for the new round."),
		}, []string{"task_id"}),
	}, s.handleSwarmReopen)
}

func (s *Server) handleSwarmListProfiles(ctx context.Context, raw json.RawMessage) (any, error) {
	var req protocol.ListProfilesRequest
	if err := decodeArgs(raw, &req); err != nil {
		return nil, err
	}
	req.IncludeModels = true
	req.TaskID = resolveMCPTaskID(req.TaskID)
	if req.TaskID == "" {
		if req.WorkspacePath == "" {
			req.WorkspacePath = s.cfg.DefaultWorkspacePath
		}
		if req.LeadAgent == "" {
			req.LeadAgent = s.cfg.DefaultLeadAgent
		}
	}
	return s.backend.ListProfiles(ctx, req)
}

func (s *Server) handleSwarmCreateTask(ctx context.Context, raw json.RawMessage) (any, error) {
	var req protocol.CreateTaskRequest
	if err := decodeArgs(raw, &req); err != nil {
		return nil, err
	}
	if req.LeadApprovalMode != "" || req.AllowLeadMerge || (req.AllowLeadMergeOverride != nil && *req.AllowLeadMergeOverride) {
		return nil, protocol.NewError(protocol.ErrForbidden, "foreground lead cannot set lead_approval_mode or allow_lead_merge via MCP; configure default_approval_mode / default_allow_lead_merge in policy.yaml or ask the user to run swarx approve-mode")
	}
	if req.WorkspacePath == "" {
		req.WorkspacePath = s.cfg.DefaultWorkspacePath
	}
	req.ReuseTaskID = resolveMCPTaskID(req.ReuseTaskID)
	if req.ReuseTaskID == "" && req.LeadAgent == "" {
		req.LeadAgent = s.cfg.DefaultLeadAgent
	}
	if strings.TrimSpace(req.WorkspacePath) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "workspace_path is required")
	}
	if strings.TrimSpace(req.Title) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "title is required")
	}
	if strings.TrimSpace(req.Goal) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "goal is required")
	}
	if req.WorktreeMode != "" && !req.WorktreeMode.Valid() {
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid worktree_mode %q", req.WorktreeMode)
	}
	return s.backend.CreateTask(ctx, req)
}

func (s *Server) handleSwarmSpawn(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		TaskID          string                `json:"task_id"`
		Name            string                `json:"name"`
		Role            protocol.WorkerRole   `json:"role"`
		ProfileID       string                `json:"profile_id"`
		VerifyPaths     []string              `json:"verify_paths"`
		Profile         string                `json:"profile"` // ergonomic alias
		Agent           string                `json:"agent"`
		Model           string                `json:"model"`
		Thinking        string                `json:"thinking"`
		ForegroundModel string                `json:"foreground_model"`
		Brief           string                `json:"brief"`
		Worktree        protocol.WorktreeMode `json:"worktree"`
		Verifier        string                `json:"verifier"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	args.TaskID = resolveMCPTaskID(args.TaskID)
	if args.ProfileID == "" {
		args.ProfileID = args.Profile
	}
	if args.TaskID == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	if strings.TrimSpace(args.Name) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "name is required")
	}
	if !args.Role.Valid() {
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid role %q", args.Role)
	}
	if strings.TrimSpace(args.ProfileID) == "" && (args.Agent == "" || args.Model == "") {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "profile_id or both agent and model are required")
	}
	if strings.TrimSpace(args.Brief) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "brief is required")
	}
	if args.Worktree != "" && !args.Worktree.Valid() {
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid worktree mode %q", args.Worktree)
	}
	return s.backend.SpawnWorker(ctx, args.TaskID, protocol.SpawnWorkerRequest{
		Name:            args.Name,
		VerifyPaths:     args.VerifyPaths,
		Role:            args.Role,
		ProfileID:       args.ProfileID,
		Agent:           args.Agent,
		Model:           args.Model,
		Thinking:        args.Thinking,
		ForegroundModel: strings.TrimSpace(args.ForegroundModel),
		Brief:           args.Brief,
		Worktree:        args.Worktree,
		Verifier:        strings.TrimSpace(args.Verifier),
	})
}

func (s *Server) handleSwarmWait(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		TaskID         string `json:"task_id"`
		SinceSeq       int64  `json:"since_seq"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	args.TaskID = resolveMCPTaskID(args.TaskID)
	if args.TaskID == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	return s.backend.Wait(ctx, args.TaskID, protocol.WaitRequest{
		SinceSeq:       args.SinceSeq,
		TimeoutSeconds: args.TimeoutSeconds,
	})
}

func (s *Server) handleSwarmStatus(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		TaskID string `json:"task_id"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	args.TaskID = resolveMCPTaskID(args.TaskID)
	if args.TaskID == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	return s.backend.GetTask(ctx, args.TaskID)
}

func (s *Server) handleSwarmBoard(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		TaskID   string  `json:"task_id"`
		SinceSeq int64   `json:"since_seq"`
		Seqs     []int64 `json:"seqs"`
		Limit    int     `json:"limit"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	args.TaskID = resolveMCPTaskID(args.TaskID)
	if args.TaskID == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	if err := validateBoardSeqs(args.Seqs, args.SinceSeq); err != nil {
		return nil, err
	}
	return s.backend.ListBoard(ctx, args.TaskID, client.ListBoardOptions{
		SinceSeq: args.SinceSeq,
		Seqs:     args.Seqs,
		Limit:    args.Limit,
	})
}

func (s *Server) handleSwarmInbox(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		TaskID   string `json:"task_id"`
		MemberID string `json:"member_id"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	args.TaskID = resolveMCPTaskID(args.TaskID)
	if args.TaskID == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	if args.MemberID == "" {
		args.MemberID = protocol.MemberLead
	}
	return s.backend.Inbox(ctx, args.TaskID, args.MemberID)
}

func (s *Server) handleSwarmAssign(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		TaskID         string                  `json:"task_id"`
		Member         string                  `json:"member"`
		AssignmentType protocol.AssignmentType `json:"assignment_type"`
		Body           string                  `json:"body"`
		RefSHA         string                  `json:"ref_sha"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	args.TaskID = resolveMCPTaskID(args.TaskID)
	if args.TaskID == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	if strings.TrimSpace(args.Member) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "member is required")
	}
	if !args.AssignmentType.Valid() {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "assignment_type must be implementation or review")
	}
	if strings.TrimSpace(args.Body) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "body is required")
	}
	return s.backend.PostMessage(ctx, args.TaskID, protocol.PostMessageRequest{
		AuthorID:       protocol.MemberLead,
		Kind:           protocol.PostAssignment,
		AssignmentType: args.AssignmentType,
		Recipients:     []string{args.Member},
		Body:           args.Body,
		RefSHA:         args.RefSHA,
	})
}

func (s *Server) handleSwarmPost(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		TaskID         string                  `json:"task_id"`
		Kind           protocol.PostKind       `json:"kind"`
		AssignmentType protocol.AssignmentType `json:"assignment_type"`
		Recipients     []string                `json:"recipients"`
		RefSHA         string                  `json:"ref_sha"`
		Body           string                  `json:"body"`
		Metadata       map[string]any          `json:"metadata"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	args.TaskID = resolveMCPTaskID(args.TaskID)
	if args.TaskID == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	if strings.TrimSpace(args.Body) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "body is required")
	}
	kind := args.Kind
	if kind == "" {
		kind = protocol.PostProgress
	}
	if !kind.Valid() {
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid post kind %q", kind)
	}
	return s.backend.PostMessage(ctx, args.TaskID, protocol.PostMessageRequest{
		AuthorID:       protocol.MemberLead,
		Kind:           kind,
		AssignmentType: args.AssignmentType,
		Recipients:     args.Recipients,
		RefSHA:         args.RefSHA,
		Body:           args.Body,
		Metadata:       args.Metadata,
	})
}

func (s *Server) handleSwarmReply(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		TaskID     string `json:"task_id"`
		WorkerID   string `json:"worker_id"`
		WorkerName string `json:"worker_name"`
		ReplyToSeq int64  `json:"reply_to_seq"`
		Body       string `json:"body"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	args.TaskID = resolveMCPTaskID(args.TaskID)
	if args.TaskID == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	if strings.TrimSpace(args.Body) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "body is required")
	}
	return s.backend.Reply(ctx, args.TaskID, protocol.ReplyRequest{
		AuthorID:   protocol.MemberLead,
		WorkerID:   args.WorkerID,
		WorkerName: args.WorkerName,
		ReplyToSeq: args.ReplyToSeq,
		Body:       args.Body,
	})
}

func (s *Server) handleSwarmApprove(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		TaskID       string            `json:"task_id"`
		PermissionID string            `json:"permission_id"`
		Decision     protocol.Decision `json:"decision"`
		Reason       string            `json:"reason"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	args.TaskID = resolveMCPTaskID(args.TaskID)
	if args.TaskID == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	if strings.TrimSpace(args.PermissionID) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "permission_id is required")
	}
	if !args.Decision.Resolved() {
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "decision must be 'allow' or 'deny', got %q", args.Decision)
	}
	// Always stamp DecidedByLeadDelegated so the daemon enforces task approval mode
	// and preserves an accurate audit trail (never spoofing DecidedByUser).
	return s.backend.ApprovePermission(ctx, args.TaskID, args.PermissionID, protocol.ApprovePermissionRequest{
		Decision:  args.Decision,
		DecidedBy: protocol.DecidedByLeadDelegated,
		Reason:    args.Reason,
	})
}

func (s *Server) handleSwarmMerge(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		TaskID       string `json:"task_id"`
		WorkerID     string `json:"worker_id"`
		WorkerName   string `json:"worker_name"`
		ExpectedSHA  string `json:"expected_sha"`
		CleanupAfter bool   `json:"cleanup_after"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	args.TaskID = resolveMCPTaskID(args.TaskID)
	if args.TaskID == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	// Always stamp Actor=lead (and never AllowLeadFlag) so daemon enforces
	// explicit user authorization (task.AllowLeadMerge).
	return s.backend.Merge(ctx, args.TaskID, protocol.MergeRequest{
		WorkerID:     args.WorkerID,
		WorkerName:   args.WorkerName,
		ExpectedSHA:  args.ExpectedSHA,
		Actor:        protocol.MemberLead,
		CleanupAfter: args.CleanupAfter,
	})
}

func (s *Server) handleSwarmWorker(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		TaskID    string `json:"task_id"`
		WorkerID  string `json:"worker_id"`
		Action    string `json:"action"`
		ProfileID string `json:"profile_id"`
		Reason    string `json:"reason"`
		Prompt    string `json:"prompt"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	args.TaskID = resolveMCPTaskID(args.TaskID)
	if args.TaskID == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	if strings.TrimSpace(args.WorkerID) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "worker_id is required")
	}
	switch args.Action {
	case "stop":
		return s.backend.StopWorker(ctx, args.TaskID, args.WorkerID, protocol.StopWorkerRequest{
			Reason: args.Reason,
		})
	case "retry":
		return s.backend.RetryWorker(ctx, args.TaskID, args.WorkerID, protocol.RetryWorkerRequest{
			Prompt: args.Prompt,
		})
	case "switch_profile":
		if strings.TrimSpace(args.ProfileID) == "" {
			return nil, protocol.NewError(protocol.ErrInvalidArgument, "profile_id is required for switch_profile")
		}
		return s.backend.SwitchProfile(ctx, args.TaskID, args.WorkerID, protocol.SwitchProfileRequest{
			ProfileID: args.ProfileID,
			Reason:    args.Reason,
		})
	default:
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid action %q (want stop, retry, or switch_profile)", args.Action)
	}
}

func (s *Server) handleSwarmComplete(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		TaskID        string  `json:"task_id"`
		Summary       string  `json:"summary"`
		AcceptSubmits []int64 `json:"accept_submits"`
		Interrupt     bool    `json:"interrupt"`
		Reason        string  `json:"reason"`
		CleanupForced bool    `json:"cleanup_forced"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	args.TaskID = resolveMCPTaskID(args.TaskID)
	if args.TaskID == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	return s.backend.CompleteTask(ctx, args.TaskID, protocol.CompleteTaskRequest{
		Summary:       args.Summary,
		AcceptSubmits: args.AcceptSubmits,
		Interrupt:     args.Interrupt,
		Reason:        args.Reason,
		CleanupForced: args.CleanupForced,
	})
}

func (s *Server) handleSwarmReopen(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		TaskID      string   `json:"task_id"`
		Reason      string   `json:"reason"`
		Title       string   `json:"title"`
		Goal        string   `json:"goal"`
		Conventions []string `json:"conventions"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	args.TaskID = resolveMCPTaskID(args.TaskID)
	if args.TaskID == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	return s.backend.ReopenTask(ctx, args.TaskID, protocol.ReopenTaskRequest{
		Title:       args.Title,
		Goal:        args.Goal,
		Conventions: args.Conventions,
		Reason:      args.Reason,
	})
}

// --- JSON Schema Helpers ---

func objectSchema(props map[string]any, required []string) map[string]any {
	s := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func boolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func intProp(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func strArrayProp(desc string) map[string]any {
	return map[string]any{
		"type":        "array",
		"description": desc,
		"items":       map[string]any{"type": "string"},
	}
}

func intArrayProp(desc string) map[string]any {
	return map[string]any{
		"type":        "array",
		"description": desc,
		"items":       map[string]any{"type": "integer"},
	}
}

func validateBoardSeqs(seqs []int64, sinceSeq int64) error {
	if len(seqs) > 0 && sinceSeq > 0 {
		return protocol.NewError(protocol.ErrInvalidArgument, "seqs and since_seq cannot be used together")
	}
	for _, seq := range seqs {
		if seq <= 0 {
			return protocol.NewError(protocol.ErrInvalidArgument, "seqs must contain positive integers")
		}
	}
	return nil
}

func enumProp(desc string, values ...string) map[string]any {
	return map[string]any{
		"type":        "string",
		"description": desc,
		"enum":        values,
	}
}
