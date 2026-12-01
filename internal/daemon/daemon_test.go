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
	"github.com/a1yamino/swarx/tests/fakeacp"
)

func testSocketDir(t *testing.T) string {
	t.Helper()
	// macOS Unix domain socket paths are limited to 104 bytes (sizeof(sun_path)),
	// so use a short directory under /tmp instead of t.TempDir().
	dir, err := os.MkdirTemp("/tmp", "oswd-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func fakeLookPath(bins map[string]string) profile.LookPathFunc {
	return func(file string) (string, error) {
		if p, ok := bins[file]; ok {
			return p, nil
		}
		return "", errors.New("not found: " + file)
	}
}

type noopSession struct{ id string }

func (n *noopSession) NativeSessionID() string { return n.id }
func (n *noopSession) DriverName() string      { return "agy" }
func (n *noopSession) Prompt(context.Context, string) (swarm.TurnResult, error) {
	return swarm.TurnResult{StopReason: "end_turn"}, nil
}
func (n *noopSession) Cancel(context.Context) error { return nil }
func (n *noopSession) Close() error                 { return nil }

type noopRuntime struct{}

func (noopRuntime) OpenSession(_ context.Context, cfg swarm.SessionConfig) (swarm.WorkerSession, error) {
	return &noopSession{id: "noop-" + cfg.WorkerName}, nil
}

func startTestDaemon(t *testing.T, extraCfg func(*Config)) (*Server, *client.Client, string) {
	t.Helper()
	dir := testSocketDir(t)
	sockPath := filepath.Join(dir, "d.sock")
	repoDir := filepath.Join(dir, "repo")
	_ = os.MkdirAll(repoDir, 0o755)

	cfg := Config{
		SocketPath:          sockPath,
		StateDir:            dir,
		ConfigDir:           filepath.Join(dir, "cfg"),
		HomeDir:             filepath.Join(dir, "home"),
		DisableGlobalConfig: false,
		Runtime:             noopRuntime{},
		SSEKeepalive:        200 * time.Millisecond,
		MonitorInterval:     -1,
		LookPath: fakeLookPath(map[string]string{
			"agy":       "/opt/homebrew/bin/agy",
			"codex":     "/opt/homebrew/bin/codex",
			"codex-acp": "/opt/homebrew/bin/codex-acp",
		}),
	}
	if extraCfg != nil {
		extraCfg(&cfg)
	}

	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
	})

	cli := client.New(client.Options{
		SocketPath:       sockPath,
		DisableAutoStart: true,
	})
	t.Cleanup(func() { _ = cli.Close() })
	return srv, cli, repoDir
}

func TestDaemonLockPIDStaleSocketAndGracefulShutdown(t *testing.T) {
	dir := testSocketDir(t)
	sockPath := filepath.Join(dir, "d.sock")
	pidPath := sockPath + ".pid"
	lockPath := sockPath + ".lock"

	// Create a stale socket file on disk before starting the server.
	if err := os.WriteFile(sockPath, []byte("stale"), 0o600); err != nil {
		t.Fatalf("write stale socket: %v", err)
	}

	srv1, err := NewServer(Config{
		SocketPath:      sockPath,
		StateDir:        dir,
		MonitorInterval: -1,
	})
	if err != nil {
		t.Fatalf("NewServer 1: %v", err)
	}
	if err := srv1.Start(context.Background()); err != nil {
		t.Fatalf("Start 1 (should clean stale socket): %v", err)
	}

	if _, err := os.Stat(pidPath); err != nil {
		t.Fatalf("expected PID file at %s: %v", pidPath, err)
	}

	// Second server targeting the same socket/lock must fail with ErrConflict!
	srv2, err := NewServer(Config{
		SocketPath:      sockPath,
		StateDir:        dir,
		MonitorInterval: -1,
	})
	if err != nil {
		t.Fatalf("NewServer 2: %v", err)
	}
	if err := srv2.Start(context.Background()); !protocol.IsCode(err, protocol.ErrConflict) {
		_ = srv2.Shutdown(context.Background())
		_ = srv1.Shutdown(context.Background())
		t.Fatalf("expected ErrConflict when second daemon starts on active socket, got %v", err)
	}
	_ = srv2.Shutdown(context.Background())

	// Graceful shutdown removes socket, PID, and lock files.
	if err := srv1.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown 1: %v", err)
	}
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
	go func() {
		done <- Run(runCtx, Config{
			SocketPath:      sockPath,
			StateDir:        dir,
			MonitorInterval: -1,
		})
	}()

	cli := client.New(client.Options{SocketPath: sockPath, DisableAutoStart: true})
	defer cli.Close()

	deadline := time.Now().Add(3 * time.Second)
	var healthy bool
	for time.Now().Before(deadline) {
		if h, err := cli.Health(context.Background()); err == nil && h.Status == "ok" {
			if !h.WorkerMCPOverridesGlobal {
				cancel()
				t.Fatal("expected daemon health to advertise worker MCP overrides")
			}
			healthy = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !healthy {
		cancel()
		t.Fatal("daemon.Run did not become healthy within 3s")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("daemon.Run returned error on clean cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon.Run did not shut down within 3s")
	}

	if _, err := os.Stat(sockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected socket %s cleaned up after Run exit, got %v", sockPath, err)
	}
}

func TestDaemonHTTPSSERoutesAndWorkerAuthIsolation(t *testing.T) {
	ctx := context.Background()
	srv, cli, repoDir := startTestDaemon(t, nil)

	// 1) Health check
	health, err := cli.Health(ctx)
	if err != nil || health.Status != "ok" || health.PID <= 0 {
		t.Fatalf("Health: %+v (%v)", health, err)
	}

	// 2) Profiles: verify POST /v1/profiles
	if _, err := cli.SetProfile(ctx, protocol.SetProfileRequest{
		Scope:   "global",
		ID:      "codex",
		Agent:   "codex",
		BestFor: "Verifier",
	}); err != nil {
		t.Fatalf("SetProfile: %v", err)
	}
	postProfs, err := cli.ListProfiles(ctx, protocol.ListProfilesRequest{
		WorkspacePath: repoDir,
		LeadAgent:     "agy",
		IncludeDetect: true,
	})
	if err != nil || len(postProfs.Profiles) != 2 || len(postProfs.Candidates) == 0 {
		t.Fatalf("POST /v1/profiles: %+v (%v)", postProfs, err)
	}

	// 3) Create two tasks + SSE subscription on task 1
	task1Resp, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Task 1", Goal: "REST+SSE", LeadAgent: "agy",
	})
	if err != nil {
		t.Fatalf("CreateTask 1: %v", err)
	}
	task2Resp, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Task 2", Goal: "Isolation", LeadAgent: "agy",
	})
	if err != nil {
		t.Fatalf("CreateTask 2: %v", err)
	}
	taskID := task1Resp.Task.ID

	stream, err := cli.SubscribeEvents(ctx, client.SubscribeOptions{TaskID: taskID})
	if err != nil {
		t.Fatalf("SubscribeEvents: %v", err)
	}
	defer stream.Close()

	// 4) Post board message & verify SSE delivery
	postResp, err := cli.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID:   protocol.MemberLead,
		Kind:       protocol.PostProgress,
		Recipients: []string{protocol.MemberAll},
		Body:       "Hello swarm over Unix socket",
	})
	if err != nil || postResp.Post.Seq != 1 {
		t.Fatalf("PostMessage: %+v (%v)", postResp, err)
	}

	select {
	case ev := <-stream.Events():
		if ev.Type != protocol.StreamBoardPosted || ev.TaskID != taskID {
			t.Fatalf("unexpected SSE event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE StreamBoardPosted event")
	}

	// 5) Worker auth & privilege isolation at daemon HTTP boundary
	w, err := srv.Coordinator().SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "work", Worktree: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatalf("SpawnWorker: %v", err)
	}
	tok, ok := srv.Coordinator().WorkerToken(w.Worker.ID)
	if !ok {
		t.Fatal("expected coordinator to issue worker token")
	}

	// Spoofed unknown worker ID (even without token) -> 401 Unauthorized
	ghostWorkerCli := client.New(client.Options{
		SocketPath: srv.SocketPath(), DisableAutoStart: true,
		WorkerID: "wrk_nonexistent",
	})
	defer ghostWorkerCli.Close()
	if _, err := ghostWorkerCli.PostMessage(ctx, taskID, protocol.PostMessageRequest{Body: "ghost"}); !protocol.IsCode(err, protocol.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for unknown worker ID, got %v", err)
	}

	// Tokenless worker request for a valid worker ID -> 401 Unauthorized
	tokenlessWorkerCli := client.New(client.Options{
		SocketPath: srv.SocketPath(), DisableAutoStart: true,
		WorkerID: w.Worker.ID,
	})
	defer tokenlessWorkerCli.Close()
	if _, err := tokenlessWorkerCli.PostMessage(ctx, taskID, protocol.PostMessageRequest{Body: "no token"}); !protocol.IsCode(err, protocol.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for tokenless worker request, got %v", err)
	}

	// Wrong token -> 401 Unauthorized on worker endpoint
	badWorkerCli := client.New(client.Options{
		SocketPath: srv.SocketPath(), DisableAutoStart: true,
		WorkerID: w.Worker.ID, WorkerToken: "wrong-token",
	})
	defer badWorkerCli.Close()
	if _, err := badWorkerCli.PostMessage(ctx, taskID, protocol.PostMessageRequest{Body: "spoof"}); !protocol.IsCode(err, protocol.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for bad worker token, got %v", err)
	}

	// Valid token -> allowed on own task's worker_post, forbidden on task2 & privileged endpoints!
	goodWorkerCli := client.New(client.Options{
		SocketPath: srv.SocketPath(), DisableAutoStart: true,
		WorkerID: w.Worker.ID, WorkerToken: tok,
	})
	defer goodWorkerCli.Close()

	if _, err := goodWorkerCli.PostMessage(ctx, taskID, protocol.PostMessageRequest{Body: "valid worker update"}); err != nil {
		t.Fatalf("expected valid worker post to succeed, got %v", err)
	}
	// Worker reading board with spoofed ?member_id=lead MUST NOT advance lead's cursor!
	leadBefore, _ := srv.Coordinator().Store().GetMemberCursor(ctx, taskID, protocol.MemberLead)
	if _, err := goodWorkerCli.ListBoard(ctx, taskID, client.ListBoardOptions{MemberID: protocol.MemberLead}); err != nil {
		t.Fatalf("worker ListBoard: %v", err)
	}
	leadAfter, _ := srv.Coordinator().Store().GetMemberCursor(ctx, taskID, protocol.MemberLead)
	if leadAfter.LastReadSeq != leadBefore.LastReadSeq {
		t.Fatalf("worker spoofed lead cursor: before=%d after=%d", leadBefore.LastReadSeq, leadAfter.LastReadSeq)
	}
	if _, err := goodWorkerCli.PostMessage(ctx, task2Resp.Task.ID, protocol.PostMessageRequest{Body: "cross-task"}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("expected ErrForbidden on cross-task worker post, got %v", err)
	}
	if _, err := goodWorkerCli.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{Summary: "pwn"}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("expected ErrForbidden when worker calls CompleteTask, got %v", err)
	}
	if _, err := goodWorkerCli.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{Mode: protocol.ApprovalAlwaysAllow}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("expected ErrForbidden when worker calls SetApprovalMode, got %v", err)
	}

	// 6) Wait heartbeat with 1s timeout
	waitResp, err := cli.Wait(ctx, taskID, protocol.WaitRequest{
		SinceSeq:       100,
		TimeoutSeconds: 1,
	})
	if err != nil || waitResp.Event.Type != protocol.EventHeartbeat {
		t.Fatalf("expected heartbeat from Wait, got %+v (%v)", waitResp, err)
	}
}

func TestDaemonPTYCreateAttachResizeAndDisconnectKeepalive(t *testing.T) {
	ctx := context.Background()
	_, cli, repoDir := startTestDaemon(t, nil)

	// Start an interactive `/bin/sh` PTY session hosted by swarxd.
	createResp, err := cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{
		WorkspacePath: repoDir,
		Command:       "/bin/sh",
		Cwd:           repoDir,
		Cols:          80,
		Rows:          24,
	})
	if err != nil {
		t.Fatalf("CreatePTYSession: %v", err)
	}
	sessID := createResp.Session.ID

	// Attach in raw mode with initial cols/rows query params (#25/#29 integration).
	conn1, err := cli.AttachPTY(ctx, sessID, client.PTYAttachOptions{
		Mode: client.PTYAttachRaw,
		Cols: 100,
		Rows: 30,
	})
	if err != nil {
		t.Fatalf("AttachPTY 1: %v", err)
	}

	// Verify cols/rows query params resized the session on attach.
	meta, err := cli.GetPTYSession(ctx, sessID)
	if err != nil || meta.Cols != 100 || meta.Rows != 30 {
		t.Fatalf("expected PTY resized to 100x30 on attach, got %+v (%v)", meta, err)
	}

	// Send a command and read output frame.
	if err := conn1.WriteInput([]byte("echo SWARX_PTY_OK\n")); err != nil {
		t.Fatalf("WriteInput: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	var collected strings.Builder
	for time.Now().Before(deadline) {
		f, rerr := conn1.ReadFrame()
		if rerr != nil {
			t.Fatalf("ReadFrame: %v", rerr)
		}
		if f.Type == protocol.PTYFrameOutput || f.Type == protocol.PTYFrameSnapshot {
			collected.Write(f.Data)
			if strings.Contains(collected.String(), "SWARX_PTY_OK") {
				break
			}
		}
	}
	if !strings.Contains(collected.String(), "SWARX_PTY_OK") {
		t.Fatalf("did not receive expected PTY output, got %q", collected.String())
	}

	// Detach client 1 -> session must remain running, and client 2 can re-attach!
	_ = conn1.Close()

	conn2, err := cli.AttachPTY(ctx, sessID, client.PTYAttachOptions{Mode: client.PTYAttachRaw})
	if err != nil {
		t.Fatalf("AttachPTY 2 after disconnect: %v", err)
	}
	defer conn2.Close()

	// Re-attach delivers in-band resize frame (100x30) followed by ring-buffer snapshot containing SWARX_PTY_OK.
	sawResize := false
	sawSnapshot := false
	reattachDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(reattachDeadline) && (!sawResize || !sawSnapshot) {
		f2, err := conn2.ReadFrame()
		if err != nil {
			t.Fatalf("ReadFrame on re-attach: %v", err)
		}
		if f2.Type == protocol.PTYFrameResize && f2.Cols == 100 && f2.Rows == 30 {
			sawResize = true
		}
		if f2.Type == protocol.PTYFrameSnapshot && strings.Contains(string(f2.Data), "SWARX_PTY_OK") {
			sawSnapshot = true
		}
	}
	if !sawResize || !sawSnapshot {
		t.Fatalf("expected resize(100x30) and snapshot containing SWARX_PTY_OK on re-attach (sawResize=%v sawSnapshot=%v)", sawResize, sawSnapshot)
	}

	if err := cli.DeletePTYSession(ctx, sessID); err != nil {
		t.Fatalf("DeletePTYSession: %v", err)
	}
}

func TestDaemonACPWorktreeAndPermissionIntegration(t *testing.T) {
	ctx := context.Background()

	// Wire a real acp.ClientPool backed by fakeacp in-process pipe transport!
	reg := acp.NewRegistry()
	fakeDriver := acp.NewACPDriver(
		acp.NewAntigravityAdapter(acp.AntigravityOptions{}),
		acp.WithTransportFactory(func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
			fs := fakeacp.NewServer(fakeacp.Config{
				Dialect:            fakeacp.DialectAntigravity,
				Scenario:           fakeacp.ScenarioPermissionBlock,
				PermissionToolName: "run_command",
				PermissionCommand:  "git push origin feature-branch",
			})
			return fakeacp.NewPipeTransport(fs), nil
		}),
	)
	if err := reg.Register(fakeDriver); err != nil {
		t.Fatalf("register fake driver: %v", err)
	}
	pool := acp.NewClientPool(reg)

	_, cli, repoDir := startTestDaemon(t, func(cfg *Config) {
		cfg.Runtime = nil // use default NewACPRuntime wired to cfg.ACPPool
		cfg.ACPPool = pool
		cfg.WorkerMCPConfig = func(string, string, string) []swarm.MCPServerConfig { return nil }
	})

	// Initialize a real temporary git repo so NewWorktreeManager exercises real git worktrees!
	initGitRepo(t, repoDir)

	taskResp, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath:    repoDir,
		Title:            "ACP + Worktree Integration",
		Goal:             "Verify real ACP permission callback and real git worktree merge",
		LeadAgent:        "agy",
		LeadApprovalMode: protocol.ApprovalLeadDelegated,
		AllowLeadMerge:   true,
		WorktreeMode:     protocol.WorktreeOn,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := taskResp.Task.ID

	spawnResp, err := cli.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name:            "fixer",
		Role:            protocol.RoleFixer,
		ProfileID:       "self",
		Brief:           "Test permission callback",
		Worktree:        protocol.WorktreeOn,
		ForegroundModel: "gemini-flash",
	})
	if err != nil {
		t.Fatalf("SpawnWorker: %v", err)
	}
	if spawnResp.Worker.ForegroundModel != "gemini-flash" {
		t.Fatalf("expected Antigravity self to inherit gemini-flash, got %q", spawnResp.Worker.ForegroundModel)
	}
	if spawnResp.Worker.BranchName == "" || spawnResp.Worker.WorktreePath == "" {
		t.Fatalf("expected isolated git worktree prepared, got %+v", spawnResp.Worker)
	}

	// Wait receives real permission_requested raised by fakeacp over ACP JSON-RPC!
	waitResp, err := cli.Wait(ctx, taskID, protocol.WaitRequest{SinceSeq: 0, TimeoutSeconds: 5})
	if err != nil || waitResp.Event.Type != protocol.EventPermissionRequested || waitResp.Event.Permission == nil {
		t.Fatalf("expected permission_requested from fakeacp worker, got %+v (%v)", waitResp, err)
	}

	// Lead approves delegated permission -> fakeacp worker unblocks and finishes turn!
	appResp, err := cli.ApprovePermission(ctx, taskID, waitResp.Event.Permission.ID, protocol.ApprovePermissionRequest{
		Decision:  protocol.DecisionAllow,
		DecidedBy: protocol.DecidedByLeadDelegated,
		Reason:    "approved in integration test",
	})
	if err != nil || appResp.Permission.Decision != protocol.DecisionAllow || appResp.Permission.DecidedBy != protocol.DecidedByLeadDelegated {
		t.Fatalf("ApprovePermission: %+v (%v)", appResp, err)
	}

	// Write a change inside the worker's real isolated worktree, commit+anchor, verify pass -> auto-merged into main!
	if err := os.WriteFile(filepath.Join(spawnResp.Worker.WorktreePath, "fixed.txt"), []byte("fixed!\n"), 0o644); err != nil {
		t.Fatalf("write worktree file: %v", err)
	}
	subResp, err := cli.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: spawnResp.Worker.ID,
		Summary:  "added fixed.txt",
	})
	if err != nil || subResp.RefSHA == "" {
		t.Fatalf("SubmitVerify: %+v (%v)", subResp, err)
	}

	repResp, err := cli.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: "verifier",
		TargetID:   spawnResp.Worker.ID,
		RefSHA:     subResp.RefSHA,
		Result:     protocol.VerifyPass,
		Summary:    "verified fixed.txt",
	})
	if err != nil {
		t.Fatalf("ReportVerify: %v", err)
	}
	if repResp.TaskStatus == protocol.TaskWaitingMerge {
		t.Fatalf("expected authorized auto-merge to succeed, got %+v", repResp)
	}

	// Verify fixed.txt is now merged in the main repository working tree!
	data, err := os.ReadFile(filepath.Join(repoDir, "fixed.txt"))
	if err != nil || strings.TrimSpace(string(data)) != "fixed!" {
		t.Fatalf("expected fixed.txt merged into main repo, got %q (%v)", string(data), err)
	}
}

func TestDaemonSynthesizedCodexSelfUsesForegroundModel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const foregroundModel = "gpt-5.4-codex"
	const defaultModel = "gpt-5-codex"
	const presetModel = "o4-mini"
	const taskGoal = "Verify the ACP prompt model"
	turns := make(chan *fakeacp.TurnContext, 8)
	sessionStore := fakeacp.NewSessionStore("")
	reg := acp.NewRegistry()
	driver := acp.NewACPDriver(acp.NewCodexAdapter(acp.CodexOptions{}),
		acp.WithTransportFactory(func(_ context.Context, spec acp.SessionSpec) (acp.Transport, error) {
			fake := fakeacp.NewServerWithStore(fakeacp.Config{
				Dialect:            fakeacp.DialectCodex,
				IgnoreModelChanges: spec.ForegroundModel == presetModel,
				OnTurn: func(turnCtx context.Context, turn *fakeacp.TurnContext) (sdk.PromptResponse, error) {
					select {
					case turns <- turn:
					case <-turnCtx.Done():
						return sdk.PromptResponse{}, turnCtx.Err()
					}
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
			}, sessionStore)
			return fakeacp.NewPipeTransport(fake), nil
		}),
	)
	if err := reg.Register(driver); err != nil {
		t.Fatalf("register fake Codex driver: %v", err)
	}
	srv, cli, repoDir := startTestDaemon(t, func(cfg *Config) {
		cfg.Runtime = nil
		cfg.ACPPool = acp.NewClientPool(reg)
		cfg.WorkerMCPConfig = func(string, string, string) []swarm.MCPServerConfig { return nil }
	})
	initGitRepo(t, repoDir)
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Pin foreground model", Goal: taskGoal,
		LeadAgent: protocol.AgentCodex, WorktreeMode: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := task.Task.ID
	setProfile := func(id, model string) {
		t.Helper()
		if _, err := cli.SetProfile(ctx, protocol.SetProfileRequest{ID: id, Agent: protocol.AgentCodex, Model: model}); err != nil {
			t.Fatalf("SetProfile %s: %v", id, err)
		}
	}
	spawnSelf := func(name, model string) protocol.Worker {
		t.Helper()
		spawn, err := cli.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
			Name: name, ProfileID: "self", ForegroundModel: model,
		})
		if err != nil {
			t.Fatalf("SpawnWorker %s: %v", name, err)
		}
		return spawn.Worker
	}
	wantTurnModel := func(want string) *fakeacp.TurnContext {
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
	switchProfile := func(workerID, profileID, wantHandoff string) {
		t.Helper()
		switched, err := cli.SwitchProfile(ctx, taskID, workerID, protocol.SwitchProfileRequest{ProfileID: profileID})
		if err != nil || switched.Handoff != wantHandoff || switched.Worker.ForegroundModel != "" {
			t.Fatalf("expected switch to %s to use %s and clear foreground model, got %+v (%v)", profileID, wantHandoff, switched, err)
		}
	}
	wantFreshDefaultTurn := func(previousSession sdk.SessionId) {
		t.Helper()
		turn := wantTurnModel(defaultModel)
		if turn.SessionID == previousSession || !strings.Contains(turn.PromptText, taskGoal) {
			t.Fatalf("expected a fresh session with the task goal, got session %q with prompt %q", turn.SessionID, turn.PromptText)
		}
	}

	worker := spawnSelf("bound", foregroundModel)
	initialTurn := wantTurnModel(foregroundModel)
	resumed, err := cli.RetryWorker(ctx, taskID, worker.ID, protocol.RetryWorkerRequest{})
	if err != nil || resumed.Handoff != "session_load" || resumed.Worker.ForegroundModel != foregroundModel {
		t.Fatalf("expected retry to load the existing session and keep the foreground model, got %+v (%v)", resumed, err)
	}
	if retryTurn := wantTurnModel(foregroundModel); retryTurn.SessionID != initialTurn.SessionID {
		t.Fatalf("expected retry to keep session %q, got %q", initialTurn.SessionID, retryTurn.SessionID)
	}

	setProfile("different", presetModel)
	switchProfile(worker.ID, "different", "session_load")
	presetTurn := wantTurnModel(presetModel)
	if presetTurn.SessionID != initialTurn.SessionID {
		t.Fatalf("expected switch to an explicit model to keep session %q, got %q", initialTurn.SessionID, presetTurn.SessionID)
	}
	switchProfile(worker.ID, "self", "context_injection")
	wantFreshDefaultTurn(presetTurn.SessionID)

	setProfile("driver-default", "")
	bound := spawnSelf("bound-to-default", foregroundModel)
	boundTurn := wantTurnModel(foregroundModel)
	switchProfile(bound.ID, "driver-default", "context_injection")
	wantFreshDefaultTurn(boundTurn.SessionID)

	for _, step := range []struct{ model, wantError string }{
		{"missing-model", `could not select foreground model "missing-model"`},
		{presetModel, `reported model "gpt-5-codex" after selecting foreground model "o4-mini"`},
	} {
		failed := spawnSelf(step.model, step.model)
		ticker := time.NewTicker(10 * time.Millisecond)
		for failed.Status != protocol.WorkerFailed {
			select {
			case turn := <-turns:
				t.Fatalf("ACP prompted on %q without verifying requested model %q", turn.Config["model"], step.model)
			case <-ticker.C:
				failed, err = srv.store.GetWorker(ctx, failed.ID)
				if err != nil {
					t.Fatalf("GetWorker: %v", err)
				}
			case <-ctx.Done():
				t.Fatalf("did not see a worker failure for model %q: %v", step.model, ctx.Err())
			}
		}
		ticker.Stop()
		if !strings.Contains(failed.LastError, step.wantError) || failed.NativeSessionID != "" {
			t.Fatalf("expected model error before opening a session for prompt, got %+v", failed)
		}
	}

	setProfile("self", presetModel) // A user-defined self preset keeps its own model.
	configured := spawnSelf("configured", foregroundModel)
	if configured.ForegroundModel != "" {
		t.Fatalf("configured self took a foreground model override: %+v", configured)
	}
	wantTurnModel(presetModel)
}

func TestACPRuntimeScopesCodexWorkerMCPOverride(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	const filterEnv = "DISABLE_MCP_CONFIG_FILTERING"
	dir := t.TempDir()
	fakeBinary := filepath.Join(dir, "fakeacp")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", fakeBinary, "../../tests/fakeacp/cmd/fakeacp").CombinedOutput(); err != nil {
		t.Fatalf("build fake ACP: %v\n%s", err, out)
	}
	launcher := filepath.Join(dir, "acp-launcher")
	if err := os.WriteFile(launcher, []byte(`#!/bin/sh
set -eu
printf '%s' "$DISABLE_MCP_CONFIG_FILTERING" > "$SWARX_TEST_ACP_ENV"
exec "$SWARX_TEST_ACP_BINARY"
`), 0o700); err != nil {
		t.Fatal(err)
	}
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
			if err := reg.Register(acp.NewACPDriver(adapter, acp.WithLookPath(acp.LookPathFunc(fakeLookPath(lookPath))))); err != nil {
				t.Fatalf("register fake ACP launcher: %v", err)
			}
			rt := NewACPRuntime(acp.NewClientPool(reg))
			cwd := t.TempDir()
			capture := filepath.Join(cwd, "launch-env")
			cfg := swarm.SessionConfig{
				TaskID: "task-1", WorkerID: "worker-1", Cwd: cwd,
				Profile: profile.Profile{Agent: tc.agent}, MCPServers: tc.servers,
				Env: map[string]string{
					filterEnv:               "false",
					"SWARX_TEST_ACP_ENV":    capture,
					"SWARX_TEST_ACP_BINARY": fakeBinary,
					"FAKEACP_CONFIG_FILE":   "",
					"FAKEACP_CONFIG_JSON":   `{"dialect":"codex"}`,
					"FAKEACP_STATE_FILE":    filepath.Join(cwd, "session.json"),
				},
			}
			openSession := func() string {
				t.Helper()
				sess, err := rt.OpenSession(ctx, cfg)
				if err != nil {
					t.Fatalf("open ACP session: %v", err)
				}
				defer sess.Close()
				got, err := os.ReadFile(capture)
				if err != nil || string(got) != tc.want {
					t.Fatalf("launcher received %s=%q, want %q (%v)", filterEnv, got, tc.want, err)
				}
				if cfg.Env[filterEnv] != "false" {
					t.Fatal("open session modified the caller's environment")
				}
				return sess.NativeSessionID()
			}
			firstID := openSession()
			if tc.resume {
				if err := os.Remove(capture); err != nil {
					t.Fatal(err)
				}
				cfg.ResumeSessionID = firstID
				if resumedID := openSession(); resumedID != firstID {
					t.Fatalf("resumed session %q, want %q", resumedID, firstID)
				}
			}
		})
	}
}

func TestDaemonRealWorktreeSafePausesUnauthorizedDirtyAndConflict(t *testing.T) {
	ctx := context.Background()
	_, cli, repoDir := startTestDaemon(t, nil)
	initGitRepo(t, repoDir)

	taskResp, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath:  repoDir,
		Title:          "Real worktree safe pauses",
		Goal:           "Verify unauthorized, dirty_worktree, and merge_conflict transition to waiting_merge",
		LeadAgent:      "agy",
		AllowLeadMerge: false,
		WorktreeMode:   protocol.WorktreeOn,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := taskResp.Task.ID

	fixer, err := cli.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "edit README", Worktree: protocol.WorktreeOn,
	})
	if err != nil {
		t.Fatalf("SpawnWorker fixer: %v", err)
	}
	verifier, err := cli.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "verify", Worktree: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatalf("SpawnWorker verifier: %v", err)
	}

	// Worker modifies README.md in its isolated worktree and submits for verification.
	if err := os.WriteFile(filepath.Join(fixer.Worker.WorktreePath, "README.md"), []byte("# worker change\n"), 0o644); err != nil {
		t.Fatalf("write worker README: %v", err)
	}
	sub, err := cli.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fixer.Worker.ID, Summary: "update README",
	})
	if err != nil || sub.RefSHA == "" {
		t.Fatalf("SubmitVerify: %+v (%v)", sub, err)
	}

	// 1) Unauthorized (AllowLeadMerge=false): ReportVerify(pass) returns 200 OK + TaskWaitingMerge (NOT HTTP 403!),
	// populates Inbox.WaitingMerge, and emits EventMergeConflict!
	rep, err := cli.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixer.Worker.ID, RefSHA: sub.RefSHA,
		Result: protocol.VerifyPass, Summary: "looks good",
	})
	if err != nil {
		t.Fatalf("ReportVerify(pass) with AllowLeadMerge=false must not fail with HTTP error: %v", err)
	}
	if rep.TaskStatus != protocol.TaskWaitingMerge {
		t.Fatalf("expected TaskWaitingMerge, got %+v", rep)
	}
	inbox, err := cli.Inbox(ctx, taskID, protocol.MemberLead)
	if err != nil || len(inbox.WaitingMerge) != 1 || inbox.WaitingMerge[0].Reason != "unauthorized" {
		t.Fatalf("expected Inbox.WaitingMerge[0].Reason=unauthorized, got %+v (%v)", inbox.WaitingMerge, err)
	}
	w1, err := cli.Wait(ctx, taskID, protocol.WaitRequest{SinceSeq: rep.Post.Seq, TimeoutSeconds: 2})
	if err != nil || w1.Event.Type != protocol.EventMergeConflict || w1.Event.Merge == nil || w1.Event.Merge.Reason != "unauthorized" {
		t.Fatalf("expected EventMergeConflict(unauthorized) with Seq > %d, got %+v (%v)", rep.Post.Seq, w1, err)
	}

	// 2) Dirty main worktree: user has uncommitted edit in main tree -> merge pauses safely
	// with dirty_worktree AND preserves the user's uncommitted edit!
	dirtyFile := filepath.Join(repoDir, "user_uncommitted.txt")
	if err := os.WriteFile(dirtyFile, []byte("precious user work\n"), 0o644); err != nil {
		t.Fatalf("write dirty file: %v", err)
	}
	allowTrue := true
	dirtyResp, err := cli.Merge(ctx, taskID, protocol.MergeRequest{
		WorkerID:      fixer.Worker.ID,
		ExpectedSHA:   sub.RefSHA,
		Actor:         protocol.MemberUser,
		AllowLeadFlag: &allowTrue,
	})
	if err != nil {
		t.Fatalf("Merge with dirty main worktree must return safe pause, got err: %v", err)
	}
	if dirtyResp.Merged || dirtyResp.TaskStatus != protocol.TaskWaitingMerge || dirtyResp.WaitingReason != "dirty_worktree" {
		t.Fatalf("expected waiting_merge(dirty_worktree), got %+v", dirtyResp)
	}
	preserved, err := os.ReadFile(dirtyFile)
	if err != nil || string(preserved) != "precious user work\n" {
		t.Fatalf("user uncommitted file was lost or modified: %q (%v)", string(preserved), err)
	}
	_ = os.Remove(dirtyFile)

	// 3) Real merge conflict: commit a conflicting README.md change on main -> merge aborts safely
	// with merge_conflict and ConflictedFiles=["README.md"], keeping main tree clean!
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# conflicting main change\n"), 0o644); err != nil {
		t.Fatalf("write conflicting main README: %v", err)
	}
	runGitInDir(t, repoDir, "add", "README.md")
	runGitInDir(t, repoDir, "commit", "-m", "main conflicting edit")

	confResp, err := cli.Merge(ctx, taskID, protocol.MergeRequest{
		WorkerID:    fixer.Worker.ID,
		ExpectedSHA: sub.RefSHA,
		Actor:       protocol.MemberLead,
	})
	if err != nil {
		t.Fatalf("Merge with real conflict must return safe pause, got err: %v", err)
	}
	if confResp.Merged || confResp.TaskStatus != protocol.TaskWaitingMerge || confResp.WaitingReason != "merge_conflict" {
		t.Fatalf("expected waiting_merge(merge_conflict), got %+v", confResp)
	}
	if len(confResp.ConflictedFiles) == 0 || confResp.ConflictedFiles[0] != "README.md" {
		t.Fatalf("expected ConflictedFiles to include README.md, got %+v", confResp.ConflictedFiles)
	}
}

func runGitInDir(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@local",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@local",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@local",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@local",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# demo\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial commit")
}

func doRawUnixGET(ctx context.Context, socketPath, path string, out any) error {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
	}
	defer tr.CloseIdleConnections()
	hc := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://swarxd"+path, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return err
	}
	return nil
}

func TestDaemonRenameTaskAndRecentActivities(t *testing.T) {
	ctx := context.Background()
	srv, cli, repoDir := startTestDaemon(t, nil)

	created, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir,
		Title:         "原标题",
		Goal:          "测试重命名与活动流回放",
		LeadAgent:     protocol.AgentAntigravity,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.ID

	// Valid rename via PATCH /v1/tasks/{id}.
	renamed, err := cli.RenameTask(ctx, taskID, "  新任务标题  ")
	if err != nil {
		t.Fatalf("RenameTask: %v", err)
	}
	if renamed.Title != "新任务标题" {
		t.Fatalf("expected trimmed title, got %q", renamed.Title)
	}

	// Empty title must return ErrInvalidArgument.
	if _, err := cli.RenameTask(ctx, taskID, "   "); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument on blank title, got %v", err)
	}

	// Missing task must return ErrNotFound.
	if _, err := cli.RenameTask(ctx, "task_missing", "valid"); !protocol.IsCode(err, protocol.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on unknown task, got %v", err)
	}

	// Worker credentials must be rejected with ErrForbidden.
	workerCli := client.New(client.Options{
		SocketPath: srv.SocketPath(), DisableAutoStart: true,
		WorkerID: "w_fake", WorkerToken: "bad-tok",
	})
	defer workerCli.Close()
	if _, err := workerCli.RenameTask(ctx, taskID, "spoof"); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for worker PATCH /v1/tasks/{id}, got %v", err)
	}

	// Snapshot includes updated title.
	snap, err := cli.GetTask(ctx, taskID)
	if err != nil || snap.Task.Title != "新任务标题" {
		t.Fatalf("expected persisted renamed title in snapshot, got %+v (%v)", snap, err)
	}
}

func TestDaemonRestartRecoveryPersistsMergePauseVerifiedSHAAndWaitCursor(t *testing.T) {
	ctx := context.Background()
	dir := testSocketDir(t)
	sockPath := filepath.Join(dir, "restart.sock")
	repoDir := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	initGitRepo(t, repoDir)

	lookPath := fakeLookPath(map[string]string{
		"agy":       "/opt/homebrew/bin/agy",
		"codex":     "/opt/homebrew/bin/codex",
		"codex-acp": "/opt/homebrew/bin/codex-acp",
	})

	startServer := func(rt swarm.Runtime) (*Server, *client.Client) {
		srv, err := NewServer(Config{
			SocketPath:      sockPath,
			StateDir:        dir,
			ConfigDir:       filepath.Join(dir, "cfg"),
			HomeDir:         filepath.Join(dir, "home"),
			Runtime:         rt,
			SSEKeepalive:    200 * time.Millisecond,
			MonitorInterval: -1,
			LookPath:        lookPath,
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		if err := srv.Start(ctx); err != nil {
			t.Fatalf("srv.Start: %v", err)
		}
		cli := client.New(client.Options{
			SocketPath:       sockPath,
			DisableAutoStart: true,
		})
		return srv, cli
	}

	// 1) First daemon instance: create task, verify branch, pause in waiting_merge, consume an earlier board event.
	srv1, cli1 := startServer(noopRuntime{})
	taskResp, err := cli1.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath:  repoDir,
		Title:          "Daemon restart recovery",
		Goal:           "Recover waiting_merge, verified_sha, and wait cursor across daemon restarts",
		LeadAgent:      protocol.AgentAntigravity,
		AllowLeadMerge: false,
		WorktreeMode:   protocol.WorktreeOn,
	})
	if err != nil {
		_ = cli1.Close()
		_ = srv1.Shutdown(ctx)
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := taskResp.Task.ID

	fixer, err := cli1.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "edit file", Worktree: protocol.WorktreeOn,
	})
	if err != nil {
		_ = cli1.Close()
		_ = srv1.Shutdown(ctx)
		t.Fatalf("SpawnWorker fixer: %v", err)
	}
	verifier, err := cli1.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "verify file", Worktree: protocol.WorktreeOff,
	})
	if err != nil {
		_ = cli1.Close()
		_ = srv1.Shutdown(ctx)
		t.Fatalf("SpawnWorker verifier: %v", err)
	}

	// Post and consume one worker->@lead message before restart.
	if _, err := cli1.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: fixer.Worker.Name, Kind: protocol.PostProgress, Recipients: []string{"lead"}, Body: "early note @lead",
	}); err != nil {
		_ = cli1.Close()
		_ = srv1.Shutdown(ctx)
		t.Fatalf("PostMessage early: %v", err)
	}
	wEarly, err := cli1.Wait(ctx, taskID, protocol.WaitRequest{SinceSeq: 0, TimeoutSeconds: 2})
	if err != nil || wEarly.Event.Type != protocol.EventBoardMessage {
		_ = cli1.Close()
		_ = srv1.Shutdown(ctx)
		t.Fatalf("expected early EventBoardMessage, got %+v (%v)", wEarly, err)
	}

	// Commit change in isolated worktree and pass verification -> pauses in waiting_merge (unauthorized).
	if err := os.WriteFile(filepath.Join(fixer.Worker.WorktreePath, "recovered.txt"), []byte("ok\n"), 0o644); err != nil {
		_ = cli1.Close()
		_ = srv1.Shutdown(ctx)
		t.Fatalf("write recovered.txt: %v", err)
	}
	sub, err := cli1.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fixer.Worker.ID, Summary: "added recovered.txt",
	})
	if err != nil || sub.RefSHA == "" {
		_ = cli1.Close()
		_ = srv1.Shutdown(ctx)
		t.Fatalf("SubmitVerify: %+v (%v)", sub, err)
	}
	rep, err := cli1.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixer.Worker.ID, RefSHA: sub.RefSHA,
		Result: protocol.VerifyPass, Summary: "verified ok",
	})
	if err != nil || rep.TaskStatus != protocol.TaskWaitingMerge {
		_ = cli1.Close()
		_ = srv1.Shutdown(ctx)
		t.Fatalf("ReportVerify: %+v (%v)", rep, err)
	}

	// Cleanly shut down first daemon.
	_ = cli1.Close()
	if err := srv1.Shutdown(ctx); err != nil {
		t.Fatalf("srv1.Shutdown: %v", err)
	}

	// 2) Second daemon instance on the SAME StateDir / SQLite DB.
	revived := make(chan string, 4)
	rt2 := &callbackRuntime{
		onOpen: func(cfg swarm.SessionConfig) swarm.WorkerSession {
			return &callbackSession{
				id: nonEmptyStr(cfg.ResumeSessionID, "re-"+cfg.WorkerName),
				onPrompt: func(text string) {
					revived <- cfg.WorkerName + ":" + text
				},
			}
		},
	}
	srv2, cli2 := startServer(rt2)
	defer func() {
		_ = cli2.Close()
		_ = srv2.Shutdown(ctx)
	}()

	// Inbox still shows waiting_merge, and Wait(0) surfaces EventMergeConflict (NOT the already-consumed early board_message!).
	inbox, err := cli2.Inbox(ctx, taskID, protocol.MemberLead)
	if err != nil || len(inbox.WaitingMerge) != 1 || inbox.WaitingMerge[0].Reason != "unauthorized" {
		t.Fatalf("expected persisted waiting_merge after daemon restart, got %+v (%v)", inbox.WaitingMerge, err)
	}
	wAfter, err := cli2.Wait(ctx, taskID, protocol.WaitRequest{SinceSeq: 0, TimeoutSeconds: 2})
	if err != nil || wAfter.Event.Type != protocol.EventMergeConflict || wAfter.Event.Merge == nil || wAfter.Event.Merge.Reason != "unauthorized" {
		t.Fatalf("expected EventMergeConflict(unauthorized) on Wait(0) after restart, got %+v (%v)", wAfter, err)
	}
	// Calling Wait(0) a second time does not replay the same EventMergeConflict.
	wSecond, err := cli2.Wait(ctx, taskID, protocol.WaitRequest{SinceSeq: 0, TimeoutSeconds: 1})
	if err != nil || wSecond.Event.Type != protocol.EventHeartbeat {
		t.Fatalf("expected heartbeat on second Wait(0) after restart, got %+v (%v)", wSecond, err)
	}

	// Mentioning stopped @fixer revives it over HTTP PostMessage!
	if _, err := cli2.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"fixer"}, Body: "@fixer confirm post-restart",
	}); err != nil {
		t.Fatalf("PostMessage @fixer: %v", err)
	}
	select {
	case msg := <-revived:
		if !strings.HasPrefix(msg, "fixer:") || !strings.Contains(msg, "confirm post-restart") {
			t.Fatalf("unexpected revived worker prompt: %q", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stopped fixer did not revive after daemon restart when @mentioned")
	}

	// User authorizes and merges using the persisted verified_sha without needing re-verification!
	allowTrue := true
	merged, err := cli2.Merge(ctx, taskID, protocol.MergeRequest{
		WorkerID:      fixer.Worker.ID,
		Actor:         protocol.MemberUser,
		AllowLeadFlag: &allowTrue,
	})
	if err != nil || !merged.Merged {
		t.Fatalf("expected post-restart merge to succeed, got %+v (%v)", merged, err)
	}
	if data, err := os.ReadFile(filepath.Join(repoDir, "recovered.txt")); err != nil || strings.TrimSpace(string(data)) != "ok" {
		t.Fatalf("expected recovered.txt merged into main repo, got %q (%v)", string(data), err)
	}
}

type callbackRuntime struct {
	onOpen func(cfg swarm.SessionConfig) swarm.WorkerSession
}

func (r *callbackRuntime) OpenSession(_ context.Context, cfg swarm.SessionConfig) (swarm.WorkerSession, error) {
	return r.onOpen(cfg), nil
}

type callbackSession struct {
	id       string
	onPrompt func(text string)
}

func (s *callbackSession) NativeSessionID() string { return s.id }
func (s *callbackSession) DriverName() string      { return "agy" }
func (s *callbackSession) Prompt(_ context.Context, text string) (swarm.TurnResult, error) {
	if s.onPrompt != nil {
		s.onPrompt(text)
	}
	return swarm.TurnResult{StopReason: "end_turn"}, nil
}
func (s *callbackSession) Cancel(context.Context) error { return nil }
func (s *callbackSession) Close() error                 { return nil }

func nonEmptyStr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func TestDaemonSharedWorkspaceSubmitAndVerifyDetectsTamper(t *testing.T) {
	ctx := context.Background()
	_, cli, repoDir := startTestDaemon(t, nil)
	initGitRepo(t, repoDir)

	taskResp, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir,
		Title:         "Shared workspace anchor",
		Goal:          "Verify shared workspace detects post-submit tampering",
		LeadAgent:     protocol.AgentAntigravity,
		WorktreeMode:  protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := taskResp.Task.ID

	fixer, err := cli.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "edit README", Worktree: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatalf("SpawnWorker fixer: %v", err)
	}
	verifier, err := cli.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "verify README", Worktree: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatalf("SpawnWorker verifier: %v", err)
	}

	// Modify a tracked file in shared workspace and submit for verification.
	readmePath := filepath.Join(repoDir, "README.md")
	if err := os.WriteFile(readmePath, []byte("# demo\nv1\n"), 0o644); err != nil {
		t.Fatalf("write README v1: %v", err)
	}
	sub1, err := cli.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fixer.Worker.ID, Summary: "updated README v1",
	})
	if err != nil {
		t.Fatalf("SubmitVerify 1: %v", err)
	}
	if !strings.Contains(sub1.RefSHA, "+patch:") {
		t.Fatalf("expected dirty shared workspace anchor '<HEAD>+patch:<hash>', got %q", sub1.RefSHA)
	}

	// Tampering with tracked file after SubmitVerify must fail ReportVerify with ErrSHADrift.
	if err := os.WriteFile(readmePath, []byte("# demo\nv2-tampered\n"), 0o644); err != nil {
		t.Fatalf("write README v2: %v", err)
	}
	if _, err := cli.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixer.Worker.ID, RefSHA: sub1.RefSHA,
		Result: protocol.VerifyPass, Summary: "should reject tracked tamper",
	}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("expected ErrSHADrift after tracked file tamper, got %v", err)
	}

	// Re-submit anchored to current state, then tamper via new untracked file -> ErrSHADrift.
	sub2, err := cli.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fixer.Worker.ID, Summary: "re-submit v2",
	})
	if err != nil || sub2.RefSHA == sub1.RefSHA {
		t.Fatalf("SubmitVerify 2 expected updated anchor: sub2=%+v err=%v", sub2, err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "extra_untracked.txt"), []byte("sneaky\n"), 0o644); err != nil {
		t.Fatalf("write extra_untracked.txt: %v", err)
	}
	if _, err := cli.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixer.Worker.ID, RefSHA: sub2.RefSHA,
		Result: protocol.VerifyPass, Summary: "should reject untracked tamper",
	}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("expected ErrSHADrift after untracked file tamper, got %v", err)
	}

	// Re-submit anchored with the untracked file and verify untampered -> passes!
	sub3, err := cli.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fixer.Worker.ID, Summary: "submit v3 with extra file",
	})
	if err != nil {
		t.Fatalf("SubmitVerify 3: %v", err)
	}
	rep, err := cli.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixer.Worker.ID, RefSHA: sub3.RefSHA,
		Result: protocol.VerifyPass, Summary: "untampered shared workspace passes",
	})
	if err != nil || rep.Post.Kind != protocol.PostVerifyPass {
		t.Fatalf("expected untampered ReportVerify pass, got %+v (%v)", rep, err)
	}
}

func TestDaemonBoardSeqsApprovalModeAndRemovedRoutes(t *testing.T) {
	ctx := context.Background()
	srv, cli, repoDir := startTestDaemon(t, nil)

	created, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Board Seqs & Routes", Goal: "Verify HTTP surface", LeadAgent: "agy",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.ID

	// 1. SetApprovalMode: only UpdatedBy == "user" is allowed.
	for _, actor := range []string{"", protocol.MemberLead} {
		if _, err := cli.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
			Mode: protocol.ApprovalAlwaysAllow, UpdatedBy: actor,
		}); !protocol.IsCode(err, protocol.ErrForbidden) {
			t.Fatalf("expected ErrForbidden for UpdatedBy=%q, got %v", actor, err)
		}
	}
	modeResp, err := cli.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
		Mode: protocol.ApprovalLeadDelegated, UpdatedBy: protocol.MemberUser,
	})
	if err != nil || modeResp.Task.LeadApprovalMode != protocol.ApprovalLeadDelegated {
		t.Fatalf("expected SetApprovalMode by user to succeed, got %+v (%v)", modeResp, err)
	}

	// 2. GET /board?seqs=... positive and negative cases.
	for i := 1; i <= 3; i++ {
		if _, err := cli.PostMessage(ctx, taskID, protocol.PostMessageRequest{
			AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Body: string(rune('a' + i - 1)),
		}); err != nil {
			t.Fatalf("PostMessage %d: %v", i, err)
		}
	}
	leadBefore, _ := srv.Coordinator().Store().GetMemberCursor(ctx, taskID, protocol.MemberLead)
	seqsResp, err := cli.ListBoard(ctx, taskID, client.ListBoardOptions{
		Seqs:     []int64{3, 1, 3},
		MemberID: protocol.MemberLead,
	})
	if err != nil {
		t.Fatalf("ListBoard(Seqs): %v", err)
	}
	if len(seqsResp.Posts) != 2 || seqsResp.Posts[0].Seq != 1 || seqsResp.Posts[1].Seq != 3 {
		t.Fatalf("unexpected ListBoard(Seqs) posts: %+v", seqsResp.Posts)
	}
	leadAfter, _ := srv.Coordinator().Store().GetMemberCursor(ctx, taskID, protocol.MemberLead)
	if leadAfter.LastReadSeq != leadBefore.LastReadSeq {
		t.Fatalf("GET /board?seqs= must not advance cursor: before=%d after=%d", leadBefore.LastReadSeq, leadAfter.LastReadSeq)
	}

	unixHTTP := &http.Client{
		Transport: &http.Transport{
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(dctx, "unix", srv.SocketPath())
			},
		},
	}
	for _, badQuery := range []string{
		"seqs=",
		"seqs=0",
		"seqs=-1",
		"seqs=1,abc",
		"seqs=1,,2",
		"seqs=1&since_seq=0",
		"seqs=1&limit=10",
	} {
		resp, err := unixHTTP.Get("http://swarxd/v1/tasks/" + taskID + "/board?" + badQuery)
		if err != nil {
			t.Fatalf("GET board?%s failed: %v", badQuery, err)
		}
		var env protocol.ErrorEnvelope
		_ = json.NewDecoder(resp.Body).Decode(&env)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || env.Error == nil || env.Error.Code != protocol.ErrInvalidArgument {
			t.Fatalf("GET board?%s = status %d, err=%+v, want 400 ErrInvalidArgument", badQuery, resp.StatusCode, env.Error)
		}
	}

	// 3. Removed routes return 404, and GET /v1/profiles returns 405 Method Not Allowed.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/v1/tasks/" + taskID + "/cursor", `{"member_id":"lead","last_read_seq":1}`},
	} {
		req, err := http.NewRequestWithContext(ctx, tc.method, "http://swarxd"+tc.path, strings.NewReader(tc.body))
		if err != nil {
			t.Fatalf("NewRequest %s %s: %v", tc.method, tc.path, err)
		}
		resp, err := unixHTTP.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404 for removed route %s %s, got %d", tc.method, tc.path, resp.StatusCode)
		}
	}

	profResp, err := unixHTTP.Get("http://swarxd" + protocol.PathProfiles)
	if err != nil {
		t.Fatalf("GET %s failed: %v", protocol.PathProfiles, err)
	}
	_ = profResp.Body.Close()
	if profResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET %s, got %d", protocol.PathProfiles, profResp.StatusCode)
	}
}

func TestTaskSessionBindingAPIAndSSE(t *testing.T) {
	ctx := context.Background()
	srv, cli, repoDir := startTestDaemon(t, nil)

	created, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir,
		Title:         "Empty shell",
		LeadAgent:     "shell",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.ID

	// Subscribe to SSE before binding so we observe live updates.
	sseCtx, sseCancel := context.WithCancel(ctx)
	defer sseCancel()
	stream, err := cli.SubscribeEvents(sseCtx, client.SubscribeOptions{TaskID: taskID})
	if err != nil {
		t.Fatalf("SubscribeEvents: %v", err)
	}
	defer stream.Close()
	eventsCh := stream.Events()

	// Missing provider must fail with invalid_argument.
	if _, err := cli.BindTaskSession(ctx, taskID, protocol.BindSessionRequest{ExternalSessionID: "s-1"}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for empty provider, got %v", err)
	}

	// Worker-authenticated client must be rejected with ErrForbidden.
	workerCli := client.New(client.Options{
		SocketPath:       srv.SocketPath(),
		DisableAutoStart: true,
		WorkerID:         "w_fake",
		WorkerToken:      "tok_fake",
	})
	defer workerCli.Close()
	if _, err := workerCli.BindTaskSession(ctx, taskID, protocol.BindSessionRequest{Provider: "mycli"}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for worker bind attempt, got %v", err)
	}

	// Bind a non-Codex custom CLI session.
	resp, err := cli.BindTaskSession(ctx, taskID, protocol.BindSessionRequest{
		Provider:          "mycli",
		ExternalSessionID: "ext-42",
		PTYSessionID:      "pty_abc",
		Cwd:               repoDir,
		ResumeArgv:        []string{"mycli", "resume", "ext-42"},
	})
	if err != nil {
		t.Fatalf("BindTaskSession: %v", err)
	}
	if resp.Binding.Provider != "mycli" || resp.Binding.ExternalSessionID != "ext-42" || resp.Binding.PTYSessionID != "pty_abc" {
		t.Fatalf("unexpected bind response: %+v", resp.Binding)
	}

	// Snapshot must expose the binding.
	snap, err := cli.GetTask(ctx, taskID)
	if err != nil || snap.SessionBinding == nil {
		t.Fatalf("expected SessionBinding in TaskSnapshot, got %+v (%v)", snap, err)
	}
	if snap.SessionBinding.Provider != "mycli" || len(snap.SessionBinding.ResumeArgv) != 3 || snap.SessionBinding.ResumeArgv[2] != "ext-42" {
		t.Fatalf("unexpected snapshot binding: %+v", snap.SessionBinding)
	}

	// SSE must have pushed StreamTaskUpdated.
	waitTaskUpdated := func(label string) {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			select {
			case ev := <-eventsCh:
				if ev.Type == protocol.StreamTaskUpdated && ev.TaskID == taskID {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for StreamTaskUpdated (%s)", label)
			}
		}
	}
	waitTaskUpdated("bind")

	// Clear the binding and verify both snapshot and SSE update.
	if err := cli.ClearTaskSessionBinding(ctx, taskID); err != nil {
		t.Fatalf("ClearTaskSessionBinding: %v", err)
	}
	waitTaskUpdated("clear")
	snapAfter, err := cli.GetTask(ctx, taskID)
	if err != nil || snapAfter.SessionBinding != nil {
		t.Fatalf("expected SessionBinding cleared in TaskSnapshot, got %+v (%v)", snapAfter.SessionBinding, err)
	}
}
