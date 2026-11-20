package protocol

import (
	"encoding/json"
	"time"
)

// WaitEvent is the structured event returned by swarm_wait when an actionable
// condition occurs or the wait interval times out with a heartbeat.
type WaitEvent struct {
	Type       WaitEventType         `json:"type"`
	TaskID     string                `json:"task_id"`
	Seq        int64                 `json:"seq,omitempty"`
	Timestamp  time.Time             `json:"timestamp"`
	Summary    string                `json:"summary,omitempty"`
	WorkerID   string                `json:"worker_id,omitempty"`
	WorkerName string                `json:"worker_name,omitempty"`
	Permission *PermissionRequest    `json:"permission,omitempty"`
	Post       *BoardPost            `json:"post,omitempty"`
	Rework     *ReworkEscalationInfo `json:"rework,omitempty"`
	Merge      *MergeConflictInfo    `json:"merge,omitempty"`
	Ready      *ReadyForLeadInfo     `json:"ready,omitempty"`
}

// ReworkEscalationInfo carries structured context when verification failures
// hit the task's rework_limit and escalate to the foreground lead.
type ReworkEscalationInfo struct {
	WorkerID       string `json:"worker_id"`
	WorkerName     string `json:"worker_name"`
	ReworkCount    int    `json:"rework_count"`
	ReworkLimit    int    `json:"rework_limit"`
	LastRefSHA     string `json:"last_ref_sha,omitempty"`
	LastFailure    string `json:"last_failure,omitempty"`
	VerifierName   string `json:"verifier_name,omitempty"`
	EscalationPost int64  `json:"escalation_post_seq,omitempty"`
}

// MergeConflictInfo carries context when a verified worktree branch cannot be
// merged automatically (unauthorized, conflict, dirty main worktree, or SHA
// drift).
type MergeConflictInfo struct {
	WorkerID        string   `json:"worker_id"`
	WorkerName      string   `json:"worker_name"`
	BranchName      string   `json:"branch_name"`
	BaseSHA         string   `json:"base_sha,omitempty"`
	HeadSHA         string   `json:"head_sha,omitempty"`
	Reason          string   `json:"reason"` // e.g. "unauthorized", "merge_conflict", "dirty_worktree", "sha_drift"
	ConflictedFiles []string `json:"conflicted_files,omitempty"`
	Message         string   `json:"message,omitempty"`
}

// ReadyForLeadInfo summarizes verified work ready for the lead's final review
// and swarm_complete call.
type ReadyForLeadInfo struct {
	WorkerID   string   `json:"worker_id,omitempty"`
	WorkerName string   `json:"worker_name,omitempty"`
	BranchName string   `json:"branch_name,omitempty"`
	HeadSHA    string   `json:"head_sha,omitempty"`
	Merged     bool     `json:"merged"`
	Summary    string   `json:"summary,omitempty"`
	Changed    []string `json:"changed_files,omitempty"`
}

// StreamEvent is an SSE envelope streamed from open-swarmd to CLI/GUI clients.
type StreamEvent struct {
	ID        string          `json:"id,omitempty"`
	Type      StreamEventType `json:"type"`
	TaskID    string          `json:"task_id,omitempty"`
	Timestamp time.Time       `json:"timestamp"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// WorkerActivityEvent is the payload of StreamWorkerActivity for read-only
// activity feeds in the desktop workbench and CLI logs.
type WorkerActivityEvent struct {
	TaskID     string         `json:"task_id"`
	WorkerID   string         `json:"worker_id"`
	WorkerName string         `json:"worker_name"`
	Kind       string         `json:"kind"` // e.g. "message_chunk", "tool_call", "tool_result", "status", "diff", "error"
	ToolName   string         `json:"tool_name,omitempty"`
	Text       string         `json:"text,omitempty"`
	Data       map[string]any `json:"data,omitempty"`
	Timestamp  time.Time      `json:"timestamp"`
}

// PTYFrame is a framed message exchanged between open-swarmd PTY host and
// attached clients (MyGo Ghostty terminal or `open-swarm attach`).
type PTYFrame struct {
	Type      PTYFrameType `json:"type"`
	SessionID string       `json:"session_id,omitempty"`
	Seq       uint64       `json:"seq,omitempty"`
	Data      []byte       `json:"data,omitempty"`
	Cols      int          `json:"cols,omitempty"`
	Rows      int          `json:"rows,omitempty"`
	CellW     int          `json:"cell_w,omitempty"`
	CellH     int          `json:"cell_h,omitempty"`
	ExitCode  *int         `json:"exit_code,omitempty"`
	Error     string       `json:"error,omitempty"`
	Timestamp time.Time    `json:"timestamp,omitempty"`
}
