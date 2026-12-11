package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

type mockDaemon struct {
	sock string
	testutil.RequestLog
}

func startMockDaemon(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte)) (*mockDaemon, *client.Client) {
	t.Helper()
	md := &mockDaemon{sock: filepath.Join(testutil.ShortTempDir(t, "osw-mcp-*"), "d.sock")}
	testutil.StartUnixHTTPGracefully(t, md.sock, md.Wrap(handler))
	cli := client.New(client.Options{SocketPath: md.sock, DisableAutoStart: true})
	t.Cleanup(func() { _ = cli.Close() })
	return md, cli
}

type stdioHarness struct{ *testutil.RPCPeer[Response] }

func startStdioServer(t *testing.T, srv *Server) *stdioHarness {
	t.Helper()
	h := &stdioHarness{testutil.StartRPC[Response](t, srv.Serve, 2*time.Second)}
	t.Cleanup(h.Close)
	return h
}

func (h *stdioHarness) sendTool(id any, name string, args map[string]any) {
	h.T.Helper()
	h.Send(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
}

func decodeToolResult(t *testing.T, resp Response) CallToolResult {
	t.Helper()
	if resp.Error != nil {
		t.Fatalf("expected tool result, got RPC error: %+v", resp.Error)
	}
	b, err := json.Marshal(resp.Result)
	testutil.NoError(t, err, "re-marshal result")
	var res CallToolResult
	testutil.NoError(t, json.Unmarshal(b, &res), "unmarshal CallToolResult")
	return res
}

func listToolNames(t *testing.T, h *stdioHarness, id int) []string {
	t.Helper()
	h.Send(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/list"})
	b, _ := json.Marshal(h.Receive().Result)
	var listRes ToolsListResult
	testutil.NoError(t, json.Unmarshal(b, &listRes), "unmarshal ToolsListResult")
	names := make([]string, 0, len(listRes.Tools))
	for _, tool := range listRes.Tools {
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	return names
}

func TestHandshakeAndModeToolLists(t *testing.T) {
	_, cli := startMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		w.WriteHeader(http.StatusOK)
	})

	leadSrv, err := NewServer(cli, Config{Mode: ModeLead})
	testutil.NoError(t, err, "NewServer lead")
	h := startStdioServer(t, leadSrv)

	h.Send(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"clientInfo":      map[string]any{"name": "test-client", "version": "1.0"},
		},
	})
	initResp := h.Receive()
	if initResp.Error != nil {
		t.Fatalf("initialize error: %+v", initResp.Error)
	}
	initBytes, _ := json.Marshal(initResp.Result)
	var initRes InitializeResult
	_ = json.Unmarshal(initBytes, &initRes)
	if initRes.ProtocolVersion != "2025-03-26" || initRes.ServerInfo.Name != "swarx" || initRes.Capabilities.Tools == nil {
		t.Fatalf("unexpected initialize result: %+v", initRes)
	}

	// Notification must produce NO response before next ping response.
	h.Send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	h.Send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"})
	if pingResp := h.Receive(); string(pingResp.ID) != "2" || pingResp.Error != nil {
		t.Fatalf("expected ping response id=2 (proving initialized emitted nothing), got %+v", pingResp)
	}

	wantLead := slices.Clone(LeadToolNames())
	sort.Strings(wantLead)
	gotLead := listToolNames(t, h, 3)
	if len(gotLead) != 15 || !slices.Equal(gotLead, wantLead) {
		t.Fatalf("lead tools mismatch:\ngot:  %v\nwant: %v", gotLead, wantLead)
	}

	// Worker mode tools/list must expose only worker_* tools.
	workerSrv, err := NewServer(cli, Config{Mode: ModeWorker, TaskID: "t-1", WorkerID: "w-1", WorkerToken: "tok"})
	testutil.NoError(t, err, "NewServer worker")
	gotWorker := listToolNames(t, startStdioServer(t, workerSrv), 10)
	wantWorker := []string{
		"worker_ask_lead", "worker_diff", "worker_integration_snapshot",
		"worker_post", "worker_read_board", "worker_report_verify", "worker_submit_verify",
	}
	for _, name := range gotWorker {
		if strings.HasPrefix(name, "swarm_") {
			t.Fatalf("worker mode leaked privileged tool %q", name)
		}
	}
	if !slices.Equal(gotWorker, wantWorker) {
		t.Fatalf("worker tools mismatch:\ngot:  %v\nwant: %v", gotWorker, wantWorker)
	}
}

func TestLeadModeTools(t *testing.T) {
	md, cli := startMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.Method + " " + r.URL.Path {
		case "GET " + protocol.PathHealth:
			testutil.WriteJSON(w, http.StatusOK, protocol.HealthResponse{Status: "ok", ForegroundModelForAllDrivers: true, LeadOwnershipSupported: true, TaskReopenSupported: true, AssignmentWorkflowSupported: true, ReviewCheckpointSupported: true})
		case "POST " + protocol.PathProfiles:
			testutil.WriteJSON(w, http.StatusOK, protocol.ListProfilesResponse{Profiles: []protocol.ProfileView{{ID: "self", Agent: "agy", Available: true}}})
		case "POST " + protocol.PathTasks:
			testutil.WriteJSON(w, http.StatusCreated, protocol.CreateTaskResponse{Task: protocol.Task{ID: "t-1", Title: "Fix CSV"}})
		case "GET /v1/tasks/t-1":
			testutil.WriteJSON(w, http.StatusOK, protocol.TaskSnapshot{Task: protocol.Task{ID: "t-1", Title: "Fix CSV", Status: protocol.TaskActive}, LatestBoardSeq: 5})
		case "POST /v1/tasks/t-1/workers":
			testutil.WriteJSON(w, http.StatusCreated, protocol.SpawnWorkerResponse{Worker: protocol.Worker{ID: "w-1", Name: "fixer"}})
		case "POST /v1/tasks/t-1/wait":
			testutil.WriteJSON(w, http.StatusOK, protocol.WaitResponse{Event: protocol.WaitEvent{Type: protocol.EventReadyForLead, TaskID: "t-1"}})
		case "GET /v1/tasks/t-1/inbox":
			testutil.WriteJSON(w, http.StatusOK, protocol.InboxResponse{TaskID: "t-1", MemberID: "lead"})
		case "GET /v1/tasks/t-1/board":
			testutil.WriteJSON(w, http.StatusOK, protocol.ListBoardResponse{TaskID: "t-1", LatestSeq: 5})
		case "POST /v1/tasks/t-1/board":
			testutil.WriteJSON(w, http.StatusCreated, protocol.PostMessageResponse{Post: protocol.BoardPost{Seq: 2, Body: "go"}})
		case "POST /v1/tasks/t-1/reply":
			testutil.WriteJSON(w, http.StatusOK, protocol.PostMessageResponse{Post: protocol.BoardPost{Seq: 3, Kind: protocol.PostReply}})
		case "POST /v1/tasks/t-1/permissions/perm-1/approve":
			testutil.WriteJSON(w, http.StatusOK, protocol.ApprovePermissionResponse{Permission: protocol.PermissionRequest{ID: "perm-1", Decision: protocol.DecisionAllow, DecidedBy: protocol.DecidedByLeadDelegated}})
		case "POST /v1/tasks/t-1/merge":
			testutil.WriteJSON(w, http.StatusOK, protocol.MergeResponse{Merged: true, MergedSHA: "deadbeef"})
		case "POST /v1/tasks/t-1/workers/w-1/stop":
			testutil.WriteJSON(w, http.StatusOK, protocol.WorkerActionResponse{Worker: protocol.Worker{ID: "w-1", Status: protocol.WorkerStopped}})
		case "POST /v1/tasks/t-1/workers/w-1/retry":
			testutil.WriteJSON(w, http.StatusOK, protocol.WorkerActionResponse{Worker: protocol.Worker{ID: "w-1", Status: protocol.WorkerRunning}, Resumed: true})
		case "POST /v1/tasks/t-1/workers/w-1/switch-profile":
			testutil.WriteJSON(w, http.StatusOK, protocol.WorkerActionResponse{Worker: protocol.Worker{ID: "w-1", ProfileID: "codex"}, Resumed: true})
		case "POST /v1/tasks/t-1/complete":
			testutil.WriteJSON(w, http.StatusOK, protocol.Task{ID: "t-1", Status: protocol.TaskCompleted})
		case "POST /v1/tasks/t-1/reopen":
			testutil.WriteJSON(w, http.StatusOK, protocol.TaskSnapshot{Task: protocol.Task{ID: "t-1", Status: protocol.TaskActive, Round: 2}})
		default:
			testutil.WriteJSON(w, http.StatusNotFound, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrNotFound, r.URL.Path)})
		}
	})

	srv, err := NewServer(cli, Config{Mode: ModeLead, DefaultWorkspacePath: "/repo", DefaultLeadAgent: "agy"})
	testutil.NoError(t, err, "NewServer")
	h := startStdioServer(t, srv)

	// Foreground lead cannot set lead_approval_mode or allow_lead_merge via MCP.
	for i, args := range []map[string]any{
		{"title": "Escalation attempt", "goal": "Should be rejected", "lead_approval_mode": "always_allow"},
		{"title": "Merge escalation attempt", "goal": "Should be rejected", "allow_lead_merge": true},
	} {
		h.sendTool(200+i, "swarm_create_task", args)
		if res := decodeToolResult(t, h.Receive()); !res.IsError || !strings.Contains(res.Content[0].Text, `"forbidden"`) {
			t.Fatalf("expected forbidden tool error for %+v, got %+v", args, res)
		}
	}

	cases := []struct {
		name  string
		args  map[string]any
		path  string
		check func(testutil.RecordedRequest) bool
	}{
		{"swarm_list_profiles", map[string]any{"include_detect": true}, protocol.PathProfiles, func(r testutil.RecordedRequest) bool { return r.Body["workspace_path"] == "/repo" }},
		{"swarm_create_task", map[string]any{"title": "Fix CSV", "goal": "Fix quoting"}, protocol.PathTasks, func(r testutil.RecordedRequest) bool {
			return r.Body["lead_agent"] == "agy" && r.Body["lead_approval_mode"] == nil && r.Body["allow_lead_merge"] == nil
		}},
		{"swarm_spawn", map[string]any{"task_id": "t-1", "name": "fixer", "role": "fixer", "profile_id": "self", "brief": "fix bug", "worktree": "on", "foreground_model": "foreground-choice", "verifier": "verifier-1"}, "/v1/tasks/t-1/workers", func(r testutil.RecordedRequest) bool {
			return r.Body["profile_id"] == "self" && r.Body["foreground_model"] == "foreground-choice" && r.Body["verifier"] == "verifier-1"
		}},
		{"swarm_wait", map[string]any{"task_id": "t-1", "since_seq": 1, "timeout_seconds": 10}, "/v1/tasks/t-1/wait", nil},
		{"swarm_status", map[string]any{"task_id": "t-1"}, "/v1/tasks/t-1", func(r testutil.RecordedRequest) bool { return r.Method == http.MethodGet }},
		{"swarm_inbox", map[string]any{"task_id": "t-1"}, "/v1/tasks/t-1/inbox", func(r testutil.RecordedRequest) bool { return r.Query == "member_id=lead" }},
		{"swarm_post", map[string]any{"task_id": "t-1", "body": "proceed", "recipients": []string{"fixer"}}, "/v1/tasks/t-1/board", func(r testutil.RecordedRequest) bool { return r.Body["author_id"] == "lead" }},
		{"swarm_reply", map[string]any{"task_id": "t-1", "worker_name": "fixer", "reply_to_seq": 4, "body": "RFC 4180"}, "/v1/tasks/t-1/reply", func(r testutil.RecordedRequest) bool { return r.Body["author_id"] == "lead" }},
		// MUST stamp decided_by=lead_delegated.
		{"swarm_approve", map[string]any{"task_id": "t-1", "permission_id": "perm-1", "decision": "allow", "reason": "safe test"}, "/v1/tasks/t-1/permissions/perm-1/approve", func(r testutil.RecordedRequest) bool {
			return r.Body["decided_by"] == string(protocol.DecidedByLeadDelegated)
		}},
		// MUST stamp actor=lead and strip allow_lead_merge override.
		{"swarm_merge", map[string]any{"task_id": "t-1", "worker_name": "fixer", "expected_sha": "abc123", "cleanup_after": true, "allow_lead_merge": true}, "/v1/tasks/t-1/merge", func(r testutil.RecordedRequest) bool {
			return r.Body["actor"] == "lead" && r.Body["allow_lead_merge"] == nil
		}},
		{"swarm_worker", map[string]any{"task_id": "t-1", "worker_id": "w-1", "action": "switch_profile", "profile_id": "codex", "reason": "quota"}, "/v1/tasks/t-1/workers/w-1/switch-profile", func(r testutil.RecordedRequest) bool {
			return r.Body["profile_id"] == "codex"
		}},
		{"swarm_worker", map[string]any{"task_id": "t-1", "worker_id": "w-1", "action": "stop", "reason": "paused"}, "/v1/tasks/t-1/workers/w-1/stop", func(r testutil.RecordedRequest) bool { return r.Body["reason"] == "paused" }},
		{"swarm_worker", map[string]any{"task_id": "t-1", "worker_id": "w-1", "action": "retry", "prompt": "continue"}, "/v1/tasks/t-1/workers/w-1/retry", func(r testutil.RecordedRequest) bool { return r.Body["prompt"] == "continue" }},
		{"swarm_complete", map[string]any{"task_id": "t-1", "summary": "all tests pass", "accept_submits": []int64{42}, "reason": "reviewed submitted patch"}, "/v1/tasks/t-1/complete", func(r testutil.RecordedRequest) bool {
			return r.Body["summary"] == "all tests pass" && r.Body["reason"] == "reviewed submitted patch" &&
				fmt.Sprint(r.Body["accept_submits"]) == "[42]" && r.Body["interrupt"] == nil && r.Body["cleanup_forced"] == nil
		}},
		{"swarm_reopen", map[string]any{"task_id": "t-1", "reason": "follow-up round"}, "/v1/tasks/t-1/reopen", func(r testutil.RecordedRequest) bool { return r.Body["reason"] == "follow-up round" }},
		// Must NOT pass member_id so lead cursor is not advanced.
		{"swarm_board", map[string]any{"task_id": "t-1", "since_seq": 2, "limit": 10}, "/v1/tasks/t-1/board", func(r testutil.RecordedRequest) bool {
			return r.Method == http.MethodGet && strings.Contains(r.Query, "since_seq=2") && strings.Contains(r.Query, "limit=10") && !strings.Contains(r.Query, "member_id")
		}},
		{"swarm_board", map[string]any{"task_id": "t-1", "seqs": []int64{1, 3}}, "/v1/tasks/t-1/board", func(r testutil.RecordedRequest) bool {
			return r.Method == http.MethodGet && (strings.Contains(r.Query, "seqs=1%2C3") || strings.Contains(r.Query, "seqs=1,3"))
		}},
		{"swarm_assign", map[string]any{"task_id": "t-1", "member": "fixer", "assignment_type": "review", "body": "Review the export"}, "/v1/tasks/t-1/board", func(r testutil.RecordedRequest) bool {
			return r.Body["author_id"] == "lead" && r.Body["kind"] == "assignment" && r.Body["assignment_type"] == "review" && fmt.Sprint(r.Body["recipients"]) == "[fixer]"
		}},
	}
	for i, tc := range cases {
		h.sendTool(i+1, tc.name, tc.args)
		res := decodeToolResult(t, h.Receive())
		if res.IsError {
			t.Fatalf("tool %s returned error: %s", tc.name, res.Content[0].Text)
		}
		last := md.Last()
		if last.Path != tc.path || (tc.check != nil && !tc.check(last)) {
			t.Fatalf("%s request mismatch: %+v", tc.name, last)
		}
	}

	// Removed lead tools must return CodeMethodNotFound without hitting daemon.
	beforeRemoved := md.Count()
	for idx, removed := range []string{"swarm_set_approval_mode", "swarm_stop", "swarm_retry", "swarm_switch_profile"} {
		h.sendTool(900+idx, removed, map[string]any{"task_id": "t-1"})
		if resp := h.Receive(); resp.Error == nil || resp.Error.Code != CodeMethodNotFound {
			t.Fatalf("expected CodeMethodNotFound for removed tool %s, got %+v", removed, resp)
		}
	}
	if md.Count() != beforeRemoved {
		t.Fatalf("removed tool calls should not hit daemon")
	}

	// Argument validation checks (must reject without hitting daemon).
	beforeInvalid := md.Count()
	for idx, tc := range []struct {
		name string
		args map[string]any
	}{
		{"swarm_status", map[string]any{}},
		{"swarm_board", map[string]any{}},
		{"swarm_assign", map[string]any{"task_id": "t-1", "assignment_type": "implementation", "body": "change"}},
		{"swarm_assign", map[string]any{"task_id": "t-1", "member": "fixer", "body": "change"}},
		{"swarm_board", map[string]any{"task_id": "t-1", "seqs": []int64{0}}},
		{"swarm_board", map[string]any{"task_id": "t-1", "seqs": []int64{1}, "since_seq": 2}},
		{"swarm_worker", map[string]any{"worker_id": "w-1", "action": "stop"}},
		{"swarm_worker", map[string]any{"task_id": "t-1", "action": "stop"}},
		{"swarm_worker", map[string]any{"task_id": "t-1", "worker_id": "w-1", "action": "invalid"}},
		{"swarm_worker", map[string]any{"task_id": "t-1", "worker_id": "w-1", "action": "switch_profile"}},
	} {
		h.sendTool(1000+idx, tc.name, tc.args)
		if res := decodeToolResult(t, h.Receive()); !res.IsError {
			t.Fatalf("expected error for %s(%+v), got success", tc.name, tc.args)
		}
	}
	if md.Count() != beforeInvalid {
		t.Fatalf("invalid tool calls should not hit daemon: got %d requests, want %d", md.Count(), beforeInvalid)
	}
}

func TestWorkerModeAllSixToolsAndPrivilegeIsolation(t *testing.T) {
	md, _ := startMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/tasks/t-9/board":
			testutil.WriteJSON(w, http.StatusCreated, protocol.PostMessageResponse{Post: protocol.BoardPost{Seq: 1, AuthorID: "w-9"}})
		case "POST /v1/tasks/t-9/submit-verify":
			testutil.WriteJSON(w, http.StatusOK, protocol.SubmitVerifyResponse{RefSHA: "1234567"})
		case "POST /v1/tasks/t-9/report-verify":
			testutil.WriteJSON(w, http.StatusOK, protocol.ReportVerifyResponse{TaskStatus: protocol.TaskActive})
		case "POST /v1/tasks/t-9/ask-lead":
			testutil.WriteJSON(w, http.StatusOK, protocol.PostMessageResponse{Post: protocol.BoardPost{Seq: 4, Kind: protocol.PostClarification}})
		case "GET /v1/tasks/t-9/board":
			testutil.WriteJSON(w, http.StatusOK, protocol.ListBoardResponse{TaskID: "t-9", LatestSeq: 4})
		case "GET /v1/tasks/t-9/diff":
			testutil.WriteJSON(w, http.StatusOK, protocol.DiffResponse{TaskID: "t-9"})
		default:
			testutil.WriteJSON(w, http.StatusNotFound, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrNotFound, r.URL.Path)})
		}
	})

	workerCli := client.New(client.Options{
		SocketPath: md.sock, DisableAutoStart: true, WorkerToken: "worker-tok-9", WorkerID: "w-9",
	})
	defer workerCli.Close()

	// Constructor must fail fast when worker context is incomplete.
	if _, err := NewServer(workerCli, Config{Mode: ModeWorker, TaskID: "t-9"}); err == nil {
		t.Fatal("expected error when WorkerID missing in worker mode")
	}
	if _, err := NewServer(workerCli, Config{Mode: ModeWorker, WorkerID: "w-9"}); err == nil {
		t.Fatal("expected error when TaskID missing in worker mode")
	}

	srv, err := NewServer(workerCli, Config{Mode: ModeWorker, TaskID: "t-9", WorkerID: "w-9", WorkerToken: "worker-tok-9"})
	testutil.NoError(t, err, "NewServer worker")
	h := startStdioServer(t, srv)

	// HARD ISOLATION CHECK: every privileged swarm_* tool MUST be rejected at
	// the protocol/dispatcher level with CodeForbidden (-32003) and 0 HTTP calls.
	privilegedTools := append(LeadToolNames(),
		"swarm_set_approval_mode", "swarm_stop", "swarm_retry", "swarm_switch_profile", "swarm_arbitrary_future_tool",
	)
	for i, name := range privilegedTools {
		h.sendTool(100+i, name, map[string]any{"task_id": "t-9"})
		if resp := h.Receive(); resp.Error == nil || resp.Error.Code != CodeForbidden {
			t.Fatalf("expected CodeForbidden (%d) for %q in worker mode, got %+v", CodeForbidden, name, resp)
		}
	}
	if got := md.Count(); got != 0 {
		t.Fatalf("privileged swarm_* calls in worker mode must NEVER reach daemon, got %d requests", got)
	}

	// Anti-spoofing: supplying another task_id or worker_id MUST be rejected with CodeForbidden.
	spoofCases := []map[string]any{
		{"name": "worker_post", "arguments": map[string]any{"task_id": "t-OTHER", "body": "hijack"}},
		{"name": "worker_post", "arguments": map[string]any{"worker_id": "w-OTHER", "body": "hijack"}},
		{"name": "worker_post", "arguments": map[string]any{"author_id": "lead", "body": "hijack"}},
		{"name": "worker_report_verify", "arguments": map[string]any{"verifier_id": "w-OTHER", "target_id": "w-1", "ref_sha": "abc", "result": "pass", "summary": "ok"}},
		{"name": "worker_post", "arguments": map[string]any{"kind": "escalation", "body": "forged escalation"}},
	}
	for i, tc := range spoofCases {
		h.Send(map[string]any{"jsonrpc": "2.0", "id": 200 + i, "method": "tools/call", "params": tc})
		if resp := h.Receive(); resp.Error == nil || resp.Error.Code != CodeForbidden {
			t.Fatalf("expected CodeForbidden for spoof case %d (%v), got %+v", i, tc, resp)
		}
	}
	if got := md.Count(); got != 0 {
		t.Fatalf("spoofed worker calls must NEVER reach daemon, got %d requests", got)
	}

	workerCases := []struct {
		name  string
		args  map[string]any
		path  string
		check func(testutil.RecordedRequest) bool
	}{
		{"worker_post", map[string]any{"body": "working on csv escaping", "recipients": []string{"lead"}}, "/v1/tasks/t-9/board", func(r testutil.RecordedRequest) bool { return r.Body["author_id"] == "w-9" }},
		{"worker_submit_verify", map[string]any{"summary": "fixed escaping", "commit_message": "fix: csv", "sample_paths": []string{"csv.go", "csv_test.go"}, "verify_commands": []string{"go test ./..."}}, "/v1/tasks/t-9/submit-verify", func(r testutil.RecordedRequest) bool {
			return r.Body["worker_id"] == "w-9" && len(r.Body["sample_paths"].([]any)) == 2 && len(r.Body["verify_commands"].([]any)) == 1
		}},
		{"worker_report_verify", map[string]any{"target_id": "w-1", "ref_sha": "1234567", "result": "pass", "summary": "all green"}, "/v1/tasks/t-9/report-verify", func(r testutil.RecordedRequest) bool { return r.Body["verifier_id"] == "w-9" }},
		// Non-git shared workspace: allow empty ref_sha and pass submit_post_seq.
		{"worker_report_verify", map[string]any{"target_id": "w-1", "result": "fail", "summary": "test failed", "submit_post_seq": 12}, "/v1/tasks/t-9/report-verify", func(r testutil.RecordedRequest) bool { return r.Body["submit_post_seq"] == float64(12) }},
		{"worker_ask_lead", map[string]any{"question": "preserve CRLF?", "options": []string{"LF", "CRLF"}}, "/v1/tasks/t-9/ask-lead", func(r testutil.RecordedRequest) bool { return r.Body["worker_id"] == "w-9" }},
		{"worker_read_board", map[string]any{"since_seq": 2, "limit": 10}, "/v1/tasks/t-9/board", func(r testutil.RecordedRequest) bool { return strings.Contains(r.Query, "member_id=w-9") }},
		{"worker_read_board", map[string]any{"seqs": []int64{2, 5}}, "/v1/tasks/t-9/board", func(r testutil.RecordedRequest) bool {
			return strings.Contains(r.Query, "seqs=2%2C5") || strings.Contains(r.Query, "seqs=2,5")
		}},
		// worker_diff: passing target_id of another worker (w-1 != w-9) MUST NOT trigger identity spoof guard.
		{"worker_diff", map[string]any{"target_id": "w-1", "target_name": "fixer"}, "/v1/tasks/t-9/diff", func(r testutil.RecordedRequest) bool {
			return strings.Contains(r.Query, "worker_id=w-1") && strings.Contains(r.Query, "worker_name=fixer")
		}},
	}
	for i, tc := range workerCases {
		h.sendTool(300+i, tc.name, tc.args)
		res := decodeToolResult(t, h.Receive())
		if res.IsError {
			t.Fatalf("worker tool %s failed: %s", tc.name, res.Content[0].Text)
		}
		last := md.Last()
		if last.Headers.Get(client.HeaderWorkerToken) != "worker-tok-9" {
			t.Fatalf("expected worker token header on %s", tc.name)
		}
		if last.Path != tc.path || (tc.check != nil && !tc.check(last)) {
			t.Fatalf("%s mismatch: %+v", tc.name, last)
		}
	}

	// Worker argument validation checks (must reject without hitting daemon).
	beforeInvalid := md.Count()
	for idx, tc := range []struct {
		name string
		args map[string]any
	}{
		{"worker_read_board", map[string]any{"seqs": []int64{0}}},
		{"worker_read_board", map[string]any{"seqs": []int64{1}, "since_seq": 2}},
		{"worker_report_verify", map[string]any{"target_id": "w-1", "result": "pass", "summary": "ok", "submit_post_seq": -1}},
	} {
		h.sendTool(400+idx, tc.name, tc.args)
		if res := decodeToolResult(t, h.Receive()); !res.IsError {
			t.Fatalf("expected validation error for %s(%+v), got success", tc.name, tc.args)
		}
	}
	if md.Count() != beforeInvalid {
		t.Fatalf("invalid worker tool calls should not hit daemon: got %d requests, want %d", md.Count(), beforeInvalid)
	}
}

func TestLeadModeRejectsWorkerToolsAndHandlesErrorsAndCancel(t *testing.T) {
	waitStarted := make(chan struct{})
	var waitCancelled atomic.Bool

	md, cli := startMockDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		switch r.URL.Path {
		case "/v1/tasks/t-1/wait":
			close(waitStarted)
			<-r.Context().Done()
			waitCancelled.Store(true)
			return
		case "/v1/tasks/t-1/merge":
			testutil.WriteJSON(w, http.StatusForbidden, protocol.ErrorEnvelope{
				Error: protocol.NewError(protocol.ErrMergeNotAuthorized, "user has not authorized lead merge"),
			})
		case "/v1/tasks/t-1/board":
			var req protocol.PostMessageRequest
			_ = json.Unmarshal(body, &req)
			testutil.WriteJSON(w, http.StatusCreated, protocol.PostMessageResponse{Post: protocol.BoardPost{Seq: 9, Body: req.Body}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	srv, err := NewServer(cli, Config{Mode: ModeLead})
	testutil.NoError(t, err, "NewServer")
	h := startStdioServer(t, srv)

	// Lead mode rejects worker_* tools with CodeForbidden.
	h.sendTool(1, "worker_submit_verify", map[string]any{"summary": "x"})
	if resp := h.Receive(); resp.Error == nil || resp.Error.Code != CodeForbidden {
		t.Fatalf("expected CodeForbidden for worker_* in lead mode, got %+v", resp)
	}
	if md.Count() != 0 {
		t.Fatalf("rejected worker_* call should not hit daemon")
	}

	// Malformed JSON -> ParseError (-32700).
	if _, err := h.Input.Write([]byte("{not-json\n")); err != nil {
		t.Fatalf("write bad json: %v", err)
	}
	if parseResp := h.Receive(); parseResp.Error == nil || parseResp.Error.Code != CodeParseError {
		t.Fatalf("expected CodeParseError, got %+v", parseResp)
	}

	// Unknown method -> MethodNotFound (-32601).
	h.Send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "resources/unknown"})
	if unkResp := h.Receive(); unkResp.Error == nil || unkResp.Error.Code != CodeMethodNotFound {
		t.Fatalf("expected CodeMethodNotFound, got %+v", unkResp)
	}

	// Domain error from daemon surfaces as MCP CallToolResult{IsError: true} with structured error code.
	h.sendTool(3, "swarm_merge", map[string]any{"task_id": "t-1"})
	if mergeRes := decodeToolResult(t, h.Receive()); !mergeRes.IsError || !strings.Contains(mergeRes.Content[0].Text, string(protocol.ErrMergeNotAuthorized)) {
		t.Fatalf("expected structured merge_not_authorized tool error, got %+v", mergeRes)
	}

	// Large payload (>128KB) must not truncate on stdio.
	bigBody := strings.Repeat("Z", 140*1024)
	h.sendTool(4, "swarm_post", map[string]any{"task_id": "t-1", "body": bigBody})
	if bigRes := decodeToolResult(t, h.Receive()); bigRes.IsError || !strings.Contains(bigRes.Content[0].Text, bigBody[:100]) {
		t.Fatalf("large stdio payload failed: isError=%v len=%d", bigRes.IsError, len(bigRes.Content[0].Text))
	}

	// notifications/cancelled aborts in-flight blocking swarm_wait.
	h.sendTool("wait-99", "swarm_wait", map[string]any{"task_id": "t-1", "timeout_seconds": 30})
	select {
	case <-waitStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("wait request did not reach daemon")
	}
	h.Send(map[string]any{
		"jsonrpc": "2.0", "method": "notifications/cancelled",
		"params": map[string]any{"requestId": "wait-99", "reason": "user interrupted"},
	})
	if cancelResp := h.Receive(); string(cancelResp.ID) != `"wait-99"` {
		t.Fatalf("expected response for cancelled wait-99, got %+v", cancelResp)
	}
	deadline := time.Now().Add(time.Second)
	for !waitCancelled.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !waitCancelled.Load() {
		t.Fatal("expected daemon request context to be cancelled by notifications/cancelled")
	}
}

func TestHandleMessageDirectNotification(t *testing.T) {
	_, cli := startMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		w.WriteHeader(http.StatusOK)
	})
	srv, err := NewServer(cli, Config{Mode: ModeLead})
	testutil.NoError(t, err, "NewServer")
	if out, ok := srv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)); ok || out != nil {
		t.Fatalf("expected no response for notification, got ok=%v out=%s", ok, string(out))
	}
	out, ok := srv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":7,"method":"ping"}`))
	if !ok || !strings.Contains(string(out), `"id":7`) {
		t.Fatalf("unexpected direct ping response: ok=%v out=%s", ok, string(out))
	}
}
