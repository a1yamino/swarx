package e2e_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/a1yamino/open-swarm/internal/acp"
	"github.com/a1yamino/open-swarm/internal/client"
	"github.com/a1yamino/open-swarm/internal/daemon"
	"github.com/a1yamino/open-swarm/internal/mcp"
	"github.com/a1yamino/open-swarm/internal/protocol"
	"github.com/a1yamino/open-swarm/internal/swarm"
	"github.com/a1yamino/open-swarm/internal/worktree"
	"github.com/a1yamino/open-swarm/tests/fakeacp"
)

// e2eWorkerHandler handles one scripted ACP worker turn using real MCP worker
// tools backed by the running open-swarmd server.
type e2eWorkerHandler func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error)

// e2eRig wires together a real daemon.Server over Unix socket, real SQLite WAL
// store, real worktree.Manager, real ptyhost, real client.Client, real Lead and
// Worker mcp.Server instances, and deterministic acp + fakeacp runtimes.
type e2eRig struct {
	t            *testing.T
	sockDir      string
	sockPath     string
	stateDir     string
	configDir    string
	homeDir      string
	worktreeRoot string
	repoDir      string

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
	workerID    string
	workerToken string
}

type e2eRigOptions struct {
	CopyCSVFixture  bool
	MonitorInterval time.Duration
	Handlers        map[string]e2eWorkerHandler // keyed by worker Name (or "*")
}

func newE2ERig(t *testing.T, opts e2eRigOptions) *e2eRig {
	t.Helper()

	// macOS Unix socket sun_path limit is 104 bytes; keep sockDir short.
	sockDir, err := os.MkdirTemp("/tmp", "oswe2e-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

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
		copyDir(t, filepath.Join("fixtures", "csv-export"), repoDir)
	} else {
		if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# e2e\n"), 0o644); err != nil {
			t.Fatalf("write README: %v", err)
		}
	}
	initGitRepo(t, repoDir)

	rig := &e2eRig{
		t:            t,
		sockDir:      sockDir,
		sockPath:     filepath.Join(sockDir, "d.sock"),
		stateDir:     stateDir,
		configDir:    configDir,
		homeDir:      homeDir,
		worktreeRoot: wtRoot,
		repoDir:      repoDir,
		workerCreds:  make(map[string]workerCreds),
		handlers:     opts.Handlers,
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
		StateDir:           rig.stateDir,
		ConfigDir:          rig.configDir,
		GlobalProfilesPath: filepath.Join(rig.configDir, "profiles.yaml"),
		GlobalPolicyPath:   filepath.Join(rig.configDir, "policy.yaml"),
		HomeDir:            rig.homeDir,
		LookPath:           lookPath,
		ACPPool:            pool,
		Worktree:           daemon.NewWorktreeManager(worktree.WithWorktreeRoot(rig.worktreeRoot)),
		MonitorInterval:    monInterval,
		SSEKeepalive:       250 * time.Millisecond,
		DefaultWaitTimeout: 5 * time.Second,
		WorkerMCPConfig: func(taskID, workerID, workerToken string) []swarm.MCPServerConfig {
			rig.mu.Lock()
			rig.workerCreds[workerID] = workerCreds{
				taskID:      taskID,
				workerID:    workerID,
				workerToken: workerToken,
			}
			rig.mu.Unlock()
			return []swarm.MCPServerConfig{
				{
					Name:    "openswarm",
					Command: "in-process-mcp-worker",
					Args:    []string{"--task", taskID, "--worker", workerID},
					Env: map[string]string{
						"OPEN_SWARM_SOCKET":       rig.sockPath,
						"OPEN_SWARM_WORKER_TOKEN": workerToken,
					},
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("daemon.NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("daemon.Start: %v", err)
	}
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
			creds = workerCreds{taskID: w.TaskID, workerID: workerID, workerToken: tok}
		}
	}

	wmcp := startWorkerMCP(r.t, r.sockPath, creds.taskID, creds.workerID, creds.workerToken)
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
	return startMCPSession(r.t, srv)
}

func (r *e2eRig) exportArtifacts(taskID, label string) string {
	r.t.Helper()
	baseDir := strings.TrimSpace(os.Getenv("OPEN_SWARM_E2E_ARTIFACT_DIR"))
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
	t      *testing.T
	inW    *io.PipeWriter
	outR   *bufio.Reader
	cancel context.CancelFunc
	done   chan error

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
	sess := startMCPSession(t, srv)
	origDone := sess.done
	sess.done = make(chan error, 1)
	go func() {
		err := <-origDone
		_ = wcli.Close()
		sess.done <- err
	}()
	return sess
}

func startMCPSession(t *testing.T, srv *mcp.Server) *mcpSession {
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
	s := &mcpSession{
		t:      t,
		inW:    inW,
		outR:   bufio.NewReaderSize(outR, 64*1024),
		cancel: cancel,
		done:   done,
	}
	s.initialize()
	return s
}

func (m *mcpSession) close() {
	m.mu.Lock()
	_ = m.inW.Close()
	m.mu.Unlock()
	m.cancel()
	select {
	case <-m.done:
	case <-time.After(3 * time.Second):
		m.t.Errorf("mcp session did not shut down within 3s")
	}
}

func (m *mcpSession) initialize() {
	m.t.Helper()
	resp := m.rpc("initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"clientInfo":      map[string]any{"name": "e2e-harness", "version": "1.0.0"},
	})
	if resp["error"] != nil {
		m.t.Fatalf("mcp initialize error: %v", resp["error"])
	}
}

func (m *mcpSession) rpc(method string, params any) map[string]any {
	m.t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      m.nextID,
		"method":  method,
		"params":  params,
	}
	b, err := json.Marshal(req)
	if err != nil {
		m.t.Fatalf("marshal mcp request: %v", err)
	}
	if _, err := m.inW.Write(append(b, '\n')); err != nil {
		m.t.Fatalf("write mcp request: %v", err)
	}
	line, err := m.outR.ReadBytes('\n')
	if err != nil {
		m.t.Fatalf("read mcp response for %s: %v", method, err)
	}
	var out map[string]any
	if err := json.Unmarshal(line, &out); err != nil {
		m.t.Fatalf("unmarshal mcp response for %s: %v (%s)", method, err, string(line))
	}
	return out
}

func (m *mcpSession) listTools() []string {
	m.t.Helper()
	resp := m.rpc("tools/list", map[string]any{})
	if resp["error"] != nil {
		m.t.Fatalf("tools/list error: %v", resp["error"])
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
	m.t.Helper()
	return m.rpc("tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
}

func (m *mcpSession) callTool(name string, args map[string]any, dst any) {
	m.t.Helper()
	resp := m.callRaw(name, args)
	if resp["error"] != nil {
		m.t.Fatalf("mcp %s rpc error: %v", name, resp["error"])
	}
	res, ok := resp["result"].(map[string]any)
	if !ok {
		m.t.Fatalf("mcp %s invalid result: %#v", name, resp["result"])
	}
	if isErr, _ := res["isError"].(bool); isErr {
		m.t.Fatalf("mcp %s returned tool error: %v", name, res["content"])
	}
	content := res["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)
	if dst != nil {
		if err := json.Unmarshal([]byte(text), dst); err != nil {
			m.t.Fatalf("unmarshal mcp %s payload: %v\npayload: %s", name, err, text)
		}
	}
}

// --- E2E Tests ---

func TestE2ECSVExportFullLifecycleAndSafeMerge(t *testing.T) {
	ctx := context.Background()

	var (
		fixerNativeSIDs []string
		fixerWorktree   string
		submittedSHAs   []string
		mu              sync.Mutex
	)

	handlers := map[string]e2eWorkerHandler{
		"fixer": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
			mu.Lock()
			fixerNativeSIDs = append(fixerNativeSIDs, string(tc.SessionID))
			fixerWorktree = tc.Cwd
			mu.Unlock()

			// Verify worker MCP strictly rejects privileged swarm_* calls!
			privResp := wmcp.callRaw("swarm_complete", map[string]any{"task_id": "any", "summary": "bypass"})
			if privResp["error"] == nil {
				return sdk.PromptResponse{}, fmt.Errorf("worker MCP allowed privileged swarm_complete call")
			}

			if tc.Turn == 1 {
				// Partial fix: fixes empty-orders trailing blank line, but intentionally
				// leaves comma/double-quote RFC 4180 escaping broken so verifier rejects!
				partial := `package csvexport

import (
	"fmt"
	"io"
	"strings"
)

const Header = "id,customer,amount"

type Order struct {
	ID          int
	Customer    string
	AmountCents int64
}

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

func ExportString(orders []Order) (string, error) {
	var b strings.Builder
	if err := Export(&b, orders); err != nil {
		return "", err
	}
	return b.String(), nil
}

func FormatAmount(cents int64) string {
	sign := ""
	if cents < 0 {
		sign = "-"
		cents = -cents
	}
	return fmt.Sprintf("%s%d.%02d", sign, cents/100, cents%100)
}
`
				if err := os.WriteFile(filepath.Join(tc.Cwd, "exporter.go"), []byte(partial), 0o644); err != nil {
					return sdk.PromptResponse{}, err
				}
				var sub protocol.SubmitVerifyResponse
				wmcp.callTool("worker_submit_verify", map[string]any{
					"summary":        "Fixed empty orders trailing blank line; ready for verification in " + tc.Cwd,
					"commit_message": "fix(csv): handle empty orders slice",
					"verifiers":      []string{"verifier"},
				}, &sub)
				mu.Lock()
				submittedSHAs = append(submittedSHAs, sub.RefSHA)
				mu.Unlock()
				return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
			}

			// Turn 2 (woken by verify_fail in the ORIGINAL fixer session!):
			// Complete RFC 4180 CSV fix using encoding/csv and run `go test ./...` inside worktree.
			complete := `package csvexport

import (
	"encoding/csv"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const Header = "id,customer,amount"

type Order struct {
	ID          int
	Customer    string
	AmountCents int64
}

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

func ExportString(orders []Order) (string, error) {
	var b strings.Builder
	if err := Export(&b, orders); err != nil {
		return "", err
	}
	return b.String(), nil
}

func FormatAmount(cents int64) string {
	sign := ""
	if cents < 0 {
		sign = "-"
		cents = -cents
	}
	return fmt.Sprintf("%s%d.%02d", sign, cents/100, cents%100)
}
`
			if err := os.WriteFile(filepath.Join(tc.Cwd, "exporter.go"), []byte(complete), 0o644); err != nil {
				return sdk.PromptResponse{}, err
			}
			var sub protocol.SubmitVerifyResponse
			wmcp.callTool("worker_submit_verify", map[string]any{
				"summary":        "Use encoding/csv for full RFC 4180 escaping; verified locally in " + tc.Cwd,
				"commit_message": "fix(csv): escape commas and double quotes per RFC 4180",
				"verifiers":      []string{"verifier"},
			}, &sub)
			mu.Lock()
			submittedSHAs = append(submittedSHAs, sub.RefSHA)
			mu.Unlock()
			return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
		},
		"verifier": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
			var board protocol.ListBoardResponse
			wmcp.callTool("worker_read_board", map[string]any{}, &board)

			// Find the latest submit_verify post.
			var latestSub *protocol.BoardPost
			for i := range board.Posts {
				if board.Posts[i].Kind == protocol.PostSubmitVerify {
					latestSub = &board.Posts[i]
				}
			}
			if latestSub == nil {
				// Still waiting on fixer's first submission.
				return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
			}

			mu.Lock()
			wtPath := fixerWorktree
			mu.Unlock()
			targetID, _ := latestSub.Metadata["author_worker_id"].(string)

			// Run REAL `go test ./...` in the fixer's isolated worktree at RefSHA!
			testOut, passed := runGoTest(wtPath)
			if !passed {
				var rep protocol.ReportVerifyResponse
				wmcp.callTool("worker_report_verify", map[string]any{
					"target_id":    targetID,
					"ref_sha":      latestSub.RefSHA,
					"result":       "fail",
					"summary":      "RFC 4180 escaping still failing in " + latestSub.RefSHA,
					"failed_tests": []string{"TestExportEscapesSpecialCharacters"},
					"repro_steps":  "cd " + wtPath + " && go test -v ./...\n" + testOut,
				}, &rep)
				return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
			}

			var rep protocol.ReportVerifyResponse
			wmcp.callTool("worker_report_verify", map[string]any{
				"target_id": targetID,
				"ref_sha":   latestSub.RefSHA,
				"result":    "pass",
				"summary":   "All csvexport unit & RFC 4180 round-trip tests passed at " + latestSub.RefSHA,
			}, &rep)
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

	// Verify Lead MCP tool list includes swarm_* and excludes worker_*.
	leadTools := lead.listTools()
	if !slices.Contains(leadTools, "swarm_list_profiles") || !slices.Contains(leadTools, "swarm_complete") {
		t.Fatalf("unexpected lead tool list: %v", leadTools)
	}

	// 1) Profiles & Safety: default `self` only; pi/claude appear ONLY as unauthorized candidates.
	var listResp protocol.ListProfilesResponse
	lead.callTool("swarm_list_profiles", map[string]any{
		"workspace_path": rig.repoDir,
		"lead_agent":     "agy",
		"include_detect": true,
	}, &listResp)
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
	var createResp protocol.CreateTaskResponse
	lead.callTool("swarm_create_task", map[string]any{
		"workspace_path":     rig.repoDir,
		"title":              "Fix CSV Export",
		"goal":               "Fix empty-orders trailing newline and RFC 4180 CSV escaping",
		"conventions":        []string{"Keep CGO_ENABLED=0", "Do not spawn private subagents"},
		"lead_agent":         "agy",
		"lead_approval_mode": "lead_delegated",
		"allow_lead_merge":   false,
		"worktree_mode":      "on",
		"rework_limit":       3,
	}, &createResp)
	taskID := createResp.Task.ID

	// Spawn verifier and fixer (isolated worktree).
	var verifierSpawn protocol.SpawnWorkerResponse
	lead.callTool("swarm_spawn", map[string]any{
		"task_id":    taskID,
		"name":       "verifier",
		"role":       "verifier",
		"profile_id": "codex-verifier",
		"brief":      "Verify @fixer submissions by running go test ./... on the anchored commit SHA.",
		"worktree":   "off",
	}, &verifierSpawn)

	var fixerSpawn protocol.SpawnWorkerResponse
	lead.callTool("swarm_spawn", map[string]any{
		"task_id":    taskID,
		"name":       "fixer",
		"role":       "fixer",
		"profile_id": "self",
		"brief":      "Fix exporter.go bugs and submit for verification via worker_submit_verify.",
		"worktree":   "on",
	}, &fixerSpawn)

	if fixerSpawn.Worker.BranchName == "" || fixerSpawn.Worker.WorktreePath == "" {
		t.Fatalf("expected fixer in isolated worktree, got %+v", fixerSpawn.Worker)
	}

	// 3) Wait until verification passes and unauthorized merge pauses in `waiting_merge`!
	var mergePauseEv protocol.WaitEvent
	deadline := time.Now().Add(15 * time.Second)
	var cursorSeq int64
	for time.Now().Before(deadline) {
		var wresp protocol.WaitResponse
		lead.callTool("swarm_wait", map[string]any{
			"task_id":         taskID,
			"since_seq":       cursorSeq,
			"timeout_seconds": 5,
		}, &wresp)
		cursorSeq = max(cursorSeq, wresp.Event.Seq)
		if wresp.Event.Type == protocol.EventMergeConflict {
			mergePauseEv = wresp.Event
			break
		}
	}
	if mergePauseEv.Type != protocol.EventMergeConflict || mergePauseEv.Merge == nil || mergePauseEv.Merge.Reason != "unauthorized" {
		t.Fatalf("expected EventMergeConflict(unauthorized) after verify_pass, got %+v", mergePauseEv)
	}

	// Assert rework loop happened in the SAME original fixer session and produced 2 distinct SHAs.
	mu.Lock()
	if len(fixerNativeSIDs) != 2 || fixerNativeSIDs[0] == "" || fixerNativeSIDs[0] != fixerNativeSIDs[1] {
		mu.Unlock()
		t.Fatalf("expected original fixer session woken for rework (same session ID across 2 turns), got %v", fixerNativeSIDs)
	}
	if len(submittedSHAs) != 2 || submittedSHAs[0] == submittedSHAs[1] {
		mu.Unlock()
		t.Fatalf("expected 2 distinct immutable commit SHAs across rework, got %v", submittedSHAs)
	}
	finalSHA := submittedSHAs[1]
	mu.Unlock()

	// Verify board contains verify_fail followed by verify_pass anchored to finalSHA.
	board, err := rig.cli.ListBoard(ctx, taskID, client.ListBoardOptions{})
	if err != nil {
		t.Fatalf("ListBoard: %v", err)
	}
	var sawFail, sawPass bool
	for _, p := range board.Posts {
		if p.Kind == protocol.PostVerifyFail {
			sawFail = true
		}
		if p.Kind == protocol.PostVerifyPass && p.RefSHA == finalSHA {
			sawPass = true
		}
	}
	if !sawFail || !sawPass {
		t.Fatalf("expected verify_fail and verify_pass(sha=%s) on board, sawFail=%v sawPass=%v", finalSHA, sawFail, sawPass)
	}

	// Main repo must STILL be untouched (failing initial fixture tests) before merge!
	if _, ok := runGoTest(rig.repoDir); ok {
		t.Fatal("main repo tests passed prematurely before merge")
	}

	// 4) Dirty main worktree protection: user has uncommitted edit -> merge pauses safely
	// with dirty_worktree AND preserves user's uncommitted file!
	userWIP := filepath.Join(rig.repoDir, "user_notes.tmp")
	if err := os.WriteFile(userWIP, []byte("precious user WIP\n"), 0o644); err != nil {
		t.Fatalf("write user WIP: %v", err)
	}
	allowTrue := true
	dirtyMerge, err := rig.cli.Merge(ctx, taskID, protocol.MergeRequest{
		WorkerID:      fixerSpawn.Worker.ID,
		ExpectedSHA:   finalSHA,
		Actor:         protocol.MemberUser,
		AllowLeadFlag: &allowTrue, // user now authorizes allow_lead_merge=true
	})
	if err != nil {
		t.Fatalf("Merge with dirty worktree should return safe pause, got err: %v", err)
	}
	if dirtyMerge.Merged || dirtyMerge.TaskStatus != protocol.TaskWaitingMerge || dirtyMerge.WaitingReason != "dirty_worktree" {
		t.Fatalf("expected safe waiting_merge(dirty_worktree), got %+v", dirtyMerge)
	}
	if gotWIP, err := os.ReadFile(userWIP); err != nil || string(gotWIP) != "precious user WIP\n" {
		t.Fatalf("user uncommitted WIP was lost/corrupted: %q (%v)", string(gotWIP), err)
	}
	var dirtyWait protocol.WaitResponse
	lead.callTool("swarm_wait", map[string]any{
		"task_id":         taskID,
		"since_seq":       cursorSeq,
		"timeout_seconds": 3,
	}, &dirtyWait)
	if dirtyWait.Event.Type != protocol.EventMergeConflict || dirtyWait.Event.Merge == nil || dirtyWait.Event.Merge.Reason != "dirty_worktree" {
		t.Fatalf("expected EventMergeConflict(dirty_worktree) from swarm_wait, got %+v", dirtyWait.Event)
	}
	cursorSeq = max(cursorSeq, dirtyWait.Event.Seq)
	_ = os.Remove(userWIP)

	// 5) Authorized merge via Lead MCP `swarm_merge` now succeeds cleanly!
	var mergeResp protocol.MergeResponse
	lead.callTool("swarm_merge", map[string]any{
		"task_id":       taskID,
		"worker_id":     fixerSpawn.Worker.ID,
		"expected_sha":  finalSHA,
		"cleanup_after": true,
	}, &mergeResp)
	if !mergeResp.Merged || mergeResp.MergedSHA == "" {
		t.Fatalf("expected clean authorized merge, got %+v", mergeResp)
	}

	// Wait delivers ready_for_lead after merge.
	var readyResp protocol.WaitResponse
	lead.callTool("swarm_wait", map[string]any{
		"task_id":         taskID,
		"since_seq":       cursorSeq,
		"timeout_seconds": 3,
	}, &readyResp)
	if readyResp.Event.Type != protocol.EventReadyForLead {
		t.Fatalf("expected EventReadyForLead after merge, got %+v", readyResp.Event)
	}

	// Main repository `go test ./...` MUST now PASS 100%!
	mainOut, mainOK := runGoTest(rig.repoDir)
	if !mainOK {
		t.Fatalf("expected merged main repository tests to PASS 100%%, got failure:\n%s", mainOut)
	}

	// Final review -> swarm_complete via Lead MCP!
	var completedTask protocol.Task
	lead.callTool("swarm_complete", map[string]any{
		"task_id": taskID,
		"summary": "CSV export empty-orders & RFC 4180 bugs fixed, verified on branch, and merged cleanly.",
	}, &completedTask)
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
					var sub protocol.SubmitVerifyResponse
					wmcp.callTool("worker_submit_verify", map[string]any{
						"summary":   fmt.Sprintf("attempt %d", r),
						"verifiers": []string{"verifier"},
					}, &sub)
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
				"verifier": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
					var board protocol.ListBoardResponse
					wmcp.callTool("worker_read_board", map[string]any{}, &board)
					var latest *protocol.BoardPost
					for i := range board.Posts {
						if board.Posts[i].Kind == protocol.PostSubmitVerify {
							latest = &board.Posts[i]
						}
					}
					if latest == nil {
						return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
					}
					targetID, _ := latest.Metadata["author_worker_id"].(string)
					var rep protocol.ReportVerifyResponse
					wmcp.callTool("worker_report_verify", map[string]any{
						"target_id":    targetID,
						"ref_sha":      latest.RefSHA,
						"result":       "fail",
						"summary":      "failing check on " + latest.RefSHA,
						"failed_tests": []string{"TestRegression"},
					}, &rep)
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
			},
		})

		lead := rig.newLeadMCP()
		defer lead.close()

		var createResp protocol.CreateTaskResponse
		lead.callTool("swarm_create_task", map[string]any{
			"workspace_path": rig.repoDir,
			"title":          "Circuit Breaker Test",
			"goal":           "Trigger 3-round rework escalation",
			"lead_agent":     "agy",
			"worktree_mode":  "on",
			"rework_limit":   3,
		}, &createResp)
		taskID := createResp.Task.ID

		lead.callTool("swarm_spawn", map[string]any{
			"task_id": taskID, "name": "verifier", "role": "verifier", "profile_id": "self", "brief": "verify", "worktree": "off",
		}, nil)
		lead.callTool("swarm_spawn", map[string]any{
			"task_id": taskID, "name": "fixer", "role": "fixer", "profile_id": "self", "brief": "fix", "worktree": "on",
		}, nil)

		var escEv protocol.WaitEvent
		deadline := time.Now().Add(10 * time.Second)
		var seq int64
		for time.Now().Before(deadline) {
			var wr protocol.WaitResponse
			lead.callTool("swarm_wait", map[string]any{
				"task_id": taskID, "since_seq": seq, "timeout_seconds": 3,
			}, &wr)
			seq = max(seq, wr.Event.Seq)
			if wr.Event.Type == protocol.EventReworkEscalated {
				escEv = wr.Event
				break
			}
		}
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

					// 1) Workspace-local safe command -> auto-allow (policy_auto)
					r1 := askPerm("run_command", sdk.ToolKindExecute, map[string]any{"CommandLine": "go test ./...", "Cwd": tc.Cwd}, nil)
					// 2) `git push origin feature` -> ask (blocks ONLY perm-worker; approved via lead_delegated)
					r2 := askPerm("run_command", sdk.ToolKindExecute, map[string]any{"CommandLine": "git push origin feature", "Cwd": tc.Cwd}, nil)
					// 3) `git push origin second` -> ask (lead switches to always_allow dynamically!)
					r3 := askPerm("run_command", sdk.ToolKindExecute, map[string]any{"CommandLine": "git push origin second", "Cwd": tc.Cwd}, nil)
					// 4) Hard redline `git push --force origin main` -> hard deny even with always_allow ON!
					r4 := askPerm("run_command", sdk.ToolKindExecute, map[string]any{"CommandLine": "git push --force origin main", "Cwd": tc.Cwd}, nil)
					// 5) Hard redline reading `~/.ssh/id_rsa` -> hard deny even with always_allow ON!
					r5 := askPerm("read_file", sdk.ToolKindRead, map[string]any{"Path": "~/.ssh/id_rsa"}, []sdk.ToolCallLocation{{Path: "~/.ssh/id_rsa"}})

					mu.Lock()
					permResults = []string{r1, r2, r3, r4, r5}
					mu.Unlock()
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
				"fast-worker": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
					var pr protocol.PostMessageResponse
					wmcp.callTool("worker_post", map[string]any{"body": "concurrent worker finished unobstructed"}, &pr)
					fastCompleted.Store(true)
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
			},
		})

		lead := rig.newLeadMCP()
		defer lead.close()

		var createResp protocol.CreateTaskResponse
		lead.callTool("swarm_create_task", map[string]any{
			"workspace_path":     rig.repoDir,
			"title":              "Permissions E2E",
			"goal":               "Exercise allow, ask, lead_delegated, always_allow toggle, and hard deny",
			"lead_agent":         "agy",
			"lead_approval_mode": "lead_delegated",
			"worktree_mode":      "off",
		}, &createResp)
		taskID := createResp.Task.ID

		lead.callTool("swarm_spawn", map[string]any{
			"task_id": taskID, "name": "perm-worker", "role": "fixer", "profile_id": "self", "brief": "run perm steps",
		}, nil)

		// Wait for first `permission_requested` (git push origin feature).
		var req1 protocol.WaitResponse
		lead.callTool("swarm_wait", map[string]any{
			"task_id": taskID, "since_seq": 0, "timeout_seconds": 5,
		}, &req1)
		if req1.Event.Type != protocol.EventPermissionRequested || req1.Event.Permission == nil {
			t.Fatalf("expected permission_requested #1, got %+v", req1.Event)
		}
		if !strings.Contains(req1.Event.Permission.CommandOrPath, "git push origin feature") {
			t.Fatalf("unexpected first ask command: %+v", req1.Event.Permission)
		}

		// While perm-worker is blocked on RequestPermission, spawn fast-worker and confirm it completes unobstructed!
		lead.callTool("swarm_spawn", map[string]any{
			"task_id": taskID, "name": "fast-worker", "role": "general", "profile_id": "self", "brief": "run immediately",
		}, nil)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && !fastCompleted.Load() {
			time.Sleep(20 * time.Millisecond)
		}
		if !fastCompleted.Load() {
			t.Fatal("fast-worker was blocked while perm-worker waited on permission")
		}

		// Lead approves #1 via swarm_approve (decided_by = lead_delegated).
		var appResp protocol.ApprovePermissionResponse
		lead.callTool("swarm_approve", map[string]any{
			"task_id":       taskID,
			"permission_id": req1.Event.Permission.ID,
			"decision":      "allow",
			"reason":        "delegated lead approved feature push",
		}, &appResp)
		if appResp.Permission.DecidedBy != protocol.DecidedByLeadDelegated {
			t.Fatalf("expected decided_by=lead_delegated, got %q", appResp.Permission.DecidedBy)
		}

		// Wait for second `permission_requested` (git push origin second), then toggle always_allow ON!
		var req2 protocol.WaitResponse
		lead.callTool("swarm_wait", map[string]any{
			"task_id": taskID, "since_seq": req1.Event.Seq, "timeout_seconds": 5,
		}, &req2)
		if req2.Event.Type != protocol.EventPermissionRequested || req2.Event.Permission == nil {
			t.Fatalf("expected permission_requested #2, got %+v", req2.Event)
		}

		var modeResp protocol.SetApprovalModeResponse
		lead.callTool("swarm_set_approval_mode", map[string]any{
			"task_id": taskID,
			"mode":    "always_allow",
		}, &modeResp)
		if len(modeResp.AutoResolved) != 1 || modeResp.AutoResolved[0].DecidedBy != protocol.DecidedByAlwaysAllow {
			t.Fatalf("expected pending ask auto-resolved by always_allow, got %+v", modeResp.AutoResolved)
		}

		// Wait for perm-worker to finish all 5 checks.
		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			done := len(permResults) == 5
			mu.Unlock()
			if done {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		mu.Lock()
		gotResults := append([]string(nil), permResults...)
		mu.Unlock()
		wantResults := []string{"allow_once", "allow_once", "allow_once", "reject_once", "reject_once"}
		if !slices.Equal(gotResults, wantResults) {
			t.Fatalf("unexpected permission outcomes\n got: %v\nwant: %v", gotResults, wantResults)
		}

		// Toggle always_allow back off to manual cleanly.
		lead.callTool("swarm_set_approval_mode", map[string]any{
			"task_id": taskID,
			"mode":    "manual",
		}, &modeResp)
		if modeResp.Task.LeadApprovalMode != protocol.ApprovalManual {
			t.Fatalf("expected mode toggled back to manual, got %q", modeResp.Task.LeadApprovalMode)
		}

		// Inspect full SQLite permission_requests audit trail.
		audit, err := rig.cli.ListPermissions(ctx, taskID, false)
		if err != nil || len(audit.Permissions) != 5 {
			t.Fatalf("expected 5 permission audit records in SQLite, got %d (%v)", len(audit.Permissions), err)
		}
		if audit.Permissions[0].DecidedBy != protocol.DecidedByPolicyAuto || audit.Permissions[0].Decision != protocol.DecisionAllow {
			t.Fatalf("unexpected audit[0]: %+v", audit.Permissions[0])
		}
		if audit.Permissions[1].DecidedBy != protocol.DecidedByLeadDelegated || audit.Permissions[1].Decision != protocol.DecisionAllow {
			t.Fatalf("unexpected audit[1]: %+v", audit.Permissions[1])
		}
		if audit.Permissions[2].DecidedBy != protocol.DecidedByAlwaysAllow || audit.Permissions[2].Decision != protocol.DecisionAllow {
			t.Fatalf("unexpected audit[2]: %+v", audit.Permissions[2])
		}
		for _, idx := range []int{3, 4} {
			if audit.Permissions[idx].DecidedBy != protocol.DecidedByPolicyAuto || audit.Permissions[idx].Decision != protocol.DecisionDeny || !audit.Permissions[idx].NonDelegable {
				t.Fatalf("expected hard non-delegable policy_auto deny at audit[%d], got %+v", idx, audit.Permissions[idx])
			}
		}
	})

	t.Run("clarification flow, quota switch profile, @monitor stall wakeup, and PTY detach/reattach", func(t *testing.T) {
		var (
			clarifyTurn2Text atomic.Value
			switchedPrompt   atomic.Value
		)
		rig := newE2ERig(t, e2eRigOptions{
			MonitorInterval: 100 * time.Millisecond,
			Handlers: map[string]e2eWorkerHandler{
				"clarifier": func(ctx context.Context, tc *fakeacp.TurnContext, wmcp *mcpSession) (sdk.PromptResponse, error) {
					if tc.Turn == 1 {
						var postResp protocol.PostMessageResponse
						wmcp.callTool("worker_ask_lead", map[string]any{
							"question": "Should zero-order exports omit the trailing newline?",
							"options":  []string{"header-only", "blank-line"},
						}, &postResp)
						return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
					}
					clarifyTurn2Text.Store(tc.PromptText)
					return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
				},
				"quota-worker": func(ctx context.Context, tc *fakeacp.TurnContext, _ *mcpSession) (sdk.PromptResponse, error) {
					if tc.Config["model"] == "gemini-pro" {
						return sdk.PromptResponse{}, sdk.NewRequestError(429, "quota exceeded for agy", map[string]any{"code": "quota_exhausted"})
					}
					// Resumed on codex-backup after SwitchWorkerProfile!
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

		var createResp protocol.CreateTaskResponse
		lead.callTool("swarm_create_task", map[string]any{
			"workspace_path": rig.repoDir,
			"title":          "Clarification + Quota + Monitor",
			"goal":           "Verify clarification, quota profile switch, and monitor ping",
			"conventions":    []string{"Preserve UTF-8 output"},
			"lead_agent":     "agy",
		}, &createResp)
		taskID := createResp.Task.ID

		// 1) Clarification flow
		lead.callTool("swarm_spawn", map[string]any{
			"task_id": taskID, "name": "clarifier", "role": "fixer", "profile_id": "self", "brief": "check spec",
		}, nil)
		var clarEv protocol.WaitResponse
		lead.callTool("swarm_wait", map[string]any{
			"task_id": taskID, "since_seq": 0, "timeout_seconds": 5,
		}, &clarEv)
		if clarEv.Event.Type != protocol.EventClarificationRequested {
			t.Fatalf("expected EventClarificationRequested, got %+v", clarEv.Event)
		}
		lead.callTool("swarm_reply", map[string]any{
			"task_id":     taskID,
			"worker_name": "clarifier",
			"body":        "Emit header-only with a single newline.",
		}, nil)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && clarifyTurn2Text.Load() == nil {
			time.Sleep(20 * time.Millisecond)
		}
		if got, _ := clarifyTurn2Text.Load().(string); !strings.Contains(got, "Emit header-only with a single newline.") {
			t.Fatalf("clarifier did not resume with lead reply, got %q", got)
		}

		// 2) Quota exhaustion -> SwitchWorkerProfile cross-driver context handoff
		var qSpawn protocol.SpawnWorkerResponse
		lead.callTool("swarm_spawn", map[string]any{
			"task_id": taskID, "name": "quota-worker", "role": "general", "profile_id": "self", "brief": "continue work",
		}, &qSpawn)
		deadline = time.Now().Add(5 * time.Second)
		var hitQuota bool
		for time.Now().Before(deadline) {
			snap, err := rig.cli.GetTask(ctx, taskID)
			if err == nil {
				for _, w := range snap.Workers {
					if w.ID == qSpawn.Worker.ID && w.Status == protocol.WorkerQuotaExhausted {
						hitQuota = true
					}
				}
			}
			if hitQuota {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !hitQuota {
			t.Fatal("quota-worker did not transition to quota_exhausted")
		}

		var swResp protocol.WorkerActionResponse
		lead.callTool("swarm_switch_profile", map[string]any{
			"task_id":    taskID,
			"worker_id":  qSpawn.Worker.ID,
			"profile_id": "codex-backup",
			"reason":     "quota exhausted on agy",
		}, &swResp)
		if !swResp.Resumed || swResp.Handoff != "context_injection" || swResp.Worker.Driver != "codex" {
			t.Fatalf("unexpected switch_profile result: %+v", swResp)
		}
		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && switchedPrompt.Load() == nil {
			time.Sleep(20 * time.Millisecond)
		}
		if handoffPrompt, _ := switchedPrompt.Load().(string); !strings.Contains(handoffPrompt, "Preserve UTF-8 output") || !strings.Contains(handoffPrompt, "Verify clarification, quota profile switch") {
			t.Fatalf("expected context handoff prompt to include goal and conventions, got %q", handoffPrompt)
		}

		// 3) @monitor idle stall wakeup
		deadline = time.Now().Add(3 * time.Second)
		var sawMonitorPing bool
		for time.Now().Before(deadline) {
			board, err := rig.cli.ListBoard(ctx, taskID, client.ListBoardOptions{})
			if err == nil {
				for _, p := range board.Posts {
					if p.Kind == protocol.PostMonitorPing && p.AuthorID == protocol.MemberMonitor {
						sawMonitorPing = true
						break
					}
				}
			}
			if sawMonitorPing {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if !sawMonitorPing {
			t.Fatal("expected @monitor to append PostMonitorPing when all workers went idle on incomplete task")
		}

		// 4) PTY Host detach/reattach over daemon Unix socket
		ptyCreated, err := rig.cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{
			WorkspacePath: rig.repoDir,
			TaskID:        taskID,
			Command:       "/bin/sh",
			Cwd:           rig.repoDir,
			Cols:          80,
			Rows:          24,
		})
		if err != nil {
			t.Fatalf("CreatePTYSession: %v", err)
		}
		ptyID := ptyCreated.Session.ID

		c1, err := rig.cli.AttachPTY(ctx, ptyID, client.PTYAttachOptions{Mode: client.PTYAttachRaw})
		if err != nil {
			t.Fatalf("AttachPTY 1: %v", err)
		}
		if err := c1.WriteInput([]byte("echo E2E_PTY_ALIVE\n")); err != nil {
			t.Fatalf("WriteInput: %v", err)
		}
		var outBuf strings.Builder
		deadline = time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && !strings.Contains(outBuf.String(), "E2E_PTY_ALIVE") {
			f, err := c1.ReadFrame()
			if err != nil {
				t.Fatalf("ReadFrame 1: %v", err)
			}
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
		if err != nil {
			t.Fatalf("AttachPTY 2: %v", err)
		}
		defer c2.Close()

		var sawSnap bool
		deadline = time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && !sawSnap {
			f, err := c2.ReadFrame()
			if err != nil {
				t.Fatalf("ReadFrame 2: %v", err)
			}
			if f.Type == protocol.PTYFrameSnapshot && strings.Contains(string(f.Data), "E2E_PTY_ALIVE") {
				sawSnap = true
			}
		}
		if !sawSnap {
			t.Fatal("reattached PTY client did not receive snapshot containing E2E_PTY_ALIVE")
		}
		if err := rig.cli.DeletePTYSession(ctx, ptyID); err != nil {
			t.Fatalf("DeletePTYSession: %v", err)
		}
	})
}

// --- Helpers ---

func runGoTest(dir string) (string, bool) {
	cmd := exec.Command("go", "test", "-v", "./...")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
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

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatalf("ReadDir %s: %v", src, err)
	}
	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())
		if entry.IsDir() {
			if err := os.MkdirAll(dstPath, 0o755); err != nil {
				t.Fatalf("MkdirAll %s: %v", dstPath, err)
			}
			copyDir(t, srcPath, dstPath)
			continue
		}
		data, err := os.ReadFile(srcPath)
		if err != nil {
			t.Fatalf("ReadFile %s: %v", srcPath, err)
		}
		if err := os.WriteFile(dstPath, data, 0o644); err != nil {
			t.Fatalf("WriteFile %s: %v", dstPath, err)
		}
	}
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
