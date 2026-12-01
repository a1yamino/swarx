// Package acp wraps github.com/coder/acp-go-sdk@v0.20.0 with a driver,
// adapter, session, and client-pool abstraction for Swarx background
// workers.
//
// Built-in ACP adapters target `agy acp --stdio` (antigravity) and `codex-acp`
// (PATH-first with `npx` fallback), while preserving extension points for
// configurable ACP servers (e.g., pi-acp, claude-code-acp) and non-ACP
// drivers.
package acp

import (
	"context"
	"encoding/json"
	"io"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/a1yamino/swarx/internal/protocol"
)

// DriverKind distinguishes ACP-speaking drivers from future non-ACP adapters
// (such as acpx or CLI one-shot runners).
type DriverKind string

const (
	DriverKindACP   DriverKind = "acp"
	DriverKindPiRPC DriverKind = "pi_rpc"
)

// Driver opens worker sessions for a specific agent runtime.
// Both ACP drivers and future non-ACP drivers implement this interface.
type Driver interface {
	Name() string
	Aliases() []string
	Kind() DriverKind
	Open(ctx context.Context, spec SessionSpec) (Session, error)
}

// Session represents a single live worker session managed by ClientPool.
type Session interface {
	DriverName() string
	NativeSessionID() string
	Capabilities() SessionCapabilities
	ConfigOptions() []ConfigOption
	Warnings() []string
	Prompt(ctx context.Context, text string) (PromptResult, error)
	SetModel(ctx context.Context, model string) error
	SetThinking(ctx context.Context, level string) error
	Cancel(ctx context.Context) error
	Close() error
	Done() <-chan struct{}
}

// Transport abstracts the bidirectional byte stream to an ACP server process
// (either a real stdio child process or an in-process io.Pipe pair for tests).
type Transport interface {
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	Stderr() string
	Close() error
}

// TransportFactory constructs a Transport for an ACP session.
type TransportFactory func(ctx context.Context, spec SessionSpec) (Transport, error)

// MCPServerConfig describes a stdio MCP server injected into a worker session
// via ACP `NewSessionRequest.McpServers` / `LoadSessionRequest.McpServers`.
type MCPServerConfig struct {
	Name    string            `json:"name"`
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// SessionSpec configures how a worker session is opened or resumed.
type SessionSpec struct {
	OnNewSessionConfig func([]ConfigOption) error
	VerifySelection    bool
	WorkerID           string
	Cwd                string
	Model              string // empty inherits official CLI default
	ForegroundModel    string // if set, select and verify this model before opening the session
	Thinking           string // empty inherits official CLI default
	Mode               string // optional ACP session mode
	ResumeSessionID    string // non-empty triggers cross-process session/load
	MCPServers         []MCPServerConfig
	Env                map[string]string
	OnEvent            EventHandler
	OnPermission       PermissionHandler
}

// SessionCapabilities summarizes agent capabilities negotiated during ACP
// Initialize.
type SessionCapabilities struct {
	LoadSession   bool   `json:"load_session"`
	ResumeSession bool   `json:"resume_session"`
	AgentName     string `json:"agent_name,omitempty"`
	AgentVersion  string `json:"agent_version,omitempty"`
}

// ConfigChoice is one selectable value inside a SessionConfigOption.
type ConfigChoice struct {
	Value          string   `json:"value"`
	Name           string   `json:"name,omitempty"`
	Description    string   `json:"description,omitempty"`
	Group          string   `json:"group,omitempty"`
	ThinkingLevels []string `json:"thinking_levels,omitempty"`
}

// ConfigOption is a driver-agnostic view of an ACP SessionConfigOption.
type ConfigOption struct {
	ID           string         `json:"id"`
	Name         string         `json:"name,omitempty"`
	Category     string         `json:"category,omitempty"` // e.g. "model", "thought_level", "mode"
	CurrentValue string         `json:"current_value,omitempty"`
	Choices      []ConfigChoice `json:"choices,omitempty"`
}

// PromptResult captures the outcome of a single Prompt turn.
type PromptResult struct {
	StopReason string `json:"stop_reason"`
	Text       string `json:"text,omitempty"`
}

// NormalizedToolCall holds trusted operation parameters extracted directly from
// an ACP ToolCall / ToolCallUpdate without trusting natural-language reasoning.
type NormalizedToolCall struct {
	ToolCallID    string          `json:"tool_call_id,omitempty"`
	ToolName      string          `json:"tool_name"`
	MCPServer     string          `json:"mcp_server,omitempty"`
	ToolKind      string          `json:"tool_kind,omitempty"`
	Title         string          `json:"title,omitempty"`
	Command       string          `json:"command,omitempty"`
	CommandArgs   []string        `json:"command_args,omitempty"`
	Cwd           string          `json:"cwd,omitempty"`
	Paths         []string        `json:"paths,omitempty"`
	CommandOrPath string          `json:"command_or_path,omitempty"`
	RawParams     json.RawMessage `json:"raw_params,omitempty"`
}

// PermissionOutcome is the decision returned by a PermissionHandler to answer
// an ACP `session/request_permission` callback.
type PermissionOutcome string

const (
	PermissionAllowOnce    PermissionOutcome = "allow_once"
	PermissionAllowAlways  PermissionOutcome = "allow_always"
	PermissionRejectOnce   PermissionOutcome = "reject_once"
	PermissionRejectAlways PermissionOutcome = "reject_always"
	PermissionCancelled    PermissionOutcome = "cancelled"
)

// PermissionOptionView describes one selectable permission option offered by
// the ACP server.
type PermissionOptionView struct {
	OptionID string `json:"option_id"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
}

// PermissionPrompt is passed to SessionSpec.OnPermission when a worker's tool
// call pauses on ACP RequestPermission.
type PermissionPrompt struct {
	SessionID  string                       `json:"session_id"`
	ToolCallID string                       `json:"tool_call_id"`
	Driver     string                       `json:"driver"`
	Normalized NormalizedToolCall           `json:"normalized"`
	Options    []PermissionOptionView       `json:"options"`
	Raw        sdk.RequestPermissionRequest `json:"-"`
}

// PermissionResolution carries the outcome chosen by the policy/approval layer.
type PermissionResolution struct {
	Outcome  PermissionOutcome `json:"outcome"`
	OptionID string            `json:"option_id,omitempty"` // optional explicit option ID override
	Reason   string            `json:"reason,omitempty"`
}

// PermissionHandler blocks until a permission decision is reached (either
// immediately via policy engine / always_allow, or paused awaiting user /
// delegated lead resolution).
type PermissionHandler func(ctx context.Context, req PermissionPrompt) (PermissionResolution, error)

// EventType classifies streamed ACP session events.
type EventType string

const (
	EventMessageChunk   EventType = "message_chunk"
	EventThoughtChunk   EventType = "thought_chunk"
	EventToolCall       EventType = "tool_call"
	EventToolCallUpdate EventType = "tool_call_update"
	EventConfigUpdate   EventType = "config_update"
	EventModeUpdate     EventType = "mode_update"
	EventWarning        EventType = "warning"
)

// Event is a normalized streaming event emitted during an ACP session.
type Event struct {
	Type          EventType           `json:"type"`
	SessionID     string              `json:"session_id"`
	Timestamp     time.Time           `json:"timestamp"`
	Text          string              `json:"text,omitempty"`
	ToolCall      *NormalizedToolCall `json:"tool_call,omitempty"`
	ToolStatus    string              `json:"tool_status,omitempty"`
	RawOutput     json.RawMessage     `json:"raw_output,omitempty"`
	ModeID        string              `json:"mode_id,omitempty"`
	ConfigOptions []ConfigOption      `json:"config_options,omitempty"`
	Warning       string              `json:"warning,omitempty"`
}

// EventHandler receives streamed events for a session.
type EventHandler func(Event)

// ToWorkerActivity converts a runtime Event into a protocol.WorkerActivityEvent
// suitable for SSE feeds in the desktop workbench and CLI logs.
func (e Event) ToWorkerActivity(taskID, workerID, workerName string) *protocol.WorkerActivityEvent {
	ts := e.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	act := &protocol.WorkerActivityEvent{
		TaskID:     taskID,
		WorkerID:   workerID,
		WorkerName: workerName,
		Kind:       string(e.Type),
		Text:       e.Text,
		Timestamp:  ts,
	}
	if e.ToolCall != nil {
		act.ToolName = e.ToolCall.ToolName
		act.Data = map[string]any{
			"tool_call_id":    e.ToolCall.ToolCallID,
			"tool_kind":       e.ToolCall.ToolKind,
			"command_or_path": e.ToolCall.CommandOrPath,
			"command":         e.ToolCall.Command,
			"cwd":             e.ToolCall.Cwd,
			"paths":           e.ToolCall.Paths,
		}
		if e.ToolStatus != "" {
			act.Data["status"] = e.ToolStatus
		}
	}
	if e.Warning != "" {
		act.Text = e.Warning
	}
	return act
}
