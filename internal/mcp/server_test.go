package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

type recordedReq struct {
	Method  string
	Path    string
	Query   string
	Headers http.Header
	Body    map[string]any
}

type mockDaemon struct {
	sock     string
	mu       sync.Mutex
	requests []recordedReq
	waitCh   chan struct{}
}

func startMockDaemon(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte)) (*mockDaemon, *client.Client) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "osw-mcp-*")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")

	md := &mockDaemon{sock: sock, waitCh: make(chan struct{})}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		if len(bytes.TrimSpace(body)) > 0 {
			_ = json.Unmarshal(body, &m)
		}
		md.mu.Lock()
		md.requests = append(md.requests, recordedReq{
			Method:  r.Method,
			Path:    r.URL.Path,
			Query:   r.URL.RawQuery,
			Headers: r.Header.Clone(),
			Body:    m,
		})
		md.mu.Unlock()
		handler(w, r, body)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
	})

	cli := client.New(client.Options{SocketPath: sock, DisableAutoStart: true})
	t.Cleanup(func() { _ = cli.Close() })
	return md, cli
}

func (m *mockDaemon) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests)
}

func (m *mockDaemon) last() recordedReq {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requests[len(m.requests)-1]
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type stdioHarness struct {
	t      *testing.T
	inW    *io.PipeWriter
	outR   *bufio.Reader
	done   chan error
	cancel context.CancelFunc
}

func startStdioServer(t *testing.T, srv *Server) *stdioHarness {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		err := srv.Serve(ctx, inR, outW)
		_ = outW.Close()
		done <- err
	}()
	h := &stdioHarness{
		t:      t,
		inW:    inW,
		outR:   bufio.NewReaderSize(outR, 32*1024),
		done:   done,
		cancel: cancel,
	}
	t.Cleanup(func() {
		_ = inW.Close()
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Errorf("mcp server did not exit cleanly")
		}
	})
	return h
}

func (h *stdioHarness) send(v any) {
	h.t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		h.t.Fatalf("marshal rpc request: %v", err)
	}
	if _, err := h.inW.Write(append(b, '\n')); err != nil {
		h.t.Fatalf("write rpc request: %v", err)
	}
}

func (h *stdioHarness) recv() Response {
	h.t.Helper()
	line, err := h.outR.ReadBytes('\n')
	if err != nil {
		h.t.Fatalf("read rpc response: %v", err)
	}
	var resp Response
	if err := json.Unmarshal(line, &resp); err != nil {
		h.t.Fatalf("unmarshal rpc response %q: %v", string(line), err)
	}
	return resp
}

func decodeToolResult(t *testing.T, resp Response) CallToolResult {
	t.Helper()
	if resp.Error != nil {
		t.Fatalf("expected tool result, got RPC error: %+v", resp.Error)
	}
	b, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatalf("re-marshal result: %v", err)
	}
	var res CallToolResult
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatalf("unmarshal CallToolResult: %v", err)
	}
	return res
}

func TestHandshakeAndModeToolLists(t *testing.T) {
	_, cli := startMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		w.WriteHeader(http.StatusOK)
	})

	leadSrv, err := NewServer(cli, Config{Mode: ModeLead})
	if err != nil {
		t.Fatalf("NewServer lead: %v", err)
	}
	h := startStdioServer(t, leadSrv)

	h.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"clientInfo":      map[string]any{"name": "test-client", "version": "1.0"},
		},
	})
	initResp := h.recv()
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
	h.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	h.send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"})
	pingResp := h.recv()
	if string(pingResp.ID) != "2" || pingResp.Error != nil {
		t.Fatalf("expected ping response id=2 (proving initialized emitted nothing), got %+v", pingResp)
	}

	h.send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/list"})
	listResp := h.recv()
	listBytes, _ := json.Marshal(listResp.Result)
	var listRes ToolsListResult
	_ = json.Unmarshal(listBytes, &listRes)

	wantLead := []string{
		"swarm_approve",
		"swarm_assign",
		"swarm_board",
		"swarm_complete",
		"swarm_create_task",
		"swarm_inbox",
		"swarm_list_profiles",
		"swarm_merge",
		"swarm_post",
		"swarm_reopen",
		"swarm_reply",
		"swarm_spawn",
		"swarm_status",
		"swarm_wait",
		"swarm_worker",
	}
	if len(listRes.Tools) != len(wantLead) {
		t.Fatalf("expected %d lead tools, got %d", len(wantLead), len(listRes.Tools))
	}
	var gotLead []string
	for _, tool := range listRes.Tools {
		gotLead = append(gotLead, tool.Name)
	}
	sort.Strings(gotLead)
	if strings.Join(gotLead, ",") != strings.Join(wantLead, ",") {
		t.Fatalf("lead tools mismatch:\ngot:  %v\nwant: %v", gotLead, wantLead)
	}

	// Worker mode tools/list must expose only worker_* tools.
	workerSrv, err := NewServer(cli, Config{Mode: ModeWorker, TaskID: "t-1", WorkerID: "w-1", WorkerToken: "tok"})
	if err != nil {
		t.Fatalf("NewServer worker: %v", err)
	}
	wh := startStdioServer(t, workerSrv)
	wh.send(map[string]any{"jsonrpc": "2.0", "id": 10, "method": "tools/list"})
	wListResp := wh.recv()
	wBytes, _ := json.Marshal(wListResp.Result)
	var wListRes ToolsListResult
	_ = json.Unmarshal(wBytes, &wListRes)

	wantWorker := []string{
		"worker_ask_lead",
		"worker_diff",
		"worker_integration_snapshot",
		"worker_post",
		"worker_read_board",
		"worker_report_verify",
		"worker_submit_verify",
	}
	var gotWorker []string
	for _, tool := range wListRes.Tools {
		gotWorker = append(gotWorker, tool.Name)
		if strings.HasPrefix(tool.Name, "swarm_") {
			t.Fatalf("worker mode leaked privileged tool %q", tool.Name)
		}
	}
	sort.Strings(gotWorker)
	if strings.Join(gotWorker, ",") != strings.Join(wantWorker, ",") {
		t.Fatalf("worker tools mismatch:\ngot:  %v\nwant: %v", gotWorker, wantWorker)
	}
}

func TestLeadModeTools(t *testing.T) {
	md, cli := startMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == protocol.PathHealth:
			writeJSON(w, http.StatusOK, protocol.HealthResponse{Status: "ok", ForegroundModelForAllDrivers: true, AssignmentWorkflowSupported: true, ReviewCheckpointSupported: true})
		case r.Method == http.MethodPost && r.URL.Path == protocol.PathProfiles:
			writeJSON(w, http.StatusOK, protocol.ListProfilesResponse{
				Profiles: []protocol.ProfileView{{ID: "self", Agent: "agy", Available: true}},
			})
		case r.Method == http.MethodPost && r.URL.Path == protocol.PathTasks:
			writeJSON(w, http.StatusCreated, protocol.CreateTaskResponse{Task: protocol.Task{ID: "t-1", Title: "Fix CSV"}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-1":
			writeJSON(w, http.StatusOK, protocol.TaskSnapshot{
				Task:           protocol.Task{ID: "t-1", Title: "Fix CSV", Status: protocol.TaskActive},
				LatestBoardSeq: 5,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/workers":
			writeJSON(w, http.StatusCreated, protocol.SpawnWorkerResponse{Worker: protocol.Worker{ID: "w-1", Name: "fixer"}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/wait":
			writeJSON(w, http.StatusOK, protocol.WaitResponse{Event: protocol.WaitEvent{Type: protocol.EventReadyForLead, TaskID: "t-1"}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-1/inbox":
			writeJSON(w, http.StatusOK, protocol.InboxResponse{TaskID: "t-1", MemberID: "lead"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-1/board":
			writeJSON(w, http.StatusOK, protocol.ListBoardResponse{TaskID: "t-1", LatestSeq: 5})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/board":
			writeJSON(w, http.StatusCreated, protocol.PostMessageResponse{Post: protocol.BoardPost{Seq: 2, Body: "go"}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/reply":
			writeJSON(w, http.StatusOK, protocol.PostMessageResponse{Post: protocol.BoardPost{Seq: 3, Kind: protocol.PostReply}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/permissions/perm-1/approve":
			writeJSON(w, http.StatusOK, protocol.ApprovePermissionResponse{
				Permission: protocol.PermissionRequest{ID: "perm-1", Decision: protocol.DecisionAllow, DecidedBy: protocol.DecidedByLeadDelegated},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/approval-mode":
			writeJSON(w, http.StatusOK, protocol.SetApprovalModeResponse{
				Task: protocol.Task{ID: "t-1", LeadApprovalMode: protocol.ApprovalAlwaysAllow},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/merge":
			writeJSON(w, http.StatusOK, protocol.MergeResponse{Merged: true, MergedSHA: "deadbeef"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/workers/w-1/stop":
			writeJSON(w, http.StatusOK, protocol.WorkerActionResponse{Worker: protocol.Worker{ID: "w-1", Status: protocol.WorkerStopped}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/workers/w-1/retry":
			writeJSON(w, http.StatusOK, protocol.WorkerActionResponse{Worker: protocol.Worker{ID: "w-1", Status: protocol.WorkerRunning}, Resumed: true})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/workers/w-1/switch-profile":
			writeJSON(w, http.StatusOK, protocol.WorkerActionResponse{Worker: protocol.Worker{ID: "w-1", ProfileID: "codex"}, Resumed: true})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/complete":
			writeJSON(w, http.StatusOK, protocol.Task{ID: "t-1", Status: protocol.TaskCompleted})
		default:
			writeJSON(w, http.StatusNotFound, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrNotFound, r.URL.Path)})
		}
	})

	srv, err := NewServer(cli, Config{
		Mode:                 ModeLead,
		DefaultWorkspacePath: "/repo",
		DefaultLeadAgent:     "agy",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := startStdioServer(t, srv)

	call := func(id int, name string, args map[string]any) CallToolResult {
		t.Helper()
		h.send(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		res := decodeToolResult(t, h.recv())
		if res.IsError {
			t.Fatalf("tool %s returned error: %s", name, res.Content[0].Text)
		}
		return res
	}

	// 1. swarm_list_profiles
	call(1, "swarm_list_profiles", map[string]any{"include_detect": true})
	if last := md.last(); last.Path != protocol.PathProfiles || last.Body["workspace_path"] != "/repo" {
		t.Fatalf("swarm_list_profiles request mismatch: %+v", last)
	}

	// 2. swarm_create_task (foreground lead cannot set lead_approval_mode or allow_lead_merge)
	h.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      201,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "swarm_create_task",
			"arguments": map[string]any{
				"title":              "Escalation attempt",
				"goal":               "Should be rejected",
				"lead_approval_mode": "always_allow",
			},
		},
	})
	if res := decodeToolResult(t, h.recv()); !res.IsError || !strings.Contains(res.Content[0].Text, `"forbidden"`) {
		t.Fatalf("expected forbidden tool error when foreground passes lead_approval_mode, got %+v", res)
	}
	h.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      202,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "swarm_create_task",
			"arguments": map[string]any{
				"title":            "Merge escalation attempt",
				"goal":             "Should be rejected",
				"allow_lead_merge": true,
			},
		},
	})
	if res := decodeToolResult(t, h.recv()); !res.IsError || !strings.Contains(res.Content[0].Text, `"forbidden"`) {
		t.Fatalf("expected forbidden tool error when foreground passes allow_lead_merge=true, got %+v", res)
	}

	call(2, "swarm_create_task", map[string]any{
		"title": "Fix CSV",
		"goal":  "Fix quoting",
	})
	if last := md.last(); last.Path != protocol.PathTasks || last.Body["lead_agent"] != "agy" ||
		last.Body["lead_approval_mode"] != nil || last.Body["allow_lead_merge"] != nil {
		t.Fatalf("swarm_create_task request mismatch: %+v", last)
	}

	// 3. swarm_spawn
	call(3, "swarm_spawn", map[string]any{"task_id": "t-1", "name": "fixer", "role": "fixer", "profile_id": "self", "brief": "fix bug", "worktree": "on", "foreground_model": "foreground-choice", "verifier": "verifier-1"})
	if last := md.last(); last.Path != "/v1/tasks/t-1/workers" || last.Body["profile_id"] != "self" || last.Body["foreground_model"] != "foreground-choice" || last.Body["verifier"] != "verifier-1" {
		t.Fatalf("swarm_spawn request mismatch: %+v", last)
	}

	// 4. swarm_wait
	call(4, "swarm_wait", map[string]any{"task_id": "t-1", "since_seq": 1, "timeout_seconds": 10})
	if last := md.last(); last.Path != "/v1/tasks/t-1/wait" {
		t.Fatalf("swarm_wait request mismatch: %+v", last)
	}

	// 5. swarm_inbox
	call(5, "swarm_inbox", map[string]any{"task_id": "t-1"})
	if last := md.last(); last.Path != "/v1/tasks/t-1/inbox" || last.Query != "member_id=lead" {
		t.Fatalf("swarm_inbox request mismatch: %+v", last)
	}

	// 6. swarm_post
	call(6, "swarm_post", map[string]any{"task_id": "t-1", "body": "proceed", "recipients": []string{"fixer"}})
	if last := md.last(); last.Path != "/v1/tasks/t-1/board" || last.Body["author_id"] != "lead" {
		t.Fatalf("swarm_post request mismatch: %+v", last)
	}

	// 7. swarm_reply
	call(7, "swarm_reply", map[string]any{"task_id": "t-1", "worker_name": "fixer", "reply_to_seq": 4, "body": "RFC 4180"})
	if last := md.last(); last.Path != "/v1/tasks/t-1/reply" || last.Body["author_id"] != "lead" {
		t.Fatalf("swarm_reply request mismatch: %+v", last)
	}

	// 8. swarm_approve — MUST stamp decided_by=lead_delegated
	call(8, "swarm_approve", map[string]any{"task_id": "t-1", "permission_id": "perm-1", "decision": "allow", "reason": "safe test"})
	if last := md.last(); last.Path != "/v1/tasks/t-1/permissions/perm-1/approve" || last.Body["decided_by"] != string(protocol.DecidedByLeadDelegated) {
		t.Fatalf("swarm_approve must enforce decided_by=lead_delegated: %+v", last)
	}

	// 9. swarm_merge — MUST stamp actor=lead and never set allow_lead_merge override
	call(10, "swarm_merge", map[string]any{"task_id": "t-1", "worker_name": "fixer", "expected_sha": "abc123", "cleanup_after": true})
	if last := md.last(); last.Path != "/v1/tasks/t-1/merge" || last.Body["actor"] != "lead" || last.Body["allow_lead_merge"] != nil {
		t.Fatalf("swarm_merge mismatch: %+v", last)
	}

	// 10. swarm_worker (switch_profile)
	call(11, "swarm_worker", map[string]any{"task_id": "t-1", "worker_id": "w-1", "action": "switch_profile", "profile_id": "codex", "reason": "quota"})
	if last := md.last(); last.Path != "/v1/tasks/t-1/workers/w-1/switch-profile" || last.Body["profile_id"] != "codex" {
		t.Fatalf("swarm_worker switch_profile mismatch: %+v", last)
	}

	// 11. swarm_complete
	call(12, "swarm_complete", map[string]any{
		"task_id": "t-1", "summary": "all tests pass", "accept_submits": []int64{42}, "reason": "reviewed submitted patch",
	})
	if last := md.last(); last.Path != "/v1/tasks/t-1/complete" || last.Body["summary"] != "all tests pass" ||
		last.Body["reason"] != "reviewed submitted patch" || fmt.Sprint(last.Body["accept_submits"]) != "[42]" ||
		last.Body["interrupt"] != nil || last.Body["cleanup_forced"] != nil {
		t.Fatalf("swarm_complete mismatch: %+v", last)
	}

	// 12. swarm_status
	call(13, "swarm_status", map[string]any{"task_id": "t-1"})
	if last := md.last(); last.Method != http.MethodGet || last.Path != "/v1/tasks/t-1" {
		t.Fatalf("swarm_status mismatch: %+v", last)
	}

	// 13. swarm_board (must NOT pass member_id so lead cursor is not advanced)
	call(14, "swarm_board", map[string]any{"task_id": "t-1", "since_seq": 2, "limit": 10})
	if last := md.last(); last.Method != http.MethodGet || last.Path != "/v1/tasks/t-1/board" ||
		!strings.Contains(last.Query, "since_seq=2") || !strings.Contains(last.Query, "limit=10") ||
		strings.Contains(last.Query, "member_id") {
		t.Fatalf("swarm_board mismatch: %+v", last)
	}
	call(15, "swarm_board", map[string]any{"task_id": "t-1", "seqs": []int64{1, 3}})
	if last := md.last(); last.Method != http.MethodGet || last.Path != "/v1/tasks/t-1/board" ||
		!strings.Contains(last.Query, "seqs=1%2C3") && !strings.Contains(last.Query, "seqs=1,3") {
		t.Fatalf("swarm_board(seqs) mismatch: %+v", last)
	}

	// swarm_worker (stop)
	call(16, "swarm_worker", map[string]any{"task_id": "t-1", "worker_id": "w-1", "action": "stop", "reason": "paused"})
	if last := md.last(); last.Path != "/v1/tasks/t-1/workers/w-1/stop" || last.Body["reason"] != "paused" {
		t.Fatalf("swarm_worker stop mismatch: %+v", last)
	}

	// swarm_worker (retry)
	call(17, "swarm_worker", map[string]any{"task_id": "t-1", "worker_id": "w-1", "action": "retry", "prompt": "continue"})
	if last := md.last(); last.Path != "/v1/tasks/t-1/workers/w-1/retry" || last.Body["prompt"] != "continue" {
		t.Fatalf("swarm_worker retry mismatch: %+v", last)
	}

	call(18, "swarm_assign", map[string]any{"task_id": "t-1", "member": "fixer", "assignment_type": "review", "body": "Review the export"})
	if last := md.last(); last.Path != "/v1/tasks/t-1/board" || last.Body["author_id"] != "lead" ||
		last.Body["kind"] != "assignment" || last.Body["assignment_type"] != "review" || fmt.Sprint(last.Body["recipients"]) != "[fixer]" {
		t.Fatalf("swarm_assign request mismatch: %+v", last)
	}

	// Removed lead tools must return CodeMethodNotFound without hitting daemon.
	beforeRemoved := md.count()
	for idx, removed := range []string{"swarm_set_approval_mode", "swarm_stop", "swarm_retry", "swarm_switch_profile"} {
		h.send(map[string]any{
			"jsonrpc": "2.0",
			"id":      900 + idx,
			"method":  "tools/call",
			"params":  map[string]any{"name": removed, "arguments": map[string]any{"task_id": "t-1"}},
		})
		resp := h.recv()
		if resp.Error == nil || resp.Error.Code != CodeMethodNotFound {
			t.Fatalf("expected CodeMethodNotFound for removed tool %s, got %+v", removed, resp)
		}
	}
	if md.count() != beforeRemoved {
		t.Fatalf("removed tool calls should not hit daemon")
	}

	// Argument validation checks (must reject without hitting daemon).
	beforeInvalid := md.count()
	for idx, tc := range []struct {
		name string
		args map[string]any
	}{
		{name: "swarm_status", args: map[string]any{}},
		{name: "swarm_board", args: map[string]any{}},
		{name: "swarm_assign", args: map[string]any{"task_id": "t-1", "assignment_type": "implementation", "body": "change"}},
		{name: "swarm_assign", args: map[string]any{"task_id": "t-1", "member": "fixer", "body": "change"}},
		{name: "swarm_board", args: map[string]any{"task_id": "t-1", "seqs": []int64{0}}},
		{name: "swarm_board", args: map[string]any{"task_id": "t-1", "seqs": []int64{1}, "since_seq": 2}},
		{name: "swarm_worker", args: map[string]any{"worker_id": "w-1", "action": "stop"}},
		{name: "swarm_worker", args: map[string]any{"task_id": "t-1", "action": "stop"}},
		{name: "swarm_worker", args: map[string]any{"task_id": "t-1", "worker_id": "w-1", "action": "invalid"}},
		{name: "swarm_worker", args: map[string]any{"task_id": "t-1", "worker_id": "w-1", "action": "switch_profile"}},
	} {
		h.send(map[string]any{
			"jsonrpc": "2.0",
			"id":      1000 + idx,
			"method":  "tools/call",
			"params":  map[string]any{"name": tc.name, "arguments": tc.args},
		})
		res := decodeToolResult(t, h.recv())
		if !res.IsError {
			t.Fatalf("expected error for %s(%+v), got success", tc.name, tc.args)
		}
	}
	if md.count() != beforeInvalid {
		t.Fatalf("invalid tool calls should not hit daemon: got %d requests, want %d", md.count(), beforeInvalid)
	}
}

func TestWorkerModeAllSixToolsAndPrivilegeIsolation(t *testing.T) {
	md, _ := startMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-9/board":
			writeJSON(w, http.StatusCreated, protocol.PostMessageResponse{Post: protocol.BoardPost{Seq: 1, AuthorID: "w-9"}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-9/submit-verify":
			writeJSON(w, http.StatusOK, protocol.SubmitVerifyResponse{RefSHA: "1234567"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-9/report-verify":
			writeJSON(w, http.StatusOK, protocol.ReportVerifyResponse{TaskStatus: protocol.TaskActive})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-9/ask-lead":
			writeJSON(w, http.StatusOK, protocol.PostMessageResponse{Post: protocol.BoardPost{Seq: 4, Kind: protocol.PostClarification}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-9/board":
			writeJSON(w, http.StatusOK, protocol.ListBoardResponse{TaskID: "t-9", LatestSeq: 4})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-9/diff":
			writeJSON(w, http.StatusOK, protocol.DiffResponse{TaskID: "t-9"})
		default:
			writeJSON(w, http.StatusNotFound, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrNotFound, r.URL.Path)})
		}
	})

	workerCli := client.New(client.Options{
		SocketPath:       md.sock,
		DisableAutoStart: true,
		WorkerToken:      "worker-tok-9",
		WorkerID:         "w-9",
	})
	defer workerCli.Close()

	// Constructor must fail fast when worker context is incomplete.
	if _, err := NewServer(workerCli, Config{Mode: ModeWorker, TaskID: "t-9"}); err == nil {
		t.Fatal("expected error when WorkerID missing in worker mode")
	}
	if _, err := NewServer(workerCli, Config{Mode: ModeWorker, WorkerID: "w-9"}); err == nil {
		t.Fatal("expected error when TaskID missing in worker mode")
	}

	srv, err := NewServer(workerCli, Config{
		Mode:        ModeWorker,
		TaskID:      "t-9",
		WorkerID:    "w-9",
		WorkerToken: "worker-tok-9",
	})
	if err != nil {
		t.Fatalf("NewServer worker: %v", err)
	}
	h := startStdioServer(t, srv)

	// HARD ISOLATION CHECK: every privileged swarm_* tool MUST be rejected at
	// the protocol/dispatcher level with CodeForbidden (-32003) and 0 HTTP calls.
	privilegedTools := []string{
		"swarm_list_profiles",
		"swarm_create_task",
		"swarm_spawn",
		"swarm_assign",
		"swarm_wait",
		"swarm_status",
		"swarm_board",
		"swarm_inbox",
		"swarm_post",
		"swarm_reply",
		"swarm_approve",
		"swarm_set_approval_mode",
		"swarm_merge",
		"swarm_stop",
		"swarm_retry",
		"swarm_switch_profile",
		"swarm_complete",
		"swarm_arbitrary_future_tool",
	}
	for i, name := range privilegedTools {
		h.send(map[string]any{
			"jsonrpc": "2.0",
			"id":      100 + i,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": map[string]any{"task_id": "t-9"}},
		})
		resp := h.recv()
		if resp.Error == nil || resp.Error.Code != CodeForbidden {
			t.Fatalf("expected CodeForbidden (%d) for %q in worker mode, got %+v", CodeForbidden, name, resp)
		}
	}
	if got := md.count(); got != 0 {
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
		h.send(map[string]any{"jsonrpc": "2.0", "id": 200 + i, "method": "tools/call", "params": tc})
		resp := h.recv()
		if resp.Error == nil || resp.Error.Code != CodeForbidden {
			t.Fatalf("expected CodeForbidden for spoof case %d (%v), got %+v", i, tc, resp)
		}
	}
	if got := md.count(); got != 0 {
		t.Fatalf("spoofed worker calls must NEVER reach daemon, got %d requests", got)
	}

	// Now verify all 5 legitimate worker_* tools succeed and bind context + token.
	callOK := func(id int, name string, args map[string]any) {
		t.Helper()
		h.send(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		res := decodeToolResult(t, h.recv())
		if res.IsError {
			t.Fatalf("worker tool %s failed: %s", name, res.Content[0].Text)
		}
		last := md.last()
		if last.Headers.Get(client.HeaderWorkerToken) != "worker-tok-9" {
			t.Fatalf("expected worker token header on %s", name)
		}
	}

	callOK(301, "worker_post", map[string]any{"body": "working on csv escaping", "recipients": []string{"lead"}})
	if last := md.last(); last.Path != "/v1/tasks/t-9/board" || last.Body["author_id"] != "w-9" {
		t.Fatalf("worker_post mismatch: %+v", last)
	}

	callOK(302, "worker_submit_verify", map[string]any{
		"summary":         "fixed escaping",
		"commit_message":  "fix: csv",
		"sample_paths":    []string{"csv.go", "csv_test.go"},
		"verify_commands": []string{"go test ./..."},
	})
	if last := md.last(); last.Path != "/v1/tasks/t-9/submit-verify" || last.Body["worker_id"] != "w-9" ||
		len(last.Body["sample_paths"].([]any)) != 2 || len(last.Body["verify_commands"].([]any)) != 1 {
		t.Fatalf("worker_submit_verify mismatch: %+v", last)
	}

	callOK(303, "worker_report_verify", map[string]any{"target_id": "w-1", "ref_sha": "1234567", "result": "pass", "summary": "all green"})
	if last := md.last(); last.Path != "/v1/tasks/t-9/report-verify" || last.Body["verifier_id"] != "w-9" {
		t.Fatalf("worker_report_verify mismatch: %+v", last)
	}

	// Non-git shared workspace: allow empty ref_sha and pass submit_post_seq.
	callOK(304, "worker_report_verify", map[string]any{"target_id": "w-1", "result": "fail", "summary": "test failed", "submit_post_seq": 12})
	if last := md.last(); last.Path != "/v1/tasks/t-9/report-verify" || last.Body["submit_post_seq"] != float64(12) {
		t.Fatalf("worker_report_verify (no ref_sha) mismatch: %+v", last)
	}

	callOK(305, "worker_ask_lead", map[string]any{"question": "preserve CRLF?", "options": []string{"LF", "CRLF"}})
	if last := md.last(); last.Path != "/v1/tasks/t-9/ask-lead" || last.Body["worker_id"] != "w-9" {
		t.Fatalf("worker_ask_lead mismatch: %+v", last)
	}

	callOK(306, "worker_read_board", map[string]any{"since_seq": 2, "limit": 10})
	if last := md.last(); last.Path != "/v1/tasks/t-9/board" || !strings.Contains(last.Query, "member_id=w-9") {
		t.Fatalf("worker_read_board mismatch: %+v", last)
	}

	callOK(307, "worker_read_board", map[string]any{"seqs": []int64{2, 5}})
	if last := md.last(); last.Path != "/v1/tasks/t-9/board" ||
		(!strings.Contains(last.Query, "seqs=2%2C5") && !strings.Contains(last.Query, "seqs=2,5")) {
		t.Fatalf("worker_read_board(seqs) mismatch: %+v", last)
	}

	// worker_diff: passing target_id of another worker (w-1 != w-9) MUST NOT trigger identity spoof guard.
	callOK(308, "worker_diff", map[string]any{"target_id": "w-1", "target_name": "fixer"})
	if last := md.last(); last.Path != "/v1/tasks/t-9/diff" ||
		!strings.Contains(last.Query, "worker_id=w-1") || !strings.Contains(last.Query, "worker_name=fixer") {
		t.Fatalf("worker_diff mismatch: %+v", last)
	}

	// Worker argument validation checks (must reject without hitting daemon).
	beforeInvalid := md.count()
	for idx, tc := range []struct {
		name string
		args map[string]any
	}{
		{name: "worker_read_board", args: map[string]any{"seqs": []int64{0}}},
		{name: "worker_read_board", args: map[string]any{"seqs": []int64{1}, "since_seq": 2}},
		{name: "worker_report_verify", args: map[string]any{"target_id": "w-1", "result": "pass", "summary": "ok", "submit_post_seq": -1}},
	} {
		h.send(map[string]any{
			"jsonrpc": "2.0",
			"id":      400 + idx,
			"method":  "tools/call",
			"params":  map[string]any{"name": tc.name, "arguments": tc.args},
		})
		res := decodeToolResult(t, h.recv())
		if !res.IsError {
			t.Fatalf("expected validation error for %s(%+v), got success", tc.name, tc.args)
		}
	}
	if md.count() != beforeInvalid {
		t.Fatalf("invalid worker tool calls should not hit daemon: got %d requests, want %d", md.count(), beforeInvalid)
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
			writeJSON(w, http.StatusForbidden, protocol.ErrorEnvelope{
				Error: protocol.NewError(protocol.ErrMergeNotAuthorized, "user has not authorized lead merge"),
			})
		case "/v1/tasks/t-1/board":
			var req protocol.PostMessageRequest
			_ = json.Unmarshal(body, &req)
			writeJSON(w, http.StatusCreated, protocol.PostMessageResponse{
				Post: protocol.BoardPost{Seq: 9, Body: req.Body},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	srv, err := NewServer(cli, Config{Mode: ModeLead})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := startStdioServer(t, srv)

	// Lead mode rejects worker_* tools with CodeForbidden.
	h.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": "worker_submit_verify", "arguments": map[string]any{"summary": "x"}},
	})
	resp := h.recv()
	if resp.Error == nil || resp.Error.Code != CodeForbidden {
		t.Fatalf("expected CodeForbidden for worker_* in lead mode, got %+v", resp)
	}
	if md.count() != 0 {
		t.Fatalf("rejected worker_* call should not hit daemon")
	}

	// Malformed JSON -> ParseError (-32700).
	if _, err := h.inW.Write([]byte("{not-json\n")); err != nil {
		t.Fatalf("write bad json: %v", err)
	}
	parseResp := h.recv()
	if parseResp.Error == nil || parseResp.Error.Code != CodeParseError {
		t.Fatalf("expected CodeParseError, got %+v", parseResp)
	}

	// Unknown method -> MethodNotFound (-32601).
	h.send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "resources/unknown"})
	unkResp := h.recv()
	if unkResp.Error == nil || unkResp.Error.Code != CodeMethodNotFound {
		t.Fatalf("expected CodeMethodNotFound, got %+v", unkResp)
	}

	// Domain error from daemon surfaces as MCP CallToolResult{IsError: true} with structured error code.
	h.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params":  map[string]any{"name": "swarm_merge", "arguments": map[string]any{"task_id": "t-1"}},
	})
	mergeRes := decodeToolResult(t, h.recv())
	if !mergeRes.IsError || !strings.Contains(mergeRes.Content[0].Text, string(protocol.ErrMergeNotAuthorized)) {
		t.Fatalf("expected structured merge_not_authorized tool error, got %+v", mergeRes)
	}

	// Large payload (>128KB) must not truncate on stdio.
	bigBody := strings.Repeat("Z", 140*1024)
	h.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params":  map[string]any{"name": "swarm_post", "arguments": map[string]any{"task_id": "t-1", "body": bigBody}},
	})
	bigRes := decodeToolResult(t, h.recv())
	if bigRes.IsError || !strings.Contains(bigRes.Content[0].Text, bigBody[:100]) {
		t.Fatalf("large stdio payload failed: isError=%v len=%d", bigRes.IsError, len(bigRes.Content[0].Text))
	}

	// notifications/cancelled aborts in-flight blocking swarm_wait.
	h.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      "wait-99",
		"method":  "tools/call",
		"params":  map[string]any{"name": "swarm_wait", "arguments": map[string]any{"task_id": "t-1", "timeout_seconds": 30}},
	})
	select {
	case <-waitStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("wait request did not reach daemon")
	}
	h.send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/cancelled",
		"params":  map[string]any{"requestId": "wait-99", "reason": "user interrupted"},
	})
	cancelResp := h.recv()
	if string(cancelResp.ID) != `"wait-99"` {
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
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if out, ok := srv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)); ok || out != nil {
		t.Fatalf("expected no response for notification, got ok=%v out=%s", ok, string(out))
	}
	out, ok := srv.HandleMessage(context.Background(), []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)))
	if !ok || !strings.Contains(string(out), `"id":7`) {
		t.Fatalf("unexpected direct ping response: ok=%v out=%s", ok, string(out))
	}
}
