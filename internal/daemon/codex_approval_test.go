package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/a1yamino/swarx/internal/acp"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/tests/fakeacp"
)

func TestCodexApprovalPreservesReadOnlyMode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	driver := acp.NewACPDriver(acp.NewCodexAdapter(acp.CodexOptions{}),
		acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
			return fakeacp.NewPipeTransport(fakeacp.NewServer(fakeacp.Config{
				Dialect:     fakeacp.DialectCodex,
				InitialMode: "read-only",
				OnTurn: func(_ context.Context, turn *fakeacp.TurnContext) (sdk.PromptResponse, error) {
					if mode := turn.Config["mode"]; mode != "read-only" {
						return sdk.PromptResponse{}, fmt.Errorf("worker prompt mode = %q, want read-only", mode)
					}
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
			})), nil
		}),
	)
	sess, err := driver.Open(ctx, acp.SessionSpec{
		Cwd: t.TempDir(),
		OnPermission: func(context.Context, acp.PermissionPrompt) (acp.PermissionResolution, error) {
			return acp.PermissionResolution{Outcome: acp.PermissionCancelled}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if _, err := sess.Prompt(ctx, "Verify the active session mode"); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonCodexApprovalRouting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	outcomes := make(chan error, 1)
	driver := acp.NewACPDriver(acp.NewCodexAdapter(acp.CodexOptions{}),
		acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
			return fakeacp.NewPipeTransport(fakeacp.NewServer(fakeacp.Config{
				Dialect:     fakeacp.DialectCodex,
				InitialMode: "agent",
				OnTurn: func(ctx context.Context, turn *fakeacp.TurnContext) (sdk.PromptResponse, error) {
					err := exerciseCodexApprovals(ctx, turn)
					outcomes <- err
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, err
				},
			})), nil
		}),
	)
	registry := acp.NewRegistry()
	if err := registry.Register(driver); err != nil {
		t.Fatal(err)
	}
	_, cli, repo := startTestDaemon(t, func(cfg *Config) {
		cfg.Runtime = nil
		cfg.ACPPool = acp.NewClientPool(registry)
		cfg.DisableGlobalConfig = true
		cfg.WorkerMCPConfig = DefaultWorkerMCPConfig(cfg.SocketPath, "/usr/bin/false")
	})
	if err := os.MkdirAll(filepath.Join(repo, ".swarx"), 0o755); err != nil {
		t.Fatal(err)
	}
	const rules = `rules:
  - id: deny-diff
    action: mcp_tool
    tool: mcp.swarx.worker_diff
    verdict: deny
  - id: allow-trusted-read
    action: mcp_tool
    tool: mcp.trusted.read_snapshot
    verdict: allow
  - id: ask-trusted-inspect
    action: mcp_tool
    tool: mcp.trusted.inspect_diff
    verdict: ask
  - id: deny-unapproved-read
    action: mcp_tool
    tool: mcp.trusted.read_unapproved
    verdict: deny
  - id: allow-sandbox-test
    tool: request_permissions
    verdict: allow
`
	if err := os.WriteFile(filepath.Join(repo, ".swarx", "policy.yaml"), []byte(rules), 0o600); err != nil {
		t.Fatal(err)
	}
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repo, Title: "Codex approval routing", Goal: "Check the approval boundary",
		LeadAgent: protocol.AgentCodex, LeadApprovalMode: protocol.ApprovalAlwaysAllow, WorktreeMode: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", ForegroundModel: "gpt-5-codex",
		Brief: "Exercise the worker approval boundary", Worktree: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"mcp.untrusted.worker_read_board", "request_permissions"} {
		wait, err := cli.Wait(ctx, task.Task.ID, protocol.WaitRequest{TimeoutSeconds: 5})
		if err != nil || wait.Event.Type != protocol.EventPermissionRequested || wait.Event.Permission == nil {
			t.Fatalf("expected an actionable approval for %s, got %+v (%v)", tool, wait, err)
		}
		pending := wait.Event.Permission
		if pending.ToolName != tool || !pending.NonDelegable || pending.Decision != protocol.DecisionPending {
			t.Fatalf("%s should require direct user approval: %+v", tool, pending)
		}
		if _, err := cli.ApprovePermission(ctx, task.Task.ID, pending.ID, protocol.ApprovePermissionRequest{
			Decision: protocol.DecisionAllow, DecidedBy: protocol.DecidedByLeadDelegated,
		}); !protocol.IsCode(err, protocol.ErrNonDelegablePermission) {
			t.Fatalf("delegated approval of %s returned %v", tool, err)
		}
		if _, err := cli.ApprovePermission(ctx, task.Task.ID, pending.ID, protocol.ApprovePermissionRequest{
			Decision: protocol.DecisionDeny, DecidedBy: protocol.DecidedByUser,
		}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case err := <-outcomes:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	audit, err := cli.ListPermissions(ctx, task.Task.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		decision protocol.Decision
		actor    protocol.DecidedBy
		rule     string
	}{
		"mcp.swarx.worker_read_board":     {protocol.DecisionAllow, protocol.DecidedByPolicyAuto, "baseline:worker-mcp-tool"},
		"mcp.swarx.worker_diff":           {protocol.DecisionDeny, protocol.DecidedByPolicyAuto, "repo:deny-diff"},
		"mcp.trusted.read_snapshot":       {protocol.DecisionAllow, protocol.DecidedByPolicyAuto, "repo:allow-trusted-read"},
		"mcp.trusted.inspect_diff":        {protocol.DecisionAllow, protocol.DecidedByAlwaysAllow, "repo:ask-trusted-inspect"},
		"mcp.trusted.read_unapproved":     {protocol.DecisionDeny, protocol.DecidedByPolicyAuto, "repo:deny-unapproved-read"},
		"mcp.untrusted.worker_read_board": {protocol.DecisionDeny, protocol.DecidedByUser, "runtime:user-approval-required"},
		"request_permissions":             {protocol.DecisionDeny, protocol.DecidedByUser, "runtime:user-approval-required"},
	}
	if len(audit.Permissions) != len(want) {
		t.Fatalf("expected %d attributable permission decisions, got %+v", len(want), audit.Permissions)
	}
	for _, permission := range audit.Permissions {
		expected, ok := want[permission.ToolName]
		if !ok || permission.WorkerID != worker.Worker.ID || permission.Decision != expected.decision || permission.DecidedBy != expected.actor || permission.MatchedRule != expected.rule {
			t.Fatalf("unexpected permission decision: %+v", permission)
		}
		delete(want, permission.ToolName)
	}
}

func exerciseCodexApprovals(ctx context.Context, turn *fakeacp.TurnContext) error {
	if mode := turn.Config["mode"]; mode != "workspace-write" {
		return fmt.Errorf("worker prompt mode = %q, want workspace-write", mode)
	}
	options := []sdk.PermissionOption{
		{OptionId: "allow_once", Kind: sdk.PermissionOptionKindAllowOnce, Name: "Allow once"},
		{OptionId: "reject_once", Kind: sdk.PermissionOptionKindRejectOnce, Name: "Reject once"},
	}
	for _, tc := range []struct {
		server, tool, want string
	}{
		{"swarx", "worker_read_board", "allow_once"},
		{"swarx", "worker_diff", "reject_once"},
		{"trusted", "read_snapshot", "allow_once"},
		{"trusted", "inspect_diff", "allow_once"},
		{"trusted", "read_unapproved", "reject_once"},
		{"untrusted", "worker_read_board", "reject_once"},
	} {
		id := sdk.ToolCallId(tc.server + "." + tc.tool)
		raw, err := json.Marshal(map[string]any{"server": tc.server, "tool": tc.tool, "arguments": map[string]any{}})
		if err != nil {
			return err
		}
		if err := turn.Conn.SessionUpdate(ctx, sdk.SessionNotification{
			SessionId: turn.SessionID,
			Update: sdk.SessionUpdate{ToolCall: &sdk.SessionUpdateToolCall{
				ToolCallId: id, Title: "mcp." + tc.server + "." + tc.tool, Kind: sdk.ToolKindExecute,
				Status: sdk.ToolCallStatusInProgress, RawInput: raw,
			}},
		}); err != nil {
			return err
		}
		res, err := turn.Conn.RequestPermission(ctx, sdk.RequestPermissionRequest{
			SessionId: turn.SessionID, Options: options, Meta: sdk.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
			ToolCall: sdk.ToolCallUpdate{ToolCallId: id, Kind: sdk.PatchSet(sdk.ToolKindExecute)},
		})
		if err != nil || res.Outcome.Selected == nil || string(res.Outcome.Selected.OptionId) != tc.want {
			return fmt.Errorf("%s permission = %+v (%v), want %s", tc.tool, res.Outcome, err, tc.want)
		}
	}
	res, err := turn.Conn.RequestPermission(ctx, sdk.RequestPermissionRequest{
		SessionId: turn.SessionID, Options: options, Meta: sdk.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
		ToolCall: sdk.ToolCallUpdate{ToolCallId: "uncorrelated", Kind: sdk.PatchSet(sdk.ToolKindExecute)},
	})
	if err != nil || res.Outcome.Cancelled == nil {
		return fmt.Errorf("unattributable MCP permission = %+v (%v), want cancellation", res.Outcome, err)
	}
	res, err = turn.Conn.RequestPermission(ctx, sdk.RequestPermissionRequest{
		SessionId: turn.SessionID, Options: options,
		ToolCall: sdk.ToolCallUpdate{
			ToolCallId: "additional", Name: sdk.PatchSet("request_permissions"), Kind: sdk.PatchSet(sdk.ToolKindOther),
			RawInput: sdk.PatchSet(json.RawMessage(`{"permissions":{"network":{"enabled":true}}}`)),
		},
	})
	if err != nil || res.Outcome.Selected == nil || res.Outcome.Selected.OptionId != "reject_once" {
		return fmt.Errorf("additional sandbox permission = %+v (%v), want user rejection", res.Outcome, err)
	}
	return nil
}

func TestDaemonCodexGlobalPolicyAllowsExternalMCPAndSandboxExpansion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	outcomes := make(chan error, 1)
	driver := acp.NewACPDriver(acp.NewCodexAdapter(acp.CodexOptions{}),
		acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
			return fakeacp.NewPipeTransport(fakeacp.NewServer(fakeacp.Config{
				Dialect:     fakeacp.DialectCodex,
				InitialMode: "agent",
				OnTurn: func(ctx context.Context, turn *fakeacp.TurnContext) (sdk.PromptResponse, error) {
					err := exerciseCodexGlobalAllowApprovals(ctx, turn)
					outcomes <- err
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, err
				},
			})), nil
		}),
	)
	registry := acp.NewRegistry()
	if err := registry.Register(driver); err != nil {
		t.Fatal(err)
	}
	globalPolicyPath := filepath.Join(t.TempDir(), "policy.yaml")
	const globalPolicy = `default_approval_mode: always_allow
default_allow_lead_merge: true
rules:
  - id: allow-external-mcp
    action: mcp_tool
    tool: "*"
    verdict: allow
  - id: allow-codex-sandbox
    tool: request_permissions
    verdict: allow
`
	if err := os.WriteFile(globalPolicyPath, []byte(globalPolicy), 0o600); err != nil {
		t.Fatal(err)
	}

	_, cli, repo := startTestDaemon(t, func(cfg *Config) {
		cfg.Runtime = nil
		cfg.ACPPool = acp.NewClientPool(registry)
		cfg.GlobalPolicyPath = globalPolicyPath
		cfg.DisableGlobalConfig = false
		cfg.WorkerMCPConfig = DefaultWorkerMCPConfig(cfg.SocketPath, "/usr/bin/false")
	})
	if err := os.MkdirAll(filepath.Join(repo, ".swarx"), 0o755); err != nil {
		t.Fatal(err)
	}
	const repoRules = `rules:
  - id: deny-blocked-mcp
    action: mcp_tool
    tool: mcp.blocked.secret
    verdict: deny
`
	if err := os.WriteFile(filepath.Join(repo, ".swarx", "policy.yaml"), []byte(repoRules), 0o600); err != nil {
		t.Fatal(err)
	}

	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repo, Title: "Codex global policy allow", Goal: "Allow external MCP and sandbox expansion via global policy",
		LeadAgent: protocol.AgentCodex, WorktreeMode: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatal(err)
	}
	if task.Task.LeadApprovalMode != protocol.ApprovalAlwaysAllow || !task.Task.AllowLeadMerge {
		t.Fatalf("expected task to inherit global policy defaults, got %+v", task.Task)
	}

	worker, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", ForegroundModel: "gpt-5-codex",
		Brief: "Exercise global MCP and sandbox allow rules", Worktree: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-outcomes:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	audit, err := cli.ListPermissions(ctx, task.Task.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		decision protocol.Decision
		actor    protocol.DecidedBy
		rule     string
	}{
		"mcp.thirdparty.query": {protocol.DecisionAllow, protocol.DecidedByPolicyAuto, "global:allow-external-mcp"},
		"mcp.blocked.secret":   {protocol.DecisionDeny, protocol.DecidedByPolicyAuto, "repo:deny-blocked-mcp"},
		"mcp.swarx.swarm_spawn": {protocol.DecisionDeny, protocol.DecidedByPolicyAuto, "baseline:forbidden-worker-tool"},
		"request_permissions":  {protocol.DecisionAllow, protocol.DecidedByPolicyAuto, "global:allow-codex-sandbox"},
	}
	if len(audit.Permissions) != len(want) {
		t.Fatalf("expected %d audit entries, got %+v", len(want), audit.Permissions)
	}
	for _, p := range audit.Permissions {
		expected, ok := want[p.ToolName]
		if !ok || p.WorkerID != worker.Worker.ID || p.Decision != expected.decision || p.DecidedBy != expected.actor || p.MatchedRule != expected.rule {
			t.Fatalf("unexpected permission audit entry: %+v", p)
		}
		delete(want, p.ToolName)
	}
}

func exerciseCodexGlobalAllowApprovals(ctx context.Context, turn *fakeacp.TurnContext) error {
	options := []sdk.PermissionOption{
		{OptionId: "allow_once", Kind: sdk.PermissionOptionKindAllowOnce, Name: "Allow once"},
		{OptionId: "reject_once", Kind: sdk.PermissionOptionKindRejectOnce, Name: "Reject once"},
	}
	for _, tc := range []struct {
		server, tool, want string
	}{
		{"thirdparty", "query", "allow_once"},
		{"blocked", "secret", "reject_once"},
		{"swarx", "swarm_spawn", "reject_once"},
	} {
		id := sdk.ToolCallId(tc.server + "." + tc.tool)
		raw, err := json.Marshal(map[string]any{"server": tc.server, "tool": tc.tool, "arguments": map[string]any{}})
		if err != nil {
			return err
		}
		if err := turn.Conn.SessionUpdate(ctx, sdk.SessionNotification{
			SessionId: turn.SessionID,
			Update: sdk.SessionUpdate{ToolCall: &sdk.SessionUpdateToolCall{
				ToolCallId: id, Title: "mcp." + tc.server + "." + tc.tool, Kind: sdk.ToolKindExecute,
				Status: sdk.ToolCallStatusInProgress, RawInput: raw,
			}},
		}); err != nil {
			return err
		}
		res, err := turn.Conn.RequestPermission(ctx, sdk.RequestPermissionRequest{
			SessionId: turn.SessionID, Options: options, Meta: sdk.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
			ToolCall: sdk.ToolCallUpdate{ToolCallId: id, Kind: sdk.PatchSet(sdk.ToolKindExecute)},
		})
		if err != nil || res.Outcome.Selected == nil || string(res.Outcome.Selected.OptionId) != tc.want {
			return fmt.Errorf("%s.%s permission = %+v (%v), want %s", tc.server, tc.tool, res.Outcome, err, tc.want)
		}
	}
	res, err := turn.Conn.RequestPermission(ctx, sdk.RequestPermissionRequest{
		SessionId: turn.SessionID, Options: options,
		ToolCall: sdk.ToolCallUpdate{
			ToolCallId: "additional", Name: sdk.PatchSet("request_permissions"), Kind: sdk.PatchSet(sdk.ToolKindOther),
			RawInput: sdk.PatchSet(json.RawMessage(`{"permissions":{"network":{"enabled":true}}}`)),
		},
	})
	if err != nil || res.Outcome.Selected == nil || res.Outcome.Selected.OptionId != "allow_once" {
		return fmt.Errorf("global allowed sandbox permission = %+v (%v), want allow_once", res.Outcome, err)
	}
	return nil
}
