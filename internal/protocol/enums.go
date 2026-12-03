// Package protocol defines the shared wire contract for swarxd, the
// swarx CLI / MCP server, and the MyGo desktop GUI.
//
// All enums serialize as explicit lowercase snake_case strings in JSON and
// SQLite. Call Valid() on incoming values at API and config boundaries.
package protocol

import "strings"

// TaskStatus represents the lifecycle state of a swarm task.
type TaskStatus string

const (
	TaskActive              TaskStatus = "active"
	TaskWaitingConfirmation TaskStatus = "waiting_confirmation"
	TaskWaitingMerge        TaskStatus = "waiting_merge"
	TaskCompleted           TaskStatus = "completed"
	TaskFailed              TaskStatus = "failed"
	TaskCancelled           TaskStatus = "cancelled"
)

// TaskStatuses lists all valid TaskStatus values.
var TaskStatuses = []TaskStatus{
	TaskActive,
	TaskWaitingConfirmation,
	TaskWaitingMerge,
	TaskCompleted,
	TaskFailed,
	TaskCancelled,
}

func (s TaskStatus) Valid() bool { return contains(TaskStatuses, s) }

// Terminal reports whether a task has reached an irreversible terminal state
// (`failed` or `cancelled`). Completed tasks enter a standby state that may be
// reopened for another collaboration round.
func (s TaskStatus) Terminal() bool {
	return s == TaskFailed || s == TaskCancelled
}

// Closed reports whether the task currently has no active collaboration round
// (`completed`, `failed`, or `cancelled`).
func (s TaskStatus) Closed() bool {
	return s == TaskCompleted || s.Terminal()
}

// WorkerStatus represents the lifecycle state of a background worker.
type WorkerStatus string

const (
	WorkerStarting             WorkerStatus = "starting"
	WorkerRunning              WorkerStatus = "running"
	WorkerIdle                 WorkerStatus = "idle"
	WorkerWaitingPermission    WorkerStatus = "waiting_permission"
	WorkerWaitingClarification WorkerStatus = "waiting_clarification"
	WorkerFailed               WorkerStatus = "failed"
	WorkerQuotaExhausted       WorkerStatus = "quota_exhausted"
	WorkerStopped              WorkerStatus = "stopped"
)

// WorkerStatuses lists all valid WorkerStatus values.
var WorkerStatuses = []WorkerStatus{
	WorkerStarting,
	WorkerRunning,
	WorkerIdle,
	WorkerWaitingPermission,
	WorkerWaitingClarification,
	WorkerFailed,
	WorkerQuotaExhausted,
	WorkerStopped,
}

func (s WorkerStatus) Valid() bool { return contains(WorkerStatuses, s) }

// Active reports whether the worker is actively executing or starting a turn.
func (s WorkerStatus) Active() bool { return s == WorkerStarting || s == WorkerRunning }

// Blocked reports whether the worker is paused waiting for external input.
func (s WorkerStatus) Blocked() bool {
	return s == WorkerWaitingPermission || s == WorkerWaitingClarification
}

// Resumable reports whether the worker can be retried or switched to another
// profile while retaining task context.
func (s WorkerStatus) Resumable() bool {
	return s == WorkerIdle || s == WorkerFailed || s == WorkerQuotaExhausted || s == WorkerStopped
}

// WorkerRole represents the responsibility assigned to a background worker.
type WorkerRole string

const (
	RoleFixer    WorkerRole = "fixer"
	RoleVerifier WorkerRole = "verifier"
	RoleGeneral  WorkerRole = "general"
)

// WorkerRoles lists all valid WorkerRole values.
var WorkerRoles = []WorkerRole{RoleFixer, RoleVerifier, RoleGeneral}

func (r WorkerRole) Valid() bool { return contains(WorkerRoles, r) }

// PostKind classifies an append-only board post.
type PostKind string

const (
	PostBrief               PostKind = "brief"
	PostAssignment          PostKind = "assignment"
	PostProgress            PostKind = "progress"
	PostSubmitVerify        PostKind = "submit_verify"
	PostIntegrationSnapshot PostKind = "integration_snapshot"
	PostVerifyPass          PostKind = "verify_pass"
	PostVerifyFail          PostKind = "verify_fail"
	PostReviewPass          PostKind = "review_pass"
	PostReviewFail          PostKind = "review_fail"
	PostTaskCompleted       PostKind = "task_completed"
	PostTaskReopened        PostKind = "task_reopened"
	PostClarification       PostKind = "clarification"
	PostReply               PostKind = "reply"
	PostEscalation          PostKind = "escalation"
	PostMonitorPing         PostKind = "monitor_ping"
)

// PostKinds lists all valid PostKind values.
var PostKinds = []PostKind{
	PostBrief,
	PostAssignment,
	PostProgress,
	PostSubmitVerify,
	PostIntegrationSnapshot,
	PostVerifyPass,
	PostVerifyFail,
	PostReviewPass,
	PostReviewFail,
	PostTaskCompleted,
	PostTaskReopened,
	PostClarification,
	PostReply,
	PostEscalation,
	PostMonitorPing,
}

func (k PostKind) Valid() bool { return contains(PostKinds, k) }

// AssignmentType distinguishes implementation and independent review work.
type AssignmentType string

const (
	AssignmentImplementation AssignmentType = "implementation"
	AssignmentReview         AssignmentType = "review"
)

func (a AssignmentType) Valid() bool {
	return a == AssignmentImplementation || a == AssignmentReview
}

// ApprovalMode controls how permission requests matching policy verdict "ask"
// are resolved. Hard "deny" verdicts are never bypassed in any mode.
type ApprovalMode string

const (
	// ApprovalManual requires the user to approve/deny via CLI or GUI.
	ApprovalManual ApprovalMode = "manual"
	// ApprovalLeadDelegated allows the foreground lead LLM to resolve delegable
	// pending permission requests via swarm_approve.
	ApprovalLeadDelegated ApprovalMode = "lead_delegated"
	// ApprovalAlwaysAllow auto-approves delegable "ask" requests with
	// decided_by="always_allow". Hard "deny" rules are never bypassed.
	ApprovalAlwaysAllow ApprovalMode = "always_allow"
)

// ApprovalModes lists all valid ApprovalMode values.
var ApprovalModes = []ApprovalMode{ApprovalManual, ApprovalLeadDelegated, ApprovalAlwaysAllow}

func (m ApprovalMode) Valid() bool { return contains(ApprovalModes, m) }

// LeadMayApprove reports whether the lead LLM is allowed to resolve delegable
// permission requests under this mode.
func (m ApprovalMode) LeadMayApprove() bool {
	return m == ApprovalLeadDelegated || m == ApprovalAlwaysAllow
}

// Verdict is the three-state result of the deterministic policy engine.
type Verdict string

const (
	VerdictAllow Verdict = "allow"
	VerdictDeny  Verdict = "deny"
	VerdictAsk   Verdict = "ask"
)

// Verdicts lists all valid Verdict values.
var Verdicts = []Verdict{VerdictAllow, VerdictDeny, VerdictAsk}

func (v Verdict) Valid() bool { return contains(Verdicts, v) }

// Decision is the persisted resolution state of a permission request.
type Decision string

const (
	DecisionPending Decision = "pending"
	DecisionAllow   Decision = "allow"
	DecisionDeny    Decision = "deny"
)

// Decisions lists all valid Decision values.
var Decisions = []Decision{DecisionPending, DecisionAllow, DecisionDeny}

func (d Decision) Valid() bool { return contains(Decisions, d) }

// Resolved reports whether the permission request has reached a final decision.
func (d Decision) Resolved() bool { return d == DecisionAllow || d == DecisionDeny }

// DecidedBy identifies the audit source of a permission decision.
type DecidedBy string

const (
	DecidedByPolicyAuto    DecidedBy = "policy_auto"
	DecidedByUser          DecidedBy = "user"
	DecidedByLeadDelegated DecidedBy = "lead_delegated"
	DecidedByAlwaysAllow   DecidedBy = "always_allow"
)

// DecidedBys lists all valid DecidedBy values.
var DecidedBys = []DecidedBy{
	DecidedByPolicyAuto,
	DecidedByUser,
	DecidedByLeadDelegated,
	DecidedByAlwaysAllow,
}

func (d DecidedBy) Valid() bool { return contains(DecidedBys, d) }

// WorktreeMode selects whether workers share the workspace or get isolated git
// worktrees.
type WorktreeMode string

const (
	WorktreeAuto WorktreeMode = "auto"
	WorktreeOn   WorktreeMode = "on"
	WorktreeOff  WorktreeMode = "off"
)

// WorktreeModes lists all valid WorktreeMode values.
var WorktreeModes = []WorktreeMode{WorktreeAuto, WorktreeOn, WorktreeOff}

func (m WorktreeMode) Valid() bool { return contains(WorktreeModes, m) }

// WorktreeScope describes the working directory prepared for a member.
type WorktreeScope string

const (
	WorktreeShared   WorktreeScope = "shared"
	WorktreeIsolated WorktreeScope = "isolated"
)

// TaskRootGitKind identifies the task checkout from which a member was spawned.
type TaskRootGitKind string

const (
	TaskRootGitCheckout       TaskRootGitKind = "checkout"
	TaskRootGitLinkedWorktree TaskRootGitKind = "linked_worktree"
)

// WorktreeReason records the decision made when preparing a member's workspace.
type WorktreeReason string

const (
	WorktreeReasonModeOn          WorktreeReason = "mode_on"
	WorktreeReasonModeOff         WorktreeReason = "mode_off"
	WorktreeReasonAutoVerifier    WorktreeReason = "auto_verifier"
	WorktreeReasonAutoNoWriters   WorktreeReason = "auto_no_active_writers"
	WorktreeReasonAutoOtherWriter WorktreeReason = "auto_other_active_writer"
	WorktreeReasonGitUnavailable  WorktreeReason = "git_unavailable"
	WorktreeReasonSharedOnly      WorktreeReason = "shared_only"
)

// WaitEventType classifies an event returned by swarm_wait.
type WaitEventType string

const (
	EventPermissionRequested    WaitEventType = "permission_requested"
	EventClarificationRequested WaitEventType = "clarification_requested"
	EventReworkEscalated        WaitEventType = "rework_escalated"
	EventMergeConflict          WaitEventType = "merge_conflict"
	EventReadyForLead           WaitEventType = "ready_for_lead"
	EventMonitorPing            WaitEventType = "monitor_ping"
	EventBoardMessage           WaitEventType = "board_message"
	EventHeartbeat              WaitEventType = "heartbeat"
)

// WaitEventTypes lists all valid WaitEventType values.
var WaitEventTypes = []WaitEventType{
	EventPermissionRequested,
	EventClarificationRequested,
	EventReworkEscalated,
	EventMergeConflict,
	EventReadyForLead,
	EventMonitorPing,
	EventBoardMessage,
	EventHeartbeat,
}

func (t WaitEventType) Valid() bool { return contains(WaitEventTypes, t) }

// NeedsLead reports whether this wait event requires attention from the lead or
// user, rather than being a periodic timeout heartbeat.
func (t WaitEventType) NeedsLead() bool { return t.Valid() && t != EventHeartbeat }

// StreamEventType classifies real-time daemon SSE events pushed to CLI/GUI.
type StreamEventType string

const (
	StreamTaskUpdated       StreamEventType = "task_updated"
	StreamTaskListUpdated   StreamEventType = "task_list_updated"
	StreamWorkerUpdated     StreamEventType = "worker_updated"
	StreamWorkerActivity    StreamEventType = "worker_activity"
	StreamBoardPosted       StreamEventType = "board_posted"
	StreamPermissionUpdated StreamEventType = "permission_updated"
	StreamWaitEvent         StreamEventType = "wait_event"
	StreamPTYUpdated        StreamEventType = "pty_updated"
	StreamPTYActivity       StreamEventType = "pty_activity"
	StreamTabUpdated        StreamEventType = "tab_updated"
	StreamTabDeleted        StreamEventType = "tab_deleted"
	StreamKeepalive         StreamEventType = "keepalive"
)

// StreamEventTypes lists all valid StreamEventType values.
var StreamEventTypes = []StreamEventType{
	StreamTaskUpdated,
	StreamTaskListUpdated,
	StreamWorkerUpdated,
	StreamWorkerActivity,
	StreamBoardPosted,
	StreamPermissionUpdated,
	StreamWaitEvent,
	StreamPTYUpdated,
	StreamPTYActivity,
	StreamTabUpdated,
	StreamTabDeleted,
	StreamKeepalive,
}

func (t StreamEventType) Valid() bool { return contains(StreamEventTypes, t) }

// AgentTabStatus represents the 4-state indicator light model for an Agent tab.
type AgentTabStatus string

const (
	AgentTabIdle    AgentTabStatus = "idle"
	AgentTabWorking AgentTabStatus = "working"
	AgentTabWaiting AgentTabStatus = "waiting"
	AgentTabError   AgentTabStatus = "error"
)

// AgentTabStatuses lists all valid AgentTabStatus values.
var AgentTabStatuses = []AgentTabStatus{
	AgentTabIdle,
	AgentTabWorking,
	AgentTabWaiting,
	AgentTabError,
}

func (s AgentTabStatus) Valid() bool { return contains(AgentTabStatuses, s) }

// PTYStatus represents the lifecycle state of a daemon-hosted foreground PTY.
type PTYStatus string

const (
	PTYRunning PTYStatus = "running"
	PTYExited  PTYStatus = "exited"
	PTYLost    PTYStatus = "lost"
)

// PTYStatuses lists all valid PTYStatus values.
var PTYStatuses = []PTYStatus{PTYRunning, PTYExited, PTYLost}

func (s PTYStatus) Valid() bool { return contains(PTYStatuses, s) }

// PTYFrameType identifies a frame exchanged over a PTY attach/mirror stream.
type PTYFrameType string

const (
	PTYFrameInput       PTYFrameType = "input"
	PTYFrameOutput      PTYFrameType = "output"
	PTYFrameResize      PTYFrameType = "resize"
	PTYFrameClear       PTYFrameType = "clear"
	PTYFrameSnapshot    PTYFrameType = "snapshot"
	PTYFrameMirrorFrame PTYFrameType = "mirror_frame"
	PTYFrameExited      PTYFrameType = "exited"
	PTYFrameError       PTYFrameType = "error"
	PTYFramePing        PTYFrameType = "ping"
	PTYFramePong        PTYFrameType = "pong"
)

// PTYFrameTypes lists all valid PTYFrameType values.
var PTYFrameTypes = []PTYFrameType{
	PTYFrameInput,
	PTYFrameOutput,
	PTYFrameResize,
	PTYFrameClear,
	PTYFrameSnapshot,
	PTYFrameMirrorFrame,
	PTYFrameExited,
	PTYFrameError,
	PTYFramePing,
	PTYFramePong,
}

func (t PTYFrameType) Valid() bool { return contains(PTYFrameTypes, t) }

// VerifyResult is the outcome of a verification or review.
type VerifyResult string

const (
	VerifyPass VerifyResult = "pass"
	VerifyFail VerifyResult = "fail"
)

func (r VerifyResult) Valid() bool { return r == VerifyPass || r == VerifyFail }

// Well-known official CLI agent identifiers used in profiles.yaml.
const (
	AgentAntigravity = "agy"
	AgentCodex       = "codex"
	AgentPi          = "pi"
	AgentClaude      = "claude"
)

// Well-known board participant identifiers.
const (
	MemberLead    = "lead"
	MemberMonitor = "monitor"
	MemberUser    = "user"
	MemberAll     = "all"
)

// IsReservedMemberName reports whether name collides (case-insensitively) with
// a built-in board participant or role-group mention alias. Singular role
// names ("fixer", "verifier", "general") remain valid worker names.
func IsReservedMemberName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case MemberLead, MemberAll, MemberUser, MemberMonitor,
		"verifiers", "fixers", "generals":
		return true
	default:
		return false
	}
}

// DefaultReworkLimit is the default number of failed verification rounds before
// rework escalates to the foreground lead.
const DefaultReworkLimit = 3

func contains[T comparable](set []T, v T) bool {
	for _, s := range set {
		if s == v {
			return true
		}
	}
	return false
}
