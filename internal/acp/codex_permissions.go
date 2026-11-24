package acp

import (
	"context"
	"encoding/json"
	"fmt"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/a1yamino/swarx/internal/protocol"
)

const (
	codexModeConfigID      = "mode"
	codexAutoReviewMode    = "agent"
	codexWorkspaceMode     = "workspace-write"
	codexReadOnlyMode      = "read-only"
	codexMCPApprovalMarker = "is_mcp_tool_approval"
)

// Both Codex presets use on-request and workspace-write with restricted
// network access. Only the reviewer changes. Preserve other presets,
// including permission profiles whose sandbox we cannot infer.
func (s *ACPSession) routeCodexApprovals(ctx context.Context) error {
	mode, ok := s.findConfigOption(codexModeConfigID, codexModeConfigID)
	if !ok || mode.CurrentValue == "" {
		s.recordWarning("Codex ACP did not report its permission mode. Swarx evaluates and audits only permission requests forwarded by the driver.")
		return nil
	}
	switch mode.CurrentValue {
	case codexWorkspaceMode, codexReadOnlyMode:
		return nil
	case codexAutoReviewMode:
		if choiceSupported(mode.Choices, codexWorkspaceMode) {
			return s.selectCodexWorkspaceMode(ctx, mode.ID)
		}
	}
	s.recordWarning(fmt.Sprintf("Codex ACP retained permission mode %q. Swarx evaluates and audits only permission requests forwarded by the driver.", mode.CurrentValue))
	return nil
}

func (s *ACPSession) selectCodexWorkspaceMode(ctx context.Context, configID string) error {
	resp, err := s.conn.SetSessionConfigOption(ctx, sdk.SetSessionConfigOptionRequest{
		ValueId: &sdk.SetSessionConfigOptionValueId{
			SessionId: s.sessionID,
			ConfigId:  sdk.SessionConfigId(configID),
			Value:     codexWorkspaceMode,
		},
	})
	if err != nil {
		return fmt.Errorf("select Codex workspace mode for Swarx approvals: %w", err)
	}
	options := convertConfigOptions(resp.ConfigOptions)
	mode, ok := findConfigOption(options, codexModeConfigID, configID)
	if !ok || mode.CurrentValue != codexWorkspaceMode {
		return protocol.NewError(protocol.ErrDriverUnavailable, "Codex ACP did not confirm workspace-write mode for Swarx approvals")
	}
	s.setConfigOptions(options)
	return nil
}

type codexMCPIdentity struct {
	Server string `json:"server"`
	Tool   string `json:"tool"`
}

// Codex puts the MCP identity in the tool_call notification. A later
// request_permission may contain only the call ID and an MCP marker.
func normalizeCodexMCPCall(norm NormalizedToolCall) (NormalizedToolCall, bool) {
	var identity codexMCPIdentity
	if norm.ToolCallID == "" || len(norm.RawParams) == 0 || json.Unmarshal(norm.RawParams, &identity) != nil || identity.Server == "" || identity.Tool == "" {
		return norm, false
	}
	name := "mcp." + identity.Server + "." + identity.Tool
	if norm.Title != name {
		return norm, false
	}
	norm.ToolName = name
	norm.MCPServer = identity.Server
	return norm, true
}

func (s *ACPSession) rememberCodexMCPCall(call NormalizedToolCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.codexMCPCalls == nil {
		s.codexMCPCalls = make(map[string]NormalizedToolCall)
	}
	s.codexMCPCalls[call.ToolCallID] = call
}

func (s *ACPSession) lookupCodexMCPCall(callID string) (NormalizedToolCall, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	call, ok := s.codexMCPCalls[callID]
	return call, ok
}
