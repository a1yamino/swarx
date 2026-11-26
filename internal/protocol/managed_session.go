package protocol

// HeaderManagedSession carries recovery evidence from an interactive CLI or
// its MCP process. Lead ownership is carried separately.
const HeaderManagedSession = "X-Swarx-Managed-Session"

type ManagedSession struct {
	TaskID        string `json:"task_id,omitempty"`
	TabID         string `json:"tab_id,omitempty"`
	PTYID         string `json:"pty_id"`
	AGYID         string `json:"agy_id,omitempty"`
	HasAGYContext bool   `json:"has_agy_context,omitempty"`
	CodexID       string `json:"codex_id,omitempty"`
}
