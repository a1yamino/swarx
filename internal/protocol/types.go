package protocol

import (
	"encoding/json"
	"strings"
	"time"
)

// MCPServerConfig describes a stdio MCP server injected into a worker session.
type MCPServerConfig struct {
	Name    string            `json:"name"`
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// Workspace maps uniquely to a working directory on disk.
type Workspace struct {
	ID        string    `json:"id"`
	RootPath  string    `json:"root_path"`
	CreatedAt time.Time `json:"created_at"`
}

// Task represents a collaborative swarm task inside a workspace.
type Task struct {
	ID                 string       `json:"id"`
	WorkspaceID        string       `json:"workspace_id"`
	Title              string       `json:"title"`
	Goal               string       `json:"goal"`
	Conventions        []string     `json:"conventions,omitempty"`
	AllowedProfiles    []string     `json:"allowed_profiles,omitempty"`
	LeadAgent          string       `json:"lead_agent"`
	LeadOwner          string       `json:"lead_owner,omitempty"`
	LeadProfile        string       `json:"lead_profile"`
	LeadApprovalMode   ApprovalMode `json:"lead_approval_mode"`
	AllowLeadMerge     bool         `json:"allow_lead_merge"`
	Status             TaskStatus   `json:"status"`
	Round              int          `json:"round,omitempty"`
	ActiveWorktreeMode WorktreeMode `json:"active_worktree_mode"`
	ReworkLimit        int          `json:"rework_limit"`
	LeadWaitSeq        int64        `json:"lead_wait_seq,omitempty"`
	CreatedAt          time.Time    `json:"created_at"`
	UpdatedAt          time.Time    `json:"updated_at"`
}

// Worker represents a background member spawned for a task.
type Worker struct {
	ID                    string          `json:"id"`
	TaskID                string          `json:"task_id"`
	Round                 int             `json:"round,omitempty"`
	Name                  string          `json:"name"`
	Role                  WorkerRole      `json:"role"`
	ProfileID             string          `json:"profile_id"`
	Driver                string          `json:"driver"`
	Model                 string          `json:"model,omitempty"` // worker-scoped catalog selection
	Thinking              string          `json:"thinking,omitempty"`
	ForegroundModel       string          `json:"foreground_model,omitempty"` // model requested for this worker's synthesized self profile
	NativeSessionID       string          `json:"native_session_id,omitempty"`
	WorktreePath          string          `json:"worktree_path,omitempty"`
	WorktreeRequested     WorktreeMode    `json:"worktree_requested,omitempty"` // explicit member override, if provided
	WorktreeMode          WorktreeMode    `json:"worktree_mode,omitempty"`      // requested or inherited at spawn
	WorktreeScope         WorktreeScope   `json:"worktree_scope,omitempty"`
	WorktreeReason        WorktreeReason  `json:"worktree_reason,omitempty"`
	TaskRootGitKind       TaskRootGitKind `json:"task_root_git_kind,omitempty"`
	TaskRootBranch        string          `json:"task_root_branch,omitempty"` // empty with known task_root_git_kind for detached HEAD
	BranchName            string          `json:"branch_name,omitempty"`
	BaseSHA               string          `json:"base_sha,omitempty"`
	HeadSHA               string          `json:"head_sha,omitempty"`
	VerifiedSHA           string          `json:"verified_sha,omitempty"`
	AssignedVerifier      string          `json:"assigned_verifier,omitempty"`
	VerificationOutputDir string          `json:"verification_output_dir,omitempty"`
	Status                WorkerStatus    `json:"status"`
	ReworkCount           int             `json:"rework_count"`
	LastError             string          `json:"last_error,omitempty"`
	LastActivityAt        *time.Time      `json:"last_activity_at,omitempty"`
	UpdatedAt             time.Time       `json:"updated_at"`
}

// WorkspaceScope also recognizes historical records which have a directory or
// a dedicated member branch but lack an explicit scope.
func (w Worker) WorkspaceScope() WorktreeScope {
	if w.WorktreeScope != "" {
		return w.WorktreeScope
	}
	if w.BranchName != "" {
		return WorktreeIsolated
	}
	if w.WorktreePath != "" {
		return WorktreeShared
	}
	return ""
}

// SelectionLabel identifies both named presets and worker-scoped selections in status views.
func (w Worker) SelectionLabel() string {
	if w.ProfileID != "" || w.Model == "" {
		return w.ProfileID
	}
	label := w.Driver + "/" + w.Model
	if w.Thinking != "" {
		label += " (" + w.Thinking + ")"
	}
	return label
}

// BoardPost is an immutable entry in a task's append-only message board.
// Seq is strictly monotonically increasing per task starting at 1.
type BoardPost struct {
	ID         string         `json:"id"`
	TaskID     string         `json:"task_id"`
	Seq        int64          `json:"seq"`
	AuthorID   string         `json:"author_id"`
	Kind       PostKind       `json:"kind"`
	Recipients []string       `json:"recipients,omitempty"`
	RefSHA     string         `json:"ref_sha,omitempty"`
	Body       string         `json:"body"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
}

// MetaInt64 reads a sequence number from an in-memory or JSON-decoded post.
func (p *BoardPost) MetaInt64(key string) int64 {
	switch v := p.Metadata[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	default:
		return 0
	}
}

// MetaString returns the trimmed metadata string, or an empty string if absent.
func (p *BoardPost) MetaString(key string) string {
	v, _ := p.Metadata[key].(string)
	return strings.TrimSpace(v)
}

// MetaStrings reads metadata strings from an in-memory or JSON-decoded post.
func (p *BoardPost) MetaStrings(key string) []string {
	switch raw := p.Metadata[key].(type) {
	case []string:
		return raw
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// MemberCursor tracks per-member read and processed board sequence positions
// to prevent duplicate wakeup on already-handled messages.
type MemberCursor struct {
	TaskID           string    `json:"task_id"`
	MemberID         string    `json:"member_id"`
	LastReadSeq      int64     `json:"last_read_seq"`
	LastProcessedSeq int64     `json:"last_processed_seq"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// PermissionRequest records an ACP tool permission check and its full audit
// trail (policy auto-decision, user approval, delegated lead approval, or
// always_allow mode).
type PermissionRequest struct {
	ID            string          `json:"id"`
	TaskID        string          `json:"task_id"`
	WorkerID      string          `json:"worker_id"`
	ToolName      string          `json:"tool_name"`
	CommandOrPath string          `json:"command_or_path"`
	RawParams     json.RawMessage `json:"raw_params,omitempty"`
	MatchedRule   string          `json:"matched_rule,omitempty"`
	Decision      Decision        `json:"decision"`
	DecidedBy     DecidedBy       `json:"decided_by,omitempty"`
	NonDelegable  bool            `json:"non_delegable,omitempty"`
	Reason        string          `json:"reason,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
	ResolvedAt    *time.Time      `json:"resolved_at,omitempty"`
}

// ProfileView is the wire representation of an authorized member profile
// exposed to leads and CLI users.
type ProfileView struct {
	ID          string   `json:"id"`
	Agent       string   `json:"agent"`
	Model       string   `json:"model,omitempty"`
	Thinking    string   `json:"thinking,omitempty"`
	BestFor     string   `json:"best_for,omitempty"`
	Fallback    string   `json:"fallback,omitempty"`
	Source      string   `json:"source,omitempty"`
	Available   bool     `json:"available"`
	CommandHint string   `json:"command_hint,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
}

// DetectedCLI describes a locally installed official CLI found via PATH lookup
// without ever executing it.
type DetectedCLI struct {
	Agent        string `json:"agent"`
	Binary       string `json:"binary"`
	Path         string `json:"path,omitempty"`
	Installed    bool   `json:"installed"`
	ACPBinary    string `json:"acp_binary,omitempty"`
	ACPPath      string `json:"acp_path,omitempty"`
	ACPAvailable bool   `json:"acp_available"`
	ViaFallback  bool   `json:"via_fallback,omitempty"`
	Authorized   bool   `json:"authorized"`
}

// ProfileIssue reports an error or warning from `swarx profiles validate`.
type ProfileIssue struct {
	ProfileID string `json:"profile_id,omitempty"`
	Severity  string `json:"severity"` // "error" or "warning"
	Code      string `json:"code"`
	Message   string `json:"message"`
}
