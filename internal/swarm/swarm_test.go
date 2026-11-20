package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/policy"
	"github.com/a1yamino/swarx/internal/profile"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/store"
)

// --- Controllable Test Runtime & Worktree Stubs ---

type scriptedSession struct {
	id         string
	driver     string
	resumeID   string
	onPrompt   func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error)
	onPerm     PermissionHandler
	onActivity ActivityHandler

	mu      sync.Mutex
	prompts []string
	closed  bool
}

func (s *scriptedSession) NativeSessionID() string { return s.id }
func (s *scriptedSession) DriverName() string      { return s.driver }
func (s *scriptedSession) Prompt(ctx context.Context, text string) (TurnResult, error) {
	s.mu.Lock()
	s.prompts = append(s.prompts, text)
	s.mu.Unlock()
	if s.onPrompt != nil {
		return s.onPrompt(ctx, text, s)
	}
	return TurnResult{StopReason: "end_turn", Text: "ok"}, nil
}
func (s *scriptedSession) Cancel(context.Context) error { return nil }
func (s *scriptedSession) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}
func (s *scriptedSession) Prompts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.prompts))
	copy(out, s.prompts)
	return out
}

type scriptedRuntime struct {
	mu          sync.Mutex
	openCount   int
	openHook    func(ctx context.Context, cfg SessionConfig) (WorkerSession, error)
	sessions    map[string][]*scriptedSession // workerName -> sessions opened
	openedSpecs []SessionConfig
}

func newScriptedRuntime(hook func(ctx context.Context, cfg SessionConfig) (WorkerSession, error)) *scriptedRuntime {
	return &scriptedRuntime{
		openHook: hook,
		sessions: make(map[string][]*scriptedSession),
	}
}

func (r *scriptedRuntime) OpenSession(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
	r.mu.Lock()
	r.openCount++
	seq := r.openCount
	r.openedSpecs = append(r.openedSpecs, cfg)
	r.mu.Unlock()

	if r.openHook != nil {
		sess, err := r.openHook(ctx, cfg)
		if err != nil {
			return nil, err
		}
		if ss, ok := sess.(*scriptedSession); ok {
			r.mu.Lock()
			r.sessions[cfg.WorkerName] = append(r.sessions[cfg.WorkerName], ss)
			r.mu.Unlock()
		}
		return sess, nil
	}
	id := cfg.ResumeSessionID
	if id == "" {
		id = fmt.Sprintf("sess-%s-%d", cfg.WorkerName, seq)
	}
	ss := &scriptedSession{
		id:         id,
		driver:     cfg.Profile.Agent,
		resumeID:   cfg.ResumeSessionID,
		onPerm:     cfg.OnPermission,
		onActivity: cfg.OnActivity,
	}
	r.mu.Lock()
	r.sessions[cfg.WorkerName] = append(r.sessions[cfg.WorkerName], ss)
	r.mu.Unlock()
	return ss, nil
}

type stubWorktree struct {
	mu           sync.Mutex
	headByWorker map[string]string
	mergeErr     string // "", "merge_conflict", "dirty_worktree"
	cleaned      map[string]bool
	diffPatch    string
}

func newStubWorktree() *stubWorktree {
	return &stubWorktree{
		headByWorker: make(map[string]string),
		cleaned:      make(map[string]bool),
		diffPatch:    "diff --git a/exporter.go b/exporter.go\n+fixed\n",
	}
}

func (w *stubWorktree) Prepare(_ context.Context, repoRoot string, opts WorktreePrepareOptions) (WorktreeHandle, error) {
	isolated := opts.Mode == protocol.WorktreeOn || (opts.Mode == protocol.WorktreeAuto && opts.ExistingActiveWriters > 0)
	if !isolated {
		return WorktreeHandle{
			TaskID:     opts.TaskID,
			WorkerID:   opts.WorkerID,
			WorkerName: opts.WorkerName,
			Mode:       opts.Mode,
			Shared:     true,
			Path:       repoRoot,
			BaseSHA:    "base000",
			HeadSHA:    "base000",
		}, nil
	}
	branch := fmt.Sprintf("swarm/%s/%s", opts.TaskID, opts.WorkerName)
	w.mu.Lock()
	w.headByWorker[opts.WorkerID] = "base000"
	w.mu.Unlock()
	return WorktreeHandle{
		TaskID:     opts.TaskID,
		WorkerID:   opts.WorkerID,
		WorkerName: opts.WorkerName,
		Mode:       protocol.WorktreeOn,
		Shared:     false,
		Path:       filepath.Join(repoRoot, ".wt", opts.WorkerName),
		BranchName: branch,
		BaseSHA:    "base000",
		HeadSHA:    "base000",
	}, nil
}

func (w *stubWorktree) CommitAndAnchor(_ context.Context, _ string, handle WorktreeHandle, _ string) (WorktreeAnchor, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	sha := fmt.Sprintf("sha_%s_%d", handle.WorkerName, time.Now().UnixNano()%100000)
	w.headByWorker[handle.WorkerID] = sha
	return WorktreeAnchor{
		BranchName:   handle.BranchName,
		BaseSHA:      handle.BaseSHA,
		HeadSHA:      sha,
		Committed:    true,
		HasChanges:   true,
		ChangedFiles: []string{"exporter.go"},
		Stat:         "1 file changed, 2 insertions(+)",
		PatchSummary: w.diffPatch,
	}, nil
}

func (w *stubWorktree) VerifyAnchor(_ context.Context, _ string, handle WorktreeHandle, expectedSHA string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	cur := w.headByWorker[handle.WorkerID]
	if cur != "" && expectedSHA != "" && cur != expectedSHA {
		return protocol.Errorf(protocol.ErrSHADrift, "branch %s drifted: expected %s, live %s", handle.BranchName, expectedSHA, cur)
	}
	return nil
}

func (w *stubWorktree) Diff(_ context.Context, _ string, handle WorktreeHandle) (protocol.BranchDiff, error) {
	return protocol.BranchDiff{
		WorkerID:     handle.WorkerID,
		WorkerName:   handle.WorkerName,
		BranchName:   handle.BranchName,
		BaseSHA:      handle.BaseSHA,
		HeadSHA:      handle.HeadSHA,
		Stat:         "exporter.go | 2 ++",
		Patch:        w.diffPatch,
		ChangedFiles: []string{"exporter.go"},
	}, nil
}

func (w *stubWorktree) Merge(_ context.Context, _ string, opts WorktreeMergeOptions) (WorktreeMergeResult, error) {
	if opts.Actor != protocol.MemberUser && !opts.AllowLeadMerge {
		return WorktreeMergeResult{
			Merged:     false,
			BranchName: opts.Handle.BranchName,
			Conflict: &protocol.MergeConflictInfo{
				WorkerID:   opts.Handle.WorkerID,
				WorkerName: opts.Handle.WorkerName,
				BranchName: opts.Handle.BranchName,
				BaseSHA:    opts.Handle.BaseSHA,
				HeadSHA:    opts.Handle.HeadSHA,
				Reason:     "unauthorized",
				Message:    "lead merge is not authorized",
			},
			Message: "lead merge is not authorized",
		}, nil
	}
	w.mu.Lock()
	errReason := w.mergeErr
	w.mu.Unlock()
	if errReason != "" {
		return WorktreeMergeResult{
			Merged:          false,
			BranchName:      opts.Handle.BranchName,
			ConflictedFiles: []string{"exporter.go"},
			Conflict: &protocol.MergeConflictInfo{
				WorkerID:        opts.Handle.WorkerID,
				WorkerName:      opts.Handle.WorkerName,
				BranchName:      opts.Handle.BranchName,
				BaseSHA:         opts.Handle.BaseSHA,
				HeadSHA:         opts.Handle.HeadSHA,
				Reason:          errReason,
				ConflictedFiles: []string{"exporter.go"},
				Message:         "merge paused due to " + errReason,
			},
			Message: "merge paused due to " + errReason,
		}, nil
	}
	return WorktreeMergeResult{
		Merged:     true,
		BranchName: opts.Handle.BranchName,
		MergedSHA:  opts.ExpectedSHA,
		Message:    "merged cleanly",
	}, nil
}

func (w *stubWorktree) Cleanup(_ context.Context, _ string, handle WorktreeHandle, confirmedMerged bool, explicitDiscard bool) error {
	if !confirmedMerged && !explicitDiscard {
		return protocol.NewError(protocol.ErrForbidden, "cleanup requires confirmed merge or explicit discard")
	}
	w.mu.Lock()
	w.cleaned[handle.WorkerID] = true
	w.mu.Unlock()
	return nil
}

func fakeLookPath(bins map[string]string) profile.LookPathFunc {
	return func(file string) (string, error) {
		if p, ok := bins[file]; ok {
			return p, nil
		}
		return "", errors.New("not found: " + file)
	}
}

func newTestCoordinator(t *testing.T, rt Runtime, wt WorktreeManager, monitorInterval time.Duration) (*Coordinator, string, string) {
	t.Helper()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "state.db")
	repoDir := filepath.Join(tmp, "repo")
	homeDir := filepath.Join(tmp, "home")
	globalProfiles := filepath.Join(tmp, "config", "profiles.yaml")
	globalPolicy := filepath.Join(tmp, "config", "policy.yaml")

	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	coord, err := New(Config{
		Store:               st,
		Runtime:             rt,
		Worktree:            wt,
		GlobalProfilesPath:  globalProfiles,
		GlobalPolicyPath:    globalPolicy,
		DisableGlobalConfig: false,
		HomeDir:             homeDir,
		LookPath: fakeLookPath(map[string]string{
			"agy":       "/opt/homebrew/bin/agy",
			"codex":     "/opt/homebrew/bin/codex",
			"codex-acp": "/opt/homebrew/bin/codex-acp",
			"pi":        "/opt/homebrew/bin/pi",
			"claude":    "/opt/homebrew/bin/claude",
		}),
		MonitorInterval:     monitorInterval,
		MonitorPollInterval: 15 * time.Millisecond,
		DefaultWaitTimeout:  2 * time.Second,
	})
	if err != nil {
		t.Fatalf("swarm.New: %v", err)
	}
	t.Cleanup(func() { _ = coord.Close() })
	return coord, repoDir, homeDir
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

// --- Behavioral Tests ---

func TestWorkspaceTaskAndAllowlistedProfiles(t *testing.T) {
	ctx := context.Background()
	coord, repoDir, _ := newTestCoordinator(t, nil, nil, -1)

	// Without config, only synthesized `self` is authorized; pi/claude are NOT authorized.
	profs, err := coord.ListProfiles(ctx, protocol.ListProfilesRequest{
		WorkspacePath: repoDir,
		LeadAgent:     protocol.AgentAntigravity,
		IncludeDetect: true,
	})
	if err != nil {
		t.Fatalf("ListProfiles: %v", err)
	}
	if len(profs.Profiles) != 1 || profs.Profiles[0].ID != "self" {
		t.Fatalf("expected only self profile, got %+v", profs.Profiles)
	}

	// Explicitly configure codex profile leaving model/thinking empty.
	if _, err := coord.SetProfile(ctx, protocol.SetProfileRequest{
		Scope:   "global",
		ID:      "codex",
		Agent:   "codex",
		BestFor: "Independent verification",
	}); err != nil {
		t.Fatalf("SetProfile codex: %v", err)
	}

	valResp, err := coord.ValidateProfiles(ctx, protocol.ValidateProfilesRequest{
		WorkspacePath: repoDir,
		LeadAgent:     protocol.AgentAntigravity,
	})
	if err != nil || !valResp.Valid {
		t.Fatalf("ValidateProfiles: valid=%v issues=%+v err=%v", valResp.Valid, valResp.Issues, err)
	}

	taskResp, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath:   repoDir,
		Title:           "Fix CSV export",
		Goal:            "Fix empty order blank line and RFC 4180 escaping",
		AllowedProfiles: []string{"self"}, // narrow task to only self
		LeadAgent:       protocol.AgentAntigravity,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := taskResp.Task.ID

	// Spawning `codex` fails with ErrProfileNotAllowed because task narrowed allowlist to [self].
	if _, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name:      "v1",
		Role:      protocol.RoleVerifier,
		ProfileID: "codex",
		Brief:     "verify",
	}); !protocol.IsCode(err, protocol.ErrProfileNotAllowed) {
		t.Fatalf("expected ErrProfileNotAllowed for narrowed codex, got %v", err)
	}
	// Spawning unconfigured `pi` fails with ErrProfileNotFound.
	if _, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name:      "p1",
		Role:      protocol.RoleGeneral,
		ProfileID: "pi",
		Brief:     "nope",
	}); !protocol.IsCode(err, protocol.ErrProfileNotFound) {
		t.Fatalf("expected ErrProfileNotFound for unconfigured pi, got %v", err)
	}

	// Spawning allowed `self` succeeds.
	spawnResp, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name:      "fixer",
		Role:      protocol.RoleFixer,
		ProfileID: "self",
		Brief:     "fix exporter.go",
	})
	if err != nil || spawnResp.Worker.ProfileID != "self" {
		t.Fatalf("SpawnWorker self: %+v (%v)", spawnResp, err)
	}

	snap, err := coord.GetTaskSnapshot(ctx, taskID)
	if err != nil || len(snap.Workers) != 1 || snap.LatestBoardSeq != 1 {
		t.Fatalf("GetTaskSnapshot mismatch: %+v (%v)", snap, err)
	}

	completed, err := coord.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{Summary: "all green"})
	if err != nil || completed.Status != protocol.TaskCompleted {
		t.Fatalf("CompleteTask: %+v (%v)", completed, err)
	}
}

func TestReworkWakeupAndThreeRoundCircuitBreaker(t *testing.T) {
	ctx := context.Background()
	var fixerTurns atomic.Int32
	var verifierTurns atomic.Int32

	rt := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
		return &scriptedSession{
			id:     "sess-" + cfg.WorkerName,
			driver: cfg.Profile.Agent,
			onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
				if cfg.WorkerName == "fixer" {
					fixerTurns.Add(1)
				} else {
					verifierTurns.Add(1)
				}
				return TurnResult{StopReason: "end_turn"}, nil
			},
		}, nil
	})
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, rt, wt, -1)

	taskResp, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir,
		Title:         "Rework test",
		Goal:          "Verify rework wakeup and 3-round escalation",
		LeadAgent:     protocol.AgentAntigravity,
		ReworkLimit:   3,
		WorktreeMode:  protocol.WorktreeOn,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := taskResp.Task.ID

	fixerResp, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "Fix bug",
	})
	if err != nil {
		t.Fatalf("SpawnWorker fixer: %v", err)
	}
	verifierResp, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "Verify fixer",
	})
	if err != nil {
		t.Fatalf("SpawnWorker verifier: %v", err)
	}

	waitUntil(t, 2*time.Second, "initial turns", func() bool {
		return fixerTurns.Load() == 1 && verifierTurns.Load() == 1
	})

	// Round 1: fixer submits -> verifier woken -> verifier reports fail -> fixer auto-woken!
	sub1, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fixerResp.Worker.ID,
		Summary:  "attempt 1",
	})
	if err != nil || sub1.RefSHA == "" {
		t.Fatalf("SubmitVerify 1: %+v (%v)", sub1, err)
	}
	waitUntil(t, 2*time.Second, "verifier woken for submit 1", func() bool {
		return verifierTurns.Load() == 2
	})

	// Reporting against wrong SHA must return ErrSHADrift.
	if _, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifierResp.Worker.ID,
		TargetID:   fixerResp.Worker.ID,
		RefSHA:     "wrong_sha",
		Result:     protocol.VerifyFail,
		Summary:    "drift check",
	}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("expected ErrSHADrift for mismatched ref_sha, got %v", err)
	}

	rep1, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID:  verifierResp.Worker.ID,
		TargetID:    fixerResp.Worker.ID,
		RefSHA:      sub1.RefSHA,
		Result:      protocol.VerifyFail,
		Summary:     "empty slice still emits extra newline",
		FailedTests: []string{"TestExportEmptyOrders"},
		ReproSteps:  "go test ./...",
	})
	if err != nil || rep1.Escalated || rep1.ReworkNum != 1 {
		t.Fatalf("ReportVerify 1: %+v (%v)", rep1, err)
	}
	waitUntil(t, 2*time.Second, "fixer woken for rework 1", func() bool {
		return fixerTurns.Load() == 2
	})

	// Round 2: fail again -> fixer woken (turn 3), still not escalated.
	sub2, _ := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{WorkerID: fixerResp.Worker.ID, Summary: "attempt 2"})
	rep2, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifierResp.Worker.ID, TargetID: fixerResp.Worker.ID, RefSHA: sub2.RefSHA,
		Result: protocol.VerifyFail, Summary: "still broken round 2",
	})
	if err != nil || rep2.Escalated || rep2.ReworkNum != 2 {
		t.Fatalf("ReportVerify 2: %+v (%v)", rep2, err)
	}
	waitUntil(t, 2*time.Second, "fixer woken for rework 2", func() bool {
		return fixerTurns.Load() == 3
	})

	// Round 3: hits rework_limit=3 -> circuit breaker trips, emits EventReworkEscalated, does NOT wake fixer!
	sub3, _ := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{WorkerID: fixerResp.Worker.ID, Summary: "attempt 3"})
	rep3, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifierResp.Worker.ID, TargetID: fixerResp.Worker.ID, RefSHA: sub3.RefSHA,
		Result: protocol.VerifyFail, Summary: "still broken round 3",
	})
	if err != nil || !rep3.Escalated || rep3.ReworkNum != 3 || rep3.TaskStatus != protocol.TaskWaitingConfirmation {
		t.Fatalf("expected escalation on round 3, got %+v (%v)", rep3, err)
	}

	ev, err := coord.Wait(ctx, taskID, 0, time.Second)
	if err != nil || ev.Type != protocol.EventReworkEscalated || ev.Rework == nil || ev.Rework.ReworkCount != 3 {
		t.Fatalf("expected EventReworkEscalated from Wait, got %+v (%v)", ev, err)
	}

	// Ensure fixer was NOT woken a 4th time after circuit breaker tripped.
	time.Sleep(80 * time.Millisecond)
	if fixerTurns.Load() != 3 {
		t.Fatalf("expected fixer held at 3 turns after circuit breaker, got %d", fixerTurns.Load())
	}
}

func TestPermissionBlockingConcurrentWorkersAndAlwaysAllowToggle(t *testing.T) {
	ctx := context.Background()
	w1Blocked := make(chan struct{})
	w1Done := make(chan bool, 1)
	w2Done := make(chan bool, 1)

	rt := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
		return &scriptedSession{
			id:     "sess-" + cfg.WorkerName,
			driver: cfg.Profile.Agent,
			onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
				switch cfg.WorkerName {
				case "worker-blocked":
					close(w1Blocked)
					// 1) Ask-verdict command blocks ONLY worker-blocked.
					ok1, err := cfg.OnPermission(ctx, PermissionPrompt{
						ToolName: "shell", Action: policy.ActionCommand,
						Command:   "git push origin feature-1",
						RawParams: json.RawMessage(`{"command":"git push origin feature-1"}`),
					})
					if err != nil || !ok1 {
						w1Done <- false
						return TurnResult{}, err
					}
					w1Done <- true
				case "worker-free":
					// Wait until worker-blocked is actively blocked, then execute safe local test!
					<-w1Blocked
					ok, err := cfg.OnPermission(ctx, PermissionPrompt{
						ToolName: "shell", Action: policy.ActionCommand,
						Command:   "go test ./...",
						RawParams: json.RawMessage(`{"command":"go test ./..."}`),
					})
					w2Done <- (err == nil && ok)
				}
				return TurnResult{StopReason: "end_turn"}, nil
			},
		}, nil
	})
	coord, repoDir, _ := newTestCoordinator(t, rt, nil, -1)

	taskResp, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath:    repoDir,
		Title:            "Perm concurrency",
		Goal:             "Test permission blocking & always_allow",
		LeadAgent:        protocol.AgentAntigravity,
		LeadApprovalMode: protocol.ApprovalManual,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := taskResp.Task.ID

	w1, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "worker-blocked", Role: protocol.RoleFixer, ProfileID: "self", Brief: "push",
	})
	if err != nil {
		t.Fatalf("spawn w1: %v", err)
	}
	if _, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "worker-free", Role: protocol.RoleFixer, ProfileID: "self", Brief: "test",
	}); err != nil {
		t.Fatalf("spawn w2: %v", err)
	}

	// Wait receives permission_requested for worker-blocked.
	ev, err := coord.Wait(ctx, taskID, 0, 2*time.Second)
	if err != nil || ev.Type != protocol.EventPermissionRequested || ev.Permission == nil {
		t.Fatalf("expected permission_requested, got %+v (%v)", ev, err)
	}
	permID := ev.Permission.ID

	// Concurrent worker-free finishes unblocked while worker-blocked is still paused!
	select {
	case ok := <-w2Done:
		if !ok {
			t.Fatal("worker-free failed safe go test while worker-blocked was paused")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker-free was blocked by worker-blocked's pending permission!")
	}

	// Lead cannot approve in manual mode!
	if _, err := coord.ApprovePermission(ctx, taskID, permID, protocol.ApprovePermissionRequest{
		Decision:  protocol.DecisionAllow,
		DecidedBy: protocol.DecidedByLeadDelegated,
	}); !protocol.IsCode(err, protocol.ErrApprovalNotDelegated) {
		t.Fatalf("expected ErrApprovalNotDelegated in manual mode, got %v", err)
	}

	// Switch to lead_delegated -> lead approves -> worker-blocked resumes!
	if _, err := coord.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
		Mode:      protocol.ApprovalLeadDelegated,
		UpdatedBy: protocol.MemberUser,
	}); err != nil {
		t.Fatalf("SetApprovalMode lead_delegated: %v", err)
	}
	appResp, err := coord.ApprovePermission(ctx, taskID, permID, protocol.ApprovePermissionRequest{
		Decision:  protocol.DecisionAllow,
		DecidedBy: protocol.DecidedByLeadDelegated,
		Reason:    "delegated approval",
	})
	if err != nil || appResp.Permission.DecidedBy != protocol.DecidedByLeadDelegated {
		t.Fatalf("ApprovePermission lead_delegated: %+v (%v)", appResp, err)
	}
	select {
	case ok := <-w1Done:
		if !ok {
			t.Fatal("worker-blocked did not receive allow resolution")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker-blocked did not resume after approval")
	}

	// Now test toggling always_allow releasing a pending request AND never bypassing hard deny!
	if _, err := coord.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{Mode: protocol.ApprovalManual}); err != nil {
		t.Fatalf("reset manual: %v", err)
	}
	pendingDone := make(chan protocol.PermissionRequest, 1)
	go func() {
		p, err := coord.EvaluateWorkerPermission(ctx, taskID, w1.Worker.ID, PermissionPrompt{
			ToolName: "shell", Action: policy.ActionCommand, Command: "npm install lodash",
		})
		if err == nil {
			pendingDone <- p
		}
	}()

	ev2, err := coord.Wait(ctx, taskID, ev.Seq, 2*time.Second)
	if err != nil || ev2.Type != protocol.EventPermissionRequested {
		t.Fatalf("expected second permission_requested, got %+v (%v)", ev2, err)
	}

	// Turn on always_allow -> immediately resolves pending ask with decided_by=always_allow!
	toggleResp, err := coord.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{Mode: protocol.ApprovalAlwaysAllow})
	if err != nil || len(toggleResp.AutoResolved) != 1 || toggleResp.AutoResolved[0].DecidedBy != protocol.DecidedByAlwaysAllow {
		t.Fatalf("expected 1 auto-resolved request on always_allow toggle, got %+v (%v)", toggleResp, err)
	}
	select {
	case resolved := <-pendingDone:
		if resolved.Decision != protocol.DecisionAllow || resolved.DecidedBy != protocol.DecidedByAlwaysAllow {
			t.Fatalf("unexpected resolved permission: %+v", resolved)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending permission did not unblock when always_allow turned on")
	}

	// Hard deny (~/.ssh) MUST NEVER be bypassed even while always_allow is ON!
	denied, err := coord.EvaluateWorkerPermission(ctx, taskID, w1.Worker.ID, PermissionPrompt{
		ToolName: "shell", Action: policy.ActionCommand, Command: "cat ~/.ssh/id_rsa",
	})
	if err != nil || denied.Decision != protocol.DecisionDeny || denied.DecidedBy != protocol.DecidedByPolicyAuto {
		t.Fatalf("hard deny was bypassed under always_allow: %+v (%v)", denied, err)
	}

	// Verify full audit log persisted.
	audit, err := coord.ListPermissions(ctx, taskID, false)
	if err != nil || len(audit.Permissions) != 4 {
		t.Fatalf("expected 4 audit records, got %d (%+v, err=%v)", len(audit.Permissions), audit.Permissions, err)
	}
}

func TestClarificationFlowAskLeadAndReply(t *testing.T) {
	ctx := context.Background()
	replyReceived := make(chan string, 1)

	rt := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
		var turn int
		return &scriptedSession{
			id:     "sess-clarify",
			driver: cfg.Profile.Agent,
			onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
				turn++
				if turn == 2 {
					replyReceived <- text
				}
				return TurnResult{StopReason: "end_turn"}, nil
			},
		}, nil
	})
	coord, repoDir, _ := newTestCoordinator(t, rt, nil, -1)

	taskResp, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Clarify", Goal: "Clarification flow", LeadAgent: protocol.AgentAntigravity,
	})
	taskID := taskResp.Task.ID
	w, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "Implement CSV export",
	})
	waitUntil(t, 2*time.Second, "fixer initial turn idle", func() bool {
		gw, _ := coord.Store().GetWorker(ctx, w.Worker.ID)
		return gw.Status == protocol.WorkerIdle
	})

	askResp, err := coord.AskLead(ctx, taskID, protocol.AskLeadRequest{
		WorkerID: w.Worker.ID,
		Question: "Should empty orders emit CRLF or LF?",
		Options:  []string{"LF", "CRLF"},
	})
	if err != nil {
		t.Fatalf("AskLead: %v", err)
	}

	ev, err := coord.Wait(ctx, taskID, 0, 2*time.Second)
	if err != nil || ev.Type != protocol.EventClarificationRequested || ev.Post == nil || ev.Post.Seq != askResp.Post.Seq {
		t.Fatalf("expected clarification_requested wait event, got %+v (%v)", ev, err)
	}

	inbox, err := coord.Inbox(ctx, taskID, protocol.MemberLead)
	if err != nil || len(inbox.UnreadPosts) == 0 {
		t.Fatalf("expected unread clarification in lead inbox, got %+v (%v)", inbox, err)
	}

	if _, err := coord.ReplyClarification(ctx, taskID, protocol.ReplyRequest{
		ReplyToSeq: askResp.Post.Seq,
		Body:       "Use LF only (id,customer,amount\\n).",
	}); err != nil {
		t.Fatalf("ReplyClarification: %v", err)
	}

	select {
	case msg := <-replyReceived:
		if !strings.Contains(msg, "Use LF only") {
			t.Fatalf("expected worker to receive lead answer, got %q", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker was not woken after ReplyClarification")
	}
}

func TestQuotaExhaustedSwitchProfileSameDriverAndCrossDriver(t *testing.T) {
	ctx := context.Background()
	var failFirst atomic.Bool
	failFirst.Store(true)
	handoffPrompts := make(chan string, 4)

	rt := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
		nativeID := cfg.ResumeSessionID
		if nativeID == "" {
			nativeID = "native-" + cfg.Profile.Agent + "-" + cfg.Profile.ID
		}
		return &scriptedSession{
			id:       nativeID,
			driver:   cfg.Profile.Agent,
			resumeID: cfg.ResumeSessionID,
			onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
				if failFirst.CompareAndSwap(true, false) {
					return TurnResult{}, protocol.NewError(protocol.ErrQuotaExhausted, "quota depleted")
				}
				handoffPrompts <- text
				return TurnResult{StopReason: "end_turn"}, nil
			},
		}, nil
	})
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, rt, wt, -1)

	_, _ = coord.SetProfile(ctx, protocol.SetProfileRequest{ID: "agy-alt", Agent: "agy", Model: "alt"})
	_, _ = coord.SetProfile(ctx, protocol.SetProfileRequest{ID: "codex", Agent: "codex", BestFor: "fallback"})

	taskResp, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir,
		Title:         "Switch profile",
		Goal:          "Fix CSV quoting",
		Conventions:   []string{"RFC 4180"},
		LeadAgent:     protocol.AgentAntigravity,
		WorktreeMode:  protocol.WorktreeOn,
	})
	taskID := taskResp.Task.ID

	w, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "Fix quoting in exporter.go",
	})

	// Wait for worker to hit quota_exhausted.
	waitUntil(t, 2*time.Second, "worker quota_exhausted", func() bool {
		gw, _ := coord.Store().GetWorker(ctx, w.Worker.ID)
		return gw.Status == protocol.WorkerQuotaExhausted
	})

	// 1) Same-driver switch (`self` agy -> `agy-alt` agy) prefers session_load!
	sw1, err := coord.SwitchWorkerProfile(ctx, taskID, w.Worker.ID, protocol.SwitchProfileRequest{
		ProfileID: "agy-alt",
		Reason:    "quota_exhausted",
	})
	if err != nil || sw1.Handoff != "session_load" || !sw1.Resumed {
		t.Fatalf("expected same-driver session_load handoff, got %+v (%v)", sw1, err)
	}
	<-handoffPrompts
	waitUntil(t, 2*time.Second, "worker idle after session_load", func() bool {
		gw, _ := coord.Store().GetWorker(ctx, w.Worker.ID)
		return gw.Status == protocol.WorkerIdle
	})

	// 2) Cross-driver switch (`agy-alt` -> `codex`) uses context_injection with goal, conventions, board history, and diff!
	sw2, err := coord.SwitchWorkerProfile(ctx, taskID, w.Worker.ID, protocol.SwitchProfileRequest{
		ProfileID: "codex",
		Reason:    "driver_switch",
	})
	if err != nil || sw2.Handoff != "context_injection" || sw2.Worker.Driver != "codex" {
		t.Fatalf("expected cross-driver context_injection handoff, got %+v (%v)", sw2, err)
	}
	select {
	case prompt := <-handoffPrompts:
		for _, want := range []string{"Fix CSV quoting", "RFC 4180", "Fix quoting in exporter.go", "exporter.go"} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("cross-driver handoff prompt missing %q:\n%s", want, prompt)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("codex worker did not receive handoff prompt")
	}
}

func TestMonitorStallAndCursorAntiDuplication(t *testing.T) {
	ctx := context.Background()
	var turns atomic.Int32

	rt := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
		return &scriptedSession{
			id:     "sess-mon",
			driver: cfg.Profile.Agent,
			onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
				turns.Add(1)
				return TurnResult{StopReason: "end_turn"}, nil
			},
		}, nil
	})
	coord, repoDir, _ := newTestCoordinator(t, rt, nil, 70*time.Millisecond)

	taskResp, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Monitor test", Goal: "Detect silent stalls", LeadAgent: protocol.AgentAntigravity,
	})
	taskID := taskResp.Task.ID
	w, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "Initial brief",
	})

	waitUntil(t, 2*time.Second, "fixer processed brief", func() bool {
		cur, _ := coord.Store().GetMemberCursor(ctx, taskID, "fixer")
		return turns.Load() == 1 && cur.LastProcessedSeq == 1
	})

	// Post an unrelated message addressed to someone else, AND an @all post authored by fixer's worker ID -> fixer MUST NOT be woken!
	_, _ = coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"other"}, Body: "note for other",
	})
	_, _ = coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: w.Worker.ID, Kind: protocol.PostProgress, Recipients: []string{protocol.MemberAll}, Body: "self broadcast @all",
	})
	time.Sleep(40 * time.Millisecond)
	if turns.Load() != 1 {
		t.Fatalf("expected fixer not woken for already-processed/unrelated/self-@all posts, got turns=%d", turns.Load())
	}

	// Wait for @monitor to post monitor_ping once task is silent past 70ms!
	waitUntil(t, 2*time.Second, "@monitor posts monitor_ping", func() bool {
		board, err := coord.ListBoard(ctx, taskID, 0, 0, "")
		if err != nil {
			return false
		}
		for _, p := range board.Posts {
			if p.Kind == protocol.PostMonitorPing && p.AuthorID == protocol.MemberMonitor {
				return true
			}
		}
		return false
	})
}

func TestAuthorizedMergeAndWaitingMergePause(t *testing.T) {
	ctx := context.Background()
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, nil, wt, -1)

	taskResp, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath:  repoDir,
		Title:          "Merge auth",
		Goal:           "Test waiting_merge and authorized merge",
		LeadAgent:      protocol.AgentAntigravity,
		AllowLeadMerge: false,
		WorktreeMode:   protocol.WorktreeOn,
	})
	taskID := taskResp.Task.ID

	fixer, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "fix", Worktree: protocol.WorktreeOn,
	})
	verifier, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "verify", Worktree: protocol.WorktreeOff,
	})

	sub, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fixer.Worker.ID, Summary: "ready",
	})
	if err != nil {
		t.Fatalf("SubmitVerify: %v", err)
	}

	// Verification passes, but AllowLeadMerge=false -> pauses cleanly in waiting_merge!
	rep, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixer.Worker.ID, RefSHA: sub.RefSHA,
		Result: protocol.VerifyPass, Summary: "all tests pass",
	})
	if err != nil || rep.TaskStatus != protocol.TaskWaitingMerge {
		t.Fatalf("expected TaskWaitingMerge when unauthorized, got %+v (%v)", rep, err)
	}

	ev, err := coord.Wait(ctx, taskID, 0, time.Second)
	if err != nil || ev.Type != protocol.EventMergeConflict || ev.Merge == nil || ev.Merge.Reason != "unauthorized" {
		t.Fatalf("expected merge_conflict(unauthorized), got %+v (%v)", ev, err)
	}

	// Lead cannot grant itself AllowLeadMerge.
	allowTrue := true
	if _, err := coord.MergeWorker(ctx, taskID, protocol.MergeRequest{
		WorkerID: fixer.Worker.ID, Actor: protocol.MemberLead, AllowLeadFlag: &allowTrue,
	}); !protocol.IsCode(err, protocol.ErrMergeNotAuthorized) {
		t.Fatalf("lead must not self-authorize allow_lead_merge, got %v", err)
	}

	// Merge conflict pauses safely in waiting_merge even when user authorizes.
	wt.mu.Lock()
	wt.mergeErr = "merge_conflict"
	wt.mu.Unlock()
	conflictResp, err := coord.MergeWorker(ctx, taskID, protocol.MergeRequest{
		WorkerID: fixer.Worker.ID, Actor: protocol.MemberUser, AllowLeadFlag: &allowTrue,
	})
	if err != nil || conflictResp.Merged || conflictResp.WaitingReason != "merge_conflict" {
		t.Fatalf("expected waiting_merge on conflict, got %+v (%v)", conflictResp, err)
	}

	// Resolve conflict -> lead now authorized (`AllowLeadMerge == true`) merges cleanly!
	wt.mu.Lock()
	wt.mergeErr = ""
	wt.mu.Unlock()
	mergedResp, err := coord.MergeWorker(ctx, taskID, protocol.MergeRequest{
		WorkerID: fixer.Worker.ID, Actor: protocol.MemberLead, ExpectedSHA: sub.RefSHA, CleanupAfter: true,
	})
	if err != nil || !mergedResp.Merged || mergedResp.MergedSHA != sub.RefSHA {
		t.Fatalf("expected clean authorized merge, got %+v (%v)", mergedResp, err)
	}

	evReady, err := coord.Wait(ctx, taskID, ev.Seq, time.Second)
	if err != nil {
		t.Fatalf("Wait after merge: %v", err)
	}
	// Might see conflict event before ready; step forward if needed.
	if evReady.Type == protocol.EventMergeConflict {
		evReady, err = coord.Wait(ctx, taskID, evReady.Seq, time.Second)
	}
	if err != nil || evReady.Type != protocol.EventReadyForLead || evReady.Ready == nil || !evReady.Ready.Merged {
		t.Fatalf("expected EventReadyForLead(merged=true), got %+v (%v)", evReady, err)
	}
}

func TestVerifierWorktreeAutoAndSecurityInvariants(t *testing.T) {
	ctx := context.Background()
	wokenCh := make(chan string, 2)
	rt := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
		var turn int
		return &scriptedSession{
			id:     "sess-" + cfg.WorkerName,
			driver: cfg.Profile.Agent,
			onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
				turn++
				if turn >= 2 {
					wokenCh <- cfg.WorkerName + ":" + text
				}
				return TurnResult{StopReason: "end_turn"}, nil
			},
		}, nil
	})
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, rt, wt, -1)

	taskResp, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir,
		Title:         "Auto worktree & invariants",
		Goal:          "Verify verifier stays shared and self-verify/empty-sha blocked",
		LeadAgent:     protocol.AgentAntigravity,
		WorktreeMode:  protocol.WorktreeAuto,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := taskResp.Task.ID

	// 1) Under WorktreeAuto: fixer-1 stays shared, verifier stays shared, fixer-2 isolates!
	f1, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-1", Role: protocol.RoleFixer, ProfileID: "self", Brief: "fix 1",
	})
	if err != nil || f1.Worker.BranchName != "" {
		t.Fatalf("expected fixer-1 shared under WorktreeAuto, got %+v (%v)", f1.Worker, err)
	}
	v1, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier-1", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "verify 1",
	})
	if err != nil || v1.Worker.BranchName != "" {
		t.Fatalf("expected verifier-1 shared under WorktreeAuto so it sees fixer-1 edits, got %+v (%v)", v1.Worker, err)
	}
	f2, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-2", Role: protocol.RoleFixer, ProfileID: "self", Brief: "fix 2",
	})
	if err != nil || f2.Worker.BranchName == "" {
		t.Fatalf("expected second writer fixer-2 isolated under WorktreeAuto, got %+v (%v)", f2.Worker, err)
	}

	waitUntil(t, 2*time.Second, "workers idle", func() bool {
		gw, _ := coord.Store().GetWorker(ctx, v1.Worker.ID)
		return gw.Status == protocol.WorkerIdle
	})

	// 2) PostMessage addressing worker by worker.ID normalizes to worker.Name and wakes it!
	postResp, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID:   protocol.MemberLead,
		Kind:       protocol.PostProgress,
		Recipients: []string{v1.Worker.ID},
		Body:       "ping by worker ID",
	})
	if err != nil || len(postResp.Post.Recipients) != 1 || postResp.Post.Recipients[0] != "verifier-1" {
		t.Fatalf("expected recipient normalized to verifier-1, got %+v (%v)", postResp.Post.Recipients, err)
	}
	select {
	case msg := <-wokenCh:
		if !strings.Contains(msg, "ping by worker ID") {
			t.Fatalf("unexpected wakeup payload: %q", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("verifier-1 was not woken when addressed by worker.ID")
	}

	// 3) ReportVerify rejects self-verification AND empty ref_sha on anchored worker!
	sub, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: f2.Worker.ID, Summary: "anchored changes",
	})
	if err != nil {
		t.Fatalf("SubmitVerify: %v", err)
	}
	if _, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: f2.Worker.ID, TargetID: f2.Worker.ID, RefSHA: sub.RefSHA,
		Result: protocol.VerifyPass, Summary: "self pass attempt",
	}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("expected ErrForbidden on self-verification, got %v", err)
	}
	if _, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: v1.Worker.ID, TargetID: f2.Worker.ID, RefSHA: "",
		Result: protocol.VerifyPass, Summary: "empty sha bypass attempt",
	}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument when ref_sha is empty for anchored worker, got %v", err)
	}
}

func TestFirstTurnPreservesPriorAllAndResumeDeliversUnprocessedVerifyFail(t *testing.T) {
	ctx := context.Background()
	var quotaOnce atomic.Bool
	promptsCh := make(chan string, 8)

	rt := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
		nativeID := cfg.ResumeSessionID
		if nativeID == "" {
			nativeID = "sess-" + cfg.WorkerName + "-" + cfg.Profile.ID
		}
		return &scriptedSession{
			id:       nativeID,
			driver:   cfg.Profile.Agent,
			resumeID: cfg.ResumeSessionID,
			onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
				promptsCh <- text
				if quotaOnce.CompareAndSwap(true, false) {
					return TurnResult{}, protocol.NewError(protocol.ErrQuotaExhausted, "quota hit during rework")
				}
				return TurnResult{StopReason: "end_turn"}, nil
			},
		}, nil
	})
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, rt, wt, -1)
	_, _ = coord.SetProfile(ctx, protocol.SetProfileRequest{ID: "agy-alt", Agent: "agy", Model: "alt"})

	taskResp, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Resume delivery", Goal: "Never drop unprocessed posts", LeadAgent: protocol.AgentAntigravity,
	})
	taskID := taskResp.Task.ID

	// Part A: Post an @all broadcast (#1) BEFORE spawning fixer (whose brief is #2).
	if _, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID:   protocol.MemberLead,
		Kind:       protocol.PostProgress,
		Recipients: []string{protocol.MemberAll},
		Body:       "GLOBAL_RULE_NO_BLANK_LINES",
	}); err != nil {
		t.Fatalf("PostMessage @all: %v", err)
	}

	fixer, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "FIXER_BRIEF_UNIQUE",
	})
	if err != nil {
		t.Fatalf("SpawnWorker fixer: %v", err)
	}
	firstPrompt := <-promptsCh
	if !strings.Contains(firstPrompt, "GLOBAL_RULE_NO_BLANK_LINES") {
		t.Fatalf("expected prior @all post #1 delivered on first turn, got:\n%s", firstPrompt)
	}
	if strings.Count(firstPrompt, "FIXER_BRIEF_UNIQUE") != 1 {
		t.Fatalf("expected brief #2 included exactly once, got:\n%s", firstPrompt)
	}
	waitUntil(t, 2*time.Second, "fixer idle after first turn", func() bool {
		gw, _ := coord.Store().GetWorker(ctx, fixer.Worker.ID)
		return gw.Status == protocol.WorkerIdle
	})

	// Part B: Fixer receives a single verify_fail post and hits ErrQuotaExhausted mid-turn,
	// then resumes via same-driver SwitchWorkerProfile (session_load).
	sub, _ := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{WorkerID: fixer.Worker.ID, Summary: "try 1"})
	quotaOnce.Store(true)
	if _, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: "verifier", TargetID: fixer.Worker.ID, RefSHA: sub.RefSHA,
		Result: protocol.VerifyFail, Summary: "UNPROCESSED_FAILURE_MARKER_42",
	}); err != nil {
		t.Fatalf("ReportVerify fail: %v", err)
	}
	// Drain the failed turn prompt and wait for worker to hit quota_exhausted.
	<-promptsCh
	waitUntil(t, 2*time.Second, "fixer quota_exhausted", func() bool {
		gw, _ := coord.Store().GetWorker(ctx, fixer.Worker.ID)
		return gw.Status == protocol.WorkerQuotaExhausted
	})

	// Resume via same-driver session_load -> must deliver UNPROCESSED_FAILURE_MARKER_42!
	sw, err := coord.SwitchWorkerProfile(ctx, taskID, fixer.Worker.ID, protocol.SwitchProfileRequest{
		ProfileID: "agy-alt", Reason: "quota_exhausted",
	})
	if err != nil || sw.Handoff != "session_load" {
		t.Fatalf("expected same-driver session_load, got %+v (%v)", sw, err)
	}
	select {
	case resumedPrompt := <-promptsCh:
		if !strings.Contains(resumedPrompt, "UNPROCESSED_FAILURE_MARKER_42") {
			t.Fatalf("resumed same-driver prompt dropped unprocessed verify_fail post:\n%s", resumedPrompt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("resumed worker never ran prompt")
	}
}

func TestNonBoardWaitEventsExceedLatestBoardSeq(t *testing.T) {
	ctx := context.Background()
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, nil, wt, -1)

	taskResp, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath:    repoDir,
		Title:            "Wait seq floor",
		Goal:             "Non-board WaitEvents must wake Wait(since_seq=LatestBoardSeq)",
		LeadAgent:        protocol.AgentAntigravity,
		LeadApprovalMode: protocol.ApprovalManual,
		AllowLeadMerge:   false,
		WorktreeMode:     protocol.WorktreeOn,
	})
	taskID := taskResp.Task.ID

	// Spawn 2 workers + 1 progress post -> LatestBoardSeq == 3.
	w1, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "b1", Worktree: protocol.WorktreeOn,
	})
	_, _ = coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "b2", Worktree: protocol.WorktreeOff,
	})
	_, _ = coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Body: "status check",
	})

	latestSeq, err := coord.Store().LatestBoardSeq(ctx, taskID)
	if err != nil || latestSeq != 3 {
		t.Fatalf("expected LatestBoardSeq=3, got %d (%v)", latestSeq, err)
	}

	// Start blocking permission evaluation (non-board WaitEvent) in background.
	permCtx, permCancel := context.WithCancel(ctx)
	defer permCancel()
	go func() {
		_, _ = coord.EvaluateWorkerPermission(permCtx, taskID, w1.Worker.ID, PermissionPrompt{
			ToolName: "shell", Action: policy.ActionCommand, Command: "git push origin feat",
		})
	}()

	// Wait(since_seq=3) MUST wake immediately with EventPermissionRequested and Seq > 3!
	ev1, err := coord.Wait(ctx, taskID, latestSeq, 2*time.Second)
	if err != nil || ev1.Type != protocol.EventPermissionRequested || ev1.Seq <= latestSeq {
		t.Fatalf("expected permission_requested with Seq > %d, got %+v (%v)", latestSeq, ev1, err)
	}
	permCancel()

	// Trigger non-board merge_conflict via unauthorized MergeWorker; Wait(since_seq=ev1.Seq) must also wake!
	if _, err := coord.MergeWorker(ctx, taskID, protocol.MergeRequest{
		WorkerID: w1.Worker.ID, Actor: protocol.MemberLead,
	}); err != nil {
		t.Fatalf("MergeWorker: %v", err)
	}
	ev2, err := coord.Wait(ctx, taskID, ev1.Seq, 2*time.Second)
	if err != nil || ev2.Type != protocol.EventMergeConflict || ev2.Seq <= ev1.Seq {
		t.Fatalf("expected merge_conflict with Seq > %d, got %+v (%v)", ev1.Seq, ev2, err)
	}
}

func TestCreateTaskReuseUpgradesEmptySessionInPlace(t *testing.T) {
	ctx := context.Background()
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, nil, wt, -1)

	// 1. Simulate opening a clean interactive Codex terminal session (Goal == "", 0 workers).
	placeholder, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath:    repoDir,
		Title:            "Codex · repo",
		Goal:             "",
		LeadAgent:        protocol.AgentCodex,
		LeadApprovalMode: protocol.ApprovalLeadDelegated,
		AllowLeadMerge:   true,
	})
	if err != nil {
		t.Fatalf("create placeholder: %v", err)
	}

	// 2. From inside that terminal ($SWARX_TASK_ID), upgrading via ReuseTaskID updates
	// the existing task in-place while preserving ID, LeadAgent, LeadApprovalMode, AllowLeadMerge.
	altRepo := t.TempDir()
	upgraded, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: altRepo,
		Title:         "三人试麦协作",
		Goal:          "组织三人试麦对话并记录结果",
		ReuseTaskID:   placeholder.Task.ID,
	})
	if err != nil {
		t.Fatalf("upgrade task in-place: %v", err)
	}
	if upgraded.Task.ID != placeholder.Task.ID {
		t.Fatalf("expected reused task ID %q, got %q", placeholder.Task.ID, upgraded.Task.ID)
	}
	if upgraded.Task.Title != "三人试麦协作" || upgraded.Task.Goal != "组织三人试麦对话并记录结果" {
		t.Fatalf("unexpected upgraded title/goal: %+v", upgraded.Task)
	}
	if upgraded.Task.LeadAgent != protocol.AgentCodex ||
		upgraded.Task.LeadApprovalMode != protocol.ApprovalLeadDelegated ||
		!upgraded.Task.AllowLeadMerge {
		t.Fatalf("in-place upgrade lost host session lead/policy: %+v", upgraded.Task)
	}
	all, err := coord.ListTasks(ctx, "", "", "")
	if err != nil || len(all.Tasks) != 1 {
		t.Fatalf("expected exactly 1 task after in-place reuse, got %d (%v)", len(all.Tasks), err)
	}

	// 3. Once a worker has been spawned, calling CreateTask with the same ReuseTaskID
	// must NOT overwrite the active multi-worker task; it creates a fresh task instead.
	if _, err := coord.SpawnWorker(ctx, upgraded.Task.ID, protocol.SpawnWorkerRequest{
		Name: "shop", Role: protocol.RoleGeneral, ProfileID: "self", Brief: "say hi", Worktree: protocol.WorktreeOff,
	}); err != nil {
		t.Fatalf("spawn worker: %v", err)
	}
	second, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir,
		Title:         "第二个独立任务",
		Goal:          "不能覆盖已有成员的任务",
		ReuseTaskID:   placeholder.Task.ID,
	})
	if err != nil {
		t.Fatalf("create second task when reuse has workers: %v", err)
	}
	if second.Task.ID == placeholder.Task.ID {
		t.Fatalf("expected new task ID when reused task already has workers, got same ID %q", second.Task.ID)
	}
}

func TestCoordinatorRenameAndRecentActivitiesCap(t *testing.T) {
	ctx := context.Background()
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, nil, wt, -1)

	created, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir,
		Title:         "初始名称",
		Goal:          "验证重命名与活动缓存上限",
		LeadAgent:     protocol.AgentAntigravity,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.ID

	renamed, err := coord.RenameTask(ctx, taskID, "已重命名任务")
	if err != nil || renamed.Title != "已重命名任务" {
		t.Fatalf("RenameTask = %+v, %v", renamed, err)
	}

	// Record 120 events and confirm snapshot preserves only the newest 100 in chronological order.
	base := time.Now().UTC()
	for i := 0; i < 120; i++ {
		coord.recordWorkerActivity(taskID, protocol.WorkerActivityEvent{
			TaskID:     taskID,
			WorkerID:   "w1",
			WorkerName: "fixer",
			Kind:       "tool_call",
			ToolName:   "edit_file",
			Text:       fmt.Sprintf("act-%03d", i),
			Timestamp:  base.Add(time.Duration(i) * time.Second),
		})
	}
	snap, err := coord.GetTaskSnapshot(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTaskSnapshot: %v", err)
	}
	if len(snap.RecentActivities) != maxTaskRecentActivities {
		t.Fatalf("expected %d recent activities, got %d", maxTaskRecentActivities, len(snap.RecentActivities))
	}
	if snap.RecentActivities[0].Text != "act-020" || snap.RecentActivities[len(snap.RecentActivities)-1].Text != "act-119" {
		t.Fatalf("unexpected activity window: first=%q last=%q", snap.RecentActivities[0].Text, snap.RecentActivities[len(snap.RecentActivities)-1].Text)
	}
}
