package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/mcp"
	"github.com/a1yamino/swarx/internal/profile"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/swarm"
	"github.com/a1yamino/swarx/internal/testutil"
)

func testSocketDir(t *testing.T) string {
	t.Helper()
	return testutil.ShortTempDir(t, "oswd-*")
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

type testHarness struct {
	t    *testing.T
	srv  *Server
	lead *client.Client
	repo string
}

func newHarness(t *testing.T, extraCfg func(*Config)) *testHarness {
	t.Helper()
	srv, cli, repo := startTestDaemon(t, extraCfg)
	return &testHarness{t: t, srv: srv, lead: cli, repo: repo}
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
	testutil.NoError(t, err, "NewServer")
	testutil.NoError(t, srv.Start(context.Background()), "srv.Start")
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	cli := client.New(client.Options{SocketPath: sockPath, DisableAutoStart: true})
	t.Cleanup(func() { _ = cli.Close() })
	return srv, cli, repoDir
}

func (h *testHarness) client(opts client.Options) *client.Client {
	h.t.Helper()
	opts.SocketPath = h.srv.SocketPath()
	opts.DisableAutoStart = true
	cli := client.New(opts)
	h.t.Cleanup(func() { _ = cli.Close() })
	return cli
}

func (h *testHarness) userClient() *client.Client {
	return h.client(client.Options{InteractiveUser: true})
}

func (h *testHarness) leadClient(source string) *client.Client {
	return h.client(client.Options{LeadSource: source})
}

func (h *testHarness) workerClient(workerID string) (*client.Client, string) {
	h.t.Helper()
	tok, ok := h.srv.Coordinator().WorkerToken(workerID)
	if !ok {
		h.t.Fatalf("missing worker token for %q", workerID)
	}
	return h.client(client.Options{WorkerID: workerID, WorkerToken: tok}), tok
}

func (h *testHarness) createTask(req protocol.CreateTaskRequest) protocol.Task {
	h.t.Helper()
	if req.WorkspacePath == "" {
		req.WorkspacePath = h.repo
	}
	if req.LeadAgent == "" {
		req.LeadAgent = protocol.AgentAntigravity
	}
	resp, err := h.lead.CreateTask(h.t.Context(), req)
	testutil.NoError(h.t, err, "CreateTask")
	return resp.Task
}

func (h *testHarness) spawnWorker(taskID string, req protocol.SpawnWorkerRequest) (protocol.SpawnWorkerResponse, *client.Client, string) {
	h.t.Helper()
	if req.ProfileID == "" && req.Agent == "" {
		req.ProfileID = "self"
	}
	resp, err := h.lead.SpawnWorker(h.t.Context(), taskID, req)
	testutil.NoError(h.t, err, "SpawnWorker "+req.Name)
	cli, tok := h.workerClient(resp.Worker.ID)
	return *resp, cli, tok
}

func (h *testHarness) restart(tweak func(*Config)) *Server {
	h.t.Helper()
	cfg := h.srv.cfg
	if tweak != nil {
		tweak(&cfg)
	}
	testutil.NoError(h.t, h.srv.Shutdown(context.Background()), "Shutdown before restart")
	restarted, err := NewServer(cfg)
	testutil.NoError(h.t, err, "NewServer restart")
	testutil.NoError(h.t, restarted.Start(context.Background()), "Start restart")
	h.t.Cleanup(func() { _ = restarted.Shutdown(context.Background()) })
	h.srv = restarted
	return restarted
}

func (h *testHarness) initGit() {
	h.t.Helper()
	initGitRepo(h.t, h.repo)
}

func (h *testHarness) writeFile(relPath, content string) {
	h.t.Helper()
	p := relPath
	if !filepath.IsAbs(p) {
		p = filepath.Join(h.repo, relPath)
	}
	testutil.NoError(h.t, os.MkdirAll(filepath.Dir(p), 0o755))
	testutil.NoError(h.t, os.WriteFile(p, []byte(content), 0o644))
}

func (h *testHarness) waitIdle(taskID, name string, minSeq int64) {
	h.t.Helper()
	ctx := h.t.Context()
	deadline := time.Now().Add(4 * time.Second)
	for {
		cursor, err := h.srv.store.GetMemberCursor(ctx, taskID, name)
		testutil.NoError(h.t, err)
		w, err := h.srv.store.GetWorkerByName(ctx, taskID, name)
		testutil.NoError(h.t, err)
		if cursor.LastProcessedSeq >= minSeq && w.Status == protocol.WorkerIdle {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("@%s did not consume #%d and idle: cursor=%d status=%s", name, minSeq, cursor.LastProcessedSeq, w.Status)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *testHarness) waitAllIdle(taskID string) {
	h.t.Helper()
	ctx := h.t.Context()
	deadline := time.Now().Add(3 * time.Second)
	for {
		state, err := h.lead.GetTask(ctx, taskID)
		testutil.NoError(h.t, err)
		active := false
		for _, w := range state.Workers {
			active = active || w.Status.Active() || w.Status.Blocked()
		}
		if !active {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("workers did not finish: %+v", state.Workers)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func callWorkerMCP(t *testing.T, srv *mcp.Server, tool string, args, dst any) {
	t.Helper()
	req, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	})
	testutil.NoError(t, err)
	raw, _ := srv.HandleMessage(t.Context(), req)
	var reply struct {
		Result mcp.CallToolResult `json:"result"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil || reply.Result.IsError || len(reply.Result.Content) != 1 {
		t.Fatalf("%s failed: %s (%v)", tool, raw, err)
	}
	testutil.NoError(t, json.Unmarshal([]byte(reply.Result.Content[0].Text), dst))
}

func runGitInDir(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@local",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@local",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	runGitInDir(t, dir, "init", "-b", "main")
	testutil.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# demo\n"), 0o644), "write README")
	runGitInDir(t, dir, "add", "README.md")
	runGitInDir(t, dir, "commit", "-m", "initial commit")
}
