package mcp

import (
	"context"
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

type leadTaskArgs struct {
	TaskID string `json:"task_id" mcp:"Task ID." required:"true"`
}

func (args *leadTaskArgs) resolveTask() error {
	args.TaskID = resolveMCPTaskID(args.TaskID)
	if args.TaskID == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	return nil
}

// LeadToolNames returns the names exposed by the lead MCP server.
func LeadToolNames() []string {
	s := &Server{cfg: Config{Mode: ModeLead}}
	s.registerLeadTools()
	names := make([]string, 0, len(s.tools))
	for _, tool := range s.tools {
		names = append(names, tool.Name)
	}
	return names
}

func (s *Server) registerLeadTools() {
	registerTool(s, "swarm_list_profiles", "List authorized member presets and runtime ACP model choices for a workspace or task.",
		func(ctx context.Context, req struct {
			WorkspacePath string   `json:"workspace_path,omitempty" mcp:"Project root directory path."`
			TaskID        string   `json:"task_id,omitempty" mcp:"Optional task ID to apply task-level profile allowlist."`
			LeadAgent     string   `json:"lead_agent,omitempty" mcp:"Pass the foreground client identifier (e.g. codex or agy) to include self before creating a task. For an existing task, omit to use its lead."`
			TaskAllowlist []string `json:"task_allowlist,omitempty" mcp:"Optional profile ID allowlist filter."`
			IncludeDetect bool     `json:"include_detect,omitempty" mcp:"Include locally installed unauthorized CLI candidates."`
			Refresh       bool     `json:"refresh,omitempty" mcp:"Re-query authorized ACP drivers for model choices."`
			IncludeModels bool     `json:"include_models,omitempty"`
		}) (any, error) {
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
			return s.backend.ListProfiles(ctx, protocol.ListProfilesRequest(req))
		})

	registerTool(s, "swarm_create_task", "Create a new Swarx collaborative task in a workspace. Task approval and merge defaults come strictly from user policy.yaml configuration (never set by foreground LLM).",
		func(ctx context.Context, req struct {
			LeadSource             string                `json:"-"` // Set by the daemon from the calling foreground session.
			WorkspacePath          string                `json:"workspace_path" mcp:"Project root directory path (defaults to server working directory)."`
			Title                  string                `json:"title" mcp:"Short human-readable task title." required:"true"`
			Goal                   string                `json:"goal" mcp:"Detailed task goal and acceptance criteria." required:"true"`
			Conventions            []string              `json:"conventions,omitempty" mcp:"Project conventions and constraints workers must follow."`
			AllowedProfiles        []string              `json:"allowed_profiles,omitempty" mcp:"Task-scoped profile ID allowlist."`
			LeadAgent              string                `json:"lead_agent" mcp:"Pass the foreground client identifier (e.g. codex or agy) for a new task unless configured on the MCP server. Omit when upgrading a hosted task to keep its lead."`
			LeadProfile            string                `json:"lead_profile,omitempty" mcp:"Optional foreground lead profile ID."`
			LeadApprovalMode       protocol.ApprovalMode `json:"lead_approval_mode,omitempty"`
			AllowLeadMerge         bool                  `json:"allow_lead_merge,omitempty"`
			AllowLeadMergeOverride *bool                 `json:"allow_lead_merge_override,omitempty"`
			WorktreeMode           protocol.WorktreeMode `json:"worktree_mode,omitempty" mcp:"Git worktree strategy for workers." enum:"auto,on,off"`
			ReworkLimit            int                   `json:"rework_limit,omitempty" mcp:"Maximum consecutive verification failures before escalating to lead (default 3)."`
			ReuseTaskID            string                `json:"reuse_task_id,omitempty" mcp:"Upgrade an existing open or completed task in place. A failed or cancelled task returns a conflict. Defaults to SWARX_TASK_ID when forwarded."`
			TabID                  string                `json:"tab_id,omitempty"`
		}) (any, error) {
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
			return s.backend.CreateTask(ctx, protocol.CreateTaskRequest(req))
		})

	registerTool(s, "swarm_spawn", "Spawn a worker with an allowed profile_id or an agent and exact catalog model ID.",
		func(ctx context.Context, args struct {
			leadTaskArgs
			spawnWorkerArgs
			Profile string `json:"profile"` // ergonomic alias
		}) (any, error) {
			if args.ProfileID == "" {
				args.ProfileID = args.Profile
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
			args.ForegroundModel = strings.TrimSpace(args.ForegroundModel)
			args.Verifier = strings.TrimSpace(args.Verifier)
			return s.backend.SpawnWorker(ctx, args.TaskID, protocol.SpawnWorkerRequest(args.spawnWorkerArgs))
		})

	registerTool(s, "swarm_wait", "Block until the next actionable swarm event (permission_requested, clarification_requested, rework_escalated, merge_conflict, ready_for_lead, board_message, monitor_ping) or timeout heartbeat. When since_seq is omitted, the server deduplicates by the lead cursor and does not replay already-processed events.",
		func(ctx context.Context, args struct {
			leadTaskArgs
			waitArgs
		}) (any, error) {
			return s.backend.Wait(ctx, args.TaskID, protocol.WaitRequest(args.waitArgs))
		})

	registerTool(s, "swarm_status", "Fetch the current task snapshot, including pending permissions and each worker's working directory and recorded worktree decision.",
		func(ctx context.Context, args leadTaskArgs) (any, error) {
			return s.backend.GetTask(ctx, args.TaskID)
		})

	registerTool(s, "swarm_board", "Read append-only message board posts for a task without advancing the lead's read cursor.",
		func(ctx context.Context, args struct {
			leadTaskArgs
			boardQuery
		}) (any, error) {
			return s.listBoard(ctx, args.TaskID, "", args.boardQuery)
		})

	registerTool(s, "swarm_inbox", "Fetch unread board posts, pending permission requests, and waiting merge conflicts for the lead (or specified member).",
		func(ctx context.Context, args struct {
			leadTaskArgs
			MemberID string `json:"member_id" mcp:"Member ID to fetch inbox for (defaults to 'lead')."`
		}) (any, error) {
			if args.MemberID == "" {
				args.MemberID = protocol.MemberLead
			}
			return s.backend.Inbox(ctx, args.TaskID, args.MemberID)
		})

	registerTool(s, "swarm_assign", "Give one available member in the current task round a new implementation or independent review deliverable. Include the deliverable and acceptance criteria in body. Use swarm_post for coordination or follow-up on existing work.",
		func(ctx context.Context, args struct {
			leadTaskArgs
			Member         string                  `json:"member" mcp:"One available member name or ID in the current task round." required:"nonblank"`
			AssignmentType protocol.AssignmentType `json:"assignment_type" mcp:"Type of deliverable." required:"true" enum:"implementation,review"`
			Body           string                  `json:"body" mcp:"Deliverable and acceptance criteria." required:"true"`
			RefSHA         string                  `json:"ref_sha" mcp:"Optional Git commit SHA reference for an implementation assignment. Swarx records the current workspace version for a review assignment."`
		}) (any, error) {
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
		})

	registerTool(s, "swarm_post", "Post to the task board as the foreground lead. Use progress for coordination or follow-up, and swarm_assign to give an existing member a new deliverable.",
		func(ctx context.Context, args struct {
			leadTaskArgs
			postArgs
			AssignmentType protocol.AssignmentType `json:"assignment_type" mcp:"Required for an assignment. Choose implementation for a new change or review for independent review." enum:"implementation,review"`
		}) (any, error) {
			req := args.message(protocol.MemberLead)
			if !req.Kind.Valid() {
				return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid post kind %q", req.Kind)
			}
			req.AssignmentType = args.AssignmentType
			return s.backend.PostMessage(ctx, args.TaskID, req)
		})

	registerTool(s, "swarm_reply", "Reply to a worker's clarification question and resume the blocked worker.",
		func(ctx context.Context, args struct {
			leadTaskArgs
			WorkerID   string `json:"worker_id" mcp:"Target worker ID."`
			WorkerName string `json:"worker_name" mcp:"Target worker name."`
			ReplyToSeq int64  `json:"reply_to_seq" mcp:"Optional clarification board post sequence number."`
			Body       string `json:"body" mcp:"Clarification answer." required:"nonblank"`
		}) (any, error) {
			return s.backend.Reply(ctx, args.TaskID, protocol.ReplyRequest{
				AuthorID:   protocol.MemberLead,
				WorkerID:   args.WorkerID,
				WorkerName: args.WorkerName,
				ReplyToSeq: args.ReplyToSeq,
				Body:       args.Body,
			})
		})

	registerTool(s, "swarm_approve", "Resolve a pending delegable permission request as the delegated foreground lead (subject to task lead_approval_mode).",
		func(ctx context.Context, args struct {
			leadTaskArgs
			PermissionID string            `json:"permission_id" mcp:"Pending permission request ID." required:"nonblank"`
			Decision     protocol.Decision `json:"decision" mcp:"Approval decision." required:"true" enum:"allow,deny"`
			Reason       string            `json:"reason" mcp:"Brief audit reason for the decision."`
		}) (any, error) {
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
		})

	registerTool(s, "swarm_merge", "Merge a verified worker worktree branch into the main branch/workspace (requires explicit user allow_lead_merge authorization).",
		func(ctx context.Context, args struct {
			leadTaskArgs
			WorkerID     string `json:"worker_id" mcp:"Target worker ID."`
			WorkerName   string `json:"worker_name" mcp:"Target worker name."`
			ExpectedSHA  string `json:"expected_sha" mcp:"Expected verified HEAD commit SHA to guard against drift."`
			CleanupAfter bool   `json:"cleanup_after" mcp:"Clean up temporary worktree and branch after confirmed merge."`
		}) (any, error) {
			// Always stamp Actor=lead (and never AllowLeadFlag) so daemon enforces
			// explicit user authorization (task.AllowLeadMerge).
			return s.backend.Merge(ctx, args.TaskID, protocol.MergeRequest{
				WorkerID:     args.WorkerID,
				WorkerName:   args.WorkerName,
				ExpectedSHA:  args.ExpectedSHA,
				Actor:        protocol.MemberLead,
				CleanupAfter: args.CleanupAfter,
			})
		})

	registerTool(s, "swarm_worker", "Manage an existing worker: stop a running/waiting worker, retry a failed/stopped worker, or switch its profile.",
		func(ctx context.Context, args struct {
			leadTaskArgs
			WorkerID  string `json:"worker_id" mcp:"Target worker ID or name." required:"nonblank"`
			Action    string `json:"action" mcp:"Worker management action." required:"true" enum:"stop,retry,switch_profile"`
			ProfileID string `json:"profile_id" mcp:"New allowlisted profile ID (required when action is 'switch_profile')."`
			Reason    string `json:"reason" mcp:"Optional reason (for 'stop' or 'switch_profile')."`
			Prompt    string `json:"prompt" mcp:"Optional follow-up prompt (for 'retry')."`
		}) (any, error) {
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
		})

	registerTool(s, "swarm_complete", "Complete a task after reviewing persisted board evidence. Without an explicit interruption the daemon rejects active workers or unresolved submissions.",
		func(ctx context.Context, args struct {
			leadTaskArgs
			completeTaskArgs
		}) (any, error) {
			return s.backend.CompleteTask(ctx, args.TaskID, protocol.CompleteTaskRequest(args.completeTaskArgs))
		})

	registerTool(s, "swarm_reopen", "Reopen a completed task for a new collaboration round while preserving prior-round history and isolating same-name workers.",
		func(ctx context.Context, args struct {
			leadTaskArgs
			reopenTaskArgs
		}) (any, error) {
			return s.backend.ReopenTask(ctx, args.TaskID, protocol.ReopenTaskRequest(args.reopenTaskArgs))
		})
}

type spawnWorkerArgs struct {
	VerifyPaths     []string              `json:"verify_paths,omitempty" mcp:"Literal project-relative input files or directories, including dependencies, for shared-workspace verification. Omit to verify the whole workspace."`
	Name            string                `json:"name" mcp:"Short unique worker name within the task." required:"nonblank"`
	Role            protocol.WorkerRole   `json:"role" mcp:"Worker role." required:"true" enum:"fixer,verifier,general"`
	ProfileID       string                `json:"profile_id,omitempty" mcp:"Allowlisted profile ID from swarm_list_profiles."`
	Agent           string                `json:"agent,omitempty" mcp:"Authorized driver for a direct catalog selection."`
	Model           string                `json:"model,omitempty" mcp:"Exact catalog model ID. Supply with agent instead of profile_id."`
	Thinking        string                `json:"thinking,omitempty" mcp:"Optional ACP thinking level for a direct catalog selection."`
	Brief           string                `json:"brief" mcp:"Assignment brief stating ownership, boundaries, and acceptance criteria." required:"true"`
	Worktree        protocol.WorktreeMode `json:"worktree,omitempty" mcp:"Override worktree mode for this worker. Omit to inherit the task mode." enum:"auto,on,off"`
	ForegroundModel string                `json:"foreground_model,omitempty" mcp:"For synthesized self, pass the model ID from the active foreground turn. Read it locally in the foreground shell with swarx current-model --lead-agent codex (or agy)."` // synthesized self only
	Verifier        string                `json:"verifier,omitempty" mcp:"Optional paired verifier worker name for verification routing."`
}

type waitArgs struct {
	SinceSeq       int64 `json:"since_seq,omitempty" mcp:"Only return events after this board sequence number (omit to let the server resume from the lead cursor without replaying processed events)."`
	TimeoutSeconds int   `json:"timeout_seconds,omitempty" mcp:"Maximum seconds to wait before returning a heartbeat event."`
}

type completeTaskArgs struct {
	Summary       string  `json:"summary,omitempty" mcp:"Final delivery summary."`
	AcceptSubmits []int64 `json:"accept_submits,omitempty" mcp:"Pending submission sequence numbers routed to the lead without a dedicated verifier. Read each post with swarm_board before accepting. Requires reason."`
	Interrupt     bool    `json:"interrupt,omitempty" mcp:"Explicitly end the task while members or submissions remain unresolved. Requires reason."`
	Reason        string  `json:"reason,omitempty" mcp:"Reason for the explicit acceptance or interruption."`
	CleanupForced bool    `json:"cleanup_forced,omitempty" mcp:"Force clean up remaining temporary worktrees."`
}

type reopenTaskArgs struct {
	Title       string   `json:"title,omitempty" mcp:"Optional updated task title for the new round."`
	Goal        string   `json:"goal,omitempty" mcp:"Optional updated task goal for the new round."`
	Conventions []string `json:"conventions,omitempty" mcp:"Optional updated project conventions for the new round."`
	Reason      string   `json:"reason,omitempty" mcp:"Optional reason for starting the new collaboration round."`
}

type postArgs struct {
	Body       string            `json:"body" mcp:"Message body." required:"nonblank" mcpWorker:"Message body. For a review verdict, summarize findings and any checks you ran."`
	Kind       protocol.PostKind `json:"kind" mcp:"Board post kind (defaults to 'progress')." enum:"brief,progress,assignment,clarification,reply,escalation,monitor_ping" mcpWorker:"Ordinary post kind (defaults to 'progress'). Omit for a review verdict." workerEnum:"progress,reply"`
	Recipients []string          `json:"recipients" mcp:"Only recipients control routing and wakeups. An assignment requires one available current worker name or ID. Other posts accept worker names/IDs, lead, user, all, verifiers, fixers or generals. Omit for a board-only note. Body @names are plain text." mcpWorker:"For ordinary posts, recipients control routing and wakeups. Use current worker names/IDs, lead, user, all, verifiers, fixers or generals. Omit or pass [] for a board-only note. Body @names are plain text. Review verdicts automatically go to lead."`
	RefSHA     string            `json:"ref_sha" mcp:"Optional Git commit SHA reference for a message or implementation assignment. Swarx records the current workspace version for a review assignment." mcpWorker:"Optional Git commit SHA reference for ordinary posts. For a review verdict, use review_seq to identify the version you reviewed."`
	Metadata   map[string]any    `json:"metadata" mcp:"Optional structured metadata."`
}

type boardQuery struct {
	SinceSeq int64   `json:"since_seq" mcp:"Only return posts after this board sequence number." mcpWorker:"Return only posts with seq greater than since_seq."`
	Seqs     []int64 `json:"seqs" mcp:"Optional list of specific board sequence numbers to fetch (cannot be combined with since_seq)."`
	Limit    int     `json:"limit" mcp:"Maximum number of posts to return."`
}

func (a postArgs) message(authorID string) protocol.PostMessageRequest {
	if a.Kind == "" {
		a.Kind = protocol.PostProgress
	}
	return protocol.PostMessageRequest{
		AuthorID: authorID, Kind: a.Kind, Body: a.Body,
		Recipients: a.Recipients, RefSHA: a.RefSHA, Metadata: a.Metadata,
	}
}

func (s *Server) listBoard(ctx context.Context, taskID, memberID string, q boardQuery) (any, error) {
	if len(q.Seqs) > 0 && q.SinceSeq > 0 {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "seqs and since_seq cannot be used together")
	}
	for _, seq := range q.Seqs {
		if seq <= 0 {
			return nil, protocol.NewError(protocol.ErrInvalidArgument, "seqs must contain positive integers")
		}
	}
	return s.backend.ListBoard(ctx, taskID, client.ListBoardOptions{
		MemberID: memberID, SinceSeq: q.SinceSeq, Seqs: q.Seqs, Limit: q.Limit,
	})
}
