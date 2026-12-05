package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/a1yamino/swarx/internal/acp"
	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/profile"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/swarm"
	"github.com/a1yamino/swarx/internal/testutil"
	"github.com/a1yamino/swarx/tests/fakeacp"
)

func TestDaemonLockPIDStaleSocketAndGracefulShutdown(t *testing.T) {
	dir := testSocketDir(t)
	sockPath := filepath.Join(dir, "d.sock")
	pidPath, lockPath := sockPath+".pid", sockPath+".lock"
	testutil.NoError(t, os.WriteFile(sockPath, []byte("stale"), 0o600))

	cfg := Config{SocketPath: sockPath, StateDir: dir, MonitorInterval: -1}
	srv1, err := NewServer(cfg)
	testutil.NoError(t, err)
	testutil.NoError(t, srv1.Start(t.Context()))
	if _, err := os.Stat(pidPath); err != nil {
		t.Fatalf("expected PID file at %s: %v", pidPath, err)
	}

	srv2, err := NewServer(cfg)
	testutil.NoError(t, err)
	if err := srv2.Start(t.Context()); !protocol.IsCode(err, protocol.ErrConflict) {
		_ = srv2.Shutdown(context.Background())
		_ = srv1.Shutdown(context.Background())
		t.Fatalf("expected ErrConflict on active socket, got %v", err)
	}
	_ = srv2.Shutdown(context.Background())

	testutil.NoError(t, srv1.Shutdown(context.Background()))
	for _, p := range []string{sockPath, pidPath, lockPath} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s removed on shutdown, stat err=%v", p, err)
		}
	}
}

func TestDaemonRunLifecycleAndContextCancel(t *testing.T) {
	dir := testSocketDir(t)
	sockPath := filepath.Join(dir, "run.sock")
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(runCtx, Config{SocketPath: sockPath, StateDir: dir, MonitorInterval: -1}) }()

	cli := client.New(client.Options{SocketPath: sockPath, DisableAutoStart: true})
	defer cli.Close()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if h, err := cli.Health(t.Context()); err == nil && h.Status == "ok" {
			if !h.WorkerMCPOverridesGlobal {
				cancel()
				t.Fatal("expected daemon health to advertise worker MCP overrides")
			}
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("daemon.Run did not become healthy within 3s")
		}
	}
	cancel()
	select {
	case err := <-done:
		testutil.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("daemon.Run did not shut down within 3s")
	}
	if _, err := os.Stat(sockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected socket %s cleaned up, got %v", sockPath, err)
	}
}

func TestDaemonHTTPSSERoutesAndWorkerAuthIsolation(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)

	if health, err := h.lead.Health(ctx); err != nil || health.Status != "ok" || health.PID <= 0 {
		t.Fatalf("Health: %+v (%v)", health, err)
	}
	_, err := h.lead.SetProfile(ctx, protocol.SetProfileRequest{Scope: "global", ID: "codex", Agent: "codex", BestFor: "Verifier"})
	testutil.NoError(t, err)
	if profs, err := h.lead.ListProfiles(ctx, protocol.ListProfilesRequest{WorkspacePath: h.repo, LeadAgent: "agy", IncludeDetect: true}); err != nil || len(profs.Profiles) != 2 || len(profs.Candidates) == 0 {
		t.Fatalf("POST /v1/profiles: %+v (%v)", profs, err)
	}

	task1 := h.createTask(protocol.CreateTaskRequest{Title: "Task 1", Goal: "REST+SSE"})
	task2 := h.createTask(protocol.CreateTaskRequest{Title: "Task 2", Goal: "Isolation"})

	stream, err := h.lead.SubscribeEvents(ctx, client.SubscribeOptions{TaskID: task1.ID})
	testutil.NoError(t, err)
	defer stream.Close()

	postResp, err := h.lead.PostMessage(ctx, task1.ID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{protocol.MemberAll}, Body: "Hello swarm",
	})
	if err != nil || postResp.Post.Seq != 1 {
		t.Fatalf("PostMessage: %+v (%v)", postResp, err)
	}
	select {
	case ev := <-stream.Events():
		if ev.Type != protocol.StreamBoardPosted || ev.TaskID != task1.ID {
			t.Fatalf("unexpected SSE event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE StreamBoardPosted")
	}

	// Worker auth & privilege isolation at daemon HTTP boundary.
	w, goodWorkerCli, _ := h.spawnWorker(task1.ID, protocol.SpawnWorkerRequest{Name: "fixer", Role: protocol.RoleFixer, Brief: "work", Worktree: protocol.WorktreeOff})
	for _, bad := range []client.Options{
		{WorkerID: "wrk_nonexistent"},
		{WorkerID: w.Worker.ID},
		{WorkerID: w.Worker.ID, WorkerToken: "wrong-token"},
	} {
		if _, err := h.client(bad).PostMessage(ctx, task1.ID, protocol.PostMessageRequest{Body: "spoof"}); !protocol.IsCode(err, protocol.ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized for %+v, got %v", bad, err)
		}
	}

	_, err = goodWorkerCli.PostMessage(ctx, task1.ID, protocol.PostMessageRequest{Body: "valid worker update"})
	testutil.NoError(t, err)
	leadBefore, _ := h.srv.store.GetMemberCursor(ctx, task1.ID, protocol.MemberLead)
	_, err = goodWorkerCli.ListBoard(ctx, task1.ID, client.ListBoardOptions{MemberID: protocol.MemberLead})
	testutil.NoError(t, err)
	if leadAfter, _ := h.srv.store.GetMemberCursor(ctx, task1.ID, protocol.MemberLead); leadAfter.LastReadSeq != leadBefore.LastReadSeq {
		t.Fatalf("worker spoofed lead cursor: %d -> %d", leadBefore.LastReadSeq, leadAfter.LastReadSeq)
	}
	if _, err := goodWorkerCli.PostMessage(ctx, task2.ID, protocol.PostMessageRequest{Body: "cross-task"}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("expected ErrForbidden on cross-task post, got %v", err)
	}
	if _, err := goodWorkerCli.CompleteTask(ctx, task1.ID, protocol.CompleteTaskRequest{Summary: "pwn"}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("expected ErrForbidden on CompleteTask, got %v", err)
	}
	if _, err := goodWorkerCli.SetApprovalMode(ctx, task1.ID, protocol.SetApprovalModeRequest{Mode: protocol.ApprovalAlwaysAllow}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("expected ErrForbidden on SetApprovalMode, got %v", err)
	}
	if _, err := goodWorkerCli.RenameTask(ctx, task1.ID, "spoof"); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("expected ErrForbidden on RenameTask, got %v", err)
	}

	// Rename validation + snapshot persistence.
	if renamed, err := h.lead.RenameTask(ctx, task1.ID, "  新任务标题  "); err != nil || renamed.Title != "新任务标题" {
		t.Fatalf("RenameTask: %+v (%v)", renamed, err)
	}
	if _, err := h.lead.RenameTask(ctx, task1.ID, "   "); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument on blank title, got %v", err)
	}
	if _, err := h.lead.RenameTask(ctx, "task_missing", "valid"); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on unknown task, got %v", err)
	}
	if snap, err := h.lead.GetTask(ctx, task1.ID); err != nil || snap.Task.Title != "新任务标题" {
		t.Fatalf("expected persisted renamed title, got %+v (%v)", snap, err)
	}

	// SetApprovalMode actor enforcement.
	for _, actor := range []string{"", protocol.MemberLead} {
		if _, err := h.lead.SetApprovalMode(ctx, task1.ID, protocol.SetApprovalModeRequest{Mode: protocol.ApprovalAlwaysAllow, UpdatedBy: actor}); !protocol.IsCode(err, protocol.ErrForbidden) {
			t.Fatalf("expected ErrForbidden for UpdatedBy=%q, got %v", actor, err)
		}
	}
	if modeResp, err := h.lead.SetApprovalMode(ctx, task1.ID, protocol.SetApprovalModeRequest{Mode: protocol.ApprovalLeadDelegated, UpdatedBy: protocol.MemberUser}); err != nil || modeResp.Task.LeadApprovalMode != protocol.ApprovalLeadDelegated {
		t.Fatalf("SetApprovalMode by user: %+v (%v)", modeResp, err)
	}

	// GET /board?seqs= positive, cursor-neutral, and invalid query handling + 404/405 checks.
	leadBefore, _ = h.srv.store.GetMemberCursor(ctx, task1.ID, protocol.MemberLead)
	seqsResp, err := h.lead.ListBoard(ctx, task1.ID, client.ListBoardOptions{Seqs: []int64{3, 1, 3}, MemberID: protocol.MemberLead})
	if err != nil || len(seqsResp.Posts) != 2 || seqsResp.Posts[0].Seq != 1 || seqsResp.Posts[1].Seq != 3 {
		t.Fatalf("ListBoard(Seqs): %+v (%v)", seqsResp, err)
	}
	if leadAfter, _ := h.srv.store.GetMemberCursor(ctx, task1.ID, protocol.MemberLead); leadAfter.LastReadSeq != leadBefore.LastReadSeq {
		t.Fatalf("GET /board?seqs= advanced cursor: %d -> %d", leadBefore.LastReadSeq, leadAfter.LastReadSeq)
	}
	unixHTTP := &http.Client{Transport: &http.Transport{DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(dctx, "unix", h.srv.SocketPath())
	}}}
	for _, q := range []string{"seqs=", "seqs=0", "seqs=-1", "seqs=1,abc", "seqs=1,,2", "seqs=1&since_seq=0", "seqs=1&limit=10"} {
		resp, err := unixHTTP.Get("http://swarxd/v1/tasks/" + task1.ID + "/board?" + q)
		testutil.NoError(t, err)
		var env protocol.ErrorEnvelope
		_ = json.NewDecoder(resp.Body).Decode(&env)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || env.Error == nil || env.Error.Code != protocol.ErrInvalidArgument {
			t.Fatalf("GET board?%s = %d %+v, want 400 ErrInvalidArgument", q, resp.StatusCode, env.Error)
		}
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://swarxd/v1/tasks/"+task1.ID+"/cursor", strings.NewReader(`{}`))
	if resp, err := unixHTTP.Do(req); err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("removed route: resp=%v err=%v", resp, err)
	} else {
		_ = resp.Body.Close()
	}
	if resp, err := unixHTTP.Get("http://swarxd" + protocol.PathProfiles); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET %s = %v (%v), want 405", protocol.PathProfiles, resp, err)
	} else {
		_ = resp.Body.Close()
	}

	if waitResp, err := h.lead.Wait(ctx, task1.ID, protocol.WaitRequest{SinceSeq: 100, TimeoutSeconds: 1}); err != nil || waitResp.Event.Type != protocol.EventHeartbeat {
		t.Fatalf("expected heartbeat from Wait, got %+v (%v)", waitResp, err)
	}
}

func TestTaskSessionBindingAPIAndSSE(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	task := h.createTask(protocol.CreateTaskRequest{Title: "Empty shell", LeadAgent: "shell"})

	stream, err := h.lead.SubscribeEvents(ctx, client.SubscribeOptions{TaskID: task.ID})
	testutil.NoError(t, err)
	defer stream.Close()

	if _, err := h.lead.BindTaskSession(ctx, task.ID, protocol.BindSessionRequest{ExternalSessionID: "s-1"}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for empty provider, got %v", err)
	}
	if _, err := h.client(client.Options{WorkerID: "w_fake", WorkerToken: "tok_fake"}).BindTaskSession(ctx, task.ID, protocol.BindSessionRequest{Provider: "mycli"}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for worker bind, got %v", err)
	}

	resp, err := h.lead.BindTaskSession(ctx, task.ID, protocol.BindSessionRequest{
		Provider: "mycli", ExternalSessionID: "ext-42", PTYSessionID: "pty_abc", Cwd: h.repo, ResumeArgv: []string{"mycli", "resume", "ext-42"},
	})
	if err != nil || resp.Binding.Provider != "mycli" || resp.Binding.ExternalSessionID != "ext-42" || resp.Binding.PTYSessionID != "pty_abc" {
		t.Fatalf("BindTaskSession: %+v (%v)", resp, err)
	}
	if snap, err := h.lead.GetTask(ctx, task.ID); err != nil || snap.SessionBinding == nil || snap.SessionBinding.Provider != "mycli" || len(snap.SessionBinding.ResumeArgv) != 3 {
		t.Fatalf("snapshot binding: %+v (%v)", snap, err)
	}
	waitUpdated := func(label string) {
		t.Helper()
		for deadline := time.After(2 * time.Second); ; {
			select {
			case ev := <-stream.Events():
				if ev.Type == protocol.StreamTaskUpdated && ev.TaskID == task.ID {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for StreamTaskUpdated (%s)", label)
			}
		}
	}
	waitUpdated("bind")
	testutil.NoError(t, h.lead.ClearTaskSessionBinding(ctx, task.ID))
	waitUpdated("clear")
	if snap, err := h.lead.GetTask(ctx, task.ID); err != nil || snap.SessionBinding != nil {
		t.Fatalf("expected SessionBinding cleared, got %+v (%v)", snap, err)
	}
}

func TestDaemonPTYCreateAttachResizeAndDisconnectKeepalive(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)

	createResp, err := h.lead.CreatePTYSession(ctx, protocol.CreatePTYRequest{
		WorkspacePath: h.repo, Command: "/bin/sh", Cwd: h.repo, Cols: 80, Rows: 24,
	})
	testutil.NoError(t, err)
	sessID := createResp.Session.ID

	conn1, err := h.lead.AttachPTY(ctx, sessID, client.PTYAttachOptions{Mode: client.PTYAttachRaw, Cols: 100, Rows: 30})
	testutil.NoError(t, err)
	if meta, err := h.lead.GetPTYSession(ctx, sessID); err != nil || meta.Cols != 100 || meta.Rows != 30 {
		t.Fatalf("expected PTY resized to 100x30 on attach, got %+v (%v)", meta, err)
	}
	testutil.NoError(t, conn1.WriteInput([]byte("echo SWARX_PTY_OK\n")))
	var collected strings.Builder
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		f, err := conn1.ReadFrame()
		testutil.NoError(t, err)
		if f.Type == protocol.PTYFrameOutput || f.Type == protocol.PTYFrameSnapshot {
			collected.Write(f.Data)
			if strings.Contains(collected.String(), "SWARX_PTY_OK") {
				break
			}
		}
	}
	if !strings.Contains(collected.String(), "SWARX_PTY_OK") {
		t.Fatalf("missing PTY output, got %q", collected.String())
	}
	_ = conn1.Close()

	conn2, err := h.lead.AttachPTY(ctx, sessID, client.PTYAttachOptions{Mode: client.PTYAttachRaw})
	testutil.NoError(t, err)
	defer conn2.Close()
	var sawResize, sawSnapshot bool
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline) && (!sawResize || !sawSnapshot); {
		f, err := conn2.ReadFrame()
		testutil.NoError(t, err)
		if f.Type == protocol.PTYFrameResize && f.Cols == 100 && f.Rows == 30 {
			sawResize = true
		}
		if f.Type == protocol.PTYFrameSnapshot && strings.Contains(string(f.Data), "SWARX_PTY_OK") {
			sawSnapshot = true
		}
	}
	if !sawResize || !sawSnapshot {
		t.Fatalf("expected resize(100x30) + snapshot on re-attach (resize=%v snap=%v)", sawResize, sawSnapshot)
	}
	testutil.NoError(t, h.lead.DeletePTYSession(ctx, sessID))
}

func TestDaemonACPWorktreeAndPermissionIntegration(t *testing.T) {
	ctx := t.Context()
	reg := acp.NewRegistry()
	testutil.NoError(t, reg.Register(acp.NewACPDriver(
		acp.NewAntigravityAdapter(acp.AntigravityOptions{}),
		acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
			return fakeacp.NewPipeTransport(fakeacp.NewServer(fakeacp.Config{
				Dialect: fakeacp.DialectAntigravity, Scenario: fakeacp.ScenarioPermissionBlock,
				PermissionToolName: "run_command", PermissionCommand: "git push origin feature-branch",
			})), nil
		}),
	)))
	h := newHarness(t, func(cfg *Config) {
		cfg.Runtime = nil
		cfg.ACPPool = acp.NewClientPool(reg)
		cfg.WorkerMCPConfig = func(string, string, string) []swarm.MCPServerConfig { return nil }
	})
	h.initGit()

	task := h.createTask(protocol.CreateTaskRequest{
		Title: "ACP + Worktree", Goal: "Verify ACP permission and worktree merge",
		LeadApprovalMode: protocol.ApprovalLeadDelegated, AllowLeadMerge: true, WorktreeMode: protocol.WorktreeOn,
	})
	spawnResp, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, Brief: "Test permission", Worktree: protocol.WorktreeOn, ForegroundModel: "gemini-flash",
	})
	if spawnResp.Worker.ForegroundModel != "gemini-flash" || spawnResp.Worker.BranchName == "" || spawnResp.Worker.WorktreePath == "" {
		t.Fatalf("unexpected worker: %+v", spawnResp.Worker)
	}

	waitResp, err := h.lead.Wait(ctx, task.ID, protocol.WaitRequest{TimeoutSeconds: 5})
	if err != nil || waitResp.Event.Type != protocol.EventPermissionRequested || waitResp.Event.Permission == nil {
		t.Fatalf("expected permission_requested, got %+v (%v)", waitResp, err)
	}
	if app, err := h.lead.ApprovePermission(ctx, task.ID, waitResp.Event.Permission.ID, protocol.ApprovePermissionRequest{
		Decision: protocol.DecisionAllow, DecidedBy: protocol.DecidedByLeadDelegated, Reason: "approved",
	}); err != nil || app.Permission.Decision != protocol.DecisionAllow || app.Permission.DecidedBy != protocol.DecidedByLeadDelegated {
		t.Fatalf("ApprovePermission: %+v (%v)", app, err)
	}

	h.writeFile(filepath.Join(spawnResp.Worker.WorktreePath, "fixed.txt"), "fixed!\n")
	sub, err := h.lead.SubmitVerify(ctx, task.ID, protocol.SubmitVerifyRequest{WorkerID: spawnResp.Worker.ID, Summary: "added fixed.txt"})
	if err != nil || sub.RefSHA == "" {
		t.Fatalf("SubmitVerify: %+v (%v)", sub, err)
	}
	rep, err := h.lead.ReportVerify(ctx, task.ID, protocol.ReportVerifyRequest{
		VerifierID: "verifier", TargetID: spawnResp.Worker.ID, RefSHA: sub.RefSHA, Result: protocol.VerifyPass, Summary: "ok",
	})
	if err != nil || rep.TaskStatus == protocol.TaskWaitingMerge {
		t.Fatalf("expected auto-merge to succeed: %+v (%v)", rep, err)
	}
	if data, err := os.ReadFile(filepath.Join(h.repo, "fixed.txt")); err != nil || strings.TrimSpace(string(data)) != "fixed!" {
		t.Fatalf("expected fixed.txt merged into main repo, got %q (%v)", data, err)
	}
}

func TestDaemonSynthesizedCodexSelfUsesForegroundModel(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const foregroundModel, defaultModel, presetModel, taskGoal = "gpt-5.4-codex", "gpt-5-codex", "o4-mini", "Verify the ACP prompt model"
	turns := make(chan *fakeacp.TurnContext, 8)
	sessionStore := fakeacp.NewSessionStore("")
	reg := acp.NewRegistry()
	testutil.NoError(t, reg.Register(acp.NewACPDriver(acp.NewCodexAdapter(acp.CodexOptions{}),
		acp.WithTransportFactory(func(_ context.Context, spec acp.SessionSpec) (acp.Transport, error) {
			return fakeacp.NewPipeTransport(fakeacp.NewServerWithStore(fakeacp.Config{
				Dialect: fakeacp.DialectCodex, IgnoreModelChanges: spec.ForegroundModel == presetModel,
				OnTurn: func(turnCtx context.Context, turn *fakeacp.TurnContext) (sdk.PromptResponse, error) {
					select {
					case turns <- turn:
						return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
					case <-turnCtx.Done():
						return sdk.PromptResponse{}, turnCtx.Err()
					}
				},
			}, sessionStore)), nil
		}),
	)))
	h := newHarness(t, func(cfg *Config) {
		cfg.Runtime = nil
		cfg.ACPPool = acp.NewClientPool(reg)
		cfg.WorkerMCPConfig = func(string, string, string) []swarm.MCPServerConfig { return nil }
	})
	h.initGit()
	task := h.createTask(protocol.CreateTaskRequest{Title: "Pin foreground model", Goal: taskGoal, LeadAgent: protocol.AgentCodex, WorktreeMode: protocol.WorktreeOff})

	setProfile := func(id, model string) {
		t.Helper()
		_, err := h.lead.SetProfile(ctx, protocol.SetProfileRequest{ID: id, Agent: protocol.AgentCodex, Model: model})
		testutil.NoError(t, err)
	}
	spawnSelf := func(name, model string) protocol.Worker {
		t.Helper()
		resp, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: name, ProfileID: "self", ForegroundModel: model})
		return resp.Worker
	}
	wantTurn := func(want string) *fakeacp.TurnContext {
		t.Helper()
		select {
		case turn := <-turns:
			if got := turn.Config["model"]; got != want {
				t.Fatalf("ACP prompt ran on %q, want %q", got, want)
			}
			return turn
		case <-ctx.Done():
			t.Fatalf("waiting for prompt on %q: %v", want, ctx.Err())
			return nil
		}
	}
	switchProf := func(workerID, profileID, wantHandoff string) {
		t.Helper()
		sw, err := h.lead.SwitchProfile(ctx, task.ID, workerID, protocol.SwitchProfileRequest{ProfileID: profileID})
		if err != nil || sw.Handoff != wantHandoff || sw.Worker.ForegroundModel != "" {
			t.Fatalf("switch to %s: %+v (%v)", profileID, sw, err)
		}
	}
	wantFreshDefault := func(prev sdk.SessionId) {
		t.Helper()
		if turn := wantTurn(defaultModel); turn.SessionID == prev || !strings.Contains(turn.PromptText, taskGoal) {
			t.Fatalf("expected fresh session with goal, got %q (%q)", turn.SessionID, turn.PromptText)
		}
	}

	worker := spawnSelf("bound", foregroundModel)
	initialTurn := wantTurn(foregroundModel)
	if resumed, err := h.lead.RetryWorker(ctx, task.ID, worker.ID, protocol.RetryWorkerRequest{}); err != nil || resumed.Handoff != "session_load" || resumed.Worker.ForegroundModel != foregroundModel {
		t.Fatalf("retry: %+v (%v)", resumed, err)
	}
	if retryTurn := wantTurn(foregroundModel); retryTurn.SessionID != initialTurn.SessionID {
		t.Fatalf("retry changed session %q -> %q", initialTurn.SessionID, retryTurn.SessionID)
	}

	setProfile("different", presetModel)
	switchProf(worker.ID, "different", "session_load")
	presetTurn := wantTurn(presetModel)
	if presetTurn.SessionID != initialTurn.SessionID {
		t.Fatalf("explicit switch changed session %q -> %q", initialTurn.SessionID, presetTurn.SessionID)
	}
	switchProf(worker.ID, "self", "context_injection")
	wantFreshDefault(presetTurn.SessionID)

	setProfile("driver-default", "")
	bound := spawnSelf("bound-to-default", foregroundModel)
	boundTurn := wantTurn(foregroundModel)
	switchProf(bound.ID, "driver-default", "context_injection")
	wantFreshDefault(boundTurn.SessionID)

	for _, step := range []struct{ model, wantErr string }{
		{"missing-model", `could not select foreground model "missing-model"`},
		{presetModel, `reported model "gpt-5-codex" after selecting foreground model "o4-mini"`},
	} {
		failed := spawnSelf(step.model, step.model)
		for failed.Status != protocol.WorkerFailed {
			select {
			case turn := <-turns:
				t.Fatalf("ACP prompted on %q without verifying %q", turn.Config["model"], step.model)
			case <-time.After(10 * time.Millisecond):
				var err error
				failed, err = h.srv.store.GetWorker(ctx, failed.ID)
				testutil.NoError(t, err)
			case <-ctx.Done():
				t.Fatalf("no failure for %q: %v", step.model, ctx.Err())
			}
		}
		if !strings.Contains(failed.LastError, step.wantErr) || failed.NativeSessionID != "" {
			t.Fatalf("unexpected failure for %q: %+v", step.model, failed)
		}
	}

	setProfile("self", presetModel)
	if configured := spawnSelf("configured", foregroundModel); configured.ForegroundModel != "" {
		t.Fatalf("configured self took foreground override: %+v", configured)
	}
	wantTurn(presetModel)
}

func TestACPRuntimeScopesCodexWorkerMCPOverride(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const filterEnv = "DISABLE_MCP_CONFIG_FILTERING"
	dir := t.TempDir()
	fakeBinary := filepath.Join(dir, "fakeacp")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", fakeBinary, "../../tests/fakeacp/cmd/fakeacp").CombinedOutput(); err != nil {
		t.Fatalf("build fake ACP: %v\n%s", err, out)
	}
	launcher := filepath.Join(dir, "acp-launcher")
	testutil.NoError(t, os.WriteFile(launcher, []byte("#!/bin/sh\nset -eu\nprintf '%s' \"$DISABLE_MCP_CONFIG_FILTERING\" > \"$SWARX_TEST_ACP_ENV\"\nexec \"$SWARX_TEST_ACP_BINARY\"\n"), 0o700))
	workerMCP := DefaultWorkerMCPConfig(filepath.Join(dir, "daemon.sock"), "/unused/swarx")("task-1", "worker-1", "fixture-token")
	customMCP := swarm.MCPServerConfig{Name: "swarx", Command: "/unused/swarx", Args: []string{"mcp", "--mode=lead"}}

	for _, tc := range []struct {
		name, agent, want string
		servers           []swarm.MCPServerConfig
		fallback, resume  bool
	}{
		{name: "Codex worker direct", agent: protocol.AgentCodex, servers: workerMCP, want: "true"},
		{name: "Codex worker fallback and resume", agent: protocol.AgentCodex, servers: workerMCP, want: "true", fallback: true, resume: true},
		{name: "Codex without injection", agent: protocol.AgentCodex, want: "false"},
		{name: "Codex with custom injection", agent: protocol.AgentCodex, servers: []swarm.MCPServerConfig{customMCP}, want: "false"},
		{name: "Codex with multiple injections", agent: protocol.AgentCodex, servers: []swarm.MCPServerConfig{workerMCP[0], {Name: "custom", Command: "/unused/custom"}}, want: "false"},
		{name: "Antigravity worker", agent: protocol.AgentAntigravity, servers: workerMCP, want: "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookPath := map[string]string{"agy": launcher, "codex-acp": launcher}
			if tc.fallback {
				delete(lookPath, "codex-acp")
				lookPath["npx"] = launcher
			}
			var adapter acp.Adapter = acp.NewCodexAdapter(acp.CodexOptions{})
			if tc.agent == protocol.AgentAntigravity {
				adapter = acp.NewAntigravityAdapter(acp.AntigravityOptions{})
			}
			reg := acp.NewRegistry()
			testutil.NoError(t, reg.Register(acp.NewACPDriver(adapter, acp.WithLookPath(acp.LookPathFunc(fakeLookPath(lookPath))))))
			rt := newACPRuntime(acp.NewClientPool(reg), "", "")
			cwd := t.TempDir()
			capture := filepath.Join(cwd, "launch-env")
			cfg := swarm.SessionConfig{
				TaskID: "task-1", WorkerID: "worker-1", Cwd: cwd,
				Profile: profile.Profile{Agent: tc.agent}, MCPServers: tc.servers,
				Env: map[string]string{
					filterEnv: "false", "SWARX_TEST_ACP_ENV": capture, "SWARX_TEST_ACP_BINARY": fakeBinary,
					"FAKEACP_CONFIG_FILE": "", "FAKEACP_CONFIG_JSON": `{"dialect":"codex"}`, "FAKEACP_STATE_FILE": filepath.Join(cwd, "session.json"),
				},
			}
			open := func() string {
				t.Helper()
				sess, err := rt.OpenSession(ctx, cfg)
				testutil.NoError(t, err)
				defer sess.Close()
				if got, err := os.ReadFile(capture); err != nil || string(got) != tc.want {
					t.Fatalf("%s=%q, want %q (%v)", filterEnv, got, tc.want, err)
				}
				if cfg.Env[filterEnv] != "false" {
					t.Fatal("open session modified caller env")
				}
				return sess.NativeSessionID()
			}
			firstID := open()
			if tc.resume {
				testutil.NoError(t, os.Remove(capture))
				cfg.ResumeSessionID = firstID
				if resumedID := open(); resumedID != firstID {
					t.Fatalf("resumed %q, want %q", resumedID, firstID)
				}
			}
		})
	}
}

func TestDaemonRealWorktreeSafePausesUnauthorizedDirtyAndConflict(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	h.initGit()

	task := h.createTask(protocol.CreateTaskRequest{Title: "Safe pauses", WorktreeMode: protocol.WorktreeOn})
	fixer, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "fixer", Role: protocol.RoleFixer, Brief: "edit README", Worktree: protocol.WorktreeOn})
	verifier, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "verifier", Role: protocol.RoleVerifier, Brief: "verify", Worktree: protocol.WorktreeOff})

	h.writeFile(filepath.Join(fixer.Worker.WorktreePath, "README.md"), "# worker change\n")
	sub, err := h.lead.SubmitVerify(ctx, task.ID, protocol.SubmitVerifyRequest{WorkerID: fixer.Worker.ID, Summary: "update README"})
	if err != nil || sub.RefSHA == "" {
		t.Fatalf("SubmitVerify: %+v (%v)", sub, err)
	}

	// 1) Unauthorized (AllowLeadMerge=false) -> TaskWaitingMerge + EventMergeConflict.
	rep, err := h.lead.ReportVerify(ctx, task.ID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixer.Worker.ID, RefSHA: sub.RefSHA, Result: protocol.VerifyPass, Summary: "ok",
	})
	if err != nil || rep.TaskStatus != protocol.TaskWaitingMerge {
		t.Fatalf("expected TaskWaitingMerge, got %+v (%v)", rep, err)
	}
	if inbox, err := h.lead.Inbox(ctx, task.ID, protocol.MemberLead); err != nil || len(inbox.WaitingMerge) != 1 || inbox.WaitingMerge[0].Reason != "unauthorized" {
		t.Fatalf("Inbox.WaitingMerge: %+v (%v)", inbox, err)
	}
	if w1, err := h.lead.Wait(ctx, task.ID, protocol.WaitRequest{SinceSeq: rep.Post.Seq, TimeoutSeconds: 2}); err != nil || w1.Event.Type != protocol.EventMergeConflict || w1.Event.Merge == nil || w1.Event.Merge.Reason != "unauthorized" {
		t.Fatalf("expected EventMergeConflict(unauthorized), got %+v (%v)", w1, err)
	}

	// 2) Dirty main worktree -> pauses safely and preserves user's uncommitted file.
	dirtyFile := filepath.Join(h.repo, "user_uncommitted.txt")
	h.writeFile(dirtyFile, "precious user work\n")
	allowTrue := true
	if res, err := h.lead.Merge(ctx, task.ID, protocol.MergeRequest{
		WorkerID: fixer.Worker.ID, ExpectedSHA: sub.RefSHA, Actor: protocol.MemberUser, AllowLeadFlag: &allowTrue,
	}); err != nil || res.Merged || res.TaskStatus != protocol.TaskWaitingMerge || res.WaitingReason != "dirty_worktree" {
		t.Fatalf("expected waiting_merge(dirty_worktree), got %+v (%v)", res, err)
	}
	if preserved, err := os.ReadFile(dirtyFile); err != nil || string(preserved) != "precious user work\n" {
		t.Fatalf("user uncommitted file lost: %q (%v)", preserved, err)
	}
	_ = os.Remove(dirtyFile)

	// 3) Real merge conflict -> aborts cleanly with ConflictedFiles=["README.md"].
	h.writeFile("README.md", "# conflicting main change\n")
	runGitInDir(t, h.repo, "add", "README.md")
	runGitInDir(t, h.repo, "commit", "-m", "main conflicting edit")
	if res, err := h.lead.Merge(ctx, task.ID, protocol.MergeRequest{
		WorkerID: fixer.Worker.ID, ExpectedSHA: sub.RefSHA, Actor: protocol.MemberLead,
	}); err != nil || res.Merged || res.TaskStatus != protocol.TaskWaitingMerge || res.WaitingReason != "merge_conflict" || len(res.ConflictedFiles) == 0 || res.ConflictedFiles[0] != "README.md" {
		t.Fatalf("expected waiting_merge(merge_conflict) on README.md, got %+v (%v)", res, err)
	}
}

func TestDaemonRestartRecoveryPersistsMergePauseVerifiedSHAAndWaitCursor(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	h.initGit()

	task := h.createTask(protocol.CreateTaskRequest{Title: "Restart recovery", WorktreeMode: protocol.WorktreeOn})
	fixer, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "fixer", Role: protocol.RoleFixer, Brief: "edit", Worktree: protocol.WorktreeOn})
	verifier, _, _ := h.spawnWorker(task.ID, protocol.SpawnWorkerRequest{Name: "verifier", Role: protocol.RoleVerifier, Brief: "verify", Worktree: protocol.WorktreeOff})

	_, err := h.lead.PostMessage(ctx, task.ID, protocol.PostMessageRequest{
		AuthorID: fixer.Worker.Name, Kind: protocol.PostProgress, Recipients: []string{"lead"}, Body: "early note @lead",
	})
	testutil.NoError(t, err)
	if wEarly, err := h.lead.Wait(ctx, task.ID, protocol.WaitRequest{TimeoutSeconds: 2}); err != nil || wEarly.Event.Type != protocol.EventBoardMessage {
		t.Fatalf("expected early EventBoardMessage, got %+v (%v)", wEarly, err)
	}

	h.writeFile(filepath.Join(fixer.Worker.WorktreePath, "recovered.txt"), "ok\n")
	sub, err := h.lead.SubmitVerify(ctx, task.ID, protocol.SubmitVerifyRequest{WorkerID: fixer.Worker.ID, Summary: "added recovered.txt"})
	if err != nil || sub.RefSHA == "" {
		t.Fatalf("SubmitVerify: %+v (%v)", sub, err)
	}
	if rep, err := h.lead.ReportVerify(ctx, task.ID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixer.Worker.ID, RefSHA: sub.RefSHA, Result: protocol.VerifyPass, Summary: "ok",
	}); err != nil || rep.TaskStatus != protocol.TaskWaitingMerge {
		t.Fatalf("ReportVerify: %+v (%v)", rep, err)
	}

	// Restart daemon on the same StateDir / SQLite DB.
	revived := make(chan string, 4)
	h.restart(func(cfg *Config) {
		cfg.Runtime = &callbackRuntime{onOpen: func(sc swarm.SessionConfig) swarm.WorkerSession {
			return &callbackSession{
				id:       defaultStr(sc.ResumeSessionID, "re-"+sc.WorkerName),
				onPrompt: func(text string) { revived <- sc.WorkerName + ":" + text },
			}
		}}
	})

	if inbox, err := h.lead.Inbox(ctx, task.ID, protocol.MemberLead); err != nil || len(inbox.WaitingMerge) != 1 || inbox.WaitingMerge[0].Reason != "unauthorized" {
		t.Fatalf("expected persisted waiting_merge after restart, got %+v (%v)", inbox, err)
	}
	if wAfter, err := h.lead.Wait(ctx, task.ID, protocol.WaitRequest{TimeoutSeconds: 2}); err != nil || wAfter.Event.Type != protocol.EventMergeConflict || wAfter.Event.Merge == nil || wAfter.Event.Merge.Reason != "unauthorized" {
		t.Fatalf("expected EventMergeConflict(unauthorized) after restart, got %+v (%v)", wAfter, err)
	}
	if wSecond, err := h.lead.Wait(ctx, task.ID, protocol.WaitRequest{TimeoutSeconds: 1}); err != nil || wSecond.Event.Type != protocol.EventHeartbeat {
		t.Fatalf("expected heartbeat on second Wait(0), got %+v (%v)", wSecond, err)
	}

	_, err = h.lead.PostMessage(ctx, task.ID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"fixer"}, Body: "@fixer confirm post-restart",
	})
	testutil.NoError(t, err)
	select {
	case msg := <-revived:
		if !strings.HasPrefix(msg, "fixer:") || !strings.Contains(msg, "confirm post-restart") {
			t.Fatalf("unexpected revived prompt: %q", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stopped fixer did not revive on @mention after restart")
	}

	allowTrue := true
	if merged, err := h.lead.Merge(ctx, task.ID, protocol.MergeRequest{
		WorkerID: fixer.Worker.ID, Actor: protocol.MemberUser, AllowLeadFlag: &allowTrue,
	}); err != nil || !merged.Merged {
		t.Fatalf("expected post-restart merge to succeed, got %+v (%v)", merged, err)
	}
	if data, err := os.ReadFile(filepath.Join(h.repo, "recovered.txt")); err != nil || strings.TrimSpace(string(data)) != "ok" {
		t.Fatalf("expected recovered.txt merged, got %q (%v)", data, err)
	}
}
