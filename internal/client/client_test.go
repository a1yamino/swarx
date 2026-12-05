package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func shortSocketPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(testutil.ShortTempDir(t, "osw-cli-*"), "d.sock")
}

func startMockClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	sock := shortSocketPath(t)
	testutil.StartUnixHTTPGracefully(t, sock, handler)
	cli := New(Options{SocketPath: sock, DisableAutoStart: true})
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

type wireExchange struct {
	line     string
	request  string
	response string
	status   int
}

func startWireClient(t *testing.T, opts Options, exchanges ...wireExchange) *Client {
	t.Helper()
	var mu sync.Mutex
	var next int
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		if next < len(exchanges) {
			t.Errorf("received %d of %d requests; next expected %s", next, len(exchanges), exchanges[next].line)
		}
	})
	opts.SocketPath, opts.DisableAutoStart = shortSocketPath(t), true
	testutil.StartUnixHTTPGracefully(t, opts.SocketPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		line := r.Method + " " + r.URL.RequestURI()
		if next >= len(exchanges) {
			t.Errorf("unexpected request %s after all exchanges", line)
			http.NotFound(w, r)
			return
		}
		exchange := exchanges[next]
		next++
		if line != exchange.line {
			t.Errorf("request %d = %s, want %s", next, line, exchange.line)
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || !equalWireBody(body, exchange.request) {
			t.Errorf("%s sent body %s, want %s (read error: %v)", line, body, exchange.request, err)
		}
		wantHeaders := map[string]string{
			"Accept":               "application/json",
			"X-Swarx-Worker-ID":    opts.WorkerID,
			"X-Swarx-Worker-Token": opts.WorkerToken,
			"Authorization":        "",
			"Content-Type":         "",
		}
		if opts.WorkerToken != "" {
			wantHeaders["Authorization"] = "Bearer " + opts.WorkerToken
		}
		if exchange.request != "" {
			wantHeaders["Content-Type"] = "application/json"
		}
		for key, want := range wantHeaders {
			if got := r.Header.Get(key); got != want {
				t.Errorf("%s header %s = %q, want %q", line, key, got, want)
			}
		}
		if exchange.response == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		status := exchange.status
		if status == 0 {
			status = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, exchange.response)
	}))
	cli := New(opts)
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

func equalWireBody(got []byte, want string) bool {
	if want == "" {
		return len(got) == 0
	}
	var gotJSON, wantJSON any
	return json.Unmarshal(got, &gotJSON) == nil && json.Unmarshal([]byte(want), &wantJSON) == nil && reflect.DeepEqual(gotJSON, wantJSON)
}

func TestDefaultSocketPath(t *testing.T) {
	t.Setenv(EnvSocketPath, "/tmp/custom-swarx.sock")
	if got := DefaultSocketPath(); got != "/tmp/custom-swarx.sock" {
		t.Fatalf("expected env override socket path, got %q", got)
	}
	t.Setenv(EnvSocketPath, "")
	wantSuffix := filepath.Join(".local", "state", "swarx", "swarxd.sock")
	if got := DefaultSocketPath(); !strings.HasSuffix(got, wantSuffix) {
		t.Fatalf("expected default socket path ending with %q, got %q", wantSuffix, got)
	}
}

func TestOlderDaemonCompatibilityRejections(t *testing.T) {
	legacy := wireExchange{line: "GET /v1/health", response: `{"status":"ok"}`}
	assignOnly := wireExchange{line: "GET /v1/health", response: `{"status":"ok","assignment_workflow_supported":true}`}
	codexModelOnly := wireExchange{line: "GET /v1/health", response: `{"status":"ok","foreground_model_supported":true}`}
	emptyOwner := ""

	cases := []struct {
		name      string
		exchanges []wireExchange
		wantText  string
		call      func(context.Context, *Client) error
	}{
		{
			name: "assignment post on legacy daemon", exchanges: []wireExchange{legacy}, wantText: "restart the updated daemon",
			call: func(ctx context.Context, c *Client) error {
				_, err := c.PostMessage(ctx, "task-1", protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentReview, Recipients: []string{"reviewer"}, Body: "Review"})
				return err
			},
		},
		{
			name: "assignment seq verdict on legacy daemon", exchanges: []wireExchange{legacy}, wantText: "restart the updated daemon",
			call: func(ctx context.Context, c *Client) error {
				_, err := c.PostMessage(ctx, "task-1", protocol.PostMessageRequest{AssignmentSeq: 17, Result: protocol.VerifyPass, Body: "Reviewed"})
				return err
			},
		},
		{
			name: "result verdict on legacy daemon", exchanges: []wireExchange{legacy}, wantText: "restart the updated daemon",
			call: func(ctx context.Context, c *Client) error {
				_, err := c.PostMessage(ctx, "task-1", protocol.PostMessageRequest{Result: protocol.VerifyFail, Body: "Reviewed"})
				return err
			},
		},
		{
			name: "submit verify with assignment_seq on legacy daemon", exchanges: []wireExchange{legacy}, wantText: "restart the updated daemon",
			call: func(ctx context.Context, c *Client) error {
				_, err := c.SubmitVerify(ctx, "task-1", protocol.SubmitVerifyRequest{AssignmentSeq: 18, Summary: "Impl"})
				return err
			},
		},
		{
			name: "review assignment without checkpoint support", exchanges: []wireExchange{assignOnly},
			call: func(ctx context.Context, c *Client) error {
				_, err := c.PostMessage(ctx, "task-1", protocol.PostMessageRequest{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentReview, Recipients: []string{"qa"}, Body: "review"})
				return err
			},
		},
		{
			name: "review verdict without checkpoint support", exchanges: []wireExchange{assignOnly},
			call: func(ctx context.Context, c *Client) error {
				_, err := c.PostMessage(ctx, "task-1", protocol.PostMessageRequest{AssignmentSeq: 2, ReviewSeq: 4, Result: protocol.VerifyPass, Body: "reviewed"})
				return err
			},
		},
		{
			name: "foreground model on legacy daemon", exchanges: []wireExchange{legacy},
			call: func(ctx context.Context, c *Client) error {
				_, err := c.SpawnWorker(ctx, "task", protocol.SpawnWorkerRequest{ProfileID: "self", ForegroundModel: "chosen-model"})
				return err
			},
		},
		{
			name: "foreground model for non-codex on codex-only daemon",
			exchanges: []wireExchange{
				codexModelOnly,
				{line: "GET /v1/tasks/agy-task", response: `{"task":{"lead_agent":"agy"}}`},
			},
			call: func(ctx context.Context, c *Client) error {
				_, err := c.SpawnWorker(ctx, "agy-task", protocol.SpawnWorkerRequest{ProfileID: "self", ForegroundModel: "current-agy-model"})
				return err
			},
		},
		{
			name: "task reuse on legacy daemon", exchanges: []wireExchange{legacy},
			call: func(ctx context.Context, c *Client) error {
				_, err := c.CreateTask(ctx, protocol.CreateTaskRequest{ReuseTaskID: "closed"})
				return err
			},
		},
		{
			name: "owned PTY launch on legacy daemon", exchanges: []wireExchange{legacy},
			call: func(ctx context.Context, c *Client) error {
				_, err := c.CreatePTYSession(ctx, protocol.CreatePTYRequest{TaskID: "busy", ExpectedLeadOwner: &emptyOwner})
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli := startWireClient(t, Options{}, tc.exchanges...)
			err := tc.call(t.Context(), cli)
			if !protocol.IsCode(err, protocol.ErrConflict) {
				t.Fatalf("expected ErrConflict, got %v", err)
			}
			if tc.wantText != "" && !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("expected error containing %q, got %v", tc.wantText, err)
			}
		})
	}

	// Ordinary chat and unassigned submissions still bypass health checks.
	cli := startWireClient(t, Options{},
		wireExchange{line: "POST /v1/tasks/task-1/board", status: http.StatusCreated,
			request: `{"author_id":"","kind":"","body":"Ordinary chat"}`, response: `{"post":{"seq":1,"kind":"progress"}}`},
		wireExchange{line: "POST /v1/tasks/task-1/submit-verify", status: http.StatusCreated,
			request: `{"worker_id":"","summary":"Unassigned"}`, response: `{"post":{"seq":2,"kind":"submit_verify"}}`},
	)
	_, err := cli.PostMessage(t.Context(), "task-1", protocol.PostMessageRequest{Body: "Ordinary chat"})
	testutil.NoError(t, err, "ordinary PostMessage")
	_, err = cli.SubmitVerify(t.Context(), "task-1", protocol.SubmitVerifyRequest{Summary: "Unassigned"})
	testutil.NoError(t, err, "unassigned SubmitVerify")
}

func TestClientRESTAllEndpointsAndAuthHeaders(t *testing.T) {
	cli := startWireClient(t, Options{WorkerToken: "tok-secret", WorkerID: "w-1"},
		wireExchange{line: "GET /v1/health", response: `{"status":"ok","pid":4242}`},
		wireExchange{line: "POST /v1/profiles", request: `{"workspace_path":"/repo","include_detect":true}`,
			response: `{"profiles":[{"id":"self","agent":"agy","available":true}],"candidates":[{"agent":"codex","binary":"codex","installed":true}]}`},
		wireExchange{line: "POST /v1/profiles/set", request: `{"id":"codex-v","agent":"codex","best_for":"verify"}`,
			response: `{"id":"codex-v","agent":"codex","best_for":"verify","available":true}`},
		wireExchange{line: "POST /v1/profiles/allow", request: `{"workspace_path":"/repo","allow_profiles":["self"]}`,
			response: `{"profiles":[{"id":"self","agent":"agy","available":true}]}`},
		wireExchange{line: "POST /v1/profiles/validate", request: `{"workspace_path":"/repo"}`,
			response: `{"valid":true,"profiles":[{"id":"self"}],"issues":[{"profile_id":"codex","severity":"warning","code":"unsupported_thinking","message":"ignored"}]}`},
		wireExchange{line: "POST /v1/tasks", status: http.StatusCreated,
			request:  `{"workspace_path":"/repo","title":"Fix CSV","goal":"Fix export","lead_agent":"agy","lead_approval_mode":"lead_delegated","allow_lead_merge":true}`,
			response: `{"task":{"id":"t-1","title":"Fix CSV","goal":"Fix export","lead_agent":"agy","lead_approval_mode":"lead_delegated","allow_lead_merge":true,"status":"active"}}`},
		wireExchange{line: "GET /v1/tasks?status=active&workspace_id=ws-1", response: `{"tasks":[{"id":"t-1","title":"Fix CSV","status":"active"}]}`},
		wireExchange{line: "GET /v1/tasks/t-1", response: `{"task":{"id":"t-1","title":"Fix CSV","status":"active"},"latest_board_seq":5}`},
		wireExchange{line: "POST /v1/tasks/t-1/workers", status: http.StatusCreated,
			request:  `{"name":"fixer","role":"fixer","profile_id":"self","brief":"fix it"}`,
			response: `{"worker":{"id":"w-1","name":"fixer","role":"fixer","profile_id":"self","status":"running"},"brief_post":{"id":"p-1","seq":1,"kind":"brief","body":"fix it"}}`},
		wireExchange{line: "POST /v1/tasks/t-1/workers/w-1/stop", request: `{"reason":"pause"}`, response: `{"worker":{"id":"w-1","status":"stopped"}}`},
		wireExchange{line: "POST /v1/tasks/t-1/workers/w-1/retry", request: `{"prompt":"continue"}`, response: `{"worker":{"id":"w-1","status":"running"},"resumed":true}`},
		wireExchange{line: "POST /v1/tasks/t-1/workers/w-1/switch-profile", request: `{"profile_id":"codex-v","reason":"quota"}`,
			response: `{"worker":{"id":"w-1","profile_id":"codex-v","status":"running"},"resumed":true,"handoff":"context_injection"}`},
		wireExchange{line: "GET /v1/tasks/t-1/board?limit=20&member_id=w-1&since_seq=1",
			response: `{"task_id":"t-1","posts":[{"id":"p-1","seq":2,"body":"hello"}],"latest_seq":2}`},
		wireExchange{line: "POST /v1/tasks/t-1/board", status: http.StatusCreated,
			request:  `{"author_id":"lead","kind":"progress","body":"update"}`,
			response: `{"post":{"id":"p-2","seq":3,"author_id":"lead","kind":"progress","body":"update"}}`},
		wireExchange{line: "GET /v1/tasks/t-1/inbox?member_id=lead",
			response: `{"task_id":"t-1","member_id":"lead","cursor":{"task_id":"t-1","member_id":"lead","last_read_seq":3}}`},
		wireExchange{line: "POST /v1/tasks/t-1/reply", request: `{"author_id":"lead","worker_id":"w-1","body":"use RFC 4180"}`,
			response: `{"post":{"id":"p-3","seq":4,"kind":"reply","body":"use RFC 4180"}}`},
		wireExchange{line: "POST /v1/tasks/t-1/submit-verify", request: `{"worker_id":"w-1","summary":"ready"}`,
			response: `{"worker":{"id":"w-1","head_sha":"abc123"},"ref_sha":"abc123","post":{"id":"p-4","seq":5,"kind":"submit_verify","ref_sha":"abc123"}}`},
		wireExchange{line: "POST /v1/tasks/t-1/report-verify",
			request:  `{"verifier_id":"w-2","target_id":"w-1","ref_sha":"abc123","result":"fail","summary":"failed"}`,
			response: `{"post":{"id":"p-5","seq":6,"kind":"verify_fail"},"escalated":true,"rework_num":3,"task_status":"waiting_confirmation"}`},
		wireExchange{line: "POST /v1/tasks/t-1/ask-lead", request: `{"worker_id":"w-1","question":"quote all fields?"}`,
			response: `{"post":{"id":"p-6","seq":7,"kind":"clarification","body":"quote all fields?"}}`},
		wireExchange{line: "POST /v1/tasks/t-1/wait", request: `{"since_seq":1,"timeout_seconds":5}`,
			response: `{"event":{"type":"ready_for_lead","task_id":"t-1","seq":7,"summary":"verified"}}`},
		wireExchange{line: "GET /v1/tasks/t-1/permissions?pending_only=true",
			response: `{"task_id":"t-1","mode":"lead_delegated","permissions":[{"id":"perm-1","worker_id":"w-1","decision":"pending"}]}`},
		wireExchange{line: "POST /v1/tasks/t-1/permissions/perm-1/approve", request: `{"decision":"allow","decided_by":"lead_delegated"}`,
			response: `{"permission":{"id":"perm-1","decision":"allow","decided_by":"lead_delegated"}}`},
		wireExchange{line: "POST /v1/tasks/t-1/approval-mode", request: `{"mode":"always_allow","updated_by":"user"}`,
			response: `{"task":{"id":"t-1","lead_approval_mode":"always_allow"}}`},
		wireExchange{line: "POST /v1/tasks/t-1/merge-authorization", request: `{"allow_lead_merge":true}`,
			response: `{"id":"t-1","allow_lead_merge":true}`},
		wireExchange{line: "POST /v1/tasks/t-1/merge", request: `{"worker_name":"fixer","actor":"lead"}`,
			response: `{"merged":true,"task_status":"active","branch_name":"swarm/t-1/fixer","merged_sha":"def456"}`},
		wireExchange{line: "GET /v1/tasks/t-1/diff?worker_name=fixer",
			response: `{"task_id":"t-1","diffs":[{"worker_name":"fixer","head_sha":"abc123","patch":"+fixed"}]}`},
		wireExchange{line: "POST /v1/tasks/t-1/complete", request: `{"summary":"done"}`, response: `{"id":"t-1","status":"completed"}`},
		wireExchange{line: "POST /v1/tasks/t-1/cancel", request: `{"reason":"test"}`, response: `{"id":"t-1","status":"cancelled"}`},
		wireExchange{line: "POST /v1/pty/sessions", status: http.StatusCreated,
			request:  `{"workspace_path":"/repo","task_id":"t-1","command":"agy"}`,
			response: `{"session":{"id":"pty-1","task_id":"t-1","command":"agy","status":"running"}}`},
		wireExchange{line: "GET /v1/pty/sessions?task_id=t-1", response: `{"sessions":[{"id":"pty-1","task_id":"t-1","status":"running"}]}`},
		wireExchange{line: "GET /v1/pty/sessions/pty-1", response: `{"id":"pty-1","status":"running"}`},
		wireExchange{line: "DELETE /v1/pty/sessions/pty-1"},
	)
	ctx := t.Context()
	check := func(name string, ok bool, err error) {
		t.Helper()
		if err != nil || !ok {
			t.Fatalf("%s failed: ok=%v err=%v", name, ok, err)
		}
	}

	h, err := cli.Health(ctx)
	check("Health", h != nil && h.PID == 4242, err)
	profs, err := cli.ListProfiles(ctx, protocol.ListProfilesRequest{WorkspacePath: "/repo", IncludeDetect: true})
	check("ListProfiles", profs != nil && len(profs.Profiles) == 1 && len(profs.Candidates) == 1, err)
	pv, err := cli.SetProfile(ctx, protocol.SetProfileRequest{ID: "codex-v", Agent: protocol.AgentCodex, BestFor: "verify"})
	check("SetProfile", pv != nil && pv.ID == "codex-v", err)
	allowed, err := cli.AllowProfiles(ctx, protocol.AllowProfilesRequest{WorkspacePath: "/repo", AllowProfiles: []string{"self"}})
	check("AllowProfiles", allowed != nil && len(allowed.Profiles) == 1, err)
	val, err := cli.ValidateProfiles(ctx, protocol.ValidateProfilesRequest{WorkspacePath: "/repo"})
	check("ValidateProfiles", val != nil && val.Valid && len(val.Issues) == 1, err)
	created, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: "/repo", Title: "Fix CSV", Goal: "Fix export",
		LeadAgent: protocol.AgentAntigravity, LeadApprovalMode: protocol.ApprovalLeadDelegated, AllowLeadMerge: true,
	})
	check("CreateTask", created != nil && created.Task.ID == "t-1" && created.Task.AllowLeadMerge, err)
	tasks, err := cli.ListTasks(ctx, ListTasksFilter{WorkspaceID: "ws-1", Status: protocol.TaskActive})
	check("ListTasks", tasks != nil && len(tasks.Tasks) == 1, err)
	snap, err := cli.GetTask(ctx, "t-1")
	check("GetTask", snap != nil && snap.LatestBoardSeq == 5, err)
	spawned, err := cli.SpawnWorker(ctx, "t-1", protocol.SpawnWorkerRequest{Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "fix it"})
	check("SpawnWorker", spawned != nil && spawned.Worker.ID == "w-1" && spawned.BriefPost != nil, err)
	stopped, err := cli.StopWorker(ctx, "t-1", "w-1", protocol.StopWorkerRequest{Reason: "pause"})
	check("StopWorker", stopped != nil && stopped.Worker.Status == protocol.WorkerStopped, err)
	retry, err := cli.RetryWorker(ctx, "t-1", "w-1", protocol.RetryWorkerRequest{Prompt: "continue"})
	check("RetryWorker", retry != nil && retry.Resumed && retry.Worker.Status == protocol.WorkerRunning, err)
	sw, err := cli.SwitchProfile(ctx, "t-1", "w-1", protocol.SwitchProfileRequest{ProfileID: "codex-v", Reason: "quota"})
	check("SwitchProfile", sw != nil && sw.Worker.ProfileID == "codex-v" && sw.Handoff == "context_injection", err)
	board, err := cli.ListBoard(ctx, "t-1", ListBoardOptions{SinceSeq: 1, Limit: 20, MemberID: "w-1"})
	check("ListBoard", board != nil && board.LatestSeq == 2, err)
	posted, err := cli.PostMessage(ctx, "t-1", protocol.PostMessageRequest{AuthorID: "lead", Kind: protocol.PostProgress, Body: "update"})
	check("PostMessage", posted != nil && posted.Post.Seq == 3, err)
	inbox, err := cli.Inbox(ctx, "t-1", "lead")
	check("Inbox", inbox != nil && inbox.MemberID == "lead", err)
	reply, err := cli.Reply(ctx, "t-1", protocol.ReplyRequest{AuthorID: "lead", WorkerID: "w-1", Body: "use RFC 4180"})
	check("Reply", reply != nil && reply.Post.Seq == 4 && reply.Post.Kind == protocol.PostReply, err)
	sub, err := cli.SubmitVerify(ctx, "t-1", protocol.SubmitVerifyRequest{WorkerID: "w-1", Summary: "ready"})
	check("SubmitVerify", sub != nil && sub.RefSHA == "abc123", err)
	rep, err := cli.ReportVerify(ctx, "t-1", protocol.ReportVerifyRequest{VerifierID: "w-2", TargetID: "w-1", RefSHA: "abc123", Result: protocol.VerifyFail, Summary: "failed"})
	check("ReportVerify", rep != nil && rep.Escalated && rep.ReworkNum == 3, err)
	question, err := cli.AskLead(ctx, "t-1", protocol.AskLeadRequest{WorkerID: "w-1", Question: "quote all fields?"})
	check("AskLead", question != nil && question.Post.Seq == 7 && question.Post.Kind == protocol.PostClarification, err)
	waitResp, err := cli.Wait(ctx, "t-1", protocol.WaitRequest{SinceSeq: 1, TimeoutSeconds: 5})
	check("Wait", waitResp != nil && waitResp.Event.Type == protocol.EventReadyForLead, err)
	perms, err := cli.ListPermissions(ctx, "t-1", true)
	check("ListPermissions", perms != nil && len(perms.Permissions) == 1, err)
	appr, err := cli.ApprovePermission(ctx, "t-1", "perm-1", protocol.ApprovePermissionRequest{Decision: protocol.DecisionAllow, DecidedBy: protocol.DecidedByLeadDelegated})
	check("ApprovePermission", appr != nil && appr.Permission.DecidedBy == protocol.DecidedByLeadDelegated, err)
	modeResp, err := cli.SetApprovalMode(ctx, "t-1", protocol.SetApprovalModeRequest{Mode: protocol.ApprovalAlwaysAllow, UpdatedBy: protocol.MemberUser})
	check("SetApprovalMode", modeResp != nil && modeResp.Task.LeadApprovalMode == protocol.ApprovalAlwaysAllow, err)
	authTask, err := cli.SetLeadMergeAuthorization(ctx, "t-1", true)
	check("SetLeadMergeAuthorization", authTask != nil && authTask.AllowLeadMerge, err)
	mergeResp, err := cli.Merge(ctx, "t-1", protocol.MergeRequest{WorkerName: "fixer", Actor: "lead"})
	check("Merge", mergeResp != nil && mergeResp.Merged && mergeResp.MergedSHA == "def456", err)
	diffResp, err := cli.Diff(ctx, "t-1", DiffOptions{WorkerName: "fixer"})
	check("Diff", diffResp != nil && len(diffResp.Diffs) == 1, err)
	completed, err := cli.CompleteTask(ctx, "t-1", protocol.CompleteTaskRequest{Summary: "done"})
	check("CompleteTask", completed != nil && completed.Status == protocol.TaskCompleted, err)
	cancelled, err := cli.CancelTask(ctx, "t-1", protocol.CancelTaskRequest{Reason: "test"})
	check("CancelTask", cancelled != nil && cancelled.Status == protocol.TaskCancelled, err)
	ptyCreated, err := cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{WorkspacePath: "/repo", TaskID: "t-1", Command: "agy"})
	check("CreatePTYSession", ptyCreated != nil && ptyCreated.Session.ID == "pty-1", err)
	ptyList, err := cli.ListPTYSessions(ctx, ListPTYFilter{TaskID: "t-1"})
	check("ListPTYSessions", ptyList != nil && len(ptyList.Sessions) == 1, err)
	pty, err := cli.GetPTYSession(ctx, "pty-1")
	check("GetPTYSession", pty != nil && pty.ID == "pty-1" && pty.Status == protocol.PTYRunning, err)
	testutil.NoError(t, cli.DeletePTYSession(ctx, "pty-1"), "DeletePTYSession")
}

func TestClientStructuredErrorDecoding(t *testing.T) {
	cli := startMockClient(t, func(w http.ResponseWriter, r *http.Request) {
		testutil.WriteJSON(w, http.StatusConflict, protocol.ErrorEnvelope{
			Error: protocol.NewError(protocol.ErrMergeConflict, "conflict in exporter.go").
				WithDetails(map[string]any{"files": []string{"exporter.go"}}).
				WithRetryable(false),
		})
	})

	_, err := cli.Merge(t.Context(), "t-1", protocol.MergeRequest{WorkerName: "fixer"})
	var pe *protocol.Error
	if !protocol.IsCode(err, protocol.ErrMergeConflict) || !errors.As(err, &pe) || pe.Details["files"] == nil {
		t.Fatalf("expected structured ErrMergeConflict with details, got %v", err)
	}
}

func TestClientLazyStartSingleflightDisabledAndTimeout(t *testing.T) {
	// 1) Concurrent requests trigger exactly one lazy-start.
	sock := shortSocketPath(t)
	var starts atomic.Int32
	cli := New(Options{
		SocketPath: sock, StartTimeout: 2 * time.Second,
		StartDaemon: func(ctx context.Context, socketPath string) error {
			starts.Add(1)
			go func() {
				time.Sleep(40 * time.Millisecond)
				testutil.StartUnixHTTPGracefully(t, socketPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case protocol.PathHealth:
						testutil.WriteJSON(w, http.StatusOK, protocol.HealthResponse{Status: "ok", PID: 99})
					case protocol.PathTasks:
						testutil.WriteJSON(w, http.StatusOK, protocol.ListTasksResponse{Tasks: []protocol.Task{{ID: "t-lazy"}}})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
			}()
			return nil
		},
	})
	defer cli.Close()

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := cli.ListTasks(t.Context(), ListTasksFilter{})
			if err != nil {
				errs <- err
			} else if len(resp.Tasks) != 1 || resp.Tasks[0].ID != "t-lazy" {
				errs <- fmt.Errorf("unexpected tasks: %+v", resp)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent lazy-start call failed: %v", err)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("expected StartDaemon called once, got %d", got)
	}

	// 2) Auto-start disabled and startup timeout both surface ErrDaemonUnavailable.
	unused := shortSocketPath(t)
	noAuto := New(Options{SocketPath: unused, DisableAutoStart: true})
	defer noAuto.Close()
	if _, err := noAuto.ListTasks(t.Context(), ListTasksFilter{}); !protocol.IsCode(err, protocol.ErrDaemonUnavailable) {
		t.Fatalf("expected ErrDaemonUnavailable when disabled, got %v", err)
	}
	timeoutCli := New(Options{
		SocketPath: unused, StartTimeout: 120 * time.Millisecond,
		StartDaemon: func(context.Context, string) error { return nil },
	})
	defer timeoutCli.Close()
	if _, err := timeoutCli.ListTasks(t.Context(), ListTasksFilter{}); !protocol.IsCode(err, protocol.ErrDaemonUnavailable) {
		t.Fatalf("expected ErrDaemonUnavailable on timeout, got %v", err)
	}
}

func TestClientSubscribeEventsSSE(t *testing.T) {
	largeText := strings.Repeat("A", 140*1024) // > 64KB bufio.Scanner limit
	cli := startMockClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != protocol.PathEvents {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("task_id") != "t-1" || r.Header.Get("Last-Event-ID") != "ev-0" {
			t.Errorf("unexpected SSE query/header: q=%v lastID=%q", r.URL.Query(), r.Header.Get("Last-Event-ID"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, ": keepalive comment\n\n")
		ev1, _ := json.Marshal(protocol.StreamEvent{Type: protocol.StreamTaskUpdated, TaskID: "t-1", Payload: json.RawMessage(`{"status":"active"}`)})
		fmt.Fprintf(w, "id: ev-1\nevent: task_updated\ndata: %s\n\n", ev1)
		bigPayload, _ := json.Marshal(map[string]string{"diff": largeText})
		ev2, _ := json.Marshal(protocol.StreamEvent{ID: "ev-2", Type: protocol.StreamWorkerActivity, TaskID: "t-1", Payload: bigPayload})
		fmt.Fprintf(w, "data: %s\n\n", ev2)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})

	stream, err := cli.SubscribeEvents(t.Context(), SubscribeOptions{TaskID: "t-1", LastEventID: "ev-0"})
	testutil.NoError(t, err, "SubscribeEvents")
	if ev1 := <-stream.Events(); ev1.ID != "ev-1" || ev1.Type != protocol.StreamTaskUpdated || ev1.TaskID != "t-1" {
		t.Fatalf("unexpected ev1: %+v", ev1)
	}
	if ev2 := <-stream.Events(); ev2.ID != "ev-2" || ev2.Type != protocol.StreamWorkerActivity || len(ev2.Payload) < len(largeText) {
		t.Fatalf("unexpected ev2 len=%d", len(ev2.Payload))
	}
	testutil.NoError(t, stream.Close(), "stream.Close")
	testutil.NoError(t, stream.Err(), "stream.Err")
}

func TestClientPTYFrameStream(t *testing.T) {
	largeSnapshot := bytes.Repeat([]byte("X"), 130*1024)
	cli := startMockClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/pty/sessions/missing/attach" {
			testutil.WriteJSON(w, http.StatusNotFound, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrNotFound, "session not found")})
			return
		}
		if r.URL.Path != "/v1/pty/sessions/pty-1/attach" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if !strings.EqualFold(r.Header.Get("Upgrade"), UpgradeProtocolPTY) {
			t.Errorf("expected Upgrade: %s, got %q", UpgradeProtocolPTY, r.Header.Get("Upgrade"))
		}
		if r.URL.Query().Get("mode") != "raw" || r.URL.Query().Get("cols") != "100" || r.URL.Query().Get("rows") != "30" {
			t.Errorf("unexpected PTY query params: %v", r.URL.Query())
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: swarx-pty\r\n\r\n")
		_ = rw.Flush()
		enc := json.NewEncoder(conn)
		dec := json.NewDecoder(bufio.NewReader(rw))
		_ = enc.Encode(protocol.PTYFrame{Type: protocol.PTYFrameSnapshot, SessionID: "pty-1", Data: largeSnapshot})
		for {
			var f protocol.PTYFrame
			if err := dec.Decode(&f); err != nil {
				return
			}
			switch f.Type {
			case protocol.PTYFrameInput:
				_ = enc.Encode(protocol.PTYFrame{Type: protocol.PTYFrameOutput, SessionID: "pty-1", Data: append([]byte("echo:"), f.Data...)})
			case protocol.PTYFrameResize:
				_ = enc.Encode(protocol.PTYFrame{Type: protocol.PTYFrameResize, SessionID: "pty-1", Cols: f.Cols, Rows: f.Rows, CellW: f.CellW, CellH: f.CellH})
			case protocol.PTYFrameClear:
				code := 0
				_ = enc.Encode(protocol.PTYFrame{Type: protocol.PTYFrameExited, SessionID: "pty-1", ExitCode: &code})
				return
			}
		}
	})

	if _, err := cli.AttachPTY(t.Context(), "missing", PTYAttachOptions{Mode: PTYAttachRaw}); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing PTY session, got %v", err)
	}
	ptyConn, err := cli.AttachPTY(t.Context(), "pty-1", PTYAttachOptions{Mode: PTYAttachRaw, Cols: 100, Rows: 30})
	testutil.NoError(t, err, "AttachPTY")
	defer ptyConn.Close()

	if snap, err := ptyConn.ReadFrame(); err != nil || snap.Type != protocol.PTYFrameSnapshot || !bytes.Equal(snap.Data, largeSnapshot) {
		t.Fatalf("snapshot mismatch: err=%v type=%s len=%d", err, snap.Type, len(snap.Data))
	}
	testutil.NoError(t, ptyConn.WriteInput([]byte("ls\n")))
	if out, err := ptyConn.ReadFrame(); err != nil || out.Type != protocol.PTYFrameOutput || string(out.Data) != "echo:ls\n" {
		t.Fatalf("unexpected output frame: %+v err=%v", out, err)
	}
	testutil.NoError(t, ptyConn.ResizePixels(120, 40, 9, 18))
	if rsz, err := ptyConn.ReadFrame(); err != nil || rsz.Type != protocol.PTYFrameResize || rsz.Cols != 120 || rsz.Rows != 40 || rsz.CellW != 9 || rsz.CellH != 18 {
		t.Fatalf("unexpected resize frame: %+v err=%v", rsz, err)
	}
	testutil.NoError(t, ptyConn.Clear())
	if exited, err := ptyConn.ReadFrame(); err != nil || exited.Type != protocol.PTYFrameExited || exited.ExitCode == nil || *exited.ExitCode != 0 {
		t.Fatalf("unexpected exited frame: %+v err=%v", exited, err)
	}
}

func TestClientListBoardSeqsAndSyncPTYTheme(t *testing.T) {
	var gotSeqsQuery string
	var gotThemeRequests atomic.Int32
	var gotThemeBody map[string]any

	cli := startMockClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-1/board":
			gotSeqsQuery = r.URL.Query().Get("seqs")
			testutil.WriteJSON(w, http.StatusOK, protocol.ListBoardResponse{
				TaskID: "t-1", Posts: []protocol.BoardPost{{Seq: 1}, {Seq: 4}, {Seq: 7}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/pty/sessions/pty-1/theme":
			gotThemeRequests.Add(1)
			_ = json.NewDecoder(r.Body).Decode(&gotThemeBody)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/pty/sessions/pty-missing/theme":
			gotThemeRequests.Add(1)
			testutil.WriteJSON(w, http.StatusNotFound, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrNotFound, "session not found")})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	ctx := t.Context()
	if resp, err := cli.ListBoard(ctx, "t-1", ListBoardOptions{Seqs: []int64{1, 4, 7}}); err != nil || len(resp.Posts) != 3 || gotSeqsQuery != "1,4,7" {
		t.Fatalf("ListBoard(Seqs): resp=%+v query=%q err=%v", resp, gotSeqsQuery, err)
	}

	type themePayload struct {
		Name string `json:"name"`
	}
	var typedNil *themePayload
	testutil.NoError(t, cli.SyncPTYTheme(ctx, "pty-1", nil))
	testutil.NoError(t, cli.SyncPTYTheme(ctx, "pty-1", typedNil))
	if gotThemeRequests.Load() != 0 {
		t.Fatalf("expected nil/typed-nil SyncPTYTheme to skip HTTP request, got %d", gotThemeRequests.Load())
	}
	testutil.NoError(t, cli.SyncPTYTheme(ctx, "pty-1", &themePayload{Name: "dark"}))
	if gotThemeBody["name"] != "dark" {
		t.Fatalf("unexpected theme payload sent: %+v", gotThemeBody)
	}
	testutil.NoError(t, cli.SyncPTYTheme(ctx, "pty-missing", &themePayload{Name: "dark"}), "ignore ErrNotFound")
}
