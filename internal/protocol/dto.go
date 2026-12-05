package protocol

import "time"

// HTTP API path constants shared between swarxd and its clients.
const (
	APIPrefix = "/v1"

	PathHealth           = "/v1/health"
	PathProfiles         = "/v1/profiles"
	PathProfilesSet      = "/v1/profiles/set"
	PathProfilesAllow    = "/v1/profiles/allow"
	PathProfilesValidate = "/v1/profiles/validate"
	PathPolicyDefaults   = "/v1/policy/defaults"
	PathTasks            = "/v1/tasks"
	PathAgentTabs        = "/v1/tabs"
	PathWorkspaces       = "/v1/workspaces"
	PathProjects         = "/v1/projects"
	PathEvents           = "/v1/events"
	PathPTYSessions      = "/v1/pty/sessions"
)

// CLIResponse is a uniform JSON envelope emitted by `swarx --json ...`.
type CLIResponse struct {
	OK    bool   `json:"ok"`
	Data  any    `json:"data,omitempty"`
	Error *Error `json:"error,omitempty"`
}

// HealthResponse is returned by GET /v1/health.
type HealthResponse struct {
	PTYHolderPID                 int       `json:"pty_holder_pid,omitempty"`
	TerminalRetentionSupported   bool      `json:"terminal_retention_supported,omitempty"`
	Status                       string    `json:"status"` // "ok"
	Version                      string    `json:"version,omitempty"`
	BuildID                      string    `json:"build_id,omitempty"`
	PID                          int       `json:"pid"`
	StartedAt                    time.Time `json:"started_at"`
	SocketPath                   string    `json:"socket_path,omitempty"`
	DBPath                       string    `json:"db_path,omitempty"`
	ForegroundModelSupported     bool      `json:"foreground_model_supported,omitempty"`
	ForegroundModelForAllDrivers bool      `json:"foreground_model_for_all_drivers,omitempty"`
	ForegroundProviderSupported  bool      `json:"foreground_provider_supported,omitempty"`
	LeadOwnershipSupported       bool      `json:"lead_ownership_supported,omitempty"`
	SidebarLifecycleSupported    bool      `json:"sidebar_lifecycle_supported,omitempty"`
	WorkerMCPOverridesGlobal     bool      `json:"worker_mcp_overrides_global,omitempty"`
	TaskReopenSupported          bool      `json:"task_reopen_supported,omitempty"`
	AssignmentWorkflowSupported  bool      `json:"assignment_workflow_supported,omitempty"`
	ReviewCheckpointSupported    bool      `json:"review_checkpoint_supported,omitempty"`
}

// EnsureWorkspaceRequest registers an existing directory as a workspace.
type EnsureWorkspaceRequest struct {
	WorkspacePath string `json:"workspace_path"`
}

// ListProfilesRequest filters authorized profiles for a repo/task context.
type ListProfilesRequest struct {
	WorkspacePath string   `json:"workspace_path,omitempty"`
	TaskID        string   `json:"task_id,omitempty"`
	LeadAgent     string   `json:"lead_agent,omitempty"`
	TaskAllowlist []string `json:"task_allowlist,omitempty"`
	IncludeDetect bool     `json:"include_detect,omitempty"`
	Refresh       bool     `json:"refresh,omitempty"`
	IncludeModels bool     `json:"include_models,omitempty"`
}

// ListProfilesResponse returns authorized profiles and (optionally) detected
// unauthorized local CLI candidates.
type ListProfilesResponse struct {
	Profiles   []ProfileView  `json:"profiles"`
	Candidates []DetectedCLI  `json:"candidates,omitempty"`
	Catalogs   []ModelCatalog `json:"catalogs,omitempty"`
}

// ModelCatalog reports ACP choices observed before applying worker-specific settings.
type ModelCatalog struct {
	Agent           string          `json:"agent"`
	ProfileID       string          `json:"profile_id,omitempty"` // populated when restricted to a preset
	Models          []CatalogChoice `json:"models,omitempty"`
	DefaultModel    string          `json:"default_model,omitempty"`
	Thinking        []CatalogChoice `json:"thinking,omitempty"`
	DefaultThinking string          `json:"default_thinking,omitempty"`
	ObservedAt      time.Time       `json:"observed_at,omitzero"`
	Error           string          `json:"error,omitempty"`
}

type CatalogChoice struct {
	ID             string   `json:"id"`
	Name           string   `json:"name,omitempty"`
	ThinkingLevels []string `json:"thinking_levels,omitempty"`
}

// SetProfileRequest adds or updates a profile in global or repo profiles.yaml.
type SetProfileRequest struct {
	Scope         string `json:"scope,omitempty"` // "global" (default) or "repo"
	WorkspacePath string `json:"workspace_path,omitempty"`
	ID            string `json:"id"`
	Agent         string `json:"agent"`
	Model         string `json:"model,omitempty"`
	Thinking      string `json:"thinking,omitempty"`
	BestFor       string `json:"best_for,omitempty"`
	Fallback      string `json:"fallback,omitempty"`
}

// AllowProfilesRequest updates repo-level allow_profiles narrowing.
type AllowProfilesRequest struct {
	WorkspacePath string   `json:"workspace_path"`
	AllowProfiles []string `json:"allow_profiles"`
}

// ValidateProfilesRequest runs profile schema & availability checks.
type ValidateProfilesRequest struct {
	WorkspacePath   string   `json:"workspace_path,omitempty"`
	LeadAgent       string   `json:"lead_agent,omitempty"`
	TaskAllowlist   []string `json:"task_allowlist,omitempty"`
	IncludeUnlisted bool     `json:"include_unlisted,omitempty"` // Inspect definitions hidden by allowlists in the editor.
}

// ValidateProfilesResponse reports profile validation results.
type ValidateProfilesResponse struct {
	Valid         bool           `json:"valid"`
	Profiles      []ProfileView  `json:"profiles"`
	Issues        []ProfileIssue `json:"issues,omitempty"`
	RepoAllowlist *[]string      `json:"repo_allowlist,omitempty"` // Present for project configuration inspection, empty when unrestricted.
}

// CreateTaskRequest creates a new swarm task in a workspace.
type CreateTaskRequest struct {
	LeadSource             string       `json:"-"` // Set by the daemon from the calling foreground session.
	WorkspacePath          string       `json:"workspace_path"`
	Title                  string       `json:"title"`
	Goal                   string       `json:"goal"`
	Conventions            []string     `json:"conventions,omitempty"`
	AllowedProfiles        []string     `json:"allowed_profiles,omitempty"`
	LeadAgent              string       `json:"lead_agent"`
	LeadProfile            string       `json:"lead_profile,omitempty"`
	LeadApprovalMode       ApprovalMode `json:"lead_approval_mode,omitempty"`
	AllowLeadMerge         bool         `json:"allow_lead_merge,omitempty"`
	AllowLeadMergeOverride *bool        `json:"allow_lead_merge_override,omitempty"`
	WorktreeMode           WorktreeMode `json:"worktree_mode,omitempty"`
	ReworkLimit            int          `json:"rework_limit,omitempty"`
	ReuseTaskID            string       `json:"reuse_task_id,omitempty"`
	TabID                  string       `json:"tab_id,omitempty"`
}

// PolicyDefaultsResponse reports resolved default approval and merge settings
// for a workspace (`repo` > `global` > `baseline`).
type PolicyDefaultsResponse struct {
	WorkspacePath        string       `json:"workspace_path"`
	ApprovalMode         ApprovalMode `json:"approval_mode"`
	ApprovalModeSource   string       `json:"approval_mode_source"`
	AllowLeadMerge       bool         `json:"allow_lead_merge"`
	AllowLeadMergeSource string       `json:"allow_lead_merge_source"`
}

// CreateTaskResponse returns the newly created task.
type CreateTaskResponse struct {
	Task Task `json:"task"`
}

// UpdateTaskRequest updates editable metadata on an existing task.
type UpdateTaskRequest struct {
	Title string `json:"title"`
}

// ReopenTaskRequest reopens a completed task for a new collaboration round.
type ReopenTaskRequest struct {
	Title       string   `json:"title,omitempty"`
	Goal        string   `json:"goal,omitempty"`
	Conventions []string `json:"conventions,omitempty"`
	Reason      string   `json:"reason,omitempty"`
}

// SetTaskArchivedRequest changes conversation visibility. A value is required.
type SetTaskArchivedRequest struct {
	Archived *bool `json:"archived"`
}

// BindSessionRequest binds an external interactive CLI session to a task so
// clients can surface and resume it generically.
type BindSessionRequest struct {
	Provider            string   `json:"provider"`
	ExternalSessionID   string   `json:"external_session_id,omitempty"`
	PTYSessionID        string   `json:"pty_session_id,omitempty"`
	Cwd                 string   `json:"cwd,omitempty"`
	ResumeArgv          []string `json:"resume_argv,omitempty"`
	InferAGYPermissions bool     `json:"infer_agy_permissions,omitempty"`
}

// BindSessionResponse returns the persisted session binding for a task.
type BindSessionResponse struct {
	Binding SessionBinding `json:"binding"`
}

// WorkerRuntimeState captures per-worker live activity, board cursor, and
// coordination wait/submission state inside TaskSnapshot.
type WorkerRuntimeState struct {
	WorkerID             string               `json:"worker_id"`
	WorkerName           string               `json:"worker_name"`
	LastActivityAt       *time.Time           `json:"last_activity_at,omitempty"`
	LastActivity         *WorkerActivityEvent `json:"last_activity,omitempty"`
	Cursor               MemberCursor         `json:"cursor"`
	WaitingOn            string               `json:"waiting_on,omitempty"`
	UnverifiedSubmitSeq  int64                `json:"unverified_submit_seq,omitempty"`
	UnverifiedSubmitSHA  string               `json:"unverified_submit_sha,omitempty"`
	AssignedVerifierName string               `json:"assigned_verifier_name,omitempty"`
}

// TaskSnapshot aggregates a task with its workers, pending permissions, and
// board metadata for status/dashboard views.
type TaskSnapshot struct {
	PendingAssignments []BoardPost           `json:"pending_assignments,omitempty"`
	Task               Task                  `json:"task"`
	Workspace          Workspace             `json:"workspace"`
	SessionBinding     *SessionBinding       `json:"session_binding,omitempty"`
	Workers            []Worker              `json:"workers"`
	MemberCursors      []MemberCursor        `json:"member_cursors,omitempty"`
	WorkerStates       []WorkerRuntimeState  `json:"worker_states,omitempty"`
	PendingPermissions []PermissionRequest   `json:"pending_permissions,omitempty"`
	RecentActivities   []WorkerActivityEvent `json:"recent_activities,omitempty"`
	LatestBoardSeq     int64                 `json:"latest_board_seq"`
	UnreadLeadCount    int                   `json:"unread_lead_count,omitempty"`
}

// ListTasksResponse returns tasks matching a workspace/status filter.
type ListTasksResponse struct {
	Tasks      []Task      `json:"tasks"`
	Workspaces []Workspace `json:"workspaces,omitempty"` // Included on request for the unfiltered list.
}

// CompleteTaskRequest marks a task completed after lead final review.
type CompleteTaskRequest struct {
	Summary       string  `json:"summary,omitempty"`
	AcceptSubmits []int64 `json:"accept_submits,omitempty"`
	Interrupt     bool    `json:"interrupt,omitempty"`
	Reason        string  `json:"reason,omitempty"`
	CleanupForced bool    `json:"cleanup_forced,omitempty"`
}

// CompletionSubmit refers to a persisted submission requiring a verdict.
type CompletionSubmit struct {
	Seq           int64  `json:"seq"`
	Author        string `json:"author"`
	RefSHA        string `json:"ref_sha,omitempty"`
	Verifier      string `json:"verifier,omitempty"`
	Failed        bool   `json:"failed,omitempty"`
	LeadCanAccept bool   `json:"lead_can_accept,omitempty"`
}

// CancelTaskRequest cancels a task and optionally discards unmerged worktrees.
type CancelTaskRequest struct {
	Reason           string `json:"reason,omitempty"`
	DiscardWorktrees bool   `json:"discard_worktrees,omitempty"`
}

// SpawnWorkerRequest spawns a background worker on a task using an allowlisted
// profile ID.
type SpawnWorkerRequest struct {
	VerifyPaths     []string     `json:"verify_paths,omitempty"`
	Name            string       `json:"name"`
	Role            WorkerRole   `json:"role"`
	ProfileID       string       `json:"profile_id,omitempty"`
	Agent           string       `json:"agent,omitempty"`
	Model           string       `json:"model,omitempty"`
	Thinking        string       `json:"thinking,omitempty"`
	Brief           string       `json:"brief"`
	Worktree        WorktreeMode `json:"worktree,omitempty"`
	ForegroundModel string       `json:"foreground_model,omitempty"` // synthesized self only
	Verifier        string       `json:"verifier,omitempty"`
}

// SpawnWorkerResponse returns the spawned worker and its initial brief post.
type SpawnWorkerResponse struct {
	Worker    Worker     `json:"worker"`
	BriefPost *BoardPost `json:"brief_post,omitempty"`
}

// StopWorkerRequest stops a running or waiting worker.
type StopWorkerRequest struct {
	Reason string `json:"reason,omitempty"`
}

// RetryWorkerRequest retries a failed, stopped, or quota-exhausted worker.
type RetryWorkerRequest struct {
	Prompt string `json:"prompt,omitempty"`
}

// SwitchProfileRequest switches a worker to a new profile while preserving
// task context (via session/load or context handoff).
type SwitchProfileRequest struct {
	ProfileID string `json:"profile_id"`
	Reason    string `json:"reason,omitempty"`
}

// WorkerActionResponse returns the updated worker state after an operational
// command (stop, retry, switch).
type WorkerActionResponse struct {
	Worker  Worker `json:"worker"`
	Resumed bool   `json:"resumed,omitempty"`
	Handoff string `json:"handoff,omitempty"` // "session_load" or "context_injection"
}

// PostMessageRequest appends a new message to a task's board.
type PostMessageRequest struct {
	AuthorID string   `json:"author_id"`
	Kind     PostKind `json:"kind"`
	// AssignmentType is required for assignment posts.
	AssignmentType AssignmentType `json:"assignment_type,omitempty"`
	// An assignment requires one current worker. Review verdicts go to lead.
	// For ordinary posts, an omitted or empty list records a board-only post.
	Recipients []string       `json:"recipients,omitempty"`
	RefSHA     string         `json:"ref_sha,omitempty"`
	Body       string         `json:"body"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	// AssignmentSeq and Result together record a review verdict. Body supplies the review summary.
	AssignmentSeq int64        `json:"assignment_seq,omitempty"`
	Result        VerifyResult `json:"result,omitempty"`
	// ReviewSeq is the board post that bound the reviewed version. It may be
	// omitted for the initial assignment and is required for a recheck.
	ReviewSeq int64 `json:"review_seq,omitempty"`
}

// PostMessageResponse returns the persisted board post with its assigned seq.
type PostMessageResponse struct {
	Post BoardPost `json:"post"`
}

// ListBoardResponse returns ordered board posts for a task.
type ListBoardResponse struct {
	TaskID    string      `json:"task_id"`
	Posts     []BoardPost `json:"posts"`
	LatestSeq int64       `json:"latest_seq"`
}

// InboxResponse returns unread posts and actionable items for a member.
// PendingClarifications is an explicit list for lead/user inboxes and is
// independent of the read cursor.
type InboxResponse struct {
	TaskID                string              `json:"task_id"`
	MemberID              string              `json:"member_id"`
	Cursor                MemberCursor        `json:"cursor"`
	UnreadPosts           []BoardPost         `json:"unread_posts,omitempty"`
	PendingClarifications []BoardPost         `json:"pending_clarifications"`
	PendingPermissions    []PermissionRequest `json:"pending_permissions,omitempty"`
	WaitingMerge          []MergeConflictInfo `json:"waiting_merge,omitempty"`
}

// ReplyRequest answers a worker's clarification request and resumes the worker.
type ReplyRequest struct {
	AuthorID   string `json:"author_id,omitempty"` // defaults to "lead" or "user"
	WorkerID   string `json:"worker_id,omitempty"`
	WorkerName string `json:"worker_name,omitempty"`
	ReplyToSeq int64  `json:"reply_to_seq,omitempty"`
	Body       string `json:"body"`
}

// SubmitVerifyRequest is used by a worker (worker_submit_verify) to commit its
// worktree branch, anchor HEAD SHA, and notify verifier(s).
type SubmitVerifyRequest struct {
	AssignmentSeq  int64    `json:"assignment_seq,omitempty"`
	WorkerID       string   `json:"worker_id"`
	Summary        string   `json:"summary"`
	CommitMessage  string   `json:"commit_message,omitempty"`
	Verifiers      []string `json:"verifiers,omitempty"`
	RefSHA         string   `json:"ref_sha,omitempty"`
	PatchSummary   string   `json:"patch_summary,omitempty"`
	SamplePaths    []string `json:"sample_paths,omitempty"`
	VerifyCommands []string `json:"verify_commands,omitempty"`
}

// SubmitVerifyResponse returns the anchored commit SHA and verification post.
type SubmitVerifyResponse struct {
	Worker Worker    `json:"worker"`
	RefSHA string    `json:"ref_sha"`
	Post   BoardPost `json:"post"`
}

// IntegrationSnapshotRequest records the final shared workspace state for independent verification.
type IntegrationSnapshotRequest struct {
	CoveredSubmitSeqs []int64  `json:"covered_submit_seqs"`
	VerifyPaths       []string `json:"verify_paths,omitempty"`
}

// ReportVerifyRequest records a verdict on a worker submission or an integration snapshot.
type ReportVerifyRequest struct {
	VerifierID             string       `json:"verifier_id"`
	TargetID               string       `json:"target_id,omitempty"`
	RefSHA                 string       `json:"ref_sha,omitempty"`
	Result                 VerifyResult `json:"result"`
	Summary                string       `json:"summary"`
	FailedTests            []string     `json:"failed_tests,omitempty"`
	ReproSteps             string       `json:"repro_steps,omitempty"`
	SubmitPostSeq          int64        `json:"submit_post_seq,omitempty"`
	IntegrationSnapshotSeq int64        `json:"integration_snapshot_seq,omitempty"`
}

// ReportVerifyResponse reports the post and whether escalation or merge was
// triggered.
type ReportVerifyResponse struct {
	Post       BoardPost  `json:"post"`
	Escalated  bool       `json:"escalated,omitempty"`
	ReworkNum  int        `json:"rework_num,omitempty"`
	TaskStatus TaskStatus `json:"task_status,omitempty"`
}

// AskLeadRequest is used by a worker (worker_ask_lead) to raise a design or
// requirements clarification question.
type AskLeadRequest struct {
	WorkerID string   `json:"worker_id"`
	Question string   `json:"question"`
	Options  []string `json:"options,omitempty"`
	Context  string   `json:"context,omitempty"`
}

// WaitRequest blocks until the next actionable WaitEvent or timeout heartbeat.
type WaitRequest struct {
	SinceSeq       int64 `json:"since_seq,omitempty"`
	TimeoutSeconds int   `json:"timeout_seconds,omitempty"`
}

// WaitResponse wraps the returned WaitEvent.
type WaitResponse struct {
	Event WaitEvent `json:"event"`
}

// ListPermissionsResponse returns permission requests (pending and/or audit
// history) for a task.
type ListPermissionsResponse struct {
	TaskID      string              `json:"task_id"`
	Mode        ApprovalMode        `json:"mode"`
	Permissions []PermissionRequest `json:"permissions"`
}

// ApprovePermissionRequest resolves a pending permission request.
type ApprovePermissionRequest struct {
	Decision  Decision  `json:"decision"` // "allow" or "deny"
	DecidedBy DecidedBy `json:"decided_by,omitempty"`
	Reason    string    `json:"reason,omitempty"`
}

// ApprovePermissionResponse returns the resolved audit record.
type ApprovePermissionResponse struct {
	Permission PermissionRequest `json:"permission"`
}

// SetApprovalModeRequest dynamically toggles a task's lead_approval_mode.
type SetApprovalModeRequest struct {
	Mode      ApprovalMode `json:"mode"`
	UpdatedBy string       `json:"updated_by,omitempty"` // "user" or "lead"
}

// SetApprovalModeResponse confirms the active approval mode and lists any
// pending requests auto-resolved when switching into always_allow.
type SetApprovalModeResponse struct {
	Task         Task                `json:"task"`
	AutoResolved []PermissionRequest `json:"auto_resolved,omitempty"`
}

// MergeRequest triggers merging a verified worktree branch into the main
// branch / workspace.
type MergeRequest struct {
	WorkerID      string `json:"worker_id,omitempty"`
	WorkerName    string `json:"worker_name,omitempty"`
	ExpectedSHA   string `json:"expected_sha,omitempty"`
	Actor         string `json:"actor,omitempty"` // "user" or "lead"
	CleanupAfter  bool   `json:"cleanup_after,omitempty"`
	AllowLeadFlag *bool  `json:"allow_lead_merge,omitempty"`
}

// MergeResponse describes the outcome of a merge attempt.
type MergeResponse struct {
	Merged          bool       `json:"merged"`
	TaskStatus      TaskStatus `json:"task_status"`
	BranchName      string     `json:"branch_name,omitempty"`
	MergedSHA       string     `json:"merged_sha,omitempty"`
	WaitingReason   string     `json:"waiting_reason,omitempty"`
	ConflictedFiles []string   `json:"conflicted_files,omitempty"`
	Message         string     `json:"message,omitempty"`
}

// BranchDiff contains the diff summary and unified patch for a worker or
// workspace.
type BranchDiff struct {
	WorkerID     string   `json:"worker_id,omitempty"`
	WorkerName   string   `json:"worker_name,omitempty"`
	BranchName   string   `json:"branch_name,omitempty"`
	BaseSHA      string   `json:"base_sha,omitempty"`
	HeadSHA      string   `json:"head_sha,omitempty"`
	Stat         string   `json:"stat,omitempty"`
	Patch        string   `json:"patch,omitempty"`
	ChangedFiles []string `json:"changed_files,omitempty"`
}

// DiffResponse returns diffs for a task (one per worker worktree or the shared
// workspace).
type DiffResponse struct {
	TaskID string       `json:"task_id"`
	Diffs  []BranchDiff `json:"diffs"`
}

// WorkspaceDiffResponse describes the working tree of a registered workspace.
// IsGit is false when the directory is outside a Git working tree.
type WorkspaceDiffResponse struct {
	IsGit bool       `json:"is_git"`
	Diff  BranchDiff `json:"diff"`
}

// CreatePTYRequest starts a daemon-hosted foreground CLI PTY session.
type CreatePTYRequest struct {
	ExpectedLeadOwner *string           `json:"expected_lead_owner,omitempty"` // Compare and transfer ownership before running a lead.
	WorkspacePath     string            `json:"workspace_path"`
	TaskID            string            `json:"task_id,omitempty"`
	TabID             string            `json:"tab_id,omitempty"`
	Command           string            `json:"command"`
	Args              []string          `json:"args,omitempty"`
	Argv              []string          `json:"argv,omitempty"` // Exact argument vector. Command may specify the executable path separately.
	Cwd               string            `json:"cwd,omitempty"`
	Env               map[string]string `json:"env,omitempty"`
	Cols              int               `json:"cols,omitempty"`
	Rows              int               `json:"rows,omitempty"`
}

// CreatePTYResponse returns the newly created PTYSession.
type CreatePTYResponse struct {
	Session PTYSession `json:"session"`
}

// ListPTYResponse lists active and recent PTY sessions.
type ListPTYResponse struct {
	Sessions []PTYSession `json:"sessions"`
}

// ResizePTYRequest resizes a daemon-hosted PTY session.
type ResizePTYRequest struct {
	Cols  int `json:"cols"`
	Rows  int `json:"rows"`
	CellW int `json:"cell_w,omitempty"`
	CellH int `json:"cell_h,omitempty"`
}

// ReportPTYActivityRequest reports CLI lifecycle hook activity for a hosted PTY.
type ReportPTYActivityRequest struct {
	State  AgentTabStatus `json:"state"`
	Source string         `json:"source,omitempty"`
}

// CreateAgentTabRequest creates a new foreground Agent tab in a workspace.
type CreateAgentTabRequest struct {
	WorkspacePath     string   `json:"workspace_path"`
	Title             string   `json:"title,omitempty"`
	Provider          string   `json:"provider"`
	Cwd               string   `json:"cwd,omitempty"`
	PTYSessionID      string   `json:"pty_session_id,omitempty"`
	ExternalSessionID string   `json:"external_session_id,omitempty"`
	ResumeArgv        []string `json:"resume_argv,omitempty"`
	ActiveTaskID      string   `json:"active_task_id,omitempty"`
	Pinned            bool     `json:"pinned,omitempty"`
	KeepAfterLoss     bool     `json:"keep_after_loss,omitempty"` // Deprecated; recovery is automatic for all terminals.
}

// UpdateAgentTabRequest updates editable or binding metadata on an Agent tab.
type UpdateAgentTabRequest struct {
	Title         *string `json:"title,omitempty"`
	PTYSessionID  *string `json:"pty_session_id,omitempty"`
	ActiveTaskID  *string `json:"active_task_id,omitempty"`
	Pinned        *bool   `json:"pinned,omitempty"`
	Archived      *bool   `json:"archived,omitempty"`
	KeepAfterLoss *bool   `json:"keep_after_loss,omitempty"` // Deprecated; true can still retry recovery for older clients.
}

// BindTabSessionRequest records or rotates the CLI session bound to an Agent tab.
// When ExternalSessionID changes (e.g. /new), ActiveTaskID is automatically cleared.
type BindTabSessionRequest struct {
	Provider          string   `json:"provider,omitempty"`
	PTYSessionID      string   `json:"pty_session_id,omitempty"`
	ExternalSessionID string   `json:"external_session_id,omitempty"`
	Cwd               string   `json:"cwd,omitempty"`
	ResumeArgv        []string `json:"resume_argv,omitempty"`
}

// ListAgentTabsResponse returns Agent tabs across workspaces.
type ListAgentTabsResponse struct {
	Tabs []AgentTab `json:"tabs"`
}
