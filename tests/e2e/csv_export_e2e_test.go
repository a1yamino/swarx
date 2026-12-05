package e2e_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/a1yamino/swarx/internal/acp"
	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/daemon"
	"github.com/a1yamino/swarx/internal/mcp"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/swarm"
	"github.com/a1yamino/swarx/internal/testutil"
	"github.com/a1yamino/swarx/internal/worktree"
	"github.com/a1yamino/swarx/tests/fakeacp"
)

// e2eWorkerHandler handles one scripted ACP worker turn using real MCP worker
// tools backed by the running swarxd server.
type e2eWorkerHandler func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error)

// e2eRig wires together a real daemon.Server over Unix socket, real SQLite WAL
// store, real worktree.Manager, real ptyhost, real client.Client, real Lead and
// Worker mcp.Server instances, and deterministic acp + fakeacp runtimes.
type e2eRig struct {
	t        *testing.T
	sockPath string
	repoDir  string

	srv *daemon.Server
	cli *client.Client

	mu          sync.Mutex
	workerCreds map[string]workerCreds // workerID -> token/task
	handlers    map[string]e2eWorkerHandler
	piCalled    atomic.Bool
	claudeCalls atomic.Bool
}

type workerCreds struct {
	taskID      string
	workerToken string
}

type e2eRigOptions struct {
	CopyCSVFixture  bool
	SkipGitInit     bool
	MonitorInterval time.Duration
	Handlers        map[string]e2eWorkerHandler // keyed by worker Name (or "*")
}

func newE2ERig(t *testing.T, opts e2eRigOptions) *e2eRig {
	t.Helper()

	sockDir := testutil.ShortTempDir(t, "oswe2e-*")

	rootDir := t.TempDir()
	repoDir := filepath.Join(rootDir, "repo")
	stateDir := filepath.Join(rootDir, "state")
	configDir := filepath.Join(rootDir, "config")
	homeDir := filepath.Join(rootDir, "home")
	wtRoot := filepath.Join(rootDir, "worktrees")
	for _, d := range []string{repoDir, stateDir, configDir, homeDir, wtRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	if opts.CopyCSVFixture {
		testutil.NoError(t, os.CopyFS(repoDir, os.DirFS(filepath.Join("fixtures", "csv-export"))))
	} else {
		testutil.NoError(t, os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# e2e\n"), 0o644), "write README")
	}
	if !opts.SkipGitInit {
		initGitRepo(t, repoDir)
	}

	rig := &e2eRig{
		t:           t,
		sockPath:    filepath.Join(sockDir, "d.sock"),
		repoDir:     repoDir,
		workerCreds: make(map[string]workerCreds),
		handlers:    opts.Handlers,
	}

	// Build a deterministic LookPath that advertises agy, codex, codex-acp AND
	// unauthorized pi/claude binaries so we can prove pi/claude are never
	// auto-authorized or invoked.
	lookPath := func(file string) (string, error) {
		switch file {
		case "agy":
			return "/opt/homebrew/bin/agy", nil
		case "codex":
			return "/opt/homebrew/bin/codex", nil
		case "codex-acp":
			return "/opt/homebrew/bin/codex-acp", nil
		case "pi":
			return "/usr/local/bin/pi", nil
		case "claude":
			return "/usr/local/bin/claude", nil
		default:
			return "", errors.New("not found: " + file)
		}
	}

	reg := acp.NewRegistry()
	registerFake := func(adapter acp.Adapter, dialect fakeacp.Dialect) {
		drv := acp.NewACPDriver(
			adapter,
			acp.WithLookPath(lookPath),
			acp.WithTransportFactory(func(_ context.Context, spec acp.SessionSpec) (acp.Transport, error) {
				fs := fakeacp.NewServer(fakeacp.Config{
					Dialect: dialect,
					OnTurn: func(ctx context.Context, tc *fakeacp.TurnContext) (sdk.PromptResponse, error) {
						return rig.dispatchTurn(ctx, spec.WorkerID, tc)
					},
				})
				return fakeacp.NewPipeTransport(fs), nil
			}),
		)
		if err := reg.Register(drv); err != nil {
			t.Fatalf("register driver %s: %v", adapter.Name(), err)
		}
	}
	registerFake(acp.NewAntigravityAdapter(acp.AntigravityOptions{}), fakeacp.DialectAntigravity)
	registerFake(acp.NewCodexAdapter(acp.CodexOptions{}), fakeacp.DialectCodex)

	// Guard against ever invoking unauthorized drivers.
	registerUnauthorizedGuard := func(name string, flag *atomic.Bool) {
		_ = reg.Register(acp.NewACPDriver(
			acp.NewCustomAdapter(acp.CustomAdapterConfig{Name: name, Binary: name}),
			acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
				flag.Store(true)
				return nil, fmt.Errorf("unauthorized CLI %s must never be executed", name)
			}),
		))
	}
	registerUnauthorizedGuard("pi", &rig.piCalled)
	registerUnauthorizedGuard("claude", &rig.claudeCalls)

	pool := acp.NewClientPool(reg)

	monInterval := opts.MonitorInterval
	if monInterval == 0 {
		monInterval = -1
	}

	srv, err := daemon.NewServer(daemon.Config{
		SocketPath:         rig.sockPath,
		StateDir:           stateDir,
		ConfigDir:          configDir,
		GlobalProfilesPath: filepath.Join(configDir, "profiles.yaml"),
		GlobalPolicyPath:   filepath.Join(configDir, "policy.yaml"),
		HomeDir:            homeDir,
		LookPath:           lookPath,
		ACPPool:            pool,
		Worktree:           daemon.NewWorktreeManager(worktree.WithWorktreeRoot(wtRoot)),
		MonitorInterval:    monInterval,
		SSEKeepalive:       250 * time.Millisecond,
		DefaultWaitTimeout: 5 * time.Second,
		WorkerMCPConfig: func(taskID, workerID, workerToken string) []swarm.MCPServerConfig {
			rig.mu.Lock()
			rig.workerCreds[workerID] = workerCreds{
				taskID:      taskID,
				workerToken: workerToken,
			}
			rig.mu.Unlock()
			return []swarm.MCPServerConfig{
				{
					Name:    "swarx",
					Command: "in-process-mcp-worker",
					Args:    []string{"--task", taskID, "--worker", workerID},
					Env: map[string]string{
						"SWARX_SOCKET":       rig.sockPath,
						"SWARX_WORKER_TOKEN": workerToken,
					},
				},
			}
		},
	})
	testutil.NoError(t, err, "daemon.NewServer")
	testutil.NoError(t, srv.Start(context.Background()), "daemon.Start")
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
	})

	cli := client.New(client.Options{
		SocketPath:       rig.sockPath,
		DisableAutoStart: true,
		RequestTimeout:   15 * time.Second,
	})
	t.Cleanup(func() { _ = cli.Close() })

	rig.srv = srv
	rig.cli = cli
	return rig
}

func (r *e2eRig) dispatchTurn(ctx context.Context, workerID string, tc *fakeacp.TurnContext) (sdk.PromptResponse, error) {
	w, err := r.srv.Coordinator().Store().GetWorker(context.Background(), workerID)
	if err != nil {
		return sdk.PromptResponse{}, err
	}

	r.mu.Lock()
	creds := r.workerCreds[workerID]
	handler := r.handlers[w.Name]
	if handler == nil {
		handler = r.handlers["*"]
	}
	r.mu.Unlock()

	if creds.workerToken == "" {
		if tok, ok := r.srv.Coordinator().WorkerToken(workerID); ok {
			creds = workerCreds{taskID: w.TaskID, workerToken: tok}
		}
	}

	wmcp := startWorkerMCP(r.t, r.sockPath, creds.taskID, workerID, creds.workerToken)
	defer wmcp.close()

	if handler == nil {
		return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
	}
	return handler(ctx, tc, wmcp)
}

func (r *e2eRig) newLeadMCP() *mcpSession {
	r.t.Helper()
	srv, err := mcp.NewServer(r.cli, mcp.Config{
		Mode:                 mcp.ModeLead,
		DefaultWorkspacePath: r.repoDir,
		DefaultLeadAgent:     protocol.AgentAntigravity,
	})
	if err != nil {
		r.t.Fatalf("mcp.NewServer(lead): %v", err)
	}
	return startMCPSession(r.t, srv.Serve)
}

func (r *e2eRig) createTask(lead *mcpSession, title, goal string, options map[string]any) string {
	r.t.Helper()
	args := map[string]any{"workspace_path": r.repoDir, "lead_agent": "agy", "title": title, "goal": goal}
	maps.Copy(args, options)
	var created protocol.CreateTaskResponse
	lead.callTool("swarm_create_task", args, &created)
	return created.Task.ID
}

func (m *mcpSession) waitEvent(taskID string, since int64, seconds int) protocol.WaitEvent {
	m.T.Helper()
	var resp protocol.WaitResponse
	m.callTool("swarm_wait", map[string]any{
		"task_id": taskID, "since_seq": since, "timeout_seconds": seconds,
	}, &resp)
	return resp.Event
}

func (m *mcpSession) waitForEvent(taskID string, kind protocol.WaitEventType, duration time.Duration, heartbeatSeconds int, onHeartbeat func()) (protocol.WaitEvent, int64) {
	m.T.Helper()
	deadline := time.Now().Add(duration)
	var cursor int64
	for time.Now().Before(deadline) {
		event := m.waitEvent(taskID, cursor, heartbeatSeconds)
		cursor = max(cursor, event.Seq)
		if event.Type == kind {
			return event, cursor
		}
		if onHeartbeat != nil && event.Type == protocol.EventHeartbeat {
			onHeartbeat()
		}
	}
	return protocol.WaitEvent{}, cursor
}

func (r *e2eRig) failIfWorkerFailed(ctx context.Context, taskID string) {
	r.t.Helper()
	if snap, err := r.cli.GetTask(ctx, taskID); err == nil {
		for _, worker := range snap.Workers {
			if worker.Status == protocol.WorkerFailed {
				r.t.Fatalf("worker %s failed: %s", worker.Name, worker.LastError)
			}
		}
	}
}

func (r *e2eRig) waitForIdle(ctx context.Context, taskID, desc string, workerIDs ...string) {
	r.t.Helper()
	waitUntilE2E(r.t, 5*time.Second, desc, func() bool {
		snap, err := r.cli.GetTask(ctx, taskID)
		if err != nil {
			return false
		}
		for _, id := range workerIDs {
			if workerStatusByID(snap.Workers, id) != protocol.WorkerIdle {
				return false
			}
		}
		return true
	})
}

func (r *e2eRig) setUserApprovalMode(ctx context.Context, taskID string, mode protocol.ApprovalMode) *protocol.SetApprovalModeResponse {
	r.t.Helper()
	resp, err := r.cli.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
		Mode: mode, UpdatedBy: protocol.MemberUser,
	})
	if err != nil {
		r.t.Fatalf("user SetApprovalMode(%s): %v", mode, err)
	}
	return resp
}

func (r *e2eRig) exportArtifacts(taskID, label string) string {
	r.t.Helper()
	baseDir := strings.TrimSpace(os.Getenv("SWARX_E2E_ARTIFACT_DIR"))
	if baseDir == "" {
		baseDir = r.t.TempDir()
	}
	outDir := filepath.Join(baseDir, label)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		r.t.Fatalf("mkdir artifact dir: %v", err)
	}

	// Copy SQLite WAL DB snapshot (flush WAL via checkpoint first).
	_, _ = r.srv.Coordinator().Store().DB().Exec("PRAGMA wal_checkpoint(TRUNCATE);")
	dbBytes, err := os.ReadFile(r.srv.DBPath())
	if err != nil {
		r.t.Fatalf("read sqlite db: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "state.db"), dbBytes, 0o644); err != nil {
		r.t.Fatalf("write state.db artifact: %v", err)
	}

	board, err := r.cli.ListBoard(context.Background(), taskID, client.ListBoardOptions{})
	if err != nil {
		r.t.Fatalf("ListBoard for artifact: %v", err)
	}
	writeJSONFile(r.t, filepath.Join(outDir, "board.json"), board)

	perms, err := r.cli.ListPermissions(context.Background(), taskID, false)
	if err != nil {
		r.t.Fatalf("ListPermissions for artifact: %v", err)
	}
	writeJSONFile(r.t, filepath.Join(outDir, "permissions.json"), perms)

	snap, err := r.cli.GetTask(context.Background(), taskID)
	if err != nil {
		r.t.Fatalf("GetTask for artifact: %v", err)
	}
	writeJSONFile(r.t, filepath.Join(outDir, "snapshot.json"), snap)

	return outDir
}

// --- Real JSON-RPC 2.0 stdio MCP client harness ---

type mcpSession struct {
	*testutil.RPCPeer[map[string]any]
	mu     sync.Mutex
	nextID int
}

func startWorkerMCP(t *testing.T, sockPath, taskID, workerID, workerToken string) *mcpSession {
	t.Helper()
	wcli := client.New(client.Options{
		SocketPath:       sockPath,
		DisableAutoStart: true,
		WorkerID:         workerID,
		WorkerToken:      workerToken,
		RequestTimeout:   10 * time.Second,
	})
	srv, err := mcp.NewServer(wcli, mcp.Config{
		Mode:        mcp.ModeWorker,
		TaskID:      taskID,
		WorkerID:    workerID,
		WorkerToken: workerToken,
	})
	if err != nil {
		_ = wcli.Close()
		t.Fatalf("mcp.NewServer(worker): %v", err)
	}
	return startMCPSession(t, func(ctx context.Context, in io.Reader, out io.Writer) error {
		defer wcli.Close()
		return srv.Serve(ctx, in, out)
	})
}

func startMCPSession(t *testing.T, serve testutil.StdioServer) *mcpSession {
	t.Helper()
	s := &mcpSession{RPCPeer: testutil.StartRPC[map[string]any](t, serve, 3*time.Second)}
	s.initialize()
	return s
}

func (m *mcpSession) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Close()
}

func (m *mcpSession) initialize() {
	m.T.Helper()
	resp := m.rpc("initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"clientInfo":      map[string]any{"name": "e2e-harness", "version": "1.0.0"},
	})
	if resp["error"] != nil {
		m.T.Fatalf("mcp initialize error: %v", resp["error"])
	}
}

func (m *mcpSession) rpc(method string, params any) map[string]any {
	m.T.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	m.Send(map[string]any{"jsonrpc": "2.0", "id": m.nextID, "method": method, "params": params})
	return m.Receive()
}

func (m *mcpSession) listTools() []string {
	m.T.Helper()
	resp := m.rpc("tools/list", map[string]any{})
	if resp["error"] != nil {
		m.T.Fatalf("tools/list error: %v", resp["error"])
	}
	res := resp["result"].(map[string]any)
	tools := res["tools"].([]any)
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		names = append(names, raw.(map[string]any)["name"].(string))
	}
	return names
}

func (m *mcpSession) callRaw(name string, args map[string]any) map[string]any {
	m.T.Helper()
	return m.rpc("tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
}

func (m *mcpSession) callTool(name string, args map[string]any, dst any) {
	m.T.Helper()
	resp := m.callRaw(name, args)
	if resp["error"] != nil {
		m.T.Fatalf("mcp %s rpc error: %v", name, resp["error"])
	}
	res, ok := resp["result"].(map[string]any)
	if !ok {
		m.T.Fatalf("mcp %s invalid result: %#v", name, resp["result"])
	}
	if isErr, _ := res["isError"].(bool); isErr {
		m.T.Fatalf("mcp %s returned tool error: %v", name, res["content"])
	}
	content := res["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)
	if dst != nil {
		if err := json.Unmarshal([]byte(text), dst); err != nil {
			m.T.Fatalf("unmarshal mcp %s payload: %v\npayload: %s", name, err, text)
		}
	}
}

func callMCP[T any](session *mcpSession, tool string, args map[string]any) T {
	session.T.Helper()
	var result T
	session.callTool(tool, args, &result)
	return result
}

func (m *mcpSession) postToBoard(taskID, body string, recipients ...string) protocol.PostMessageResponse {
	m.T.Helper()
	args := map[string]any{"task_id": taskID, "body": body}
	if len(recipients) > 0 {
		args["recipients"] = recipients
	}
	return callMCP[protocol.PostMessageResponse](m, "swarm_post", args)
}

func (m *mcpSession) completeTask(taskID, summary string) protocol.Task {
	m.T.Helper()
	return callMCP[protocol.Task](m, "swarm_complete", map[string]any{"task_id": taskID, "summary": summary})
}

func (m *mcpSession) readWorkerBoard(seqs ...int64) []protocol.BoardPost {
	m.T.Helper()
	args := make(map[string]any)
	if len(seqs) > 0 {
		args["seqs"] = seqs
	}
	return callMCP[protocol.ListBoardResponse](m, "worker_read_board", args).Posts
}

func (m *mcpSession) workerDiff(targetID string) protocol.DiffResponse {
	m.T.Helper()
	return callMCP[protocol.DiffResponse](m, "worker_diff", map[string]any{"target_id": targetID})
}

func (m *mcpSession) submitForVerification(summary, commit string, samples, commands []string) protocol.SubmitVerifyResponse {
	m.T.Helper()
	args := map[string]any{"summary": summary, "verifiers": []string{"verifier"}}
	if commit != "" {
		args["commit_message"] = commit
	}
	if samples != nil {
		args["sample_paths"] = samples
	}
	if commands != nil {
		args["verify_commands"] = commands
	}
	return callMCP[protocol.SubmitVerifyResponse](m, "worker_submit_verify", args)
}

type e2eAssignment struct {
	name, brief string
	role        protocol.WorkerRole
	profile     string
	worktree    protocol.WorktreeMode
}

func spawnArgs(taskID string, assignment e2eAssignment) map[string]any {
	profile := assignment.profile
	if profile == "" {
		profile = "self"
	}
	args := map[string]any{
		"task_id": taskID, "name": assignment.name, "role": assignment.role,
		"profile_id": profile, "brief": assignment.brief,
	}
	if assignment.worktree != "" {
		args["worktree"] = assignment.worktree
	}
	return args
}

func (m *mcpSession) spawn(taskID string, assignment e2eAssignment) protocol.SpawnWorkerResponse {
	m.T.Helper()
	return callMCP[protocol.SpawnWorkerResponse](m, "swarm_spawn", spawnArgs(taskID, assignment))
}

// --- E2E Tests ---

// The first revision fixes the extra empty line; the second also fixes RFC 4180 quoting.
const partialCSVFix = `package csvexport

import (
	"fmt"
	"io"
	"strings"
)

func Export(w io.Writer, orders []Order) error {
	var b strings.Builder
	b.WriteString(Header)
	b.WriteString("\n")
	for _, o := range orders {
		fmt.Fprintf(&b, "%d,%s,%s\n", o.ID, o.Customer, FormatAmount(o.AmountCents))
	}
	_, err := io.WriteString(w, b.String())
	return err
}

`

const completeCSVFix = `package csvexport

import (
	"encoding/csv"
	"io"
	"strconv"
	"strings"
)

func Export(w io.Writer, orders []Order) error {
	cw := csv.NewWriter(w)
	if err := cw.Write(strings.Split(Header, ",")); err != nil {
		return err
	}
	for _, o := range orders {
		if err := cw.Write([]string{strconv.Itoa(o.ID), o.Customer, FormatAmount(o.AmountCents)}); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

`

func TestE2ECSVExportFullLifecycleAndSafeMerge(t *testing.T) {
	ctx := context.Background()

	var (
		fixerNativeSIDs []string
		fixerTurn2Text  string
		submittedSHAs   []string
		submittedSeqs   []int64
		workerToolsSeen []string
		mu              sync.Mutex
	)

	handlers := map[string]e2eWorkerHandler{
		"fixer": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
			mu.Lock()
			fixerNativeSIDs = append(fixerNativeSIDs, string(tc.SessionID))
			mu.Unlock()

			// Verify worker MCP strictly rejects privileged swarm_* calls!
			privResp := wmcp.callRaw("swarm_complete", map[string]any{"task_id": "any", "summary": "bypass"})
			if privResp["error"] == nil {
				return sdk.PromptResponse{}, fmt.Errorf("worker MCP allowed privileged swarm_complete call")
			}

			source := completeCSVFix
			summary := "Use encoding/csv for full RFC 4180 escaping; verified locally"
			commit := "fix(csv): escape commas and double quotes per RFC 4180"
			if tc.Turn == 1 {
				tools := wmcp.listTools()
				mu.Lock()
				workerToolsSeen = append([]string(nil), tools...)
				mu.Unlock()

				source = partialCSVFix
				summary = "Fixed empty orders trailing blank line; ready for verification"
				commit = "fix(csv): handle empty orders slice"
			} else {
				// Verification failure must wake the original fixer with the first submission.
				mu.Lock()
				fixerTurn2Text = tc.PromptText
				mu.Unlock()
				if !strings.Contains(tc.PromptText, "submit_post_seq: #") {
					return sdk.PromptResponse{}, fmt.Errorf("expected verify_fail wakeup prompt to contain submit_post_seq: #, got:\n%s", tc.PromptText)
				}
			}
			if err := os.WriteFile(filepath.Join(tc.Cwd, "exporter.go"), []byte(source), 0o644); err != nil {
				return sdk.PromptResponse{}, err
			}
			sub := wmcp.submitForVerification(summary, commit, []string{"exporter_test.go"}, []string{"go test ./..."})
			mu.Lock()
			submittedSHAs = append(submittedSHAs, sub.RefSHA)
			submittedSeqs = append(submittedSeqs, sub.Post.Seq)
			mu.Unlock()
			return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
		},
		"verifier": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
			if !strings.Contains(tc.PromptText, "[submit_verify]") {
				for _, want := range []string{"worker_diff", "worker_read_board", "submit_post_seq"} {
					if !strings.Contains(tc.PromptText, want) {
						return sdk.PromptResponse{}, fmt.Errorf("verifier initial prompt missing %q:\n%s", want, tc.PromptText)
					}
				}
				return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
			}

			// 1) Inspect structured metadata directly in verifier's wakeup tc.PromptText.
			submitSeq, ok := extractPromptSeq(rePromptSubmitSeq, tc.PromptText)
			if !ok || submitSeq <= 0 {
				return sdk.PromptResponse{}, fmt.Errorf("verifier wakeup prompt missing #<seq> [submit_verify]:\n%s", tc.PromptText)
			}
			for _, want := range []string{
				"author_worker_id: ",
				"worktree_path: ",
				"branch_name: ",
				"sample_paths: exporter_test.go",
				"verify_commands: go test ./...",
				"ref_sha=",
			} {
				if !strings.Contains(tc.PromptText, want) {
					return sdk.PromptResponse{}, fmt.Errorf("verifier wakeup prompt missing %q:\n%s", want, tc.PromptText)
				}
			}
			promptAuthorID := extractPromptMetaField(tc.PromptText, "author_worker_id")
			promptWT := extractPromptMetaField(tc.PromptText, "worktree_path")
			promptBranch := extractPromptMetaField(tc.PromptText, "branch_name")
			promptSamples := extractPromptMetaField(tc.PromptText, "sample_paths")
			promptCmds := extractPromptMetaField(tc.PromptText, "verify_commands")
			if promptAuthorID == "" || promptWT == "" || promptBranch == "" || promptSamples == "" || promptCmds == "" {
				return sdk.PromptResponse{}, fmt.Errorf("verifier prompt metadata incomplete: author=%q wt=%q branch=%q samples=%q cmds=%q",
					promptAuthorID, promptWT, promptBranch, promptSamples, promptCmds)
			}

			// 2) Fetch the exact submit_verify post via worker_read_board(seqs) and diff via worker_diff(target_id).
			posts := wmcp.readWorkerBoard(submitSeq)
			if len(posts) != 1 || posts[0].Seq != submitSeq || posts[0].Kind != protocol.PostSubmitVerify {
				return sdk.PromptResponse{}, fmt.Errorf("worker_read_board(seqs=[%d]) returned unexpected posts: %+v", submitSeq, posts)
			}
			subPost := posts[0]
			targetID := subPost.MetaString("author_worker_id")
			wtPath := subPost.MetaString("worktree_path")
			branchName := subPost.MetaString("branch_name")
			samplePaths := subPost.MetaStrings("sample_paths")
			verifyCmds := subPost.MetaStrings("verify_commands")
			if targetID != promptAuthorID || wtPath != promptWT || branchName != promptBranch {
				return sdk.PromptResponse{}, fmt.Errorf("prompt vs board metadata mismatch: prompt=(%s,%s,%s) board=(%s,%s,%s)",
					promptAuthorID, promptWT, promptBranch, targetID, wtPath, branchName)
			}
			if len(samplePaths) == 0 || len(verifyCmds) == 0 || subPost.RefSHA == "" {
				return sdk.PromptResponse{}, fmt.Errorf("submit_verify #%d missing sample_paths/verify_commands/ref_sha: %+v", submitSeq, subPost)
			}

			diffResp := wmcp.workerDiff(targetID)
			if len(diffResp.Diffs) != 1 {
				return sdk.PromptResponse{}, fmt.Errorf("worker_diff(target_id=%q) expected 1 diff, got %d", targetID, len(diffResp.Diffs))
			}
			diff := diffResp.Diffs[0]
			if diff.WorkerID != targetID || diff.HeadSHA != subPost.RefSHA || len(diff.ChangedFiles) == 0 || strings.TrimSpace(diff.Patch) == "" {
				return sdk.PromptResponse{}, fmt.Errorf("worker_diff returned incomplete diff: %+v", diff)
			}
			if !slices.Contains(diff.ChangedFiles, "exporter.go") {
				return sdk.PromptResponse{}, fmt.Errorf("expected exporter.go in worker_diff changed_files, got %v", diff.ChangedFiles)
			}

			// 3) Inspect sample_paths and execute verify_commands in worktree_path from metadata (NO closure shared var).
			testOut, passed, err := verifyFixtureFiles(wtPath, samplePaths, verifyCmds[0])
			if err != nil {
				return sdk.PromptResponse{}, err
			}

			// Record the verdict against the exact submitted revision.
			args := map[string]any{
				"target_id": targetID, "ref_sha": subPost.RefSHA, "submit_post_seq": submitSeq,
				"result": "pass", "summary": "All csvexport unit & RFC 4180 round-trip tests passed at " + subPost.RefSHA,
			}
			if !passed {
				args["result"] = "fail"
				args["summary"] = "RFC 4180 escaping still failing in " + subPost.RefSHA
				args["failed_tests"] = []string{"TestExportEscapesSpecialCharacters"}
				args["repro_steps"] = "cd " + wtPath + " && " + verifyCmds[0] + "\n" + testOut
			}
			rep := callMCP[protocol.ReportVerifyResponse](wmcp, "worker_report_verify", args)
			if gotSeq := rep.Post.MetaInt64("submit_post_seq"); gotSeq != submitSeq {
				return sdk.PromptResponse{}, fmt.Errorf("expected %s verdict metadata submit_post_seq=%d, got %d (%+v)", args["result"], submitSeq, gotSeq, rep.Post.Metadata)
			}
			return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
		},
	}

	rig := newE2ERig(t, e2eRigOptions{
		CopyCSVFixture: true,
		Handlers:       handlers,
	})

	// Precondition: fixture repo tests MUST fail initially on the two deliberate bugs.
	initOut, initOK := runGoTest(rig.repoDir)
	if initOK {
		t.Fatalf("expected initial csv-export fixture tests to fail, but passed:\n%s", initOut)
	}
	if !strings.Contains(initOut, "TestExportEmptyOrdersWritesOnlyHeader") || !strings.Contains(initOut, "TestExportEscapesSpecialCharacters") {
		t.Fatalf("unexpected initial fixture failure output:\n%s", initOut)
	}

	lead := rig.newLeadMCP()
	defer lead.close()

	// Verify the Lead MCP catalog includes direct assignment and excludes removed and worker tools.
	leadTools := lead.listTools()
	if len(leadTools) != 15 {
		t.Fatalf("expected 15 lead tools, got %d: %v", len(leadTools), leadTools)
	}
	for _, required := range []string{"swarm_list_profiles", "swarm_assign", "swarm_complete", "swarm_reopen", "swarm_worker"} {
		if !slices.Contains(leadTools, required) {
			t.Fatalf("lead MCP lacks %q: %v", required, leadTools)
		}
	}
	for _, removed := range []string{"swarm_set_approval_mode", "swarm_stop", "swarm_retry", "swarm_switch_profile"} {
		if slices.Contains(leadTools, removed) {
			t.Fatalf("removed lead tool %q must not be exposed: %v", removed, leadTools)
		}
	}
	for _, toolName := range leadTools {
		if strings.HasPrefix(toolName, "worker_") {
			t.Fatalf("lead MCP leaked worker tool %q: %v", toolName, leadTools)
		}
	}

	// 1) Profiles & Safety: default `self` only; pi/claude appear ONLY as unauthorized candidates.
	listResp := callMCP[protocol.ListProfilesResponse](lead, "swarm_list_profiles", map[string]any{
		"workspace_path": rig.repoDir,
		"lead_agent":     "agy",
		"include_detect": true,
	})
	if len(listResp.Profiles) != 1 || listResp.Profiles[0].ID != "self" || listResp.Profiles[0].Agent != "agy" {
		t.Fatalf("expected only default self profile initially, got %+v", listResp.Profiles)
	}
	if listResp.Profiles[0].Model != "" || listResp.Profiles[0].Thinking != "" {
		t.Fatalf("expected self profile to leave model/thinking empty, got %+v", listResp.Profiles[0])
	}
	for _, cand := range listResp.Candidates {
		if (cand.Agent == "pi" || cand.Agent == "claude") && cand.Authorized {
			t.Fatalf("unauthorized local CLI %s must never be authorized by default: %+v", cand.Agent, cand)
		}
	}

	// L1 configure codex verifier profile (leaving model/thinking empty to inherit official CLI defaults) & validate.
	if _, err := rig.cli.SetProfile(ctx, protocol.SetProfileRequest{
		Scope:   "global",
		ID:      "codex-verifier",
		Agent:   "codex",
		BestFor: "Independent verification and test execution",
	}); err != nil {
		t.Fatalf("SetProfile(codex-verifier): %v", err)
	}
	valResp, err := rig.cli.ValidateProfiles(ctx, protocol.ValidateProfilesRequest{
		WorkspacePath: rig.repoDir,
		LeadAgent:     "agy",
	})
	if err != nil || !valResp.Valid {
		t.Fatalf("ValidateProfiles failed: %+v (%v)", valResp, err)
	}

	// 2) Create task with worktree_mode=on and allow_lead_merge=false (explicit user auth required to merge).
	// Verify foreground MCP cannot escalate lead_approval_mode directly.
	escResp := lead.callRaw("swarm_create_task", map[string]any{
		"workspace_path":     rig.repoDir,
		"title":              "Escalated",
		"goal":               "Must be rejected",
		"lead_agent":         "agy",
		"lead_approval_mode": "lead_delegated",
	})
	escResult, _ := escResp["result"].(map[string]any)
	if isErr, _ := escResult["isError"].(bool); !isErr {
		t.Fatalf("expected tool error when foreground sets lead_approval_mode, got %+v", escResp)
	}
	taskID := rig.createTask(lead, "Fix CSV Export",
		"Fix empty-orders trailing newline and RFC 4180 CSV escaping", map[string]any{
			"conventions":   []string{"Keep CGO_ENABLED=0", "Do not spawn private subagents"},
			"worktree_mode": "on",
			"rework_limit":  3,
		})
	rig.setUserApprovalMode(ctx, taskID, protocol.ApprovalLeadDelegated)

	// Spawn verifier and fixer (isolated worktree).
	verifierSpawn := lead.spawn(taskID, e2eAssignment{
		name: "verifier", role: "verifier",
		brief: "Verify @fixer submissions by running go test ./... on the anchored commit SHA.", profile: "codex-verifier", worktree: "off",
	})

	fixerSpawn := lead.spawn(taskID, e2eAssignment{
		name: "fixer", role: "fixer",
		brief: "Fix exporter.go bugs and submit for verification via worker_submit_verify.", worktree: "on",
	})

	if fixerSpawn.Worker.BranchName == "" || fixerSpawn.Worker.WorktreePath == "" {
		t.Fatalf("expected fixer in isolated worktree, got %+v", fixerSpawn.Worker)
	}

	// 3) Wait until verification passes and unauthorized merge pauses in `waiting_merge`!
	mergePauseEv, cursorSeq := lead.waitForEvent(taskID, protocol.EventMergeConflict, 15*time.Second, 5, func() { rig.failIfWorkerFailed(ctx, taskID) })
	if mergePauseEv.Type != protocol.EventMergeConflict || mergePauseEv.Merge == nil || mergePauseEv.Merge.Reason != "unauthorized" {
		if snap, serr := rig.cli.GetTask(ctx, taskID); serr == nil {
			t.Fatalf("expected EventMergeConflict(unauthorized) after verify_pass, got %+v (workers=%+v)", mergePauseEv, snap.Workers)
		}
		t.Fatalf("expected EventMergeConflict(unauthorized) after verify_pass, got %+v", mergePauseEv)
	}
	rig.waitForIdle(ctx, taskID, "fixer and verifier idle after merge pause", fixerSpawn.Worker.ID, verifierSpawn.Worker.ID)

	// Check the tools exposed to the actual worker session, including integration review.
	mu.Lock()
	if len(workerToolsSeen) != 7 || !slices.Contains(workerToolsSeen, "worker_diff") || !slices.Contains(workerToolsSeen, "worker_integration_snapshot") {
		mu.Unlock()
		t.Fatalf("expected seven worker tools including diff and integration snapshot, got %v", workerToolsSeen)
	}
	for _, wt := range workerToolsSeen {
		if strings.HasPrefix(wt, "swarm_") {
			mu.Unlock()
			t.Fatalf("worker MCP leaked lead tool %q: %v", wt, workerToolsSeen)
		}
	}
	// Assert rework loop happened in the SAME original fixer session and produced 2 distinct SHAs.
	if len(fixerNativeSIDs) != 2 || fixerNativeSIDs[0] == "" || fixerNativeSIDs[0] != fixerNativeSIDs[1] {
		mu.Unlock()
		t.Fatalf("expected original fixer session woken for rework (same session ID across 2 turns), got %v", fixerNativeSIDs)
	}
	if len(submittedSHAs) != 2 || submittedSHAs[0] == submittedSHAs[1] {
		mu.Unlock()
		t.Fatalf("expected 2 distinct immutable commit SHAs across rework, got %v", submittedSHAs)
	}
	if len(submittedSeqs) != 2 || submittedSeqs[0] <= 0 || submittedSeqs[1] <= submittedSeqs[0] {
		mu.Unlock()
		t.Fatalf("expected 2 increasing submit_verify seqs, got %v", submittedSeqs)
	}
	if !strings.Contains(fixerTurn2Text, fmt.Sprintf("submit_post_seq: #%d", submittedSeqs[0])) {
		mu.Unlock()
		t.Fatalf("expected fixer turn 2 wakeup to cite submit_post_seq: #%d, got:\n%s", submittedSeqs[0], fixerTurn2Text)
	}
	firstSubmitSeq := submittedSeqs[0]
	secondSubmitSeq := submittedSeqs[1]
	finalSHA := submittedSHAs[1]
	mu.Unlock()

	// Verify board contains verify_fail and verify_pass with submit_post_seq retained.
	board, err := rig.cli.ListBoard(ctx, taskID, client.ListBoardOptions{})
	testutil.NoError(t, err, "ListBoard")
	var sawFail, sawPass bool
	for _, p := range board.Posts {
		if p.Kind == protocol.PostVerifyFail {
			if got := p.MetaInt64("submit_post_seq"); got != firstSubmitSeq {
				t.Fatalf("expected verify_fail metadata submit_post_seq=%d, got %d (%+v)", firstSubmitSeq, got, p.Metadata)
			}
			sawFail = true
		}
		if p.Kind == protocol.PostVerifyPass && p.RefSHA == finalSHA {
			if got := p.MetaInt64("submit_post_seq"); got != secondSubmitSeq {
				t.Fatalf("expected verify_pass metadata submit_post_seq=%d, got %d (%+v)", secondSubmitSeq, got, p.Metadata)
			}
			sawPass = true
		}
	}
	if !sawFail || !sawPass {
		t.Fatalf("expected verify_fail and verify_pass(sha=%s) on board, sawFail=%v sawPass=%v", finalSHA, sawFail, sawPass)
	}
	seqBoard := callMCP[protocol.ListBoardResponse](lead, "swarm_board", map[string]any{
		"task_id": taskID,
		"seqs":    []int64{secondSubmitSeq, firstSubmitSeq, secondSubmitSeq},
	})
	if len(seqBoard.Posts) != 2 || seqBoard.Posts[0].Seq != firstSubmitSeq || seqBoard.Posts[1].Seq != secondSubmitSeq {
		t.Fatalf("expected swarm_board(seqs) to return deduplicated ascending posts [%d,%d], got %+v", firstSubmitSeq, secondSubmitSeq, seqBoard.Posts)
	}

	// Main repo must STILL be untouched (failing initial fixture tests) before merge!
	if _, ok := runGoTest(rig.repoDir); ok {
		t.Fatal("main repo tests passed prematurely before merge")
	}

	// 4) Dirty main worktree protection: user has uncommitted edit -> merge pauses safely
	// with dirty_worktree AND preserves user's uncommitted file!
	userWIP := filepath.Join(rig.repoDir, "user_notes.tmp")
	testutil.NoError(t, os.WriteFile(userWIP, []byte("precious user WIP\n"), 0o644), "write user WIP")
	allowTrue := true
	dirtyMerge, err := rig.cli.Merge(ctx, taskID, protocol.MergeRequest{
		WorkerID:      fixerSpawn.Worker.ID,
		ExpectedSHA:   finalSHA,
		Actor:         protocol.MemberUser,
		AllowLeadFlag: &allowTrue, // user now authorizes allow_lead_merge=true
	})
	testutil.NoError(t, err, "Merge with dirty worktree should return safe pause, got err")
	if dirtyMerge.Merged || dirtyMerge.TaskStatus != protocol.TaskWaitingMerge || dirtyMerge.WaitingReason != "dirty_worktree" {
		t.Fatalf("expected safe waiting_merge(dirty_worktree), got %+v", dirtyMerge)
	}
	if gotWIP, err := os.ReadFile(userWIP); err != nil || string(gotWIP) != "precious user WIP\n" {
		t.Fatalf("user uncommitted WIP was lost/corrupted: %q (%v)", string(gotWIP), err)
	}
	dirtyWait := lead.waitEvent(taskID, cursorSeq, 3)
	if dirtyWait.Type != protocol.EventMergeConflict || dirtyWait.Merge == nil || dirtyWait.Merge.Reason != "dirty_worktree" {
		t.Fatalf("expected EventMergeConflict(dirty_worktree) from swarm_wait, got %+v", dirtyWait)
	}
	cursorSeq = max(cursorSeq, dirtyWait.Seq)
	_ = os.Remove(userWIP)

	// 5) Authorized merge via Lead MCP `swarm_merge` now succeeds cleanly!
	mergeResp := callMCP[protocol.MergeResponse](lead, "swarm_merge", map[string]any{
		"task_id":       taskID,
		"worker_id":     fixerSpawn.Worker.ID,
		"expected_sha":  finalSHA,
		"cleanup_after": true,
	})
	if !mergeResp.Merged || mergeResp.MergedSHA == "" {
		t.Fatalf("expected clean authorized merge, got %+v", mergeResp)
	}

	// Wait delivers ready_for_lead after merge.
	readyResp := lead.waitEvent(taskID, cursorSeq, 3)
	if readyResp.Type != protocol.EventReadyForLead {
		t.Fatalf("expected EventReadyForLead after merge, got %+v", readyResp)
	}

	// Main repository `go test ./...` MUST now PASS 100%!
	mainOut, mainOK := runGoTest(rig.repoDir)
	if !mainOK {
		t.Fatalf("expected merged main repository tests to PASS 100%%, got failure:\n%s", mainOut)
	}

	// Final review -> swarm_complete via Lead MCP!
	completedTask := lead.completeTask(taskID, "CSV export empty-orders & RFC 4180 bugs fixed, verified on branch, and merged cleanly.")
	if completedTask.Status != protocol.TaskCompleted {
		t.Fatalf("expected completed task status, got %q", completedTask.Status)
	}

	// Unauthorized CLIs pi/claude were NEVER invoked.
	if rig.piCalled.Load() || rig.claudeCalls.Load() {
		t.Fatalf("unauthorized CLIs were invoked! pi=%v claude=%v", rig.piCalled.Load(), rig.claudeCalls.Load())
	}

	// Export & inspect SQLite + board + permissions artifacts.
	artDir := rig.exportArtifacts(taskID, "csv-export-lifecycle")
	for _, f := range []string{"state.db", "board.json", "permissions.json", "snapshot.json"} {
		info, err := os.Stat(filepath.Join(artDir, f))
		if err != nil || info.Size() == 0 {
			t.Fatalf("missing or empty artifact %s: err=%v", f, err)
		}
	}
}

func TestE2ECircuitBreakerClarificationPermissionsSwitchMonitorAndPTY(t *testing.T) {
	ctx := context.Background()

	t.Run("3-round rework circuit breaker delivers rework_escalated", func(t *testing.T) {
		var fixerRound atomic.Int32
		rig := newE2ERig(t, e2eRigOptions{
			Handlers: map[string]e2eWorkerHandler{
				"fixer": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
					r := fixerRound.Add(1)
					content := fmt.Sprintf("attempt %d\n", r)
					if err := os.WriteFile(filepath.Join(tc.Cwd, "work.txt"), []byte(content), 0o644); err != nil {
						return sdk.PromptResponse{}, err
					}
					wmcp.submitForVerification(fmt.Sprintf("attempt %d", r), "", nil, nil)
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
				"verifier": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
					posts := wmcp.readWorkerBoard()
					var latest *protocol.BoardPost
					for i := range posts {
						if posts[i].Kind == protocol.PostSubmitVerify {
							latest = &posts[i]
						}
					}
					if latest == nil {
						return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
					}
					targetID, _ := latest.Metadata["author_worker_id"].(string)
					callMCP[protocol.ReportVerifyResponse](wmcp, "worker_report_verify", map[string]any{
						"target_id":    targetID,
						"ref_sha":      latest.RefSHA,
						"result":       "fail",
						"summary":      "failing check on " + latest.RefSHA,
						"failed_tests": []string{"TestRegression"},
					})
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
			},
		})

		lead := rig.newLeadMCP()
		defer lead.close()

		taskID := rig.createTask(lead, "Circuit Breaker Test",
			"Trigger 3-round rework escalation", map[string]any{
				"worktree_mode": "on",
				"rework_limit":  3,
			})

		lead.callTool("swarm_spawn", spawnArgs(taskID, e2eAssignment{name: "verifier", role: "verifier", brief: "verify", worktree: "off"}), nil)
		lead.callTool("swarm_spawn", spawnArgs(taskID, e2eAssignment{name: "fixer", role: "fixer", brief: "fix", worktree: "on"}), nil)

		escEv, _ := lead.waitForEvent(taskID, protocol.EventReworkEscalated, 10*time.Second, 3, nil)
		if escEv.Type != protocol.EventReworkEscalated || escEv.Rework == nil || escEv.Rework.ReworkCount != 3 || escEv.Rework.ReworkLimit != 3 {
			t.Fatalf("expected EventReworkEscalated(3/3), got %+v", escEv)
		}
		snap, err := rig.cli.GetTask(ctx, taskID)
		if err != nil || snap.Task.Status != protocol.TaskWaitingConfirmation {
			t.Fatalf("expected task status waiting_confirmation, got %+v (%v)", snap.Task.Status, err)
		}
	})

	t.Run("permissions baseline, concurrent isolation, lead_delegated, always_allow toggle, and hard deny", func(t *testing.T) {
		var (
			permResults   []string
			fastCompleted atomic.Bool
			mu            sync.Mutex
		)
		rig := newE2ERig(t, e2eRigOptions{
			Handlers: map[string]e2eWorkerHandler{
				"perm-worker": func(ctx context.Context, tc *fakeacp.TurnContext, _ *mcpSession) (sdk.PromptResponse, error) {
					askPerm := func(tool string, kind sdk.ToolKind, raw map[string]any, locs []sdk.ToolCallLocation) string {
						rawBytes, _ := json.Marshal(raw)
						resp, err := tc.Conn.RequestPermission(ctx, sdk.RequestPermissionRequest{
							SessionId: tc.SessionID,
							ToolCall: sdk.ToolCallUpdate{
								ToolCallId: sdk.ToolCallId(fmt.Sprintf("perm-%d", time.Now().UnixNano())),
								Name:       sdk.PatchSet(tool),
								Kind:       sdk.PatchSet(kind),
								RawInput:   sdk.PatchSet(json.RawMessage(rawBytes)),
								Locations:  sdk.PatchSet(locs),
							},
							Options: []sdk.PermissionOption{
								{OptionId: "allow_once", Kind: sdk.PermissionOptionKindAllowOnce, Name: "Allow once"},
								{OptionId: "reject_once", Kind: sdk.PermissionOptionKindRejectOnce, Name: "Reject once"},
							},
						})
						if err != nil {
							return "err:" + err.Error()
						}
						if resp.Outcome.Selected != nil {
							return string(resp.Outcome.Selected.OptionId)
						}
						return "cancelled"
					}

					var outcomes []string
					for _, command := range []string{
						"go test ./...",                // automatic policy allow
						"git push origin feature",      // delegated lead approval
						"git push origin second",       // resolved when always_allow is enabled
						"git push --force origin main", // hard deny in every mode
					} {
						outcomes = append(outcomes, askPerm("run_command", sdk.ToolKindExecute,
							map[string]any{"CommandLine": command, "Cwd": tc.Cwd}, nil))
					}
					const protectedPath = "~/.ssh/id_rsa"
					outcomes = append(outcomes, askPerm("read_file", sdk.ToolKindRead,
						map[string]any{"Path": protectedPath}, []sdk.ToolCallLocation{{Path: protectedPath}}))
					mu.Lock()
					permResults = outcomes
					mu.Unlock()
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
				"fast-worker": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
					callMCP[protocol.PostMessageResponse](wmcp, "worker_post", map[string]any{"body": "concurrent worker finished unobstructed"})
					fastCompleted.Store(true)
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
			},
		})

		lead := rig.newLeadMCP()
		defer lead.close()

		taskID := rig.createTask(lead, "Permissions E2E",
			"Exercise allow, ask, lead_delegated, always_allow toggle, and hard deny", map[string]any{
				"worktree_mode": "off",
			})
		rig.setUserApprovalMode(ctx, taskID, protocol.ApprovalLeadDelegated)

		lead.callTool("swarm_spawn", spawnArgs(taskID, e2eAssignment{name: "perm-worker", role: "fixer", brief: "run perm steps"}), nil)

		// Wait for first `permission_requested` (git push origin feature).
		req1 := lead.waitEvent(taskID, 0, 5)
		if req1.Type != protocol.EventPermissionRequested || req1.Permission == nil {
			t.Fatalf("expected permission_requested #1, got %+v", req1)
		}
		if !strings.Contains(req1.Permission.CommandOrPath, "git push origin feature") {
			t.Fatalf("unexpected first ask command: %+v", req1.Permission)
		}

		// While perm-worker is blocked on RequestPermission, spawn fast-worker and confirm it completes unobstructed!
		lead.callTool("swarm_spawn", spawnArgs(taskID, e2eAssignment{name: "fast-worker", role: "general", brief: "run immediately"}), nil)
		waitUntilE2E(t, 5*time.Second, "fast-worker finishes while perm-worker waits", fastCompleted.Load)

		// Lead approves #1 via swarm_approve (decided_by = lead_delegated).
		appResp := callMCP[protocol.ApprovePermissionResponse](lead, "swarm_approve", map[string]any{
			"task_id":       taskID,
			"permission_id": req1.Permission.ID,
			"decision":      "allow",
			"reason":        "delegated lead approved feature push",
		})
		if appResp.Permission.DecidedBy != protocol.DecidedByLeadDelegated {
			t.Fatalf("expected decided_by=lead_delegated, got %q", appResp.Permission.DecidedBy)
		}

		// Wait for second `permission_requested` (git push origin second), then toggle always_allow ON!
		req2 := lead.waitEvent(taskID, req1.Seq, 5)
		if req2.Type != protocol.EventPermissionRequested || req2.Permission == nil {
			t.Fatalf("expected permission_requested #2, got %+v", req2)
		}

		// Lead MCP must no longer expose swarm_set_approval_mode; non-user SetApprovalMode must fail with ErrForbidden.
		removedResp := lead.callRaw("swarm_set_approval_mode", map[string]any{
			"task_id": taskID,
			"mode":    "always_allow",
		})
		if removedResp["error"] == nil {
			t.Fatalf("expected RPC error calling removed swarm_set_approval_mode, got %+v", removedResp)
		}
		for _, badActor := range []string{protocol.MemberLead, ""} {
			if _, err := rig.cli.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
				Mode:      protocol.ApprovalAlwaysAllow,
				UpdatedBy: badActor,
			}); !protocol.IsCode(err, protocol.ErrForbidden) {
				t.Fatalf("expected ErrForbidden for SetApprovalMode(UpdatedBy=%q), got %v", badActor, err)
			}
		}

		// User toggles always_allow ON via client (UpdatedBy: user).
		modeResp := rig.setUserApprovalMode(ctx, taskID, protocol.ApprovalAlwaysAllow)
		if len(modeResp.AutoResolved) != 1 || modeResp.AutoResolved[0].DecidedBy != protocol.DecidedByAlwaysAllow {
			t.Fatalf("expected pending ask auto-resolved by always_allow, got %+v", modeResp.AutoResolved)
		}

		// Wait for perm-worker to finish all 5 checks.
		waitUntilE2E(t, 5*time.Second, "five permission decisions", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(permResults) == 5
		})
		mu.Lock()
		gotResults := append([]string(nil), permResults...)
		mu.Unlock()
		wantResults := []string{"allow_once", "allow_once", "allow_once", "reject_once", "reject_once"}
		if !slices.Equal(gotResults, wantResults) {
			t.Fatalf("unexpected permission outcomes\n got: %v\nwant: %v", gotResults, wantResults)
		}

		// User toggles always_allow back off to manual cleanly.
		modeResp = rig.setUserApprovalMode(ctx, taskID, protocol.ApprovalManual)
		if modeResp.Task.LeadApprovalMode != protocol.ApprovalManual {
			t.Fatalf("expected mode toggled back to manual, got %q", modeResp.Task.LeadApprovalMode)
		}

		// Inspect full SQLite permission_requests audit trail.
		audit, err := rig.cli.ListPermissions(ctx, taskID, false)
		if err != nil || len(audit.Permissions) != 5 {
			t.Fatalf("expected 5 permission audit records in SQLite, got %d (%v)", len(audit.Permissions), err)
		}
		for i, want := range []struct {
			actor    protocol.DecidedBy
			decision protocol.Decision
			redline  bool
		}{
			{protocol.DecidedByPolicyAuto, protocol.DecisionAllow, false},
			{protocol.DecidedByLeadDelegated, protocol.DecisionAllow, false},
			{protocol.DecidedByAlwaysAllow, protocol.DecisionAllow, false},
			{protocol.DecidedByPolicyAuto, protocol.DecisionDeny, true},
			{protocol.DecidedByPolicyAuto, protocol.DecisionDeny, true},
		} {
			got := audit.Permissions[i]
			if got.DecidedBy != want.actor || got.Decision != want.decision || (want.redline && !got.NonDelegable) {
				t.Fatalf("unexpected audit[%d]: got %+v, expected %+v", i, got, want)
			}
		}
	})

	t.Run("clarification flow, swarm_worker stop/retry/switch_profile, @monitor stall wakeup, and PTY detach/reattach", func(t *testing.T) {
		var (
			clarifierTurns atomic.Int32
			cmu            sync.Mutex
			clarifyPrompts []string
			switchedPrompt atomic.Value
		)
		rig := newE2ERig(t, e2eRigOptions{
			MonitorInterval: 100 * time.Millisecond,
			Handlers: map[string]e2eWorkerHandler{
				"clarifier": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
					if clarifierTurns.Add(1) == 1 {
						callMCP[protocol.PostMessageResponse](wmcp, "worker_ask_lead", map[string]any{
							"question": "Should zero-order exports omit the trailing newline?",
							"options":  []string{"header-only", "blank-line"},
						})
						return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
					}
					cmu.Lock()
					clarifyPrompts = append(clarifyPrompts, tc.PromptText)
					cmu.Unlock()
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
				"quota-worker": func(ctx context.Context, tc *fakeacp.TurnContext, _ *mcpSession) (sdk.PromptResponse, error) {
					if tc.Config["model"] == "gemini-pro" {
						return sdk.PromptResponse{}, sdk.NewRequestError(429, "quota exceeded for agy", map[string]any{"code": "quota_exhausted"})
					}
					// Resumed on codex-backup after swarm_worker(action="switch_profile")!
					switchedPrompt.Store(tc.PromptText)
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
			},
		})

		// Register backup codex profile.
		if _, err := rig.cli.SetProfile(ctx, protocol.SetProfileRequest{
			Scope: "global", ID: "codex-backup", Agent: "codex", BestFor: "Quota fallback",
		}); err != nil {
			t.Fatalf("SetProfile codex-backup: %v", err)
		}

		lead := rig.newLeadMCP()
		defer lead.close()

		taskID := rig.createTask(lead, "Clarification + Quota + Monitor",
			"Verify clarification, quota profile switch, and monitor ping", map[string]any{
				"conventions": []string{"Preserve UTF-8 output"},
			})

		// 1) Clarification flow + swarm_worker stop/retry
		clarSpawn := lead.spawn(taskID, e2eAssignment{name: "clarifier", role: "fixer", brief: "check spec"})
		clarEv := lead.waitEvent(taskID, 0, 5)
		if clarEv.Type != protocol.EventClarificationRequested {
			t.Fatalf("expected EventClarificationRequested, got %+v", clarEv)
		}
		lead.callTool("swarm_reply", map[string]any{
			"task_id":     taskID,
			"worker_name": "clarifier",
			"body":        "Emit header-only with a single newline.",
		}, nil)
		waitForReply := func(index int) string {
			t.Helper()
			var prompt string
			waitUntilE2E(t, 5*time.Second, "clarifier received reply and is idle", func() bool {
				cmu.Lock()
				if len(clarifyPrompts) > index {
					prompt = clarifyPrompts[index]
				}
				cmu.Unlock()
				snap, err := rig.cli.GetTask(ctx, taskID)
				return prompt != "" && err == nil && workerStatusByID(snap.Workers, clarSpawn.Worker.ID) == protocol.WorkerIdle
			})
			return prompt
		}
		clarTurn2 := waitForReply(0)
		if !strings.Contains(clarTurn2, "Emit header-only with a single newline.") {
			t.Fatalf("clarifier did not resume with lead reply, got %q", clarTurn2)
		}

		// Verify swarm_worker(stop) & swarm_worker(retry).
		stopResp := callMCP[protocol.WorkerActionResponse](lead, "swarm_worker", map[string]any{
			"task_id":   taskID,
			"worker_id": clarSpawn.Worker.ID,
			"action":    "stop",
			"reason":    "e2e stop check",
		})
		if stopResp.Worker.Status != protocol.WorkerStopped {
			t.Fatalf("expected stopped worker after swarm_worker(stop), got %+v", stopResp)
		}
		retryResp := callMCP[protocol.WorkerActionResponse](lead, "swarm_worker", map[string]any{
			"task_id":   taskID,
			"worker_id": clarSpawn.Worker.ID,
			"action":    "retry",
			"prompt":    "continue after retry",
		})
		if !retryResp.Resumed {
			t.Fatalf("expected resumed=true after swarm_worker(retry), got %+v", retryResp)
		}
		clarTurn3 := waitForReply(1)
		if !strings.Contains(clarTurn3, "continue after retry") {
			t.Fatalf("expected retry prompt on clarifier turn 3, got %q", clarTurn3)
		}

		// 2) Quota exhaustion -> swarm_worker(switch_profile) cross-driver context handoff
		qSpawn := lead.spawn(taskID, e2eAssignment{name: "quota-worker", role: "general", brief: "continue work"})
		waitUntilE2E(t, 5*time.Second, "quota-worker exhausted quota", func() bool {
			snap, err := rig.cli.GetTask(ctx, taskID)
			return err == nil && workerStatusByID(snap.Workers, qSpawn.Worker.ID) == protocol.WorkerQuotaExhausted
		})

		swResp := callMCP[protocol.WorkerActionResponse](lead, "swarm_worker", map[string]any{
			"task_id":    taskID,
			"worker_id":  qSpawn.Worker.ID,
			"action":     "switch_profile",
			"profile_id": "codex-backup",
			"reason":     "quota exhausted on agy",
		})
		if !swResp.Resumed || swResp.Handoff != "context_injection" || swResp.Worker.Driver != "codex" {
			t.Fatalf("unexpected swarm_worker(switch_profile) result: %+v", swResp)
		}
		waitUntilE2E(t, 5*time.Second, "handoff prompt", func() bool { return switchedPrompt.Load() != nil })
		if handoffPrompt, _ := switchedPrompt.Load().(string); !strings.Contains(handoffPrompt, "Preserve UTF-8 output") || !strings.Contains(handoffPrompt, "Verify clarification, quota profile switch") {
			t.Fatalf("expected context handoff prompt to include goal and conventions, got %q", handoffPrompt)
		}

		// 3) @monitor idle stall wakeup
		waitUntilE2E(t, 3*time.Second, "monitor ping after workers went idle", func() bool {
			board, err := rig.cli.ListBoard(ctx, taskID, client.ListBoardOptions{})
			return err == nil && slices.ContainsFunc(board.Posts, func(p protocol.BoardPost) bool {
				return p.Kind == protocol.PostMonitorPing && p.AuthorID == protocol.MemberMonitor
			})
		})

		// 4) PTY Host detach/reattach over daemon Unix socket
		ptyCreated, err := rig.cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{
			WorkspacePath: rig.repoDir,
			TaskID:        taskID,
			Command:       "/bin/sh",
			Cwd:           rig.repoDir,
			Cols:          80,
			Rows:          24,
		})
		testutil.NoError(t, err, "CreatePTYSession")
		ptyID := ptyCreated.Session.ID

		c1, err := rig.cli.AttachPTY(ctx, ptyID, client.PTYAttachOptions{Mode: client.PTYAttachRaw})
		testutil.NoError(t, err, "AttachPTY 1")
		testutil.NoError(t, c1.WriteInput([]byte("echo E2E_PTY_ALIVE\n")), "WriteInput")
		var outBuf strings.Builder
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && !strings.Contains(outBuf.String(), "E2E_PTY_ALIVE") {
			f, err := c1.ReadFrame()
			testutil.NoError(t, err, "ReadFrame 1")
			if f.Type == protocol.PTYFrameOutput || f.Type == protocol.PTYFrameSnapshot {
				outBuf.Write(f.Data)
			}
		}
		if !strings.Contains(outBuf.String(), "E2E_PTY_ALIVE") {
			t.Fatalf("PTY did not echo marker: %q", outBuf.String())
		}
		_ = c1.Close()

		// Verify PTY stays running after client detach, and second client sees snapshot!
		meta, err := rig.cli.GetPTYSession(ctx, ptyID)
		if err != nil || meta.Status != protocol.PTYRunning {
			t.Fatalf("expected PTY still running after client detach, got %+v (%v)", meta, err)
		}
		c2, err := rig.cli.AttachPTY(ctx, ptyID, client.PTYAttachOptions{Mode: client.PTYAttachRaw})
		testutil.NoError(t, err, "AttachPTY 2")
		defer c2.Close()

		var sawSnap bool
		deadline = time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && !sawSnap {
			f, err := c2.ReadFrame()
			testutil.NoError(t, err, "ReadFrame 2")
			if f.Type == protocol.PTYFrameSnapshot && strings.Contains(string(f.Data), "E2E_PTY_ALIVE") {
				sawSnap = true
			}
		}
		if !sawSnap {
			t.Fatal("reattached PTY client did not receive snapshot containing E2E_PTY_ALIVE")
		}
		testutil.NoError(t, rig.cli.DeletePTYSession(ctx, ptyID), "DeletePTYSession")
	})
}

func TestE2ENonGitSharedWorkspaceVerification(t *testing.T) {
	ctx := context.Background()

	var (
		submitSeqRecorded atomic.Int64
		verifyCalled      atomic.Bool
	)

	handlers := map[string]e2eWorkerHandler{
		"fixer": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
			fixed := `package nongit

func Add(a, b int) int {
	return a + b
}
`
			if err := os.WriteFile(filepath.Join(tc.Cwd, "calc.go"), []byte(fixed), 0o644); err != nil {
				return sdk.PromptResponse{}, err
			}
			sub := wmcp.submitForVerification("Fixed Add in non-git shared workspace", "", []string{"calc.go", "calc_test.go"}, []string{"go test ./..."})
			if sub.RefSHA != "" || sub.Worker.BranchName != "" {
				return sdk.PromptResponse{}, fmt.Errorf("expected empty ref_sha and branch_name in non-git shared workspace, got sha=%q branch=%q", sub.RefSHA, sub.Worker.BranchName)
			}
			submitSeqRecorded.Store(sub.Post.Seq)
			return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
		},
		"verifier": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
			if !strings.Contains(tc.PromptText, "[submit_verify]") {
				return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
			}
			submitSeq, ok := extractPromptSeq(rePromptSubmitSeq, tc.PromptText)
			if !ok || submitSeq <= 0 {
				return sdk.PromptResponse{}, fmt.Errorf("verifier wakeup missing #<seq> [submit_verify]:\n%s", tc.PromptText)
			}
			for _, want := range []string{
				"author_worker_id: ",
				"worktree_path: ",
				"sample_paths: calc.go, calc_test.go",
				"verify_commands: go test ./...",
			} {
				if !strings.Contains(tc.PromptText, want) {
					return sdk.PromptResponse{}, fmt.Errorf("verifier wakeup missing %q:\n%s", want, tc.PromptText)
				}
			}

			posts := wmcp.readWorkerBoard(submitSeq)
			if len(posts) != 1 || posts[0].Seq != submitSeq || posts[0].RefSHA != "" {
				return sdk.PromptResponse{}, fmt.Errorf("unexpected submit_verify post for non-git workspace: %+v", posts)
			}
			subPost := posts[0]
			targetID := subPost.MetaString("author_worker_id")
			wtPath := subPost.MetaString("worktree_path")
			samplePaths := subPost.MetaStrings("sample_paths")
			verifyCmds := subPost.MetaStrings("verify_commands")
			if targetID == "" || wtPath == "" || len(samplePaths) != 2 || len(verifyCmds) != 1 {
				return sdk.PromptResponse{}, fmt.Errorf("incomplete non-git submit_verify metadata: %+v", subPost.Metadata)
			}

			// worker_diff must succeed cleanly in a non-git shared workspace.
			wmcp.workerDiff(targetID)

			out, passed, err := verifyFixtureFiles(wtPath, samplePaths, verifyCmds[0])
			if err != nil {
				return sdk.PromptResponse{}, err
			}
			if !passed {
				return sdk.PromptResponse{}, fmt.Errorf("expected non-git go test ./... to pass, failed:\n%s", out)
			}

			// Report pass WITHOUT ref_sha in non-git shared directory!
			verifyCalled.Store(true)
			rep := callMCP[protocol.ReportVerifyResponse](wmcp, "worker_report_verify", map[string]any{
				"target_id":       targetID,
				"submit_post_seq": submitSeq,
				"result":          "pass",
				"summary":         "Non-git shared directory verification passed",
			})
			if gotSeq := rep.Post.MetaInt64("submit_post_seq"); gotSeq != submitSeq {
				return sdk.PromptResponse{}, fmt.Errorf("expected verify_pass submit_post_seq=%d, got %d", submitSeq, gotSeq)
			}
			return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
		},
	}

	rig := newE2ERig(t, e2eRigOptions{
		SkipGitInit: true,
		Handlers:    handlers,
	})

	// Confirm the workspace has NO .git directory and fails tests initially.
	if _, err := os.Stat(filepath.Join(rig.repoDir, ".git")); !os.IsNotExist(err) {
		t.Fatalf("expected non-git temp dir without .git, stat err=%v", err)
	}
	testutil.NoError(t, os.WriteFile(filepath.Join(rig.repoDir, "go.mod"), []byte("module example.com/nongit\n\ngo 1.22\n"), 0o644), "write go.mod")
	testutil.NoError(t, os.WriteFile(filepath.Join(rig.repoDir, "calc.go"), []byte("package nongit\n\nfunc Add(a, b int) int {\n\treturn a - b\n}\n"), 0o644), "write buggy calc.go")
	testutil.NoError(t, os.WriteFile(filepath.Join(rig.repoDir, "calc_test.go"), []byte("package nongit\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif got := Add(2, 3); got != 5 {\n\t\tt.Fatalf(\"got %d, want 5\", got)\n\t}\n}\n"), 0o644), "write calc_test.go")
	if out, ok := runGoTest(rig.repoDir); ok {
		t.Fatalf("expected initial non-git test to fail, got pass:\n%s", out)
	}

	lead := rig.newLeadMCP()
	defer lead.close()

	taskID := rig.createTask(lead, "Non-Git Shared Verification",
		"Fix Add in non-git shared directory and verify without ref_sha", map[string]any{
			"worktree_mode": "off",
		})

	verSpawn := lead.spawn(taskID, e2eAssignment{name: "verifier", role: "verifier", brief: "verify shared workspace", worktree: "off"})
	fixSpawn := lead.spawn(taskID, e2eAssignment{name: "fixer", role: "fixer", brief: "fix calc.go", worktree: "off"})

	readyEv, _ := lead.waitForEvent(taskID, protocol.EventReadyForLead, 15*time.Second, 5, func() { rig.failIfWorkerFailed(ctx, taskID) })
	if readyEv.Type != protocol.EventReadyForLead || readyEv.Ready == nil || !readyEv.Ready.Merged || readyEv.Ready.HeadSHA != "" {
		t.Fatalf("expected EventReadyForLead(merged=true, head_sha='') for non-git shared flow, got %+v", readyEv)
	}
	if !verifyCalled.Load() {
		t.Fatal("expected verifier to complete non-git report_verify")
	}
	rig.waitForIdle(ctx, taskID, "non-git fixer and verifier idle", fixSpawn.Worker.ID, verSpawn.Worker.ID)

	completed := lead.completeTask(taskID, "Non-git shared directory flow completed.")
	if completed.Status != protocol.TaskCompleted {
		t.Fatalf("expected completed task, got %q", completed.Status)
	}
	if out, ok := runGoTest(rig.repoDir); !ok {
		t.Fatalf("expected non-git workspace tests to pass after completion:\n%s", out)
	}

	board, err := rig.cli.ListBoard(ctx, taskID, client.ListBoardOptions{})
	testutil.NoError(t, err, "ListBoard")
	subSeq := submitSeqRecorded.Load()
	var sawSubmit, sawPass bool
	for _, p := range board.Posts {
		if p.Kind == protocol.PostSubmitVerify && p.Seq == subSeq && p.RefSHA == "" {
			sawSubmit = true
		}
		if p.Kind == protocol.PostVerifyPass && p.RefSHA == "" && p.MetaInt64("submit_post_seq") == subSeq {
			sawPass = true
		}
	}
	if !sawSubmit || !sawPass {
		t.Fatalf("expected non-git submit_verify(#%d) and verify_pass(submit_post_seq=%d), posts=%+v", subSeq, subSeq, board.Posts)
	}
}

func TestE2EMemberStallMonitorAndActivityIsolation(t *testing.T) {
	ctx := context.Background()

	t.Run("busy peer worker does not mask monitor_ping for idle verifier", func(t *testing.T) {
		var (
			busyOnce          sync.Once
			busyStarted       = make(chan struct{})
			releaseBusyOnce   sync.Once
			releaseBusy       = make(chan struct{})
			closeReleaseBusy  = func() { releaseBusyOnce.Do(func() { close(releaseBusy) }) }
			verifierInitOnce  sync.Once
			verifierTurn1Done = make(chan struct{})
			verifierVerified  atomic.Bool
			submittedSeq      atomic.Int64
			monitorPromptText atomic.Value
		)
		defer closeReleaseBusy()

		rig := newE2ERig(t, e2eRigOptions{
			MonitorInterval: 120 * time.Millisecond,
			Handlers: map[string]e2eWorkerHandler{
				"busy-worker": func(ctx context.Context, tc *fakeacp.TurnContext, _ *mcpSession) (sdk.PromptResponse, error) {
					busyOnce.Do(func() { close(busyStarted) })
					ticker := time.NewTicker(20 * time.Millisecond)
					defer ticker.Stop()
					for {
						select {
						case <-releaseBusy:
							return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
						case <-ctx.Done():
							return sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}, nil
						case <-ticker.C:
							if tc.Conn != nil {
								_ = tc.Conn.SessionUpdate(ctx, sdk.SessionNotification{
									SessionId: tc.SessionID,
									Update:    sdk.UpdateAgentMessageText("busy-working..."),
								})
							}
						}
					}
				},
				"fixer": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
					if err := os.WriteFile(filepath.Join(tc.Cwd, "fix.txt"), []byte("ready\n"), 0o644); err != nil {
						return sdk.PromptResponse{}, err
					}
					sub := wmcp.submitForVerification("Submitted fix while busy-worker runs", "", []string{"fix.txt"}, []string{"test -f fix.txt"})
					submittedSeq.Store(sub.Post.Seq)
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
				"verifier": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
					if !strings.Contains(tc.PromptText, "[submit_verify]") && !strings.Contains(tc.PromptText, "[monitor_ping]") {
						verifierInitOnce.Do(func() { close(verifierTurn1Done) })
						return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
					}
					if strings.Contains(tc.PromptText, "[submit_verify]") && !strings.Contains(tc.PromptText, "[monitor_ping]") {
						// Intentionally ignore direct submit_verify and go idle so @monitor must ping & wake verifier!
						return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
					}

					monitorPromptText.Store(tc.PromptText)
					subSeq, ok := extractPromptSeq(rePromptSubmitSeqMeta, tc.PromptText)
					if !ok || subSeq <= 0 {
						return sdk.PromptResponse{}, fmt.Errorf("monitor_ping wakeup missing submit_post_seq: #\n%s", tc.PromptText)
					}
					posts := wmcp.readWorkerBoard(subSeq)
					if len(posts) != 1 || posts[0].Seq != subSeq {
						return sdk.PromptResponse{}, fmt.Errorf("worker_read_board(seqs=[%d]) returned %+v", subSeq, posts)
					}
					subPost := posts[0]
					targetID := subPost.MetaString("author_worker_id")
					wtPath := subPost.MetaString("worktree_path")
					if _, err := os.Stat(filepath.Join(wtPath, "fix.txt")); err != nil {
						return sdk.PromptResponse{}, fmt.Errorf("expected fix.txt in %q: %w", wtPath, err)
					}
					wmcp.workerDiff(targetID)

					verifierVerified.Store(true)
					callMCP[protocol.ReportVerifyResponse](wmcp, "worker_report_verify", map[string]any{
						"target_id":       targetID,
						"ref_sha":         subPost.RefSHA,
						"submit_post_seq": subSeq,
						"result":          "pass",
						"summary":         "Verified after @monitor wakeup despite busy peer",
					})
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
			},
		})

		lead := rig.newLeadMCP()
		defer lead.close()

		taskID := rig.createTask(lead, "Monitor Peer Busy Isolation",
			"Ensure busy-worker does not block @monitor ping to idle verifier", map[string]any{
				"worktree_mode": "off",
			})

		busySpawn := lead.spawn(taskID, e2eAssignment{name: "busy-worker", role: "general", brief: "long running background job"})
		<-busyStarted

		verSpawn := lead.spawn(taskID, e2eAssignment{name: "verifier", role: "verifier", brief: "verify submissions"})
		<-verifierTurn1Done
		rig.waitForIdle(ctx, taskID, "verifier idle after turn 1", verSpawn.Worker.ID)

		fixSpawn := lead.spawn(taskID, e2eAssignment{name: "fixer", role: "fixer", brief: "write fix.txt and submit"})

		// Wait for EventReadyForLead triggered by verifier AFTER @monitor wakes it up,
		// while busy-worker is STILL running!
		readyEv, _ := lead.waitForEvent(taskID, protocol.EventReadyForLead, 10*time.Second, 3, func() { rig.failIfWorkerFailed(ctx, taskID) })
		if readyEv.Type != protocol.EventReadyForLead || !verifierVerified.Load() {
			t.Fatalf("expected EventReadyForLead after @monitor woke verifier, got %+v (verified=%v)", readyEv, verifierVerified.Load())
		}
		rig.waitForIdle(ctx, taskID, "fixer and verifier idle after monitor wakeup", fixSpawn.Worker.ID, verSpawn.Worker.ID)

		// Confirm busy-worker remained Active (WorkerRunning) the entire time.
		snapWhileBusy, err := rig.cli.GetTask(ctx, taskID)
		testutil.NoError(t, err, "GetTask while busy")
		if gotStatus := workerStatusByID(snapWhileBusy.Workers, busySpawn.Worker.ID); gotStatus != protocol.WorkerRunning {
			t.Fatalf("expected busy-worker to still be running when verifier completed, got %q", gotStatus)
		}

		// Verify board has PostMonitorPing targeting verifier (and NOT @lead while busy-worker was active).
		board, err := rig.cli.ListBoard(ctx, taskID, client.ListBoardOptions{})
		testutil.NoError(t, err, "ListBoard")
		subSeq := submittedSeq.Load()
		var sawVerifierPing, sawPass bool
		for _, p := range board.Posts {
			if p.Kind == protocol.PostMonitorPing {
				if slices.Contains(p.Recipients, protocol.MemberLead) {
					t.Fatalf("unexpected @lead monitor_ping while busy-worker was running: %+v", p)
				}
				if slices.Contains(p.Recipients, "verifier") && p.MetaInt64("submit_post_seq") == subSeq {
					sawVerifierPing = true
				}
			}
			if p.Kind == protocol.PostVerifyPass && p.MetaInt64("submit_post_seq") == subSeq {
				sawPass = true
			}
		}
		if !sawVerifierPing || !sawPass {
			t.Fatalf("expected monitor_ping(verifier, submit_post_seq=%d) and verify_pass, sawPing=%v sawPass=%v posts=%+v", subSeq, sawVerifierPing, sawPass, board.Posts)
		}

		closeReleaseBusy()
		rig.waitForIdle(ctx, taskID, "busy-worker idle after release", busySpawn.Worker.ID)
	})

	t.Run("chunk flood preserves peer tool_call and updates LastActivityAt and MemberCursors", func(t *testing.T) {
		var (
			floodOnce        sync.Once
			floodSent        = make(chan struct{})
			releaseFloodOnce sync.Once
			releaseFlood     = make(chan struct{})
			closeRelease     = func() { releaseFloodOnce.Do(func() { close(releaseFlood) }) }
		)
		defer closeRelease()

		emitToolCall := func(ctx context.Context, tc *fakeacp.TurnContext, callID, name, title string) {
			if tc.Conn == nil {
				return
			}
			rawInput, _ := json.Marshal(map[string]any{"CommandLine": name, "Cwd": tc.Cwd})
			_ = tc.Conn.SessionUpdate(ctx, sdk.SessionNotification{
				SessionId: tc.SessionID,
				Update: sdk.SessionUpdate{
					ToolCall: &sdk.SessionUpdateToolCall{
						ToolCallId: sdk.ToolCallId(callID),
						Name:       sdk.Ptr(name),
						Kind:       sdk.ToolKindExecute,
						Title:      title,
						Status:     sdk.ToolCallStatusCompleted,
						RawInput:   rawInput,
					},
				},
			})
		}

		rig := newE2ERig(t, e2eRigOptions{
			MonitorInterval: -1,
			Handlers: map[string]e2eWorkerHandler{
				"tool-worker": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
					if tc.Turn == 1 {
						emitToolCall(ctx, tc, "tw-call-1", "run_command", "Initial tool check")
						return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
					}
					emitToolCall(ctx, tc, "tw-call-2", "go_test_second", "Follow-up tool check")
					callMCP[protocol.PostMessageResponse](wmcp, "worker_post", map[string]any{"body": "tool-worker turn 2 finished"})
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
				"chunk-flooder": func(ctx context.Context, tc *fakeacp.TurnContext, _ *mcpSession) (sdk.PromptResponse, error) {
					emitToolCall(ctx, tc, "cf-call-1", "read_file", "Inspect file before flood")
					if tc.Conn != nil {
						for i := 0; i < 50; i++ {
							_ = tc.Conn.SessionUpdate(ctx, sdk.SessionNotification{
								SessionId: tc.SessionID,
								Update:    sdk.UpdateAgentThoughtText(fmt.Sprintf("thought-%02d-", i)),
							})
						}
						for i := 0; i < 100; i++ {
							_ = tc.Conn.SessionUpdate(ctx, sdk.SessionNotification{
								SessionId: tc.SessionID,
								Update:    sdk.UpdateAgentMessageText(fmt.Sprintf("中文流式输出-%02d-甲乙丙丁|", i)),
							})
						}
					}
					floodOnce.Do(func() { close(floodSent) })
					select {
					case <-releaseFlood:
						return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
					case <-ctx.Done():
						return sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}, nil
					}
				},
			},
		})

		lead := rig.newLeadMCP()
		defer lead.close()

		taskID := rig.createTask(lead, "Activity Isolation & Cursor Persistence",
			"Ensure streaming chunks do not evict peer tool_calls and persist cursors/LastActivityAt", map[string]any{
				"worktree_mode": "off",
			})

		// 1) tool-worker completes Turn 1 and Turn 2 (woken by @tool-worker post).
		twSpawn := lead.spawn(taskID, e2eAssignment{name: "tool-worker", role: "fixer", brief: "run initial tool"})
		rig.waitForIdle(ctx, taskID, "tool-worker idle after turn 1", twSpawn.Worker.ID)

		followPost := lead.postToBoard(taskID, "@tool-worker run second tool check", "tool-worker")
		waitUntilE2E(t, 5*time.Second, "tool-worker processed follow-up post", func() bool {
			snap, err := rig.cli.GetTask(ctx, taskID)
			if err != nil || workerStatusByID(snap.Workers, twSpawn.Worker.ID) != protocol.WorkerIdle {
				return false
			}
			for _, st := range snap.WorkerStates {
				if st.WorkerID == twSpawn.Worker.ID && st.Cursor.LastProcessedSeq >= followPost.Post.Seq {
					return true
				}
			}
			return false
		})

		// 2) Spawn chunk-flooder and wait for its 150 streaming chunks to arrive while active.
		cfSpawn := lead.spawn(taskID, e2eAssignment{name: "chunk-flooder", role: "general", brief: "emit chunk flood"})
		<-floodSent

		var liveSnap *protocol.TaskSnapshot
		waitUntilE2E(t, 5*time.Second, "chunk-flooder message_chunk visible in TaskSnapshot", func() bool {
			snap, err := rig.cli.GetTask(ctx, taskID)
			if err != nil {
				return false
			}
			for _, st := range snap.WorkerStates {
				if st.WorkerID == cfSpawn.Worker.ID && st.LastActivity != nil && st.LastActivity.Kind == "message_chunk" {
					liveSnap = snap
					return true
				}
			}
			return false
		})

		// Verify tool-worker's tool_call events survived the 150-chunk flood in RecentActivities and WorkerStates.
		var twToolCallCount, cfToolCallCount, cfChunkCount int
		var sawGoTestSecond bool
		for _, ev := range liveSnap.RecentActivities {
			if ev.WorkerID == twSpawn.Worker.ID && ev.Kind == "tool_call" {
				twToolCallCount++
				if ev.ToolName == "go_test_second" {
					sawGoTestSecond = true
				}
			}
			if ev.WorkerID == cfSpawn.Worker.ID {
				switch ev.Kind {
				case "tool_call":
					cfToolCallCount++
				case "message_chunk", "thought_chunk":
					cfChunkCount++
					if len(ev.Text) > 512 {
						t.Fatalf("expected folded chunk <= 512 bytes, got %d", len(ev.Text))
					}
					if !utf8.ValidString(ev.Text) {
						t.Fatalf("folded chunk truncated mid-UTF8 rune: %q", ev.Text)
					}
				}
			}
		}
		if twToolCallCount < 2 || !sawGoTestSecond {
			t.Fatalf("expected tool-worker tool_call events preserved across chunk flood, count=%d sawSecond=%v acts=%+v", twToolCallCount, sawGoTestSecond, liveSnap.RecentActivities)
		}
		if cfToolCallCount != 1 || cfChunkCount != 1 {
			t.Fatalf("expected chunk-flooder to retain 1 tool_call and fold chunks to 1 slot, got tool=%d chunk=%d", cfToolCallCount, cfChunkCount)
		}

		// 3) Release chunk-flooder and confirm SQLite LastActivityAt and MemberCursors persistence!
		closeRelease()
		rig.waitForIdle(ctx, taskID, "chunk-flooder idle", cfSpawn.Worker.ID)

		finalSnap, err := rig.cli.GetTask(ctx, taskID)
		testutil.NoError(t, err, "GetTask final")
		statesByID := make(map[string]protocol.WorkerRuntimeState, len(finalSnap.WorkerStates))
		for _, st := range finalSnap.WorkerStates {
			statesByID[st.WorkerID] = st
		}
		twState := statesByID[twSpawn.Worker.ID]
		cfState := statesByID[cfSpawn.Worker.ID]
		if twState.LastActivity == nil || twState.LastActivity.Kind != "tool_call" || twState.LastActivityAt == nil {
			t.Fatalf("unexpected tool-worker WorkerRuntimeState: %+v", twState)
		}
		if cfState.LastActivity == nil || cfState.LastActivity.Kind != "message_chunk" || cfState.LastActivityAt == nil {
			t.Fatalf("unexpected chunk-flooder WorkerRuntimeState: %+v", cfState)
		}
		if twState.Cursor.LastReadSeq < followPost.Post.Seq || twState.Cursor.LastProcessedSeq < followPost.Post.Seq {
			t.Fatalf("expected tool-worker cursor >= %d, got %+v", followPost.Post.Seq, twState.Cursor)
		}
		if cfState.Cursor.LastReadSeq < cfSpawn.BriefPost.Seq || cfState.Cursor.LastProcessedSeq < cfSpawn.BriefPost.Seq {
			t.Fatalf("expected chunk-flooder cursor >= %d, got %+v", cfSpawn.BriefPost.Seq, cfState.Cursor)
		}

		// Verify SQLite persistence directly for LastActivityAt and MemberCursors.
		store := rig.srv.Coordinator().Store()
		for _, wid := range []string{twSpawn.Worker.ID, cfSpawn.Worker.ID} {
			dbWorker, werr := store.GetWorker(ctx, wid)
			if werr != nil || dbWorker.LastActivityAt == nil || dbWorker.LastActivityAt.IsZero() {
				t.Fatalf("expected persisted LastActivityAt for worker %s, got %+v (%v)", wid, dbWorker.LastActivityAt, werr)
			}
		}
		dbCursors, err := store.ListMemberCursors(ctx, taskID)
		testutil.NoError(t, err, "ListMemberCursors")
		cursorByMember := make(map[string]protocol.MemberCursor, len(dbCursors))
		for _, c := range dbCursors {
			cursorByMember[c.MemberID] = c
		}
		if c := cursorByMember["tool-worker"]; c.LastReadSeq < followPost.Post.Seq || c.LastProcessedSeq < followPost.Post.Seq {
			t.Fatalf("expected persisted tool-worker cursor >= %d, got %+v", followPost.Post.Seq, c)
		}
		if c := cursorByMember["chunk-flooder"]; c.LastReadSeq < cfSpawn.BriefPost.Seq || c.LastProcessedSeq < cfSpawn.BriefPost.Seq {
			t.Fatalf("expected persisted chunk-flooder cursor >= %d, got %+v", cfSpawn.BriefPost.Seq, c)
		}
	})
}

func TestE2EKernelSafetyAndRoutingBoundaries(t *testing.T) {
	ctx := context.Background()

	t.Run("reserved worker names rejected with ErrInvalidArgument", func(t *testing.T) {
		rig := newE2ERig(t, e2eRigOptions{MonitorInterval: -1})
		lead := rig.newLeadMCP()
		defer lead.close()

		taskID := rig.createTask(lead, "Reserved Names Guard",
			"Reject reserved member names", nil)

		for _, reserved := range []string{"all", "lead", "verifiers", "USER", "monitor", "fixers", "generals"} {
			if _, err := rig.cli.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
				Name:      reserved,
				Role:      protocol.RoleFixer,
				ProfileID: "self",
				Brief:     "should fail",
			}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
				t.Fatalf("expected ErrInvalidArgument spawning reserved name %q, got %v", reserved, err)
			}
		}
		for _, reserved := range []string{"all", "lead", "verifiers"} {
			resp := lead.callRaw("swarm_spawn", map[string]any{
				"task_id":    taskID,
				"name":       reserved,
				"role":       "fixer",
				"profile_id": "self",
				"brief":      "should fail",
			})
			res, ok := resp["result"].(map[string]any)
			if !ok || res["isError"] != true {
				t.Fatalf("expected MCP tool error for reserved name %q, got %+v", reserved, resp)
			}
		}
		snap, err := rig.cli.GetTask(ctx, taskID)
		if err != nil || len(snap.Workers) != 0 {
			t.Fatalf("expected 0 spawned workers after reserved name rejections, got %d (%v)", len(snap.Workers), err)
		}
	})

	t.Run("only explicit recipients wake workers", func(t *testing.T) {
		var aliceTurns, bobTurns atomic.Int32
		rig := newE2ERig(t, e2eRigOptions{
			MonitorInterval: -1,
			Handlers: map[string]e2eWorkerHandler{
				"alice": func(ctx context.Context, tc *fakeacp.TurnContext, _ *mcpSession) (sdk.PromptResponse, error) {
					aliceTurns.Add(1)
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
				"bob": func(ctx context.Context, tc *fakeacp.TurnContext, _ *mcpSession) (sdk.PromptResponse, error) {
					bobTurns.Add(1)
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
			},
		})
		lead := rig.newLeadMCP()
		defer lead.close()

		taskID := rig.createTask(lead, "Explicit board recipients",
			"Route posts using only explicit recipients", map[string]any{
				"worktree_mode": "off",
			})

		aliceSpawn := lead.spawn(taskID, e2eAssignment{name: "alice", role: "fixer", brief: "alice brief"})
		bobSpawn := lead.spawn(taskID, e2eAssignment{name: "bob", role: "general", brief: "bob brief"})

		waitUntilE2E(t, 5*time.Second, "alice and bob finish initial turns", func() bool {
			snap, err := rig.cli.GetTask(ctx, taskID)
			return err == nil &&
				aliceTurns.Load() == 1 && bobTurns.Load() == 1 &&
				workerStatusByID(snap.Workers, aliceSpawn.Worker.ID) == protocol.WorkerIdle &&
				workerStatusByID(snap.Workers, bobSpawn.Worker.ID) == protocol.WorkerIdle
		})

		token, ok := rig.srv.Coordinator().WorkerToken(aliceSpawn.Worker.ID)
		if !ok {
			t.Fatal("missing worker token")
		}
		worker := startWorkerMCP(t, rig.sockPath, taskID, aliceSpawn.Worker.ID, token)
		defer worker.close()
		note := callMCP[protocol.PostMessageResponse](worker, "worker_post", map[string]any{"body": "@all @lead @bob @oai/sky @codex"})
		if len(note.Post.Recipients) != 0 {
			t.Fatalf("worker body routed: %+v", note.Post)
		}
		for _, tc := range []struct {
			session *mcpSession
			tool    string
		}{{lead, "swarm_post"}, {worker, "worker_post"}} {
			args := map[string]any{"body": "invalid", "recipients": []string{"bob", "oai"}}
			if tc.tool == "swarm_post" {
				args["task_id"] = taskID
			}
			raw := tc.session.callRaw(tc.tool, args)
			result, ok := raw["result"].(map[string]any)
			if !ok || result["isError"] != true || !strings.Contains(fmt.Sprint(result["content"]), "oai") || !strings.Contains(fmt.Sprint(result["content"]), "available recipients") {
				t.Fatalf("%s error: %+v", tc.tool, raw)
			}
		}
		snap, err := rig.cli.GetTask(ctx, taskID)
		if err != nil || snap.LatestBoardSeq != note.Post.Seq {
			t.Fatalf("rejected posts advanced board: %+v (%v)", snap, err)
		}
		// Unprocessed history for Alice must not wake her when a new post only targets Bob.
		_, err = rig.srv.Coordinator().Store().AppendBoardPost(ctx, protocol.BoardPost{TaskID: taskID, Kind: protocol.PostProgress, AuthorID: "lead", Recipients: []string{"alice"}, Body: "older inbox item"})
		testutil.NoError(t, err)
		for _, msg := range []string{
			"@oai/sky @codex @lead @all @alice @bob",
			"contact user@example.com or foo@all or pkg@bob without waking anyone",
			"email a.b@alice and test@all should also stay silent",
		} {
			postResp := lead.postToBoard(taskID, msg)
			if len(postResp.Post.Recipients) != 0 {
				t.Fatalf("expected 0 recipients for %q, got %v", msg, postResp.Post.Recipients)
			}
		}

		// Give coordinator plenty of time; neither worker should wake.
		time.Sleep(150 * time.Millisecond)
		if aliceTurns.Load() != 1 || bobTurns.Load() != 1 {
			t.Fatalf("expected non-boundary @ mentions not to wake workers, got alice=%d bob=%d", aliceTurns.Load(), bobTurns.Load())
		}

		// Positive control: the explicit ID, group and name resolve to Bob once.
		wakeBob := lead.postToBoard(taskID, "please check @alice @all now", bobSpawn.Worker.ID, " @GENERALS ", "@bob")
		if !slices.Equal(wakeBob.Post.Recipients, []string{"bob"}) {
			t.Fatalf("expected recipient [bob], got %v", wakeBob.Post.Recipients)
		}
		waitUntilE2E(t, 5*time.Second, "bob woken by valid @bob mention", func() bool {
			return bobTurns.Load() == 2
		})
		if aliceTurns.Load() != 1 {
			t.Fatalf("expected alice to stay at 1 turn when only @bob mentioned, got %d", aliceTurns.Load())
		}
	})

	t.Run("pre-spawn @all broadcast is excluded from new worker cursor and first prompt", func(t *testing.T) {
		var (
			mu               sync.Mutex
			latecomerPrompts []string
		)
		rig := newE2ERig(t, e2eRigOptions{
			MonitorInterval: -1,
			Handlers: map[string]e2eWorkerHandler{
				"latecomer": func(ctx context.Context, tc *fakeacp.TurnContext, _ *mcpSession) (sdk.PromptResponse, error) {
					mu.Lock()
					latecomerPrompts = append(latecomerPrompts, tc.PromptText)
					mu.Unlock()
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
			},
		})
		lead := rig.newLeadMCP()
		defer lead.close()

		taskID := rig.createTask(lead, "Board Head Cursor on Spawn",
			"Do not replay pre-spawn @all broadcasts into new worker initial prompt", map[string]any{
				"worktree_mode": "off",
			})

		// Broadcast @all BEFORE spawning latecomer.
		preAll := lead.postToBoard(taskID, "@all PRE_SPAWN_ALL_BROADCAST_MARKER historical announcement", "all")
		if !slices.Contains(preAll.Post.Recipients, protocol.MemberAll) {
			t.Fatalf("expected @all recipient on pre-spawn broadcast, got %v", preAll.Post.Recipients)
		}

		// Spawn latecomer AFTER the @all post.
		lateSpawn := lead.spawn(taskID, e2eAssignment{name: "latecomer", role: "general", brief: "fresh assignment after broadcast"})
		if lateSpawn.BriefPost == nil || lateSpawn.BriefPost.Seq != preAll.Post.Seq+1 {
			t.Fatalf("expected brief post right after pre-spawn @all (#%d), got %+v", preAll.Post.Seq, lateSpawn.BriefPost)
		}

		waitUntilE2E(t, 5*time.Second, "latecomer completes initial turn", func() bool {
			snap, err := rig.cli.GetTask(ctx, taskID)
			mu.Lock()
			n := len(latecomerPrompts)
			mu.Unlock()
			return err == nil && n == 1 && workerStatusByID(snap.Workers, lateSpawn.Worker.ID) == protocol.WorkerIdle
		})

		mu.Lock()
		turn1Prompt := latecomerPrompts[0]
		mu.Unlock()
		if strings.Contains(turn1Prompt, "PRE_SPAWN_ALL_BROADCAST_MARKER") || strings.Contains(turn1Prompt, "Additional messages:") {
			t.Fatalf("expected pre-spawn @all broadcast to be excluded from latecomer first prompt, got:\n%s", turn1Prompt)
		}
		if !strings.Contains(turn1Prompt, "fresh assignment after broadcast") {
			t.Fatalf("expected latecomer brief in first prompt, got:\n%s", turn1Prompt)
		}

		// Verify cursor started at board head (preAll.Seq) and advanced to BriefPost.Seq, leaving Inbox unread empty.
		cur, err := rig.srv.Coordinator().Store().GetMemberCursor(ctx, taskID, "latecomer")
		if err != nil || cur.LastReadSeq != lateSpawn.BriefPost.Seq || cur.LastProcessedSeq != lateSpawn.BriefPost.Seq {
			t.Fatalf("expected latecomer cursor at brief seq #%d, got %+v (%v)", lateSpawn.BriefPost.Seq, cur, err)
		}
		inbox, err := rig.cli.Inbox(ctx, taskID, "latecomer")
		if err != nil || len(inbox.UnreadPosts) != 0 {
			t.Fatalf("expected 0 unread posts for latecomer after brief, got %+v (%v)", inbox, err)
		}

		// Positive control: a new @all broadcast AFTER spawn DOES wake latecomer on turn 2.
		lead.postToBoard(taskID, "@all POST_SPAWN_ALL_BROADCAST_MARKER live update", "all")
		waitUntilE2E(t, 5*time.Second, "latecomer woken by post-spawn @all", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(latecomerPrompts) == 2
		})
		mu.Lock()
		turn2Prompt := latecomerPrompts[1]
		mu.Unlock()
		if !strings.Contains(turn2Prompt, "POST_SPAWN_ALL_BROADCAST_MARKER") {
			t.Fatalf("expected post-spawn @all in turn 2 prompt, got:\n%s", turn2Prompt)
		}
	})
}

// --- Helpers ---

var (
	rePromptSubmitSeq     = regexp.MustCompile(`(?m)^- #(\d+) \[submit_verify\]`)
	rePromptSubmitSeqMeta = regexp.MustCompile(`(?m)^\s*submit_post_seq:\s*#(\d+)\s*$`)
)

func verifyFixtureFiles(worktree string, paths []string, command string) (output string, passed bool, err error) {
	for _, path := range paths {
		if _, err := os.Stat(filepath.Join(worktree, path)); err != nil {
			return "", false, fmt.Errorf("sample_path %q missing in worktree %q: %w", path, worktree, err)
		}
	}
	output, passed = runCommandInDir(worktree, command)
	return output, passed, nil
}

func extractPromptSeq(pattern *regexp.Regexp, promptText string) (int64, bool) {
	m := pattern.FindStringSubmatch(promptText)
	if len(m) < 2 {
		return 0, false
	}
	v, err := strconv.ParseInt(m[1], 10, 64)
	return v, err == nil && v > 0
}

func extractPromptMetaField(promptText, key string) string {
	re := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(key) + `:\s*(.+?)\s*$`)
	m := re.FindStringSubmatch(promptText)
	if len(m) < 2 {
		return ""
	}
	return strings.TrimSpace(m[1])
}

func workerStatusByID(workers []protocol.Worker, id string) protocol.WorkerStatus {
	for _, w := range workers {
		if w.ID == id {
			return w.Status
		}
	}
	return ""
}

func waitUntilE2E(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}

func runCommandInDir(dir, cmdLine string) (string, bool) {
	fields := strings.Fields(cmdLine)
	if len(fields) == 0 {
		return "empty command", false
	}
	cmd := exec.Command(fields[0], fields[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

func runGoTest(dir string) (string, bool) {
	return runCommandInDir(dir, "go test -v ./...")
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=E2E",
			"GIT_AUTHOR_EMAIL=e2e@local",
			"GIT_COMMITTER_NAME=E2E",
			"GIT_COMMITTER_EMAIL=e2e@local",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	run("init", "-b", "main")
	run("add", "-A")
	run("commit", "-m", "initial commit")
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("MarshalIndent %s: %v", path, err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}
