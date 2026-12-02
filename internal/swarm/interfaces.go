// Package swarm implements the Swarx multi-agent coordination engine:
// workspace/task/profile management, background worker lifecycle & profile
// switching, append-only message board with explicit recipient routing and anti-duplicate
// cursors, rework circuit-breaker state machine, @monitor stall detection,
// deterministic permission blocking & dynamic approval mode switching,
// clarification routing, authorized worktree merges, and swarm_wait / SSE
// event delivery.
package swarm

import (
	"context"
	"encoding/json"
	"path/filepath"
	"time"

	"github.com/a1yamino/swarx/internal/policy"
	"github.com/a1yamino/swarx/internal/profile"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/store"
)

// MCPServerConfig describes a stdio MCP server injected into a worker session.
type MCPServerConfig struct {
	Name    string            `json:"name"`
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// PermissionPrompt carries trusted, normalized tool parameters extracted by
// the ACP runtime layer before executing a worker tool call.
type PermissionPrompt struct {
	ToolName      string            `json:"tool_name"`
	Action        policy.ActionKind `json:"action"`
	Command       string            `json:"command,omitempty"`
	Path          string            `json:"path,omitempty"`
	Paths         []string          `json:"paths,omitempty"`
	Cwd           string            `json:"cwd,omitempty"`
	CommandOrPath string            `json:"command_or_path,omitempty"`
	RawParams     json.RawMessage   `json:"raw_params,omitempty"`
	// UserApprovalReason requires the user's own decision after hard-deny checks.
	UserApprovalReason string `json:"user_approval_reason,omitempty"`
	// DefaultUserApprovalReason requires the user's own decision if no configured
	// policy matches and the baseline does not hard-deny the request.
	DefaultUserApprovalReason string `json:"default_user_approval_reason,omitempty"`
}

// PermissionHandler blocks a worker's tool call until the coordinator approves
// or denies it.
type PermissionHandler func(ctx context.Context, prompt PermissionPrompt) (allowed bool, err error)

// ActivityHandler receives real-time read-only worker activity events for SSE
// streaming and idle-stall reset.
type ActivityHandler func(ev protocol.WorkerActivityEvent)

// SessionConfig configures how Runtime opens or resumes a background worker
// session.
type SessionConfig struct {
	OnCatalog       func(protocol.ModelCatalog) error
	TaskID          string
	WorkerID        string
	WorkerName      string
	Profile         profile.Profile
	ForegroundModel string
	Cwd             string
	ResumeSessionID string // non-empty prefers cross-process session/load
	MCPServers      []MCPServerConfig
	Env             map[string]string
	OnActivity      ActivityHandler
	OnPermission    PermissionHandler
}

// TurnResult captures the outcome of a single Prompt turn on a WorkerSession.
type TurnResult struct {
	StopReason string
	Text       string
}

// WorkerSession represents one live background worker session.
type WorkerSession interface {
	NativeSessionID() string
	DriverName() string
	Prompt(ctx context.Context, text string) (TurnResult, error)
	Cancel(ctx context.Context) error
	Close() error
}

// Runtime opens background worker sessions (wired to internal/acp in Phase 3,
// or stubbed cleanly in behavioral unit tests).
type Runtime interface {
	OpenSession(ctx context.Context, cfg SessionConfig) (WorkerSession, error)
}

// WorktreePrepareOptions describes how to prepare a worker's working copy.
type WorktreePrepareOptions struct {
	TaskID                string
	WorkerID              string
	WorkerName            string
	Mode                  protocol.WorktreeMode
	ExistingActiveWriters int
	BaseRef               string
}

// WorktreeHandle identifies a worker's prepared working directory (shared
// workspace or isolated git worktree on an independent branch).
type WorktreeHandle struct {
	VerifyPaths     []string
	TaskID          string                   `json:"task_id"`
	WorkerID        string                   `json:"worker_id,omitempty"`
	WorkerName      string                   `json:"worker_name"`
	Mode            protocol.WorktreeMode    `json:"mode"`
	Shared          bool                     `json:"shared"`
	FallbackReason  protocol.WorktreeReason  `json:"fallback_reason,omitempty"`
	Path            string                   `json:"path"`
	BranchName      string                   `json:"branch_name,omitempty"`
	TaskRootGitKind protocol.TaskRootGitKind `json:"task_root_git_kind,omitempty"`
	TaskRootBranch  string                   `json:"task_root_branch,omitempty"`
	BaseSHA         string                   `json:"base_sha,omitempty"`
	HeadSHA         string                   `json:"head_sha,omitempty"`
}

// WorktreeAnchor is the immutable commit snapshot created at submit_verify.
type WorktreeAnchor struct {
	BranchName   string   `json:"branch_name,omitempty"`
	BaseSHA      string   `json:"base_sha,omitempty"`
	HeadSHA      string   `json:"head_sha"`
	Committed    bool     `json:"committed"`
	HasChanges   bool     `json:"has_changes"`
	ChangedFiles []string `json:"changed_files,omitempty"`
	Stat         string   `json:"stat,omitempty"`
	PatchSummary string   `json:"patch_summary,omitempty"`
}

// WorktreeMergeOptions configures merging a verified worker branch into main.
type WorktreeMergeOptions struct {
	Handle         WorktreeHandle
	ExpectedSHA    string
	AllowLeadMerge bool
	Actor          string // "user" or "lead"
	CleanupAfter   bool
	CommitMessage  string
}

// WorktreeMergeResult describes the outcome of a merge attempt.
type WorktreeMergeResult struct {
	Merged          bool                        `json:"merged"`
	BranchName      string                      `json:"branch_name,omitempty"`
	MergedSHA       string                      `json:"merged_sha,omitempty"`
	FastForward     bool                        `json:"fast_forward,omitempty"`
	CleanedUp       bool                        `json:"cleaned_up,omitempty"`
	Conflict        *protocol.MergeConflictInfo `json:"conflict,omitempty"`
	ConflictedFiles []string                    `json:"conflicted_files,omitempty"`
	Message         string                      `json:"message,omitempty"`
}

// WorktreeManager abstracts shared-workspace vs isolated git worktree
// operations (wired to internal/worktree in Phase 3).
type WorktreeManager interface {
	Prepare(ctx context.Context, repoRoot string, opts WorktreePrepareOptions) (WorktreeHandle, error)
	CommitAndAnchor(ctx context.Context, repoRoot string, handle WorktreeHandle, commitMessage string) (WorktreeAnchor, error)
	VerifyAnchor(ctx context.Context, repoRoot string, handle WorktreeHandle, expectedSHA string) error
	Diff(ctx context.Context, repoRoot string, handle WorktreeHandle) (protocol.BranchDiff, error)
	Merge(ctx context.Context, repoRoot string, opts WorktreeMergeOptions) (WorktreeMergeResult, error)
	Cleanup(ctx context.Context, repoRoot string, handle WorktreeHandle, confirmedMerged bool, explicitDiscard bool) error
}

// WorkerMCPConfigFunc optionally produces MCPServerConfig entries injected into
// newly opened worker sessions (e.g. `swarx mcp --mode=worker`).
type WorkerMCPConfigFunc func(taskID, workerID, workerToken string) []MCPServerConfig

// Config configures a swarm Coordinator.
type Config struct {
	Store               *store.Store
	Runtime             Runtime
	Worktree            WorktreeManager
	GlobalProfilesPath  string
	GlobalPolicyPath    string
	DisableGlobalConfig bool
	HomeDir             string
	LookPath            profile.LookPathFunc
	WorkerMCPConfig     WorkerMCPConfigFunc
	// MonitorInterval sets the inactivity duration before @monitor posts a
	// monitor_ping on an active task whose workers are all silent.
	// Defaults to 60s; set < 0 to disable background monitoring.
	MonitorInterval time.Duration
	// MonitorPollInterval sets how often the monitor checks for silence.
	// Defaults to MonitorInterval/4 (clamped between 10ms and 5s).
	MonitorPollInterval time.Duration
	// DefaultWaitTimeout is used when WaitRequest.TimeoutSeconds <= 0.
	// Defaults to 30s.
	DefaultWaitTimeout time.Duration
}

// sharedOnlyWorktreeManager is the safe fallback when no WorktreeManager is
// configured: all workers share the repository root without git mutations.
type sharedOnlyWorktreeManager struct{}

func (sharedOnlyWorktreeManager) Prepare(_ context.Context, repoRoot string, opts WorktreePrepareOptions) (WorktreeHandle, error) {
	return WorktreeHandle{
		TaskID:         opts.TaskID,
		WorkerID:       opts.WorkerID,
		WorkerName:     opts.WorkerName,
		Mode:           protocol.WorktreeOff,
		Shared:         true,
		FallbackReason: protocol.WorktreeReasonSharedOnly,
		Path:           filepath.Clean(repoRoot),
	}, nil
}

func (sharedOnlyWorktreeManager) CommitAndAnchor(_ context.Context, _ string, handle WorktreeHandle, _ string) (WorktreeAnchor, error) {
	return WorktreeAnchor{
		BranchName: handle.BranchName,
		BaseSHA:    handle.BaseSHA,
		HeadSHA:    handle.HeadSHA,
	}, nil
}

func (sharedOnlyWorktreeManager) VerifyAnchor(_ context.Context, _ string, handle WorktreeHandle, expectedSHA string) error {
	if expectedSHA != "" && handle.HeadSHA != "" && handle.HeadSHA != expectedSHA {
		return protocol.Errorf(protocol.ErrSHADrift, "anchor SHA drifted: expected %s, got %s", expectedSHA, handle.HeadSHA)
	}
	return nil
}

func (sharedOnlyWorktreeManager) Diff(_ context.Context, _ string, handle WorktreeHandle) (protocol.BranchDiff, error) {
	return protocol.BranchDiff{
		WorkerID:   handle.WorkerID,
		WorkerName: handle.WorkerName,
		BranchName: handle.BranchName,
		BaseSHA:    handle.BaseSHA,
		HeadSHA:    handle.HeadSHA,
	}, nil
}

func (sharedOnlyWorktreeManager) Merge(_ context.Context, _ string, opts WorktreeMergeOptions) (WorktreeMergeResult, error) {
	if opts.Handle.Shared || opts.Handle.BranchName == "" {
		return WorktreeMergeResult{
			Merged:    true,
			MergedSHA: opts.Handle.HeadSHA,
			Message:   "shared workspace requires no branch merge",
		}, nil
	}
	if opts.Actor != protocol.MemberUser && !opts.AllowLeadMerge {
		return WorktreeMergeResult{
			Merged:     false,
			BranchName: opts.Handle.BranchName,
			Conflict: &protocol.MergeConflictInfo{
				WorkerID:   opts.Handle.WorkerID,
				WorkerName: opts.Handle.WorkerName,
				BranchName: opts.Handle.BranchName,
				BaseSHA:    opts.Handle.BaseSHA,
				HeadSHA:    opts.Handle.HeadSHA,
				Reason:     "unauthorized",
				Message:    "lead merge is not authorized by the user",
			},
			Message: "lead merge is not authorized by the user",
		}, nil
	}
	return WorktreeMergeResult{
		Merged:     true,
		BranchName: opts.Handle.BranchName,
		MergedSHA:  opts.Handle.HeadSHA,
	}, nil
}

func (sharedOnlyWorktreeManager) Cleanup(_ context.Context, _ string, _ WorktreeHandle, _ bool, _ bool) error {
	return nil
}
