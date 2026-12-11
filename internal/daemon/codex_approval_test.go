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

	"github.com/stillpluto/swarx/internal/acp"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/tests/fakeacp"
)

type mcpApprovalCase struct {
	server, tool, want string
}

type auditExpectation struct {
	decision protocol.Decision
	actor    protocol.DecidedBy
	rule     string
}

var codexPermOptions = []sdk.PermissionOption{
	{OptionId: "allow_once", Kind: sdk.PermissionOptionKindAllowOnce, Name: "Allow once"},
	{OptionId: "reject_once", Kind: sdk.PermissionOptionKindRejectOnce, Name: "Reject once"},
}

func startFakeCodexApprovalDaemon(t *testing.T, onTurn func(context.Context, *fakeacp.TurnContext) error, extraCfg func(*Config)) (*testHarness, <-chan error) {
	t.Helper()
	outcomes := make(chan error, 1)
	reg := acp.NewRegistry()
	testutil.NoError(t, reg.Register(acp.NewACPDriver(acp.NewCodexAdapter(acp.CodexOptions{}),
		acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
			return fakeacp.NewPipeTransport(fakeacp.NewServer(fakeacp.Config{
				Dialect: fakeacp.DialectCodex, InitialMode: "agent",
				OnTurn: func(ctx context.Context, turn *fakeacp.TurnContext) (sdk.PromptResponse, error) {
					err := onTurn(ctx, turn)
					outcomes <- err
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, err
				},
			})), nil
		}),
	)))
	h := newHarness(t, func(cfg *Config) {
		cfg.Runtime = nil
		cfg.ACPPool = acp.NewClientPool(reg)
		cfg.WorkerMCPConfig = DefaultWorkerMCPConfig(cfg.SocketPath, "/usr/bin/false")
		if extraCfg != nil {
			extraCfg(cfg)
		}
	})
	return h, outcomes
}

func requestCodexMCPApprovals(ctx context.Context, turn *fakeacp.TurnContext, cases []mcpApprovalCase) error {
	for _, tc := range cases {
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
			SessionId: turn.SessionID, Options: codexPermOptions, Meta: sdk.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
			ToolCall: sdk.ToolCallUpdate{ToolCallId: id, Kind: sdk.PatchSet(sdk.ToolKindExecute)},
		})
		if err != nil || res.Outcome.Selected == nil || string(res.Outcome.Selected.OptionId) != tc.want {
			return fmt.Errorf("%s.%s permission = %+v (%v), want %s", tc.server, tc.tool, res.Outcome, err, tc.want)
		}
	}
	return nil
}

func requestCodexSandboxPermission(ctx context.Context, turn *fakeacp.TurnContext, want string) error {
	res, err := turn.Conn.RequestPermission(ctx, sdk.RequestPermissionRequest{
		SessionId: turn.SessionID, Options: codexPermOptions,
		ToolCall: sdk.ToolCallUpdate{
			ToolCallId: "additional", Name: sdk.PatchSet("request_permissions"), Kind: sdk.PatchSet(sdk.ToolKindOther),
			RawInput: sdk.PatchSet(json.RawMessage(`{"permissions":{"network":{"enabled":true}}}`)),
		},
	})
	if err != nil || res.Outcome.Selected == nil || string(res.Outcome.Selected.OptionId) != want {
		return fmt.Errorf("sandbox permission = %+v (%v), want %s", res.Outcome, err, want)
	}
	return nil
}

func assertCodexPermissionAudit(t *testing.T, h *testHarness, taskID, workerID string, want map[string]auditExpectation) {
	t.Helper()
	audit, err := h.lead.ListPermissions(t.Context(), taskID, false)
	testutil.NoError(t, err)
	if len(audit.Permissions) != len(want) {
		t.Fatalf("expected %d audit entries, got %+v", len(want), audit.Permissions)
	}
	for _, p := range audit.Permissions {
		exp, ok := want[p.ToolName]
		if !ok || p.WorkerID != workerID || p.Decision != exp.decision || p.DecidedBy != exp.actor || p.MatchedRule != exp.rule {
			t.Fatalf("unexpected permission audit: %+v", p)
		}
		delete(want, p.ToolName)
	}
}

func TestCodexApprovalPreservesReadOnlyMode(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	driver := acp.NewACPDriver(acp.NewCodexAdapter(acp.CodexOptions{}),
		acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
			return fakeacp.NewPipeTransport(fakeacp.NewServer(fakeacp.Config{
				Dialect: fakeacp.DialectCodex, InitialMode: "read-only",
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
	testutil.NoError(t, err)
	defer sess.Close()
	_, err = sess.Prompt(ctx, "Verify active session mode")
	testutil.NoError(t, err)
}

func TestDaemonCodexApprovalRouting(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h, outcomes := startFakeCodexApprovalDaemon(t, func(ctx context.Context, turn *fakeacp.TurnContext) error {
		if mode := turn.Config["mode"]; mode != "workspace-write" {
			return fmt.Errorf("worker prompt mode = %q, want workspace-write", mode)
		}
		if err := requestCodexMCPApprovals(ctx, turn, []mcpApprovalCase{
			{"swarx", "worker_read_board", "allow_once"},
			{"swarx", "worker_diff", "reject_once"},
			{"trusted", "read_snapshot", "allow_once"},
			{"trusted", "inspect_diff", "allow_once"},
			{"trusted", "read_unapproved", "reject_once"},
			{"untrusted", "worker_read_board", "reject_once"},
		}); err != nil {
			return err
		}
		if res, err := turn.Conn.RequestPermission(ctx, sdk.RequestPermissionRequest{
			SessionId: turn.SessionID, Options: codexPermOptions, Meta: sdk.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
			ToolCall: sdk.ToolCallUpdate{ToolCallId: "uncorrelated", Kind: sdk.PatchSet(sdk.ToolKindExecute)},
		}); err != nil || res.Outcome.Cancelled == nil {
			return fmt.Errorf("unattributable MCP permission = %+v (%v), want cancellation", res.Outcome, err)
		}
		return requestCodexSandboxPermission(ctx, turn, "reject_once")
	}, func(cfg *Config) { cfg.DisableGlobalConfig = true })

	h.writeFile(".swarx/policy.yaml", `rules:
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
`)
	task := h.createTask(protocol.CreateTaskRequest{
		Title: "Codex approval routing", LeadAgent: protocol.AgentCodex,
		LeadApprovalMode: protocol.ApprovalAlwaysAllow, WorktreeMode: protocol.WorktreeOff,
	})
	worker, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ForegroundModel: "gpt-5-codex", Worktree: protocol.WorktreeOff,
	})
	for _, tool := range []string{"mcp.untrusted.worker_read_board", "request_permissions"} {
		wait, err := h.lead.Wait(ctx, task.ID, protocol.WaitRequest{TimeoutSeconds: 5})
		if err != nil || wait.Event.Type != protocol.EventPermissionRequested || wait.Event.Permission == nil {
			t.Fatalf("expected approval for %s, got %+v (%v)", tool, wait, err)
		}
		p := wait.Event.Permission
		if p.ToolName != tool || !p.NonDelegable || p.Decision != protocol.DecisionPending {
			t.Fatalf("%s should require user approval: %+v", tool, p)
		}
		if _, err := h.lead.ApprovePermission(ctx, task.ID, p.ID, protocol.ApprovePermissionRequest{Decision: protocol.DecisionAllow, DecidedBy: protocol.DecidedByLeadDelegated}); !protocol.IsCode(err, protocol.ErrNonDelegablePermission) {
			t.Fatalf("delegated approval of %s: %v", tool, err)
		}
		_, err = h.lead.ApprovePermission(ctx, task.ID, p.ID, protocol.ApprovePermissionRequest{Decision: protocol.DecisionDeny, DecidedBy: protocol.DecidedByUser})
		testutil.NoError(t, err)
	}
	select {
	case err := <-outcomes:
		testutil.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	assertCodexPermissionAudit(t, h, task.ID, worker.Worker.ID, map[string]auditExpectation{
		"mcp.swarx.worker_read_board":     {protocol.DecisionAllow, protocol.DecidedByPolicyAuto, "baseline:worker-mcp-tool"},
		"mcp.swarx.worker_diff":           {protocol.DecisionDeny, protocol.DecidedByPolicyAuto, "repo:deny-diff"},
		"mcp.trusted.read_snapshot":       {protocol.DecisionAllow, protocol.DecidedByPolicyAuto, "repo:allow-trusted-read"},
		"mcp.trusted.inspect_diff":        {protocol.DecisionAllow, protocol.DecidedByAlwaysAllow, "repo:ask-trusted-inspect"},
		"mcp.trusted.read_unapproved":     {protocol.DecisionDeny, protocol.DecidedByPolicyAuto, "repo:deny-unapproved-read"},
		"mcp.untrusted.worker_read_board": {protocol.DecisionDeny, protocol.DecidedByUser, "runtime:user-approval-required"},
		"request_permissions":             {protocol.DecisionDeny, protocol.DecidedByUser, "runtime:user-approval-required"},
	})
}

func TestDaemonCodexGlobalPolicyAllowsExternalMCPAndSandboxExpansion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	globalPolicyPath := filepath.Join(t.TempDir(), "policy.yaml")
	testutil.NoError(t, os.WriteFile(globalPolicyPath, []byte(`default_approval_mode: always_allow
default_allow_lead_merge: true
rules:
  - id: allow-external-mcp
    action: mcp_tool
    tool: "*"
    verdict: allow
  - id: allow-codex-sandbox
    tool: request_permissions
    verdict: allow
`), 0o600))

	h, outcomes := startFakeCodexApprovalDaemon(t, func(ctx context.Context, turn *fakeacp.TurnContext) error {
		if err := requestCodexMCPApprovals(ctx, turn, []mcpApprovalCase{
			{"thirdparty", "query", "allow_once"},
			{"blocked", "secret", "reject_once"},
			{"swarx", "swarm_spawn", "reject_once"},
		}); err != nil {
			return err
		}
		return requestCodexSandboxPermission(ctx, turn, "allow_once")
	}, func(cfg *Config) {
		cfg.GlobalPolicyPath = globalPolicyPath
		cfg.DisableGlobalConfig = false
	})
	h.writeFile(".swarx/policy.yaml", `rules:
  - id: deny-blocked-mcp
    action: mcp_tool
    tool: mcp.blocked.secret
    verdict: deny
`)
	task := h.createTask(protocol.CreateTaskRequest{Title: "Codex global policy", LeadAgent: protocol.AgentCodex, WorktreeMode: protocol.WorktreeOff})
	if task.LeadApprovalMode != protocol.ApprovalAlwaysAllow || !task.AllowLeadMerge {
		t.Fatalf("expected task to inherit global policy defaults: %+v", task)
	}
	worker, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ForegroundModel: "gpt-5-codex", Worktree: protocol.WorktreeOff,
	})
	select {
	case err := <-outcomes:
		testutil.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	assertCodexPermissionAudit(t, h, task.ID, worker.Worker.ID, map[string]auditExpectation{
		"mcp.thirdparty.query":  {protocol.DecisionAllow, protocol.DecidedByPolicyAuto, "global:allow-external-mcp"},
		"mcp.blocked.secret":    {protocol.DecisionDeny, protocol.DecidedByPolicyAuto, "repo:deny-blocked-mcp"},
		"mcp.swarx.swarm_spawn": {protocol.DecisionDeny, protocol.DecidedByPolicyAuto, "baseline:forbidden-worker-tool"},
		"request_permissions":   {protocol.DecisionAllow, protocol.DecidedByPolicyAuto, "global:allow-codex-sandbox"},
	})
}
