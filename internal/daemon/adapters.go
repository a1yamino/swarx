package daemon

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/a1yamino/swarx/internal/acp"
	"github.com/a1yamino/swarx/internal/policy"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/swarm"
	"github.com/a1yamino/swarx/internal/worktree"
)

// --- ACP Runtime Adapter ---

type acpRuntimeAdapter struct {
	pool                  *acp.ClientPool
	workerCodexHomeConfig string
	piSessionDir          string
}

// NewACPRuntime wraps an *acp.ClientPool to satisfy swarm.Runtime.
// If pool is nil, a new ClientPool with the default registry is constructed.
func NewACPRuntime(pool *acp.ClientPool) swarm.Runtime {
	return newACPRuntime(pool, "", "")
}

func newACPRuntime(pool *acp.ClientPool, workerCodexHomeConfig, piSessionDir string) *acpRuntimeAdapter {
	if pool == nil {
		pool = acp.NewClientPool(nil)
	}
	return &acpRuntimeAdapter{
		pool:                  pool,
		workerCodexHomeConfig: workerCodexHomeConfig,
		piSessionDir:          strings.TrimSpace(piSessionDir),
	}
}

func (a *acpRuntimeAdapter) OpenSession(ctx context.Context, cfg swarm.SessionConfig) (swarm.WorkerSession, error) {
	env, err := a.workerEnv(cfg.Profile.Agent, cfg.ResumeSessionID, cfg.Env)
	if err != nil {
		return nil, err
	}
	mcpServers := make([]acp.MCPServerConfig, 0, len(cfg.MCPServers))
	for _, m := range cfg.MCPServers {
		mcpServers = append(mcpServers, acp.MCPServerConfig{
			Name:    m.Name,
			Command: m.Command,
			Args:    append([]string(nil), m.Args...),
			Env:     m.Env,
		})
	}

	scopedWorkerMCP := hasScopedWorkerMCP(cfg, mcpServers)
	if cfg.Profile.Agent == protocol.AgentPi && a.piSessionDir != "" {
		nextEnv := make(map[string]string, len(env)+1)
		maps.Copy(nextEnv, env)
		if strings.TrimSpace(nextEnv["SWARX_PI_SESSION_DIR"]) == "" {
			nextEnv["SWARX_PI_SESSION_DIR"] = a.piSessionDir
		}
		env = nextEnv
	}
	spec := acp.SessionSpec{
		WorkerID:        cfg.WorkerID,
		Cwd:             cfg.Cwd,
		Model:           cfg.Profile.Model,
		ForegroundModel: cfg.ForegroundModel,
		Thinking:        cfg.Profile.Thinking,
		ResumeSessionID: cfg.ResumeSessionID,
		MCPServers:      mcpServers,
		Env:             env,
		OnEvent: func(ev acp.Event) {
			if cfg.OnActivity != nil {
				if act := ev.ToWorkerActivity(cfg.TaskID, cfg.WorkerID, cfg.WorkerName); act != nil {
					cfg.OnActivity(*act)
				}
			}
		},
	}
	if cfg.OnPermission != nil {
		spec.OnPermission = func(pctx context.Context, req acp.PermissionPrompt) (acp.PermissionResolution, error) {
			userApprovalReason, defaultUserApprovalReason := workerUserApprovalReasons(req, scopedWorkerMCP)
			prompt := swarm.PermissionPrompt{
				ToolName:                  req.Normalized.ToolName,
				Action:                    classifyNormalizedAction(req.Normalized),
				Command:                   req.Normalized.Command,
				Paths:                     req.Normalized.Paths,
				Cwd:                       req.Normalized.Cwd,
				CommandOrPath:             req.Normalized.CommandOrPath,
				RawParams:                 req.Normalized.RawParams,
				UserApprovalReason:        userApprovalReason,
				DefaultUserApprovalReason: defaultUserApprovalReason,
			}
			if len(req.Normalized.Paths) > 0 {
				prompt.Path = req.Normalized.Paths[0]
			}
			allowed, err := cfg.OnPermission(pctx, prompt)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return acp.PermissionResolution{Outcome: acp.PermissionCancelled}, nil
				}
				return acp.PermissionResolution{}, err
			}
			if allowed {
				return acp.PermissionResolution{Outcome: acp.PermissionAllowOnce}, nil
			}
			return acp.PermissionResolution{Outcome: acp.PermissionRejectOnce}, nil
		}
	}
	if cfg.OnCatalog != nil {
		spec.OnNewSessionConfig = func(options []acp.ConfigOption) error {
			return cfg.OnCatalog(catalogFromOptions(cfg.Profile.Agent, options))
		}
	}
	spec.VerifySelection = cfg.Profile.Source == "catalog" ||
		(cfg.Profile.Agent == protocol.AgentPi && (strings.TrimSpace(cfg.Profile.Model) != "" || strings.TrimSpace(cfg.Profile.Thinking) != ""))
	// Codex ACP otherwise discards the restricted worker server when Codex
	// already has a server with the same name. Scope the override to the
	// worker subprocess and its single Swarx injection.
	if cfg.Profile.Agent == protocol.AgentCodex && scopedWorkerMCP {
		spec.Env = make(map[string]string, len(env)+1)
		maps.Copy(spec.Env, env)
		spec.Env["DISABLE_MCP_CONFIG_FILTERING"] = "true"
	}

	sess, err := a.pool.Open(ctx, cfg.Profile.Agent, spec)
	if err != nil {
		return nil, err
	}
	return &acpSessionAdapter{sess: sess}, nil
}

func hasScopedWorkerMCP(cfg swarm.SessionConfig, servers []acp.MCPServerConfig) bool {
	if (cfg.Profile.Agent != protocol.AgentCodex && cfg.Profile.Agent != protocol.AgentPi) || len(servers) != 1 {
		return false
	}
	server := servers[0]
	socketPath := server.Env["SWARX_SOCKET"]
	return server.Name == "swarx" && server.Command != "" && socketPath != "" && server.Env["SWARX_WORKER_TOKEN"] != "" &&
		slices.Equal(server.Args, swarxWorkerMCPArgs(socketPath, cfg.TaskID, cfg.WorkerID))
}

func workerUserApprovalReasons(req acp.PermissionPrompt, scopedWorkerMCP bool) (required, fallback string) {
	if req.Driver != protocol.AgentCodex && req.Driver != protocol.AgentPi {
		return "", ""
	}
	if req.Driver == protocol.AgentCodex && req.Normalized.ToolName == "request_permissions" {
		return "Additional sandbox access requires user approval. Review the requested scopes in the permission details.", ""
	}
	if server := req.Normalized.MCPServer; server != "" && !(scopedWorkerMCP && server == "swarx") {
		return "", "This MCP tool is outside the task's scoped Swarx server and has no matching policy rule. User approval is required."
	}
	return "", ""
}

type acpSessionAdapter struct {
	sess acp.Session
}

func (s *acpSessionAdapter) NativeSessionID() string { return s.sess.NativeSessionID() }
func (s *acpSessionAdapter) DriverName() string      { return s.sess.DriverName() }
func (s *acpSessionAdapter) Prompt(ctx context.Context, text string) (swarm.TurnResult, error) {
	res, err := s.sess.Prompt(ctx, text)
	if err != nil {
		return swarm.TurnResult{}, err
	}
	return swarm.TurnResult{StopReason: res.StopReason, Text: res.Text}, nil
}
func (s *acpSessionAdapter) Cancel(ctx context.Context) error { return s.sess.Cancel(ctx) }
func (s *acpSessionAdapter) Close() error                     { return s.sess.Close() }

func classifyNormalizedAction(tc acp.NormalizedToolCall) policy.ActionKind {
	name := strings.ToLower(strings.TrimSpace(tc.ToolName))
	kind := strings.ToLower(strings.TrimSpace(tc.ToolKind))
	if tc.MCPServer != "" || strings.HasPrefix(name, "mcp_") || strings.HasPrefix(name, "worker_") || strings.HasPrefix(name, "swarm_") {
		return policy.ActionMCPTool
	}
	if strings.TrimSpace(tc.Command) != "" || kind == "execute" {
		return policy.ActionCommand
	}
	switch kind {
	case "read", "search":
		return policy.ActionFileRead
	case "edit", "write", "delete", "move":
		return policy.ActionFileWrite
	}
	if strings.Contains(name, "read") || strings.Contains(name, "view") || strings.Contains(name, "search") || strings.Contains(name, "list") || strings.Contains(name, "grep") {
		return policy.ActionFileRead
	}
	if strings.Contains(name, "write") || strings.Contains(name, "edit") || strings.Contains(name, "patch") || strings.Contains(name, "create") || strings.Contains(name, "delete") {
		return policy.ActionFileWrite
	}
	if len(tc.Paths) > 0 {
		return policy.ActionFileWrite
	}
	return policy.ActionUnknown
}

// --- Worktree Manager Adapter ---

type worktreeManagerAdapter struct {
	opts []worktree.Option

	mu       sync.Mutex
	managers map[string]*worktree.Manager
}

// NewWorktreeManager constructs a swarm.WorktreeManager backed by
// internal/worktree. Non-git workspace directories gracefully fall back to
// shared-directory mode.
func NewWorktreeManager(opts ...worktree.Option) swarm.WorktreeManager {
	return &worktreeManagerAdapter{
		opts:     opts,
		managers: make(map[string]*worktree.Manager),
	}
}

func (w *worktreeManagerAdapter) managerFor(repoRoot string) (*worktree.Manager, error) {
	clean := filepath.Clean(repoRoot)
	w.mu.Lock()
	defer w.mu.Unlock()
	if m, ok := w.managers[clean]; ok {
		return m, nil
	}
	m, err := worktree.NewManager(clean, w.opts...)
	if err != nil {
		return nil, err
	}
	w.managers[clean] = m
	return m, nil
}

func (w *worktreeManagerAdapter) Prepare(ctx context.Context, repoRoot string, opts swarm.WorktreePrepareOptions) (swarm.WorktreeHandle, error) {
	m, err := w.managerFor(repoRoot)
	if err != nil {
		// Non-git directory: fall back to shared directory when isolation wasn't explicitly forced.
		if opts.Mode != protocol.WorktreeOn {
			return swarm.WorktreeHandle{
				TaskID:         opts.TaskID,
				WorkerID:       opts.WorkerID,
				WorkerName:     opts.WorkerName,
				Mode:           protocol.WorktreeOff,
				Shared:         true,
				FallbackReason: protocol.WorktreeReasonGitUnavailable,
				Path:           filepath.Clean(repoRoot),
			}, nil
		}
		return swarm.WorktreeHandle{}, err
	}

	h, err := m.Prepare(ctx, worktree.PrepareOptions{
		TaskID:                opts.TaskID,
		WorkerID:              opts.WorkerID,
		WorkerName:            opts.WorkerName,
		Mode:                  opts.Mode,
		ExistingActiveWriters: opts.ExistingActiveWriters,
		BaseRef:               opts.BaseRef,
	})
	if err != nil {
		return swarm.WorktreeHandle{}, err
	}
	return toSwarmHandle(h), nil
}

func (w *worktreeManagerAdapter) CommitAndAnchor(ctx context.Context, repoRoot string, handle swarm.WorktreeHandle, commitMessage string) (swarm.WorktreeAnchor, error) {
	m, err := w.managerFor(repoRoot)
	if err != nil {
		if handle.Shared && len(handle.VerifyPaths) > 0 {
			sha, err := worktree.SharedInputAnchor(ctx, handle.Path, handle.VerifyPaths)
			return swarm.WorktreeAnchor{HeadSHA: sha}, err
		}
		if handle.Shared {
			return swarm.WorktreeAnchor{
				BranchName: handle.BranchName,
				BaseSHA:    handle.BaseSHA,
				HeadSHA:    handle.HeadSHA,
			}, nil
		}
		return swarm.WorktreeAnchor{}, err
	}
	a, err := m.CommitAnchor(ctx, fromSwarmHandle(handle), commitMessage)
	if err != nil {
		return swarm.WorktreeAnchor{}, err
	}
	return swarm.WorktreeAnchor{
		BranchName:   a.BranchName,
		BaseSHA:      a.BaseSHA,
		HeadSHA:      a.HeadSHA,
		Committed:    a.Committed,
		HasChanges:   a.HasChanges,
		ChangedFiles: a.ChangedFiles,
		Stat:         a.Stat,
		PatchSummary: a.PatchSummary,
	}, nil
}

func (w *worktreeManagerAdapter) VerifyAnchor(ctx context.Context, repoRoot string, handle swarm.WorktreeHandle, expectedSHA string) error {
	m, err := w.managerFor(repoRoot)
	if err != nil {
		if handle.Shared && len(handle.VerifyPaths) > 0 {
			return worktree.VerifySharedAnchor(ctx, fromSwarmHandle(handle), expectedSHA)
		}
		if handle.Shared {
			return nil
		}
		return err
	}
	return m.VerifyAnchor(ctx, fromSwarmHandle(handle), expectedSHA)
}

func (w *worktreeManagerAdapter) Diff(ctx context.Context, repoRoot string, handle swarm.WorktreeHandle) (protocol.BranchDiff, error) {
	m, err := w.managerFor(repoRoot)
	if err != nil {
		if handle.Shared {
			return protocol.BranchDiff{
				WorkerID:   handle.WorkerID,
				WorkerName: handle.WorkerName,
			}, nil
		}
		return protocol.BranchDiff{}, err
	}
	return m.Diff(ctx, fromSwarmHandle(handle))
}

func (w *worktreeManagerAdapter) Merge(ctx context.Context, repoRoot string, opts swarm.WorktreeMergeOptions) (swarm.WorktreeMergeResult, error) {
	m, err := w.managerFor(repoRoot)
	if err != nil {
		if opts.Handle.Shared {
			return swarm.WorktreeMergeResult{
				Merged:    true,
				MergedSHA: opts.Handle.HeadSHA,
			}, nil
		}
		return swarm.WorktreeMergeResult{}, err
	}
	res, err := m.Merge(ctx, worktree.MergeOptions{
		Handle:         fromSwarmHandle(opts.Handle),
		ExpectedSHA:    opts.ExpectedSHA,
		AllowLeadMerge: opts.AllowLeadMerge,
		Actor:          opts.Actor,
		CleanupAfter:   opts.CleanupAfter,
		CommitMessage:  opts.CommitMessage,
	})
	// worktree.Manager.Merge returns BOTH a populated res.Conflict AND a
	// typed error for all safe-pause states (unauthorized, sha_drift,
	// dirty_worktree, merge_conflict). Preserve res.Conflict so Coordinator
	// transitions cleanly to TaskWaitingMerge instead of aborting with an error.
	if err != nil && res.Conflict == nil {
		return swarm.WorktreeMergeResult{}, err
	}
	return swarm.WorktreeMergeResult{
		Merged:          res.Merged,
		BranchName:      res.BranchName,
		MergedSHA:       res.MergedSHA,
		FastForward:     res.FastForward,
		CleanedUp:       res.CleanedUp,
		Conflict:        res.Conflict,
		ConflictedFiles: res.ConflictedFiles,
		Message:         res.Message,
	}, nil
}

func (w *worktreeManagerAdapter) Cleanup(ctx context.Context, repoRoot string, handle swarm.WorktreeHandle, confirmedMerged bool, explicitDiscard bool) error {
	m, err := w.managerFor(repoRoot)
	if err != nil {
		return nil
	}
	return m.Cleanup(ctx, fromSwarmHandle(handle), worktree.CleanupOptions{
		ConfirmedMerged: confirmedMerged,
		ExplicitDiscard: explicitDiscard,
	})
}

func toSwarmHandle(h worktree.Handle) swarm.WorktreeHandle {
	return swarm.WorktreeHandle{
		TaskID:          h.TaskID,
		WorkerID:        h.WorkerID,
		WorkerName:      h.WorkerName,
		Mode:            h.Mode,
		Shared:          h.Shared,
		Path:            h.Path,
		BranchName:      h.BranchName,
		TaskRootGitKind: h.TaskRootGitKind,
		TaskRootBranch:  h.TaskRootBranch,
		BaseSHA:         h.BaseSHA,
		HeadSHA:         h.HeadSHA,
	}
}

func fromSwarmHandle(h swarm.WorktreeHandle) worktree.Handle {
	return worktree.Handle{
		VerifyPaths:     h.VerifyPaths,
		TaskID:          h.TaskID,
		WorkerID:        h.WorkerID,
		WorkerName:      h.WorkerName,
		Mode:            h.Mode,
		Shared:          h.Shared,
		Path:            h.Path,
		BranchName:      h.BranchName,
		TaskRootGitKind: h.TaskRootGitKind,
		TaskRootBranch:  h.TaskRootBranch,
		BaseSHA:         h.BaseSHA,
		HeadSHA:         h.HeadSHA,
	}
}

// DefaultWorkerMCPConfig builds the restricted worker MCP server configuration
// (`swarx mcp --mode=worker`) pointing back to socketPath with the
// worker's scoped bearer token.
func DefaultWorkerMCPConfig(socketPath string, binaryPath string) swarm.WorkerMCPConfigFunc {
	if strings.TrimSpace(binaryPath) == "" {
		binaryPath, _ = os.Executable()
	}
	return func(taskID, workerID, workerToken string) []swarm.MCPServerConfig {
		if binaryPath == "" {
			return nil
		}
		return []swarm.MCPServerConfig{
			{
				Name:    "swarx",
				Command: binaryPath,
				Args:    swarxWorkerMCPArgs(socketPath, taskID, workerID),
				Env: map[string]string{
					"SWARX_SOCKET":       socketPath,
					"SWARX_WORKER_TOKEN": workerToken,
				},
			},
		}
	}
}

func swarxWorkerMCPArgs(socketPath, taskID, workerID string) []string {
	return []string{
		"--socket", socketPath,
		"mcp", "--mode=worker",
		"--task", taskID,
		"--worker", workerID,
	}
}
