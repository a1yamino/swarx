package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

func shortSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "osw-cli-*")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "d.sock")
}

func startUnixServer(t *testing.T, sock string, handler http.Handler) *http.Server {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sock, err)
	}
	srv := &http.Server{Handler: handler}
	go func() {
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
	})
	return srv
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func TestDefaultSocketPath(t *testing.T) {
	t.Setenv(EnvSocketPath, "/tmp/custom-swarx.sock")
	if got := DefaultSocketPath(); got != "/tmp/custom-swarx.sock" {
		t.Fatalf("expected env override socket path, got %q", got)
	}

	t.Setenv(EnvSocketPath, "")
	got := DefaultSocketPath()
	wantSuffix := filepath.Join(".local", "state", "swarx", "swarxd.sock")
	if !strings.HasSuffix(got, wantSuffix) {
		t.Fatalf("expected default socket path ending with %q, got %q", wantSuffix, got)
	}
}

func TestAssignmentWorkflowRejectsOlderDaemonBeforeWriting(t *testing.T) {
	ctx := context.Background()
	sock := shortSocketPath(t)
	var healthChecks, posts, submissions atomic.Int32
	startUnixServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == protocol.PathHealth:
			healthChecks.Add(1)
			writeJSON(w, http.StatusOK, protocol.HealthResponse{Status: "ok"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/task-1/board":
			posts.Add(1)
			writeJSON(w, http.StatusCreated, protocol.PostMessageResponse{Post: protocol.BoardPost{Seq: 1, Kind: protocol.PostProgress}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/task-1/submit-verify":
			submissions.Add(1)
			writeJSON(w, http.StatusCreated, protocol.SubmitVerifyResponse{Post: protocol.BoardPost{Seq: 2, Kind: protocol.PostSubmitVerify}})
		default:
			http.NotFound(w, r)
		}
	}))
	cli := New(Options{SocketPath: sock, DisableAutoStart: true})
	t.Cleanup(func() { _ = cli.Close() })
	checkConflict := func(err error) {
		t.Helper()
		if !protocol.IsCode(err, protocol.ErrConflict) || !strings.Contains(err.Error(), "restart the updated daemon") {
			t.Fatalf("expected an actionable incompatible daemon error, got %v", err)
		}
	}
	for _, req := range []protocol.PostMessageRequest{
		{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentReview, Recipients: []string{"reviewer"}, Body: "Review"},
		{AssignmentSeq: 17, Result: protocol.VerifyPass, Body: "Reviewed"},
		{Result: protocol.VerifyFail, Body: "Reviewed"},
	} {
		_, err := cli.PostMessage(ctx, "task-1", req)
		checkConflict(err)
	}
	_, err := cli.SubmitVerify(ctx, "task-1", protocol.SubmitVerifyRequest{AssignmentSeq: 18, Summary: "Implementation"})
	checkConflict(err)
	if posts.Load() != 0 || submissions.Load() != 0 || healthChecks.Load() != 4 {
		t.Fatalf("incompatible operations reached a write endpoint: health=%d posts=%d submissions=%d", healthChecks.Load(), posts.Load(), submissions.Load())
	}
	if _, err := cli.PostMessage(ctx, "task-1", protocol.PostMessageRequest{Body: "Ordinary chat"}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.SubmitVerify(ctx, "task-1", protocol.SubmitVerifyRequest{Summary: "Unassigned submission"}); err != nil {
		t.Fatal(err)
	}
	if posts.Load() != 1 || submissions.Load() != 1 || healthChecks.Load() != 4 {
		t.Fatalf("existing operations should skip feature checks: health=%d posts=%d submissions=%d", healthChecks.Load(), posts.Load(), submissions.Load())
	}
}
func TestReviewRequiresCheckpointSupportBeforeWriting(t *testing.T) {
	sock := shortSocketPath(t)
	startUnixServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != protocol.PathHealth {
			t.Errorf("old daemon received %s %s", r.Method, r.URL.Path)
		}
		writeJSON(w, http.StatusOK, protocol.HealthResponse{Status: "ok", AssignmentWorkflowSupported: true})
	}))
	c := New(Options{SocketPath: sock, DisableAutoStart: true})
	defer c.Close()
	for _, req := range []protocol.PostMessageRequest{
		{Kind: protocol.PostAssignment, AssignmentType: protocol.AssignmentReview, Recipients: []string{"qa"}, Body: "review candidate"},
		{AssignmentSeq: 2, ReviewSeq: 4, Result: protocol.VerifyPass, Body: "reviewed"},
	} {
		if _, err := c.PostMessage(t.Context(), "task-1", req); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("old assignment daemon accepted versioned review: %v", err)
		}
	}
}

func TestForegroundModelRequiresSupportBeforeSpawn(t *testing.T) {
	sock := shortSocketPath(t)
	startUnixServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != protocol.PathHealth {
			t.Errorf("old daemon received unexpected request: %s %s", r.Method, r.URL.Path)
		}
		writeJSON(w, http.StatusOK, protocol.HealthResponse{Status: "ok"})
	}))
	cli := New(Options{SocketPath: sock, DisableAutoStart: true})
	defer cli.Close()
	_, err := cli.SpawnWorker(context.Background(), "task", protocol.SpawnWorkerRequest{ProfileID: "self", ForegroundModel: "chosen-model"})
	var reason *protocol.Error
	if !errors.As(err, &reason) || reason.Code != protocol.ErrConflict {
		t.Fatalf("expected an upgrade conflict before spawning the worker, got %v", err)
	}
}

func TestOldDaemonCannotSilentlyForkOrLaunchASecondLead(t *testing.T) {
	sock := shortSocketPath(t)
	startUnixServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != protocol.PathHealth {
			t.Errorf("old daemon received %s %s", r.Method, r.URL.Path)
		}
		writeJSON(w, http.StatusOK, protocol.HealthResponse{Status: "ok"})
	}))
	c := New(Options{SocketPath: sock, DisableAutoStart: true})
	defer c.Close()
	owner := ""
	_, err := c.CreateTask(context.Background(), protocol.CreateTaskRequest{ReuseTaskID: "closed"})
	if !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatal(err)
	}
	_, err = c.CreatePTYSession(context.Background(), protocol.CreatePTYRequest{TaskID: "busy", ExpectedLeadOwner: &owner})
	if !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatal(err)
	}
}

func TestCodexOnlyDaemonDoesNotStartAntigravityWithDefaultModel(t *testing.T) {
	sock := shortSocketPath(t)
	startUnixServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case protocol.PathHealth:
			writeJSON(w, http.StatusOK, protocol.HealthResponse{Status: "ok", ForegroundModelSupported: true})
		case "/v1/tasks/agy-task":
			writeJSON(w, http.StatusOK, protocol.TaskSnapshot{Task: protocol.Task{LeadAgent: protocol.AgentAntigravity}})
		default:
			t.Errorf("unexpected request to Codex-only daemon: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	cli := New(Options{SocketPath: sock, DisableAutoStart: true})
	defer cli.Close()
	_, err := cli.SpawnWorker(context.Background(), "agy-task", protocol.SpawnWorkerRequest{ProfileID: "self", ForegroundModel: "current-agy-model"})
	if !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected upgrade conflict, got %v", err)
	}
}

func TestClientRESTAllEndpointsAndAuthHeaders(t *testing.T) {
	sock := shortSocketPath(t)
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	var (
		mu       sync.Mutex
		recorded []string
	)
	record := func(r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		recorded = append(recorded, r.Method+" "+r.URL.RequestURI())
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		if got := r.Header.Get(HeaderWorkerToken); got != "tok-secret" {
			t.Errorf("missing worker token header on %s %s: %q", r.Method, r.URL.Path, got)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok-secret" {
			t.Errorf("missing bearer auth header on %s %s: %q", r.Method, r.URL.Path, got)
		}
		if got := r.Header.Get(HeaderWorkerID); got != "w-1" {
			t.Errorf("missing worker id header on %s %s: %q", r.Method, r.URL.Path, got)
		}

		switch {
		case r.Method == http.MethodGet && r.URL.Path == protocol.PathHealth:
			writeJSON(w, http.StatusOK, protocol.HealthResponse{
				Status:     "ok",
				Version:    "0.1.0",
				PID:        4242,
				StartedAt:  now,
				SocketPath: sock,
			})
		case r.Method == http.MethodPost && r.URL.Path == protocol.PathProfiles:
			var req protocol.ListProfilesRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, protocol.ListProfilesResponse{
				Profiles:   []protocol.ProfileView{{ID: "self", Agent: protocol.AgentAntigravity, Available: true}},
				Candidates: []protocol.DetectedCLI{{Agent: protocol.AgentCodex, Binary: "codex", Installed: true}},
			})
		case r.Method == http.MethodPost && r.URL.Path == protocol.PathProfilesSet:
			var req protocol.SetProfileRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, protocol.ProfileView{ID: req.ID, Agent: req.Agent, Model: req.Model, Thinking: req.Thinking, BestFor: req.BestFor, Available: true})
		case r.Method == http.MethodPost && r.URL.Path == protocol.PathProfilesAllow:
			var req protocol.AllowProfilesRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, protocol.ListProfilesResponse{
				Profiles: []protocol.ProfileView{{ID: req.AllowProfiles[0], Agent: protocol.AgentAntigravity, Available: true}},
			})
		case r.Method == http.MethodPost && r.URL.Path == protocol.PathProfilesValidate:
			writeJSON(w, http.StatusOK, protocol.ValidateProfilesResponse{
				Valid:    true,
				Profiles: []protocol.ProfileView{{ID: "self", Agent: protocol.AgentAntigravity, Available: true}},
				Issues:   []protocol.ProfileIssue{{ProfileID: "codex", Severity: "warning", Code: "unsupported_thinking", Message: "ignored"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == protocol.PathTasks:
			writeJSON(w, http.StatusOK, protocol.ListTasksResponse{
				Tasks: []protocol.Task{{ID: "t-1", Title: "Fix CSV", Status: protocol.TaskActive}},
			})
		case r.Method == http.MethodPost && r.URL.Path == protocol.PathTasks:
			var req protocol.CreateTaskRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusCreated, protocol.CreateTaskResponse{
				Task: protocol.Task{
					ID:               "t-1",
					Title:            req.Title,
					Goal:             req.Goal,
					LeadAgent:        req.LeadAgent,
					LeadApprovalMode: req.LeadApprovalMode,
					AllowLeadMerge:   req.AllowLeadMerge,
					Status:           protocol.TaskActive,
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-1":
			writeJSON(w, http.StatusOK, protocol.TaskSnapshot{
				Task:           protocol.Task{ID: "t-1", Title: "Fix CSV", Status: protocol.TaskActive},
				LatestBoardSeq: 5,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/complete":
			writeJSON(w, http.StatusOK, protocol.Task{ID: "t-1", Status: protocol.TaskCompleted})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/cancel":
			writeJSON(w, http.StatusOK, protocol.Task{ID: "t-1", Status: protocol.TaskCancelled})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/workers":
			var req protocol.SpawnWorkerRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusCreated, protocol.SpawnWorkerResponse{
				Worker:    protocol.Worker{ID: "w-1", TaskID: "t-1", Name: req.Name, Role: req.Role, ProfileID: req.ProfileID, Status: protocol.WorkerRunning},
				BriefPost: &protocol.BoardPost{ID: "p-1", TaskID: "t-1", Seq: 1, Kind: protocol.PostBrief, Body: req.Brief},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/workers/w-1/stop":
			writeJSON(w, http.StatusOK, protocol.WorkerActionResponse{Worker: protocol.Worker{ID: "w-1", Status: protocol.WorkerStopped}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/workers/w-1/retry":
			writeJSON(w, http.StatusOK, protocol.WorkerActionResponse{Worker: protocol.Worker{ID: "w-1", Status: protocol.WorkerRunning}, Resumed: true})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/workers/w-1/switch-profile":
			var req protocol.SwitchProfileRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, protocol.WorkerActionResponse{
				Worker:  protocol.Worker{ID: "w-1", ProfileID: req.ProfileID, Status: protocol.WorkerRunning},
				Resumed: true,
				Handoff: "context_injection",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-1/board":
			writeJSON(w, http.StatusOK, protocol.ListBoardResponse{
				TaskID:    "t-1",
				Posts:     []protocol.BoardPost{{ID: "p-1", Seq: 2, Body: "hello"}},
				LatestSeq: 2,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/board":
			var req protocol.PostMessageRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusCreated, protocol.PostMessageResponse{
				Post: protocol.BoardPost{ID: "p-2", TaskID: "t-1", Seq: 3, AuthorID: req.AuthorID, Kind: req.Kind, Body: req.Body},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-1/inbox":
			writeJSON(w, http.StatusOK, protocol.InboxResponse{
				TaskID:   "t-1",
				MemberID: r.URL.Query().Get("member_id"),
				Cursor:   protocol.MemberCursor{TaskID: "t-1", MemberID: "lead", LastReadSeq: 3},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/reply":
			var req protocol.ReplyRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, protocol.PostMessageResponse{
				Post: protocol.BoardPost{ID: "p-3", Seq: 4, Kind: protocol.PostReply, Body: req.Body},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/submit-verify":
			var req protocol.SubmitVerifyRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, protocol.SubmitVerifyResponse{
				Worker: protocol.Worker{ID: req.WorkerID, HeadSHA: "abc123"},
				RefSHA: "abc123",
				Post:   protocol.BoardPost{ID: "p-4", Seq: 5, Kind: protocol.PostSubmitVerify, RefSHA: "abc123"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/report-verify":
			var req protocol.ReportVerifyRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, protocol.ReportVerifyResponse{
				Post:       protocol.BoardPost{ID: "p-5", Seq: 6, Kind: protocol.PostVerifyFail},
				Escalated:  true,
				ReworkNum:  3,
				TaskStatus: protocol.TaskWaitingConfirmation,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/ask-lead":
			var req protocol.AskLeadRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, protocol.PostMessageResponse{
				Post: protocol.BoardPost{ID: "p-6", Seq: 7, Kind: protocol.PostClarification, Body: req.Question},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/wait":
			writeJSON(w, http.StatusOK, protocol.WaitResponse{
				Event: protocol.WaitEvent{
					Type:      protocol.EventReadyForLead,
					TaskID:    "t-1",
					Seq:       7,
					Timestamp: now,
					Summary:   "verified",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-1/permissions":
			writeJSON(w, http.StatusOK, protocol.ListPermissionsResponse{
				TaskID: "t-1",
				Mode:   protocol.ApprovalLeadDelegated,
				Permissions: []protocol.PermissionRequest{
					{ID: "perm-1", TaskID: "t-1", WorkerID: "w-1", Decision: protocol.DecisionPending},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/permissions/perm-1/approve":
			var req protocol.ApprovePermissionRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, protocol.ApprovePermissionResponse{
				Permission: protocol.PermissionRequest{ID: "perm-1", Decision: req.Decision, DecidedBy: req.DecidedBy},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/approval-mode":
			var req protocol.SetApprovalModeRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, protocol.SetApprovalModeResponse{
				Task: protocol.Task{ID: "t-1", LeadApprovalMode: req.Mode},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/merge-authorization":
			var req struct {
				AllowLeadMerge bool `json:"allow_lead_merge"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, protocol.Task{ID: "t-1", AllowLeadMerge: req.AllowLeadMerge})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/merge":
			writeJSON(w, http.StatusOK, protocol.MergeResponse{
				Merged:     true,
				TaskStatus: protocol.TaskActive,
				BranchName: "swarm/t-1/fixer",
				MergedSHA:  "def456",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-1/diff":
			writeJSON(w, http.StatusOK, protocol.DiffResponse{
				TaskID: "t-1",
				Diffs:  []protocol.BranchDiff{{WorkerName: "fixer", HeadSHA: "abc123", Patch: "+fixed"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == protocol.PathPTYSessions:
			writeJSON(w, http.StatusOK, protocol.ListPTYResponse{
				Sessions: []protocol.PTYSession{{ID: "pty-1", TaskID: "t-1", Status: protocol.PTYRunning}},
			})
		case r.Method == http.MethodPost && r.URL.Path == protocol.PathPTYSessions:
			var req protocol.CreatePTYRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusCreated, protocol.CreatePTYResponse{
				Session: protocol.PTYSession{ID: "pty-1", TaskID: req.TaskID, Command: req.Command, Status: protocol.PTYRunning},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/pty/sessions/pty-1":
			writeJSON(w, http.StatusOK, protocol.PTYSession{ID: "pty-1", Status: protocol.PTYRunning})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/pty/sessions/pty-1/resize":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/pty/sessions/pty-1/clear":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/pty/sessions/pty-1":
			w.WriteHeader(http.StatusNoContent)
		default:
			writeJSON(w, http.StatusNotFound, protocol.ErrorEnvelope{
				Error: protocol.NewError(protocol.ErrNotFound, "unhandled route "+r.Method+" "+r.URL.Path),
			})
		}
	})

	startUnixServer(t, sock, mux)

	cli := New(Options{
		SocketPath:       sock,
		DisableAutoStart: true,
		WorkerToken:      "tok-secret",
		WorkerID:         "w-1",
	})
	defer cli.Close()
	ctx := context.Background()

	h, err := cli.Health(ctx)
	if err != nil || h.PID != 4242 {
		t.Fatalf("Health: %+v, err=%v", h, err)
	}
	profs, err := cli.ListProfiles(ctx, protocol.ListProfilesRequest{WorkspacePath: "/repo", IncludeDetect: true})
	if err != nil || len(profs.Profiles) != 1 || len(profs.Candidates) != 1 {
		t.Fatalf("ListProfiles: %+v, err=%v", profs, err)
	}
	pv, err := cli.SetProfile(ctx, protocol.SetProfileRequest{ID: "codex-v", Agent: protocol.AgentCodex, BestFor: "verify"})
	if err != nil || pv.ID != "codex-v" || pv.Model != "" || pv.Thinking != "" {
		t.Fatalf("SetProfile: %+v, err=%v", pv, err)
	}
	allowed, err := cli.AllowProfiles(ctx, protocol.AllowProfilesRequest{WorkspacePath: "/repo", AllowProfiles: []string{"self"}})
	if err != nil || len(allowed.Profiles) != 1 {
		t.Fatalf("AllowProfiles: %+v, err=%v", allowed, err)
	}
	val, err := cli.ValidateProfiles(ctx, protocol.ValidateProfilesRequest{WorkspacePath: "/repo"})
	if err != nil || !val.Valid || len(val.Issues) != 1 {
		t.Fatalf("ValidateProfiles: %+v, err=%v", val, err)
	}
	created, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath:    "/repo",
		Title:            "Fix CSV",
		Goal:             "Fix export",
		LeadAgent:        protocol.AgentAntigravity,
		LeadApprovalMode: protocol.ApprovalLeadDelegated,
		AllowLeadMerge:   true,
	})
	if err != nil || created.Task.ID != "t-1" || !created.Task.AllowLeadMerge {
		t.Fatalf("CreateTask: %+v, err=%v", created, err)
	}
	tasks, err := cli.ListTasks(ctx, ListTasksFilter{WorkspaceID: "ws-1", Status: protocol.TaskActive})
	if err != nil || len(tasks.Tasks) != 1 {
		t.Fatalf("ListTasks: %+v, err=%v", tasks, err)
	}
	snap, err := cli.GetTask(ctx, "t-1")
	if err != nil || snap.LatestBoardSeq != 5 {
		t.Fatalf("GetTask: %+v, err=%v", snap, err)
	}
	spawned, err := cli.SpawnWorker(ctx, "t-1", protocol.SpawnWorkerRequest{Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "fix it"})
	if err != nil || spawned.Worker.ID != "w-1" || spawned.BriefPost == nil {
		t.Fatalf("SpawnWorker: %+v, err=%v", spawned, err)
	}
	if _, err := cli.StopWorker(ctx, "t-1", "w-1", protocol.StopWorkerRequest{Reason: "pause"}); err != nil {
		t.Fatalf("StopWorker: %v", err)
	}
	if _, err := cli.RetryWorker(ctx, "t-1", "w-1", protocol.RetryWorkerRequest{Prompt: "continue"}); err != nil {
		t.Fatalf("RetryWorker: %v", err)
	}
	sw, err := cli.SwitchProfile(ctx, "t-1", "w-1", protocol.SwitchProfileRequest{ProfileID: "codex-v", Reason: "quota"})
	if err != nil || sw.Worker.ProfileID != "codex-v" || sw.Handoff != "context_injection" {
		t.Fatalf("SwitchProfile: %+v, err=%v", sw, err)
	}
	board, err := cli.ListBoard(ctx, "t-1", ListBoardOptions{SinceSeq: 1, Limit: 20, MemberID: "w-1"})
	if err != nil || board.LatestSeq != 2 {
		t.Fatalf("ListBoard: %+v, err=%v", board, err)
	}
	posted, err := cli.PostMessage(ctx, "t-1", protocol.PostMessageRequest{AuthorID: "lead", Kind: protocol.PostProgress, Body: "update"})
	if err != nil || posted.Post.Seq != 3 {
		t.Fatalf("PostMessage: %+v, err=%v", posted, err)
	}
	inbox, err := cli.Inbox(ctx, "t-1", "lead")
	if err != nil || inbox.MemberID != "lead" {
		t.Fatalf("Inbox: %+v, err=%v", inbox, err)
	}
	if _, err := cli.Reply(ctx, "t-1", protocol.ReplyRequest{AuthorID: "lead", WorkerID: "w-1", Body: "use RFC 4180"}); err != nil {
		t.Fatalf("Reply: %v", err)
	}
	sub, err := cli.SubmitVerify(ctx, "t-1", protocol.SubmitVerifyRequest{WorkerID: "w-1", Summary: "ready"})
	if err != nil || sub.RefSHA != "abc123" {
		t.Fatalf("SubmitVerify: %+v, err=%v", sub, err)
	}
	rep, err := cli.ReportVerify(ctx, "t-1", protocol.ReportVerifyRequest{VerifierID: "w-2", TargetID: "w-1", RefSHA: "abc123", Result: protocol.VerifyFail, Summary: "failed"})
	if err != nil || !rep.Escalated || rep.ReworkNum != 3 {
		t.Fatalf("ReportVerify: %+v, err=%v", rep, err)
	}
	if _, err := cli.AskLead(ctx, "t-1", protocol.AskLeadRequest{WorkerID: "w-1", Question: "quote all fields?"}); err != nil {
		t.Fatalf("AskLead: %v", err)
	}
	waitResp, err := cli.Wait(ctx, "t-1", protocol.WaitRequest{SinceSeq: 1, TimeoutSeconds: 5})
	if err != nil || waitResp.Event.Type != protocol.EventReadyForLead {
		t.Fatalf("Wait: %+v, err=%v", waitResp, err)
	}
	perms, err := cli.ListPermissions(ctx, "t-1", true)
	if err != nil || len(perms.Permissions) != 1 {
		t.Fatalf("ListPermissions: %+v, err=%v", perms, err)
	}
	appr, err := cli.ApprovePermission(ctx, "t-1", "perm-1", protocol.ApprovePermissionRequest{Decision: protocol.DecisionAllow, DecidedBy: protocol.DecidedByLeadDelegated})
	if err != nil || appr.Permission.DecidedBy != protocol.DecidedByLeadDelegated {
		t.Fatalf("ApprovePermission: %+v, err=%v", appr, err)
	}
	modeResp, err := cli.SetApprovalMode(ctx, "t-1", protocol.SetApprovalModeRequest{Mode: protocol.ApprovalAlwaysAllow, UpdatedBy: protocol.MemberUser})
	if err != nil || modeResp.Task.LeadApprovalMode != protocol.ApprovalAlwaysAllow {
		t.Fatalf("SetApprovalMode: %+v, err=%v", modeResp, err)
	}
	authTask, err := cli.SetLeadMergeAuthorization(ctx, "t-1", true)
	if err != nil || !authTask.AllowLeadMerge {
		t.Fatalf("SetLeadMergeAuthorization: %+v, err=%v", authTask, err)
	}
	mergeResp, err := cli.Merge(ctx, "t-1", protocol.MergeRequest{WorkerName: "fixer", Actor: "lead"})
	if err != nil || !mergeResp.Merged || mergeResp.MergedSHA != "def456" {
		t.Fatalf("Merge: %+v, err=%v", mergeResp, err)
	}
	diffResp, err := cli.Diff(ctx, "t-1", DiffOptions{WorkerName: "fixer"})
	if err != nil || len(diffResp.Diffs) != 1 {
		t.Fatalf("Diff: %+v, err=%v", diffResp, err)
	}
	if _, err := cli.CompleteTask(ctx, "t-1", protocol.CompleteTaskRequest{Summary: "done"}); err != nil {
		t.Fatalf("CompleteTask: %v", err)
	}
	if _, err := cli.CancelTask(ctx, "t-1", protocol.CancelTaskRequest{Reason: "test"}); err != nil {
		t.Fatalf("CancelTask: %v", err)
	}
	ptyCreated, err := cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{WorkspacePath: "/repo", TaskID: "t-1", Command: "agy"})
	if err != nil || ptyCreated.Session.ID != "pty-1" {
		t.Fatalf("CreatePTYSession: %+v, err=%v", ptyCreated, err)
	}
	ptyList, err := cli.ListPTYSessions(ctx, ListPTYFilter{TaskID: "t-1"})
	if err != nil || len(ptyList.Sessions) != 1 {
		t.Fatalf("ListPTYSessions: %+v, err=%v", ptyList, err)
	}
	if _, err := cli.GetPTYSession(ctx, "pty-1"); err != nil {
		t.Fatalf("GetPTYSession: %v", err)
	}
	if err := cli.ResizePTYSession(ctx, "pty-1", protocol.ResizePTYRequest{Cols: 120, Rows: 40}); err != nil {
		t.Fatalf("ResizePTYSession: %v", err)
	}
	if err := cli.ClearPTYSession(ctx, "pty-1"); err != nil {
		t.Fatalf("ClearPTYSession: %v", err)
	}
	if err := cli.DeletePTYSession(ctx, "pty-1"); err != nil {
		t.Fatalf("DeletePTYSession: %v", err)
	}
}

func TestClientStructuredErrorDecoding(t *testing.T) {
	sock := shortSocketPath(t)
	startUnixServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusConflict, protocol.ErrorEnvelope{
			Error: protocol.NewError(protocol.ErrMergeConflict, "conflict in exporter.go").
				WithDetails(map[string]any{"files": []string{"exporter.go"}}).
				WithRetryable(false),
		})
	}))

	cli := New(Options{SocketPath: sock, DisableAutoStart: true})
	defer cli.Close()

	_, err := cli.Merge(context.Background(), "t-1", protocol.MergeRequest{WorkerName: "fixer"})
	if err == nil {
		t.Fatal("expected structured merge conflict error")
	}
	if !protocol.IsCode(err, protocol.ErrMergeConflict) {
		t.Fatalf("expected ErrMergeConflict, got %v", err)
	}
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Details["files"] == nil {
		t.Fatalf("expected error details preserved, got %+v", pe)
	}
}

func TestClientLazyStartAndSingleflight(t *testing.T) {
	sock := shortSocketPath(t)
	var starts atomic.Int32

	cli := New(Options{
		SocketPath:   sock,
		StartTimeout: 2 * time.Second,
		StartDaemon: func(ctx context.Context, socketPath string) error {
			starts.Add(1)
			// Simulate async daemon startup delay before listening on the socket.
			go func() {
				time.Sleep(40 * time.Millisecond)
				startUnixServer(t, socketPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case protocol.PathHealth:
						writeJSON(w, http.StatusOK, protocol.HealthResponse{Status: "ok", PID: 99})
					case protocol.PathTasks:
						writeJSON(w, http.StatusOK, protocol.ListTasksResponse{Tasks: []protocol.Task{{ID: "t-lazy"}}})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
			}()
			return nil
		},
	})
	defer cli.Close()

	// Concurrent requests before daemon is running should trigger exactly one start.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := cli.ListTasks(context.Background(), ListTasksFilter{})
			if err != nil {
				errs <- err
				return
			}
			if len(resp.Tasks) != 1 || resp.Tasks[0].ID != "t-lazy" {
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
		t.Fatalf("expected StartDaemon called exactly once, got %d", got)
	}
}

func TestClientLazyStartDisabledAndTimeout(t *testing.T) {
	sock := shortSocketPath(t)
	noAuto := New(Options{SocketPath: sock, DisableAutoStart: true})
	defer noAuto.Close()
	_, err := noAuto.ListTasks(context.Background(), ListTasksFilter{})
	if !protocol.IsCode(err, protocol.ErrDaemonUnavailable) {
		t.Fatalf("expected ErrDaemonUnavailable when auto-start disabled, got %v", err)
	}

	timeoutCli := New(Options{
		SocketPath:   sock,
		StartTimeout: 120 * time.Millisecond,
		StartDaemon: func(ctx context.Context, socketPath string) error {
			return nil // never listens -> must time out cleanly
		},
	})
	defer timeoutCli.Close()
	_, err = timeoutCli.ListTasks(context.Background(), ListTasksFilter{})
	if !protocol.IsCode(err, protocol.ErrDaemonUnavailable) {
		t.Fatalf("expected ErrDaemonUnavailable on startup timeout, got %v", err)
	}
}

func TestClientSubscribeEventsSSE(t *testing.T) {
	sock := shortSocketPath(t)
	largeText := strings.Repeat("A", 140*1024) // > 64KB bufio.Scanner limit

	startUnixServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != protocol.PathEvents {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("task_id") != "t-1" || r.Header.Get("Last-Event-ID") != "ev-0" {
			t.Errorf("unexpected SSE query/header: q=%v lastID=%q", r.URL.Query(), r.Header.Get("Last-Event-ID"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)

		// Comment line + standard event + large event + multi-line data event.
		fmt.Fprint(w, ": keepalive comment\n\n")
		ev1, _ := json.Marshal(protocol.StreamEvent{
			Type:    protocol.StreamTaskUpdated,
			TaskID:  "t-1",
			Payload: json.RawMessage(`{"status":"active"}`),
		})
		fmt.Fprintf(w, "id: ev-1\nevent: task_updated\ndata: %s\n\n", ev1)

		bigPayload, _ := json.Marshal(map[string]string{"diff": largeText})
		ev2, _ := json.Marshal(protocol.StreamEvent{
			ID:      "ev-2",
			Type:    protocol.StreamWorkerActivity,
			TaskID:  "t-1",
			Payload: bigPayload,
		})
		fmt.Fprintf(w, "data: %s\n\n", ev2)
		flusher.Flush()
		<-r.Context().Done()
	}))

	cli := New(Options{SocketPath: sock, DisableAutoStart: true})
	defer cli.Close()

	stream, err := cli.SubscribeEvents(context.Background(), SubscribeOptions{
		TaskID:      "t-1",
		LastEventID: "ev-0",
	})
	if err != nil {
		t.Fatalf("SubscribeEvents: %v", err)
	}

	ev1 := <-stream.Events()
	if ev1.ID != "ev-1" || ev1.Type != protocol.StreamTaskUpdated || ev1.TaskID != "t-1" {
		t.Fatalf("unexpected ev1: %+v", ev1)
	}
	ev2 := <-stream.Events()
	if ev2.ID != "ev-2" || ev2.Type != protocol.StreamWorkerActivity || len(ev2.Payload) < len(largeText) {
		t.Fatalf("unexpected ev2 len=%d", len(ev2.Payload))
	}

	if err := stream.Close(); err != nil {
		t.Fatalf("stream.Close: %v", err)
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("expected nil Err() after clean Close(), got %v", err)
	}
}

func TestClientPTYFrameStream(t *testing.T) {
	sock := shortSocketPath(t)
	largeSnapshot := bytes.Repeat([]byte("X"), 130*1024)

	startUnixServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/pty/sessions/missing/attach" {
			writeJSON(w, http.StatusNotFound, protocol.ErrorEnvelope{
				Error: protocol.NewError(protocol.ErrNotFound, "session not found"),
			})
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

		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("ResponseWriter does not implement http.Hijacker")
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()

		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: swarx-pty\r\n\r\n")
		_ = rw.Flush()

		enc := json.NewEncoder(conn)
		dec := json.NewDecoder(bufio.NewReader(rw))

		// Send large snapshot frame immediately after upgrade.
		_ = enc.Encode(protocol.PTYFrame{Type: protocol.PTYFrameSnapshot, SessionID: "pty-1", Data: largeSnapshot})

		// Echo input/resize/clear frames back until closed.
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
	}))

	cli := New(Options{SocketPath: sock, DisableAutoStart: true})
	defer cli.Close()

	// Verify HTTP error before upgrade is decoded as *protocol.Error.
	if _, err := cli.AttachPTY(context.Background(), "missing", PTYAttachOptions{Mode: PTYAttachRaw}); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing PTY session, got %v", err)
	}

	ptyConn, err := cli.AttachPTY(context.Background(), "pty-1", PTYAttachOptions{Mode: PTYAttachRaw, Cols: 100, Rows: 30})
	if err != nil {
		t.Fatalf("AttachPTY: %v", err)
	}
	defer ptyConn.Close()

	snap, err := ptyConn.ReadFrame()
	if err != nil || snap.Type != protocol.PTYFrameSnapshot || !bytes.Equal(snap.Data, largeSnapshot) {
		t.Fatalf("snapshot mismatch: err=%v type=%s len=%d", err, snap.Type, len(snap.Data))
	}

	if err := ptyConn.WriteInput([]byte("ls\n")); err != nil {
		t.Fatalf("WriteInput: %v", err)
	}
	out, err := ptyConn.ReadFrame()
	if err != nil || out.Type != protocol.PTYFrameOutput || string(out.Data) != "echo:ls\n" {
		t.Fatalf("unexpected output frame: %+v err=%v", out, err)
	}

	if err := ptyConn.ResizePixels(120, 40, 9, 18); err != nil {
		t.Fatalf("ResizePixels: %v", err)
	}
	rsz, err := ptyConn.ReadFrame()
	if err != nil || rsz.Type != protocol.PTYFrameResize || rsz.Cols != 120 || rsz.Rows != 40 || rsz.CellW != 9 || rsz.CellH != 18 {
		t.Fatalf("unexpected resize frame: %+v err=%v", rsz, err)
	}

	if err := ptyConn.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	exited, err := ptyConn.ReadFrame()
	if err != nil || exited.Type != protocol.PTYFrameExited || exited.ExitCode == nil || *exited.ExitCode != 0 {
		t.Fatalf("unexpected exited frame: %+v err=%v", exited, err)
	}
}

func TestClientListBoardSeqsAndSyncPTYTheme(t *testing.T) {
	sock := shortSocketPath(t)
	var gotSeqsQuery string
	var gotThemeRequests atomic.Int32
	var gotThemeBody map[string]any

	startUnixServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-1/board":
			gotSeqsQuery = r.URL.Query().Get("seqs")
			writeJSON(w, http.StatusOK, protocol.ListBoardResponse{
				TaskID: "t-1",
				Posts:  []protocol.BoardPost{{Seq: 1}, {Seq: 4}, {Seq: 7}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/pty/sessions/pty-1/theme":
			gotThemeRequests.Add(1)
			_ = json.NewDecoder(r.Body).Decode(&gotThemeBody)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/pty/sessions/pty-missing/theme":
			gotThemeRequests.Add(1)
			writeJSON(w, http.StatusNotFound, protocol.ErrorEnvelope{
				Error: protocol.NewError(protocol.ErrNotFound, "session not found"),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	cli := New(Options{SocketPath: sock, DisableAutoStart: true})
	defer cli.Close()
	ctx := context.Background()

	resp, err := cli.ListBoard(ctx, "t-1", ListBoardOptions{Seqs: []int64{1, 4, 7}})
	if err != nil || len(resp.Posts) != 3 {
		t.Fatalf("ListBoard(Seqs): %+v, err=%v", resp, err)
	}
	if gotSeqsQuery != "1,4,7" {
		t.Fatalf("expected seqs=1,4,7 query param, got %q", gotSeqsQuery)
	}

	type themePayload struct {
		Name string `json:"name"`
	}
	var typedNil *themePayload
	if err := cli.SyncPTYTheme(ctx, "pty-1", nil); err != nil {
		t.Fatalf("SyncPTYTheme(nil) returned err: %v", err)
	}
	if err := cli.SyncPTYTheme(ctx, "pty-1", typedNil); err != nil {
		t.Fatalf("SyncPTYTheme(typedNil) returned err: %v", err)
	}
	if gotThemeRequests.Load() != 0 {
		t.Fatalf("expected nil/typed-nil SyncPTYTheme to skip HTTP request, got %d", gotThemeRequests.Load())
	}

	if err := cli.SyncPTYTheme(ctx, "pty-1", &themePayload{Name: "dark"}); err != nil {
		t.Fatalf("SyncPTYTheme(valid) returned err: %v", err)
	}
	if gotThemeBody["name"] != "dark" {
		t.Fatalf("unexpected theme payload sent: %+v", gotThemeBody)
	}

	if err := cli.SyncPTYTheme(ctx, "pty-missing", &themePayload{Name: "dark"}); err != nil {
		t.Fatalf("expected SyncPTYTheme to ignore ErrNotFound, got %v", err)
	}
}
