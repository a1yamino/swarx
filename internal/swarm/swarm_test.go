package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	if err := os.Mkdir(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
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

	// Non-user callers ("lead", "") cannot change approval mode!
	for _, caller := range []string{"", protocol.MemberLead} {
		if _, err := coord.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
			Mode:      protocol.ApprovalAlwaysAllow,
			UpdatedBy: caller,
		}); !protocol.IsCode(err, protocol.ErrForbidden) {
			t.Fatalf("expected ErrForbidden when UpdatedBy=%q calls SetApprovalMode, got %v", caller, err)
		}
	}

	// Now test toggling always_allow releasing a pending request AND never bypassing hard deny!
	if _, err := coord.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
		Mode:      protocol.ApprovalManual,
		UpdatedBy: protocol.MemberUser,
	}); err != nil {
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
	toggleResp, err := coord.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
		Mode:      protocol.ApprovalAlwaysAllow,
		UpdatedBy: protocol.MemberUser,
	})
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
		if !strings.Contains(msg, "Use LF only") || !strings.Contains(msg, fmt.Sprintf("reply_to_seq: #%d", askResp.Post.Seq)) {
			t.Fatalf("expected worker to receive lead answer with reply_to_seq, got %q", msg)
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

func TestFirstTurnStartsAtBoardHeadAndResumeDeliversUnprocessedVerifyFail(t *testing.T) {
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
		WorkspacePath: repoDir, Title: "Resume delivery", Goal: "Start new workers at board head and never drop unprocessed posts", LeadAgent: protocol.AgentAntigravity,
	})
	taskID := taskResp.Task.ID

	// Part A: Post an @all broadcast (#1) BEFORE spawning fixer (whose brief is #2).
	// New workers start their cursor at preBriefSeq (#1) and must NOT pull prior @all broadcasts.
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
	if strings.Contains(firstPrompt, "GLOBAL_RULE_NO_BLANK_LINES") {
		t.Fatalf("expected pre-spawn @all post #1 NOT delivered on first turn, got:\n%s", firstPrompt)
	}
	if strings.Count(firstPrompt, "FIXER_BRIEF_UNIQUE") != 1 {
		t.Fatalf("expected brief #2 included exactly once, got:\n%s", firstPrompt)
	}
	waitUntil(t, 2*time.Second, "fixer idle after first turn", func() bool {
		gw, _ := coord.Store().GetWorker(ctx, fixer.Worker.ID)
		return gw.Status == protocol.WorkerIdle
	})

	// Post-@all AFTER spawn IS delivered normally.
	if _, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID:   protocol.MemberLead,
		Kind:       protocol.PostProgress,
		Recipients: []string{protocol.MemberAll},
		Body:       "POST_SPAWN_BROADCAST_RULE",
	}); err != nil {
		t.Fatalf("PostMessage post-spawn @all: %v", err)
	}
	select {
	case secondPrompt := <-promptsCh:
		if !strings.Contains(secondPrompt, "POST_SPAWN_BROADCAST_RULE") {
			t.Fatalf("expected post-spawn @all delivered, got:\n%s", secondPrompt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fixer did not receive post-spawn @all broadcast")
	}
	waitUntil(t, 2*time.Second, "fixer idle after post-spawn @all", func() bool {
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
	v1, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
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

	// Submit + pass verification, then ReportVerify triggers unauthorized merge pause (non-board WaitEvent).
	sub, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: w1.Worker.ID, Summary: "ready for verify",
	})
	if err != nil {
		t.Fatalf("SubmitVerify: %v", err)
	}
	rep, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: v1.Worker.ID, TargetID: w1.Worker.ID, RefSHA: sub.RefSHA,
		Result: protocol.VerifyPass, Summary: "verified",
	})
	if err != nil || rep.TaskStatus != protocol.TaskWaitingMerge {
		t.Fatalf("ReportVerify: %+v (%v)", rep, err)
	}
	ev2, err := coord.Wait(ctx, taskID, rep.Post.Seq, 2*time.Second)
	if err != nil || ev2.Type != protocol.EventMergeConflict || ev2.Seq <= rep.Post.Seq || ev2.Seq <= ev1.Seq {
		t.Fatalf("expected merge_conflict with Seq > %d and > %d, got %+v (%v)", rep.Post.Seq, ev1.Seq, ev2, err)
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
	// must NOT overwrite the active multi-worker task; the caller must explicitly start a separate conversation.
	if _, err := coord.SpawnWorker(ctx, upgraded.Task.ID, protocol.SpawnWorkerRequest{
		Name: "shop", Role: protocol.RoleGeneral, ProfileID: "self", Brief: "say hi", Worktree: protocol.WorktreeOff,
	}); err != nil {
		t.Fatalf("spawn worker: %v", err)
	}
	for _, tc := range []struct {
		id   string
		code protocol.ErrorCode
	}{{upgraded.Task.ID, protocol.ErrConflict}, {"missing", protocol.ErrNotFound}} {
		_, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repoDir, Title: "New task", ReuseTaskID: tc.id})
		if !protocol.IsCode(err, tc.code) {
			t.Fatalf("reuse %s: %v", tc.id, err)
		}
	}
	if _, err := coord.CancelTask(ctx, upgraded.Task.ID, protocol.CancelTaskRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repoDir, Title: "New task", ReuseTaskID: upgraded.Task.ID}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("reuse terminal task: %v", err)
	}
	all, err = coord.ListTasks(ctx, "", "", "")
	if err != nil || len(all.Tasks) != 1 || all.Tasks[0].Title != upgraded.Task.Title || !all.Tasks[0].Status.Terminal() {
		t.Fatalf("reuse changed tasks: %+v, %v", all.Tasks, err)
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

	// Record 120 events and confirm snapshot preserves only the newest per-worker cap in chronological order.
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
	if len(snap.RecentActivities) != maxWorkerRecentActivities {
		t.Fatalf("expected %d recent activities, got %d", maxWorkerRecentActivities, len(snap.RecentActivities))
	}
	if snap.RecentActivities[0].Text != "act-090" || snap.RecentActivities[len(snap.RecentActivities)-1].Text != "act-119" {
		t.Fatalf("unexpected activity window: first=%q last=%q", snap.RecentActivities[0].Text, snap.RecentActivities[len(snap.RecentActivities)-1].Text)
	}
}

func TestWaitDefaultCursorNoDuplicateAndPreservesUnreadInbox(t *testing.T) {
	ctx := context.Background()
	coord, repoDir, _ := newTestCoordinator(t, nil, nil, -1)

	created, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Wait cursor", Goal: "Server-side lead_wait_seq", LeadAgent: protocol.AgentAntigravity,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.ID
	w, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "work",
	})
	if err != nil {
		t.Fatalf("SpawnWorker: %v", err)
	}

	askResp, err := coord.AskLead(ctx, taskID, protocol.AskLeadRequest{
		WorkerID: w.Worker.ID, Question: "Use LF or CRLF?",
	})
	if err != nil {
		t.Fatalf("AskLead: %v", err)
	}

	// First Wait(0) delivers clarification and persists lead_wait_seq without touching member_cursors.last_read_seq.
	ev1, err := coord.Wait(ctx, taskID, 0, time.Second)
	if err != nil || ev1.Type != protocol.EventClarificationRequested || ev1.Post == nil || ev1.Post.Seq != askResp.Post.Seq {
		t.Fatalf("expected clarification_requested on first Wait(0), got %+v (%v)", ev1, err)
	}

	inbox, err := coord.Inbox(ctx, taskID, protocol.MemberLead)
	if err != nil || inbox.Cursor.LastReadSeq != 0 || len(inbox.UnreadPosts) == 0 {
		t.Fatalf("Wait(0) must not advance member_cursors.last_read_seq or clear Inbox.UnreadPosts: %+v (%v)", inbox, err)
	}

	// Second Wait(0) MUST NOT re-deliver the same clarification event.
	ev2, err := coord.Wait(ctx, taskID, 0, 80*time.Millisecond)
	if err != nil || ev2.Type != protocol.EventHeartbeat {
		t.Fatalf("expected heartbeat on second Wait(0) without new events, got %+v (%v)", ev2, err)
	}

	// Explicit since_seq > 0 continues to work independently for callers managing their own cursor.
	evExplicit, err := coord.Wait(ctx, taskID, 1, time.Second)
	if err != nil || evExplicit.Type != protocol.EventClarificationRequested || evExplicit.Seq != ev1.Seq {
		t.Fatalf("expected explicit Wait(since_seq=1) to return event seq=%d, got %+v (%v)", ev1.Seq, evExplicit, err)
	}

	if _, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{AuthorID: w.Worker.ID, Body: "text @lead @all"}); err != nil {
		t.Fatal(err)
	}
	if ev, err := coord.Wait(ctx, taskID, 0, 80*time.Millisecond); err != nil || ev.Type != protocol.EventHeartbeat {
		t.Fatalf("body-only post woke lead: %+v (%v)", ev, err)
	}

	// A new worker post explicitly addressing lead wakes Wait(0) immediately with EventBoardMessage.
	msgResp, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: w.Worker.ID, Kind: protocol.PostProgress, Recipients: []string{"lead"}, Body: "Ready for review @lead",
	})
	if err != nil {
		t.Fatalf("PostMessage: %v", err)
	}
	ev3, err := coord.Wait(ctx, taskID, 0, time.Second)
	if err != nil || ev3.Type != protocol.EventBoardMessage || ev3.Post == nil || ev3.Post.Seq != msgResp.Post.Seq {
		t.Fatalf("expected EventBoardMessage on Wait(0), got %+v (%v)", ev3, err)
	}
	ev4, err := coord.Wait(ctx, taskID, 0, 80*time.Millisecond)
	if err != nil || ev4.Type != protocol.EventHeartbeat {
		t.Fatalf("expected heartbeat after consuming board_message, got %+v (%v)", ev4, err)
	}
}

func TestRestartRehydrationRecoveryAndRevival(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "state.db")
	repoDir := filepath.Join(tmp, "repo")
	if err := os.Mkdir(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	homeDir := filepath.Join(tmp, "home")
	globalProfiles := filepath.Join(tmp, "config", "profiles.yaml")
	globalPolicy := filepath.Join(tmp, "config", "policy.yaml")

	wt := newStubWorktree()
	lookPath := fakeLookPath(map[string]string{
		"agy": "/opt/homebrew/bin/agy",
	})

	openCoord := func(rt Runtime) (*store.Store, *Coordinator) {
		st, err := store.Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		coord, err := New(Config{
			Store:              st,
			Runtime:            rt,
			Worktree:           wt,
			GlobalProfilesPath: globalProfiles,
			GlobalPolicyPath:   globalPolicy,
			HomeDir:            homeDir,
			LookPath:           lookPath,
			MonitorInterval:    -1,
			DefaultWaitTimeout: 2 * time.Second,
		})
		if err != nil {
			_ = st.Close()
			t.Fatalf("swarm.New: %v", err)
		}
		return st, coord
	}

	// --- First daemon lifetime ---
	rt1 := newScriptedRuntime(nil)
	st1, coord1 := openCoord(rt1)

	taskResp, err := coord1.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath:    repoDir,
		Title:            "Restart recovery",
		Goal:             "Survive daemon restart cleanly",
		LeadAgent:        protocol.AgentAntigravity,
		LeadApprovalMode: protocol.ApprovalManual,
		AllowLeadMerge:   false,
		WorktreeMode:     protocol.WorktreeOn,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := taskResp.Task.ID

	fixerResp, err := coord1.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "implement feature", Worktree: protocol.WorktreeOn,
	})
	if err != nil {
		t.Fatalf("SpawnWorker fixer: %v", err)
	}
	verifierResp, err := coord1.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "verify fixer", Worktree: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatalf("SpawnWorker verifier: %v", err)
	}
	waitUntil(t, 2*time.Second, "workers idle before restart", func() bool {
		f, _ := st1.GetWorker(ctx, fixerResp.Worker.ID)
		v, _ := st1.GetWorker(ctx, verifierResp.Worker.ID)
		return f.Status == protocol.WorkerIdle && v.Status == protocol.WorkerIdle && f.NativeSessionID != ""
	})

	// 1) Consumed event before restart: should NOT be replayed after restart.
	if _, err := coord1.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: fixerResp.Worker.Name, Kind: protocol.PostProgress, Recipients: []string{"lead"}, Body: "consumed before restart @lead",
	}); err != nil {
		t.Fatalf("PostMessage consumed: %v", err)
	}
	consumedEv, err := coord1.Wait(ctx, taskID, 0, time.Second)
	if err != nil || consumedEv.Type != protocol.EventBoardMessage {
		t.Fatalf("expected EventBoardMessage before restart, got %+v (%v)", consumedEv, err)
	}

	// 2) Unconsumed board event before restart: SHOULD be replayed after restart.
	unconsumedPost, err := coord1.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: fixerResp.Worker.Name, Kind: protocol.PostProgress, Recipients: []string{"lead"}, Body: "unconsumed before restart @lead",
	})
	if err != nil {
		t.Fatalf("PostMessage unconsumed: %v", err)
	}

	// 3) Verified SHA + unauthorized waiting_merge persisted in SQLite.
	sub, err := coord1.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fixerResp.Worker.ID, Summary: "done",
	})
	if err != nil {
		t.Fatalf("SubmitVerify: %v", err)
	}
	rep, err := coord1.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifierResp.Worker.ID, TargetID: fixerResp.Worker.ID, RefSHA: sub.RefSHA,
		Result: protocol.VerifyPass, Summary: "verified cleanly",
	})
	if err != nil || rep.TaskStatus != protocol.TaskWaitingMerge {
		t.Fatalf("ReportVerify: %+v (%v)", rep, err)
	}

	// 4) Durable pending permission in SQLite before restart with a worker in waiting_permission
	// (tests WorkerWaitingPermission -> stopped normalization and SetApprovalMode(always_allow) revival).
	permWorker, err := coord1.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "perm-worker", Role: protocol.RoleGeneral, ProfileID: "self", Brief: "request permission", Worktree: protocol.WorktreeOff,
	})
	if err != nil {
		t.Fatalf("SpawnWorker perm-worker: %v", err)
	}
	waitUntil(t, 2*time.Second, "perm-worker idle before simulating waiting_permission", func() bool {
		pw, _ := st1.GetWorker(ctx, permWorker.Worker.ID)
		return pw.Status == protocol.WorkerIdle && pw.NativeSessionID != ""
	})
	if err := st1.UpdateWorkerStatus(ctx, permWorker.Worker.ID, protocol.WorkerWaitingPermission, ""); err != nil {
		t.Fatalf("set perm-worker waiting_permission: %v", err)
	}
	pendingPerm, err := st1.CreatePermissionRequest(ctx, protocol.PermissionRequest{
		TaskID:        taskID,
		WorkerID:      verifierResp.Worker.ID,
		ToolName:      "shell",
		CommandOrPath: "git push origin test",
		Decision:      protocol.DecisionPending,
		NonDelegable:  true,
	})
	if err != nil {
		t.Fatalf("CreatePermissionRequest non-delegable: %v", err)
	}
	delegablePerm, err := st1.CreatePermissionRequest(ctx, protocol.PermissionRequest{
		TaskID:        taskID,
		WorkerID:      permWorker.Worker.ID,
		ToolName:      "shell",
		CommandOrPath: "npm install lodash",
		Decision:      protocol.DecisionPending,
		NonDelegable:  false,
	})
	if err != nil {
		t.Fatalf("CreatePermissionRequest delegable: %v", err)
	}

	// Shut down first coordinator & SQLite store.
	if err := coord1.Close(); err != nil {
		t.Fatalf("coord1.Close: %v", err)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("st1.Close: %v", err)
	}

	// --- Second daemon lifetime (rehydrated from same SQLite DB) ---
	revivedCh := make(chan string, 8)
	rt2 := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
		id := cfg.ResumeSessionID
		if id == "" {
			id = "fresh-" + cfg.WorkerName
		}
		return &scriptedSession{
			id:       id,
			driver:   cfg.Profile.Agent,
			resumeID: cfg.ResumeSessionID,
			onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
				revivedCh <- cfg.WorkerName + "|" + cfg.ResumeSessionID + "|" + text
				return TurnResult{StopReason: "end_turn"}, nil
			},
		}, nil
	})
	st2, coord2 := openCoord(rt2)
	defer func() {
		_ = coord2.Close()
		_ = st2.Close()
	}()

	// Verify idle workers were normalized to stopped with empty last_error, waiting_permission normalized
	// to stopped with "daemon restarted", and verified_sha preserved.
	reFixer, err := st2.GetWorker(ctx, fixerResp.Worker.ID)
	if err != nil || reFixer.Status != protocol.WorkerStopped || reFixer.LastError != "" || reFixer.VerifiedSHA != sub.RefSHA {
		t.Fatalf("unexpected rehydrated fixer: %+v (%v)", reFixer, err)
	}
	rePermWorker, err := st2.GetWorker(ctx, permWorker.Worker.ID)
	if err != nil || rePermWorker.Status != protocol.WorkerStopped || rePermWorker.LastError != "daemon restarted" {
		t.Fatalf("expected waiting_permission normalized to stopped('daemon restarted'), got %+v (%v)", rePermWorker, err)
	}

	// Verify waiting_merges preserved in Inbox.
	inbox, err := coord2.Inbox(ctx, taskID, protocol.MemberLead)
	if err != nil || len(inbox.WaitingMerge) != 1 || inbox.WaitingMerge[0].WorkerID != fixerResp.Worker.ID {
		t.Fatalf("expected persisted waiting_merge after restart, got %+v (%v)", inbox.WaitingMerge, err)
	}

	// Verify Wait(0) replays: (1) unconsumed board_message (NOT consumedEv!), (2) pending permissions, (3) waiting_merge, then heartbeat.
	r1, err := coord2.Wait(ctx, taskID, 0, time.Second)
	if err != nil || r1.Type != protocol.EventBoardMessage || r1.Post == nil || r1.Post.Seq != unconsumedPost.Post.Seq {
		t.Fatalf("expected unconsumed EventBoardMessage seq=%d after restart, got %+v (%v)", unconsumedPost.Post.Seq, r1, err)
	}
	r2, err := coord2.Wait(ctx, taskID, 0, time.Second)
	if err != nil || r2.Type != protocol.EventPermissionRequested || r2.Permission == nil || r2.Permission.ID != pendingPerm.ID {
		t.Fatalf("expected EventPermissionRequested(%s) after restart, got %+v (%v)", pendingPerm.ID, r2, err)
	}
	r2b, err := coord2.Wait(ctx, taskID, 0, time.Second)
	if err != nil || r2b.Type != protocol.EventPermissionRequested || r2b.Permission == nil || r2b.Permission.ID != delegablePerm.ID {
		t.Fatalf("expected EventPermissionRequested(%s) after restart, got %+v (%v)", delegablePerm.ID, r2b, err)
	}
	r3, err := coord2.Wait(ctx, taskID, 0, time.Second)
	if err != nil || r3.Type != protocol.EventMergeConflict || r3.Merge == nil || r3.Merge.WorkerID != fixerResp.Worker.ID {
		t.Fatalf("expected EventMergeConflict after restart, got %+v (%v)", r3, err)
	}
	r4, err := coord2.Wait(ctx, taskID, 0, 80*time.Millisecond)
	if err != nil || r4.Type != protocol.EventHeartbeat {
		t.Fatalf("expected heartbeat after draining rehydrated events, got %+v (%v)", r4, err)
	}

	// Switching to always_allow after restart auto-approves delegablePerm and revives stopped perm-worker!
	modeResp, err := coord2.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
		Mode:      protocol.ApprovalAlwaysAllow,
		UpdatedBy: protocol.MemberUser,
	})
	if err != nil || len(modeResp.AutoResolved) != 1 || modeResp.AutoResolved[0].ID != delegablePerm.ID {
		t.Fatalf("expected always_allow to auto-resolve delegablePerm after restart, got %+v (%v)", modeResp, err)
	}
	select {
	case msg := <-revivedCh:
		if !strings.HasPrefix(msg, "perm-worker|") {
			t.Fatalf("expected perm-worker revived by always_allow after restart, got %q", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("perm-worker was not revived after always_allow auto-resolved pre-restart permission")
	}

	// Approving pre-restart non-delegable pending permission revives stopped verifier!
	if _, err := coord2.ApprovePermission(ctx, taskID, pendingPerm.ID, protocol.ApprovePermissionRequest{
		Decision:  protocol.DecisionAllow,
		DecidedBy: protocol.DecidedByUser,
		Reason:    "approved after restart",
	}); err != nil {
		t.Fatalf("ApprovePermission after restart: %v", err)
	}
	select {
	case msg := <-revivedCh:
		if !strings.HasPrefix(msg, "verifier|") {
			t.Fatalf("expected verifier revived on permission approval, got %q", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("verifier was not revived after approving pre-restart permission")
	}

	// Directly mentioning @fixer on board revives stopped fixer via session_load!
	if _, err := coord2.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"fixer"}, Body: "@fixer please check formatting",
	}); err != nil {
		t.Fatalf("PostMessage @fixer: %v", err)
	}
	select {
	case msg := <-revivedCh:
		if !strings.HasPrefix(msg, "fixer|sess-fixer") || !strings.Contains(msg, "please check formatting") {
			t.Fatalf("expected fixer revived with session_load and board message, got %q", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stopped fixer was not revived when directly @mentioned after restart")
	}

	// Verified SHA survived restart: user-authorized lead merge succeeds without re-verification!
	allowTrue := true
	if _, err := coord2.SetLeadMergeAuthorization(ctx, taskID, allowTrue); err != nil {
		t.Fatalf("SetLeadMergeAuthorization: %v", err)
	}
	mergedResp, err := coord2.MergeWorker(ctx, taskID, protocol.MergeRequest{
		WorkerID: fixerResp.Worker.ID, Actor: protocol.MemberLead,
	})
	if err != nil || !mergedResp.Merged || mergedResp.MergedSHA != sub.RefSHA {
		t.Fatalf("expected post-restart MergeWorker to succeed using persisted verified_sha, got %+v (%v)", mergedResp, err)
	}
}

func TestMonitorDedupWaitEventAndTargetedVerifierPing(t *testing.T) {
	ctx := context.Background()

	t.Run("deduplicates ping per idle window and delivers EventMonitorPing to Wait", func(t *testing.T) {
		coord, repoDir, _ := newTestCoordinator(t, nil, nil, 60*time.Millisecond)
		taskResp, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
			WorkspacePath: repoDir, Title: "Monitor dedup", Goal: "Single ping per silence", LeadAgent: protocol.AgentAntigravity,
		})
		taskID := taskResp.Task.ID
		_, _ = coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
			Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "work",
		})

		ev, err := coord.Wait(ctx, taskID, 0, 2*time.Second)
		if err != nil || ev.Type != protocol.EventMonitorPing || ev.Post == nil || ev.Post.AuthorID != protocol.MemberMonitor {
			t.Fatalf("expected EventMonitorPing from Wait, got %+v (%v)", ev, err)
		}

		// Wait > 2.5x MonitorInterval with no new activity: count of monitor_ping MUST stay 1!
		time.Sleep(170 * time.Millisecond)
		board, err := coord.ListBoard(ctx, taskID, 0, 0, "")
		if err != nil {
			t.Fatalf("ListBoard: %v", err)
		}
		pingCount := 0
		for _, p := range board.Posts {
			if p.Kind == protocol.PostMonitorPing {
				pingCount++
			}
		}
		if pingCount != 1 {
			t.Fatalf("expected exactly 1 deduplicated monitor_ping in one idle window, got %d", pingCount)
		}

		// New activity resets dedup flag so a subsequent silence window can ping once again.
		_, _ = coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
			AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Body: "still checking",
		})
		ev2, err := coord.Wait(ctx, taskID, 0, 2*time.Second)
		if err != nil || ev2.Type != protocol.EventMonitorPing || ev2.Seq <= ev.Seq {
			t.Fatalf("expected second EventMonitorPing after activity reset, got %+v (%v)", ev2, err)
		}
	})

	t.Run("targets idle verifier when submit_verify is unverified", func(t *testing.T) {
		var verifierTurns atomic.Int32
		rt := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
			return &scriptedSession{
				id:     "sess-" + cfg.WorkerName,
				driver: cfg.Profile.Agent,
				onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
					if cfg.WorkerName == "verifier" {
						verifierTurns.Add(1)
					}
					return TurnResult{StopReason: "end_turn"}, nil
				},
			}, nil
		})
		wt := newStubWorktree()
		coord, repoDir, _ := newTestCoordinator(t, rt, wt, 80*time.Millisecond)

		taskResp, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
			WorkspacePath: repoDir, Title: "Targeted monitor", Goal: "Ping unverified verifier", LeadAgent: protocol.AgentAntigravity,
		})
		taskID := taskResp.Task.ID
		fixer, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
			Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "fix",
		})
		_, _ = coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
			Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "verify",
		})
		waitUntil(t, 2*time.Second, "verifier initial turn", func() bool {
			return verifierTurns.Load() == 1
		})

		// Fixer submits for verification; verifier runs turn 2 without calling ReportVerify and returns to idle.
		if _, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
			WorkerID: fixer.Worker.ID, Summary: "needs verification",
		}); err != nil {
			t.Fatalf("SubmitVerify: %v", err)
		}
		waitUntil(t, 2*time.Second, "verifier turn 2 complete", func() bool {
			return verifierTurns.Load() == 2
		})

		// After silence past MonitorInterval, @monitor pings @verifier specifically and wakes turn 3!
		waitUntil(t, 2*time.Second, "monitor pings and wakes verifier", func() bool {
			return verifierTurns.Load() >= 3
		})
		board, err := coord.ListBoard(ctx, taskID, 0, 0, "")
		if err != nil {
			t.Fatalf("ListBoard: %v", err)
		}
		var foundTargeted bool
		for _, p := range board.Posts {
			if p.Kind == protocol.PostMonitorPing && len(p.Recipients) == 1 && p.Recipients[0] == "verifier" {
				foundTargeted = true
				break
			}
		}
		if !foundTargeted {
			t.Fatalf("expected monitor_ping targeted at verifier, posts=%+v", board.Posts)
		}

		// Verifier ran turn 3 without calling ReportVerify and went silent again:
		// next silence window MUST escalate to @lead via EventMonitorPing instead of looping forever on verifier!
		escEv, err := coord.Wait(ctx, taskID, 0, 2*time.Second)
		if err != nil || escEv.Type != protocol.EventMonitorPing || escEv.Post == nil || !hasDirectRecipient(escEv.Post.Recipients, protocol.MemberLead) {
			t.Fatalf("expected monitor to escalate to @lead after stalled verifier was already pinged, got %+v (%v)", escEv, err)
		}
	})
}

func TestVerifyPassResetsConsecutiveReworkCount(t *testing.T) {
	ctx := context.Background()
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, nil, wt, -1)

	taskResp, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Rework reset", Goal: "Consecutive rework count",
		LeadAgent: protocol.AgentAntigravity, ReworkLimit: 3, WorktreeMode: protocol.WorktreeOff,
	})
	taskID := taskResp.Task.ID
	fixer, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "fix",
	})
	verifier, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "verify",
	})

	submitAndReport := func(res protocol.VerifyResult, summary string) protocol.ReportVerifyResponse {
		t.Helper()
		sub, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
			WorkerID: fixer.Worker.ID, Summary: summary,
		})
		if err != nil {
			t.Fatalf("SubmitVerify(%s): %v", summary, err)
		}
		rep, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
			VerifierID: verifier.Worker.ID, TargetID: fixer.Worker.ID, RefSHA: sub.RefSHA,
			Result: res, Summary: summary,
		})
		if err != nil {
			t.Fatalf("ReportVerify(%s): %v", summary, err)
		}
		return rep
	}

	// 2 fails -> 1 pass (must reset rework_count to 0) -> 2 more fails MUST NOT trip breaker -> 3rd fail trips breaker!
	if rep := submitAndReport(protocol.VerifyFail, "fail 1"); rep.Escalated || rep.ReworkNum != 1 {
		t.Fatalf("expected rework 1 non-escalated, got %+v", rep)
	}
	if rep := submitAndReport(protocol.VerifyFail, "fail 2"); rep.Escalated || rep.ReworkNum != 2 {
		t.Fatalf("expected rework 2 non-escalated, got %+v", rep)
	}
	if rep := submitAndReport(protocol.VerifyPass, "pass resets counter"); rep.Escalated || rep.ReworkNum != 0 {
		t.Fatalf("expected rework reset to 0 on VerifyPass, got %+v", rep)
	}
	gw, _ := coord.Store().GetWorker(ctx, fixer.Worker.ID)
	if gw.ReworkCount != 0 {
		t.Fatalf("expected persisted rework_count=0 after VerifyPass, got %d", gw.ReworkCount)
	}

	if rep := submitAndReport(protocol.VerifyFail, "post-pass fail 1"); rep.Escalated || rep.ReworkNum != 1 {
		t.Fatalf("expected post-pass rework 1 non-escalated, got %+v", rep)
	}
	if rep := submitAndReport(protocol.VerifyFail, "post-pass fail 2"); rep.Escalated || rep.ReworkNum != 2 {
		t.Fatalf("expected post-pass rework 2 non-escalated, got %+v", rep)
	}
	if rep := submitAndReport(protocol.VerifyFail, "post-pass fail 3"); !rep.Escalated || rep.ReworkNum != 3 || rep.TaskStatus != protocol.TaskWaitingConfirmation {
		t.Fatalf("expected escalation on 3rd consecutive failure after pass, got %+v", rep)
	}
}

func TestStoppedAndQuotaExhaustedReviveOnDirectMentionOnly(t *testing.T) {
	ctx := context.Background()
	var failQuota atomic.Bool
	failQuota.Store(true)
	var stoppedTurns atomic.Int32
	var quotaTurns atomic.Int32

	rt := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
		return &scriptedSession{
			id:       nonEmpty(cfg.ResumeSessionID, "sess-"+cfg.WorkerName),
			driver:   cfg.Profile.Agent,
			resumeID: cfg.ResumeSessionID,
			onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
				if cfg.WorkerName == "w-quota" {
					quotaTurns.Add(1)
					if failQuota.CompareAndSwap(true, false) {
						return TurnResult{}, protocol.NewError(protocol.ErrQuotaExhausted, "quota depleted")
					}
					return TurnResult{StopReason: "end_turn"}, nil
				}
				stoppedTurns.Add(1)
				return TurnResult{StopReason: "end_turn"}, nil
			},
		}, nil
	})
	coord, repoDir, _ := newTestCoordinator(t, rt, nil, -1)

	taskResp, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Revival rules", Goal: "Direct mention revives stopped/quota only", LeadAgent: protocol.AgentAntigravity,
	})
	taskID := taskResp.Task.ID

	wStopped, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "w-stopped", Role: protocol.RoleFixer, ProfileID: "self", Brief: "work 1",
	})
	wQuota, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "w-quota", Role: protocol.RoleFixer, ProfileID: "self", Brief: "work 2",
	})

	waitUntil(t, 2*time.Second, "initial worker states settled", func() bool {
		g1, _ := coord.Store().GetWorker(ctx, wStopped.Worker.ID)
		g2, _ := coord.Store().GetWorker(ctx, wQuota.Worker.ID)
		return g1.Status == protocol.WorkerIdle && g2.Status == protocol.WorkerQuotaExhausted
	})

	if _, err := coord.StopWorker(ctx, taskID, wStopped.Worker.ID, protocol.StopWorkerRequest{Reason: "manual pause"}); err != nil {
		t.Fatalf("StopWorker: %v", err)
	}

	// @all broadcast MUST NOT revive stopped or quota_exhausted workers!
	_, _ = coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{protocol.MemberAll}, Body: "broadcast @all",
	})
	time.Sleep(100 * time.Millisecond)
	if stoppedTurns.Load() != 1 || quotaTurns.Load() != 1 {
		t.Fatalf("@all must not revive stopped/quota workers: stoppedTurns=%d quotaTurns=%d", stoppedTurns.Load(), quotaTurns.Load())
	}

	// Direct @w-stopped revives w-stopped!
	_, _ = coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"w-stopped"}, Body: "@w-stopped please resume",
	})
	waitUntil(t, 2*time.Second, "w-stopped revived", func() bool {
		return stoppedTurns.Load() == 2
	})

	// Direct @w-quota revives w-quota!
	_, _ = coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"w-quota"}, Body: "@w-quota quota refreshed, continue",
	})
	waitUntil(t, 2*time.Second, "w-quota revived", func() bool {
		return quotaTurns.Load() == 2
	})

	// Terminal task: direct @w-stopped MUST NOT revive!
	if _, err := coord.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{Summary: "done"}); err != nil {
		t.Fatalf("CompleteTask: %v", err)
	}
	_, _ = coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"w-stopped"}, Body: "@w-stopped post after completion",
	})
	time.Sleep(100 * time.Millisecond)
	if stoppedTurns.Load() != 2 {
		t.Fatalf("terminal task must not revive stopped worker, got turns=%d", stoppedTurns.Load())
	}
}

func TestMergeRequiresVerifiedSHAAndSubmitClearsOldVerifiedSHA(t *testing.T) {
	ctx := context.Background()
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, nil, wt, -1)

	// 1) Task with verifier: unverified merge is rejected; mismatched expected_sha is rejected;
	// new SubmitVerify clears verified_sha so merge is rejected again until re-verified.
	taskResp, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath:  repoDir,
		Title:          "Verified SHA merge gate",
		Goal:           "Require verified_sha before merge",
		LeadAgent:      protocol.AgentAntigravity,
		AllowLeadMerge: true,
		WorktreeMode:   protocol.WorktreeOn,
	})
	taskID := taskResp.Task.ID
	fixer, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "fix", Worktree: protocol.WorktreeOn,
	})
	verifier, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "verify", Worktree: protocol.WorktreeOff,
	})

	sub1, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fixer.Worker.ID, Summary: "first submission",
	})
	if err != nil {
		t.Fatalf("SubmitVerify 1: %v", err)
	}

	if _, err := coord.MergeWorker(ctx, taskID, protocol.MergeRequest{
		WorkerID: fixer.Worker.ID, Actor: protocol.MemberLead,
	}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict merging unverified branch, got %v", err)
	}

	// Pass verification -> verified_sha set.
	if _, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: verifier.Worker.ID, TargetID: fixer.Worker.ID, RefSHA: sub1.RefSHA,
		Result: protocol.VerifyPass, Summary: "ok",
	}); err != nil {
		t.Fatalf("ReportVerify pass: %v", err)
	}
	gw, _ := coord.Store().GetWorker(ctx, fixer.Worker.ID)
	if gw.VerifiedSHA != sub1.RefSHA {
		t.Fatalf("expected verified_sha=%q, got %q", sub1.RefSHA, gw.VerifiedSHA)
	}

	// An invalid explicit reviewer must fail before a new anchor replaces the verified SHA.
	beforeSeq, err := coord.Store().LatestBoardSeq(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{WorkerID: fixer.Worker.ID, Verifiers: []string{"verifier", "oai"}, Summary: "invalid destination"})
	if !protocol.IsCode(err, protocol.ErrInvalidArgument) || !strings.Contains(err.Error(), "oai") {
		t.Fatalf("unknown verifier: %v", err)
	}
	after, err := coord.Store().GetWorker(ctx, fixer.Worker.ID)
	if err != nil || after.VerifiedSHA != sub1.RefSHA || after.HeadSHA != sub1.RefSHA {
		t.Fatalf("invalid submission changed git state: %+v (%v)", after, err)
	}
	if err := wt.VerifyAnchor(ctx, repoDir, worktreeHandleFromWorker(after, repoDir), sub1.RefSHA); err != nil {
		t.Fatal(err)
	}
	if seq, err := coord.Store().LatestBoardSeq(ctx, taskID); err != nil || seq != beforeSeq {
		t.Fatalf("invalid submission advanced board: %d (%v)", seq, err)
	}

	// Mismatched expected_sha -> ErrSHADrift.
	if _, err := coord.MergeWorker(ctx, taskID, protocol.MergeRequest{
		WorkerID: fixer.Worker.ID, Actor: protocol.MemberLead, ExpectedSHA: "different_sha",
	}); !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("expected ErrSHADrift when expected_sha != verified_sha, got %v", err)
	}

	// Re-submit clears verified_sha -> MergeWorker rejected again!
	sub2, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fixer.Worker.ID, Summary: "second submission",
	})
	if err != nil || sub2.Worker.VerifiedSHA != "" {
		t.Fatalf("expected SubmitVerify to clear verified_sha, got %+v (%v)", sub2.Worker, err)
	}
	gw, _ = coord.Store().GetWorker(ctx, fixer.Worker.ID)
	if gw.VerifiedSHA != "" {
		t.Fatalf("expected persisted verified_sha cleared after SubmitVerify, got %q", gw.VerifiedSHA)
	}
	if _, err := coord.MergeWorker(ctx, taskID, protocol.MergeRequest{
		WorkerID: fixer.Worker.ID, Actor: protocol.MemberLead,
	}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict after new SubmitVerify cleared verified_sha, got %v", err)
	}

	// 2) Task WITHOUT verifier: merge succeeds and explicitly notes lack of independent verifier.
	taskNoVer, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath:  repoDir,
		Title:          "No verifier merge",
		Goal:           "Merge without verifier notes warning",
		LeadAgent:      protocol.AgentAntigravity,
		AllowLeadMerge: true,
		WorktreeMode:   protocol.WorktreeOn,
	})
	soloFixer, _ := coord.SpawnWorker(ctx, taskNoVer.Task.ID, protocol.SpawnWorkerRequest{
		Name: "solo", Role: protocol.RoleFixer, ProfileID: "self", Brief: "solo fix", Worktree: protocol.WorktreeOn,
	})
	_, _ = coord.SubmitVerify(ctx, taskNoVer.Task.ID, protocol.SubmitVerifyRequest{
		WorkerID: soloFixer.Worker.ID, Summary: "solo ready",
	})
	soloMerge, err := coord.MergeWorker(ctx, taskNoVer.Task.ID, protocol.MergeRequest{
		WorkerID: soloFixer.Worker.ID, Actor: protocol.MemberLead,
	})
	if err != nil || !soloMerge.Merged || !strings.Contains(soloMerge.Message, "(merged without independent verifier)") {
		t.Fatalf("expected merge without verifier to succeed with note, got %+v (%v)", soloMerge, err)
	}
}

func TestVerifierRoleCheckPairingRoleGroupMentionsAndLeadWakeup(t *testing.T) {
	ctx := context.Background()
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, nil, wt, -1)

	taskResp, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Routing and roles", Goal: "P2-1, P2-2, P2-4 checks",
		LeadAgent: protocol.AgentAntigravity, WorktreeMode: protocol.WorktreeOff,
	})
	taskID := taskResp.Task.ID

	v1, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier-1", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "v1",
	})
	v2, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier-2", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "v2",
	})
	vStopped, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier-3", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "v3",
	})
	_, _ = coord.StopWorker(ctx, taskID, vStopped.Worker.ID, protocol.StopWorkerRequest{Reason: "paused"})

	fixerA, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-a", Role: protocol.RoleFixer, ProfileID: "self", Brief: "a", Verifier: v2.Worker.Name,
	})
	if err != nil || fixerA.Worker.AssignedVerifier != "verifier-2" {
		t.Fatalf("expected fixer-a assigned_verifier=verifier-2, got %+v (%v)", fixerA.Worker, err)
	}
	fixerB, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-b", Role: protocol.RoleFixer, ProfileID: "self", Brief: "b",
	})

	// 1) Paired verifier routing: fixer-a routes ONLY to verifier-2.
	subA, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fixerA.Worker.ID, Summary: "a ready",
	})
	if err != nil || len(subA.Post.Recipients) != 1 || subA.Post.Recipients[0] != "verifier-2" {
		t.Fatalf("expected fixer-a routed only to paired verifier-2, got %+v (%v)", subA.Post.Recipients, err)
	}

	// 2) Unpaired worker with multiple active verifiers routes deterministically to 1 verifier (not all).
	subB, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fixerB.Worker.ID, Summary: "b ready",
	})
	if err != nil || len(subB.Post.Recipients) != 1 || (subB.Post.Recipients[0] != v1.Worker.Name && subB.Post.Recipients[0] != v2.Worker.Name) {
		t.Fatalf("expected fixer-b routed to 1 active verifier, got %+v (%v)", subB.Post.Recipients, err)
	}

	// 3) Non-verifier worker calling ReportVerify is rejected with ErrForbidden.
	if _, err := coord.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
		VerifierID: fixerB.Worker.ID, TargetID: fixerA.Worker.ID, RefSHA: subA.RefSHA,
		Result: protocol.VerifyPass, Summary: "fixer trying to approve",
	}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("expected ErrForbidden when non-verifier worker calls ReportVerify, got %v", err)
	}

	// 4) @verifiers group mention expands to active (non-stopped) verifiers only.
	groupPost, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"verifiers"}, Body: "Check test matrix @verifiers",
	})
	if err != nil {
		t.Fatalf("PostMessage @verifiers: %v", err)
	}
	if len(groupPost.Post.Recipients) != 2 || groupPost.Post.Recipients[0] != "verifier-1" || groupPost.Post.Recipients[1] != "verifier-2" {
		t.Fatalf("expected @verifiers expanded to [verifier-1 verifier-2], got %+v", groupPost.Post.Recipients)
	}

	// 5) Ordinary worker post directly mentioning @lead immediately wakes Wait(0) with EventBoardMessage.
	leadMsg, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: fixerA.Worker.ID, Kind: protocol.PostProgress, Recipients: []string{"lead"}, Body: "Heads up @lead, schema ready",
	})
	if err != nil {
		t.Fatalf("PostMessage @lead: %v", err)
	}
	ev, err := coord.Wait(ctx, taskID, 0, time.Second)
	if err != nil || ev.Type != protocol.EventBoardMessage || ev.Post == nil || ev.Post.Seq != leadMsg.Post.Seq || ev.WorkerName != "fixer-a" {
		t.Fatalf("expected EventBoardMessage from fixer-a, got %+v (%v)", ev, err)
	}
}

func TestWaitingClarificationNotRevivedByUnrelatedPost(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "state.db")
	repoDir := filepath.Join(tmp, "repo")
	globalProfiles := filepath.Join(tmp, "config", "profiles.yaml")
	lookPath := fakeLookPath(map[string]string{"agy": "/opt/homebrew/bin/agy"})

	// 1) First instance: worker asks 2 clarifications -> enters waiting_clarification.
	st1, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open 1: %v", err)
	}
	coord1, err := New(Config{
		Store:              st1,
		GlobalProfilesPath: globalProfiles,
		LookPath:           lookPath,
		MonitorInterval:    -1,
	})
	if err != nil {
		t.Fatalf("New 1: %v", err)
	}
	taskResp, _ := coord1.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Clarification guard", Goal: "Do not bypass waiting_clarification", LeadAgent: protocol.AgentAntigravity,
	})
	taskID := taskResp.Task.ID
	w, _ := coord1.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "work",
	})
	q1, _ := coord1.AskLead(ctx, taskID, protocol.AskLeadRequest{WorkerID: w.Worker.ID, Question: "Question 1?"})
	q2, _ := coord1.AskLead(ctx, taskID, protocol.AskLeadRequest{WorkerID: w.Worker.ID, Question: "Question 2?"})
	_ = coord1.Close()
	_ = st1.Close()

	// 2) Reopen with a live runtime: fixer has NO runner and remains in waiting_clarification.
	var turns atomic.Int32
	rt2 := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
		return &scriptedSession{
			id:     "sess-reopen",
			driver: cfg.Profile.Agent,
			onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
				turns.Add(1)
				return TurnResult{StopReason: "end_turn"}, nil
			},
		}, nil
	})
	st2, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open 2: %v", err)
	}
	defer st2.Close()
	coord2, err := New(Config{
		Store:              st2,
		Runtime:            rt2,
		GlobalProfilesPath: globalProfiles,
		LookPath:           lookPath,
		MonitorInterval:    -1,
	})
	if err != nil {
		t.Fatalf("New 2: %v", err)
	}
	defer coord2.Close()

	// Unrelated @all AND direct @fixer progress post MUST NOT revive fixer while clarifications are pending!
	_, _ = coord2.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{protocol.MemberAll}, Body: "unrelated broadcast",
	})
	_, _ = coord2.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"fixer"}, Body: "unrelated ping to @fixer",
	})
	// Answering only Q1 still leaves Q2 unanswered -> MUST NOT revive yet!
	if _, err := coord2.ReplyClarification(ctx, taskID, protocol.ReplyRequest{ReplyToSeq: q1.Post.Seq, Body: "Answer 1"}); err != nil {
		t.Fatalf("ReplyClarification q1: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if turns.Load() != 0 {
		t.Fatalf("waiting_clarification worker must not revive before all clarifications are answered, got turns=%d", turns.Load())
	}
	gw, _ := st2.GetWorker(ctx, w.Worker.ID)
	if gw.Status != protocol.WorkerWaitingClarification {
		t.Fatalf("expected worker still waiting_clarification, got %q", gw.Status)
	}

	// Answering the last clarification Q2 transitions to idle and revives fixer!
	if _, err := coord2.ReplyClarification(ctx, taskID, protocol.ReplyRequest{ReplyToSeq: q2.Post.Seq, Body: "Answer 2"}); err != nil {
		t.Fatalf("ReplyClarification q2: %v", err)
	}
	waitUntil(t, 2*time.Second, "fixer revived after last clarification answered", func() bool {
		return turns.Load() >= 1
	})
}

func TestRoleGroupExcludesFailedAndQuotaAndRespectsLiteralMemberName(t *testing.T) {
	ctx := context.Background()
	var quotaTurns atomic.Int32
	var failQuota atomic.Bool
	failQuota.Store(true)

	rt := newScriptedRuntime(func(ctx context.Context, cfg SessionConfig) (WorkerSession, error) {
		return &scriptedSession{
			id:     "sess-" + cfg.WorkerName,
			driver: cfg.Profile.Agent,
			onPrompt: func(ctx context.Context, text string, s *scriptedSession) (TurnResult, error) {
				switch cfg.WorkerName {
				case "fixer-quota":
					quotaTurns.Add(1)
					if failQuota.CompareAndSwap(true, false) {
						return TurnResult{}, protocol.NewError(protocol.ErrQuotaExhausted, "quota hit")
					}
				case "v-quota":
					return TurnResult{}, protocol.NewError(protocol.ErrQuotaExhausted, "quota hit")
				case "fixer-failed", "v-failed":
					return TurnResult{}, errors.New("crashed")
				}
				return TurnResult{StopReason: "end_turn"}, nil
			},
		}, nil
	})
	wt := newStubWorktree()
	coord, repoDir, _ := newTestCoordinator(t, rt, wt, -1)

	taskResp, _ := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "Group routing filter", Goal: "Filter failed/quota & honor literal names", LeadAgent: protocol.AgentAntigravity,
	})
	taskID := taskResp.Task.ID

	fActive, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-active", Role: protocol.RoleFixer, ProfileID: "self", Brief: "active",
	})
	fQuota, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-quota", Role: protocol.RoleFixer, ProfileID: "self", Brief: "quota",
	})
	fFailed, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer-failed", Role: protocol.RoleFixer, ProfileID: "self", Brief: "failed",
	})
	vGood, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "v-good", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "good verifier",
	})
	vFailed, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "v-failed", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "failed verifier",
	})
	vQuota, _ := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "v-quota", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "quota verifier",
	})

	waitUntil(t, 2*time.Second, "all workers settle into initial statuses", func() bool {
		check := func(id string, want protocol.WorkerStatus) bool {
			gw, err := coord.Store().GetWorker(ctx, id)
			return err == nil && gw.Status == want
		}
		return check(fActive.Worker.ID, protocol.WorkerIdle) &&
			check(fQuota.Worker.ID, protocol.WorkerQuotaExhausted) &&
			check(fFailed.Worker.ID, protocol.WorkerFailed) &&
			check(vGood.Worker.ID, protocol.WorkerIdle) &&
			check(vFailed.Worker.ID, protocol.WorkerFailed) &&
			check(vQuota.Worker.ID, protocol.WorkerQuotaExhausted)
	})

	// 1) @fixers authored by fixer-active excludes author itself, fixer-failed, AND fixer-quota (must NOT revive fixer-quota!).
	postFixers, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: fActive.Worker.Name, Kind: protocol.PostProgress, Recipients: []string{"fixers"}, Body: "ping @fixers",
	})
	if err != nil {
		t.Fatalf("PostMessage @fixers: %v", err)
	}
	if len(postFixers.Post.Recipients) != 0 {
		t.Fatalf("expected @fixers by sole active fixer to exclude self/failed/quota, got %+v", postFixers.Post.Recipients)
	}
	time.Sleep(80 * time.Millisecond)
	if quotaTurns.Load() != 1 {
		t.Fatalf("@fixers must not revive quota_exhausted worker, got turns=%d", quotaTurns.Load())
	}

	// 2) SubmitVerify routes ONLY to v-good, skipping v-failed and v-quota!
	sub, err := coord.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{
		WorkerID: fActive.Worker.ID, Summary: "ready",
	})
	if err != nil || len(sub.Post.Recipients) != 1 || sub.Post.Recipients[0] != vGood.Worker.Name {
		t.Fatalf("expected SubmitVerify routed only to v-good (excluding failed/quota verifiers), got %+v (%v)", sub.Post.Recipients, err)
	}

	// 3) Reserved plural role-group aliases ("verifiers", "fixers", "generals") are rejected,
	// while singular "verifier" remains allowed and does not shadow @verifiers.
	for _, reserved := range []string{"verifiers", "fixers", "generals", "lead", "all", "user", "monitor"} {
		if _, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
			Name: reserved, Role: protocol.RoleGeneral, ProfileID: "self", Brief: "reserved",
		}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument for reserved name %q, got %v", reserved, err)
		}
	}
	if _, err := coord.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "self", Brief: "singular name allowed",
	}); err != nil {
		t.Fatalf("expected singular 'verifier' to be allowed, got %v", err)
	}
	literalPost, err := coord.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: protocol.MemberLead, Kind: protocol.PostProgress, Recipients: []string{"verifier"}, Body: "hello @verifier",
	})
	if err != nil {
		t.Fatalf("PostMessage @verifier: %v", err)
	}
	if len(literalPost.Post.Recipients) != 1 || literalPost.Post.Recipients[0] != "verifier" {
		t.Fatalf("expected @verifier routed strictly to singular 'verifier', got %+v", literalPost.Post.Recipients)
	}
}

func TestRehydrateHonorsLeadAckCursorLastProcessedSeq(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "state.db")
	repoDir := filepath.Join(tmp, "repo")
	globalProfiles := filepath.Join(tmp, "config", "profiles.yaml")
	lookPath := fakeLookPath(map[string]string{"agy": "/opt/homebrew/bin/agy"})

	st1, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open 1: %v", err)
	}
	coord1, err := New(Config{
		Store:              st1,
		GlobalProfilesPath: globalProfiles,
		LookPath:           lookPath,
		MonitorInterval:    -1,
	})
	if err != nil {
		t.Fatalf("New 1: %v", err)
	}
	taskResp, _ := coord1.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, Title: "AckCursor restart", Goal: "Respect LastProcessedSeq on rehydrate", LeadAgent: protocol.AgentAntigravity,
	})
	taskID := taskResp.Task.ID
	w, _ := coord1.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Brief: "work",
	})
	pAcked, _ := coord1.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: w.Worker.Name, Kind: protocol.PostProgress, Recipients: []string{"lead"}, Body: "acked via cursor @lead",
	})
	// Lead acks via MarkProcessed(LastProcessedSeq) WITHOUT calling Wait(0), so task.LeadWaitSeq remains 0.
	if _, err := st1.MarkProcessed(ctx, taskID, protocol.MemberLead, pAcked.Post.Seq); err != nil {
		t.Fatalf("MarkProcessed: %v", err)
	}
	pUnacked, _ := coord1.PostMessage(ctx, taskID, protocol.PostMessageRequest{
		AuthorID: w.Worker.Name, Kind: protocol.PostProgress, Recipients: []string{"lead"}, Body: "unacked after cursor @lead",
	})
	_ = coord1.Close()
	_ = st1.Close()

	// Reopen: rehydrate must NOT replay pAcked (even for explicit Wait(since_seq=1)), only pUnacked!
	st2, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open 2: %v", err)
	}
	defer st2.Close()
	coord2, err := New(Config{
		Store:              st2,
		GlobalProfilesPath: globalProfiles,
		LookPath:           lookPath,
		MonitorInterval:    -1,
	})
	if err != nil {
		t.Fatalf("New 2: %v", err)
	}
	defer coord2.Close()

	evExplicit, err := coord2.Wait(ctx, taskID, 1, time.Second)
	if err != nil || evExplicit.Type != protocol.EventBoardMessage || evExplicit.Post == nil || evExplicit.Post.Seq != pUnacked.Post.Seq {
		t.Fatalf("Wait(since_seq=1) must skip acked post #%d and return unacked #%d, got %+v (%v)", pAcked.Post.Seq, pUnacked.Post.Seq, evExplicit, err)
	}
	evZero, err := coord2.Wait(ctx, taskID, 0, 80*time.Millisecond)
	if err != nil || evZero.Type != protocol.EventHeartbeat {
		t.Fatalf("Wait(0) after consuming unacked post must return heartbeat, got %+v (%v)", evZero, err)
	}
}

func TestCreateTaskInheritsPolicyDefaultsAndExplicitOverrides(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	globalPolicy := filepath.Join(tmp, "global-policy.yaml")
	if err := os.WriteFile(globalPolicy, []byte("default_approval_mode: lead_delegated\ndefault_allow_lead_merge: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	coord, err := New(Config{
		Store:            st,
		GlobalPolicyPath: globalPolicy,
		MonitorInterval:  -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer coord.Close()

	repoA := filepath.Join(tmp, "repo-a")
	if err := os.MkdirAll(filepath.Join(repoA, ".swarx"), 0o755); err != nil {
		t.Fatal(err)
	}
	// repo-a inherits global lead_delegated + allow_lead_merge=true when omitted.
	tA, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoA, Title: "Repo A", Goal: "Test global defaults", LeadAgent: protocol.AgentCodex,
	})
	if err != nil {
		t.Fatalf("CreateTask repoA: %v", err)
	}
	if tA.Task.LeadApprovalMode != protocol.ApprovalLeadDelegated || !tA.Task.AllowLeadMerge {
		t.Fatalf("expected global defaults (lead_delegated, true), got %+v", tA.Task)
	}

	// Explicit AllowLeadMergeOverride=false overrides global true on creation.
	denyMerge := false
	tAOverride, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoA, Title: "Repo A Override", Goal: "Explicit false", LeadAgent: protocol.AgentCodex,
		LeadApprovalMode: protocol.ApprovalManual, AllowLeadMergeOverride: &denyMerge,
	})
	if err != nil {
		t.Fatalf("CreateTask override: %v", err)
	}
	if tAOverride.Task.LeadApprovalMode != protocol.ApprovalManual || tAOverride.Task.AllowLeadMerge {
		t.Fatalf("expected explicit override (manual, false), got %+v", tAOverride.Task)
	}

	// repo-b overrides global in .swarx/policy.yaml.
	repoB := filepath.Join(tmp, "repo-b")
	if err := os.MkdirAll(filepath.Join(repoB, ".swarx"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoB, ".swarx", "policy.yaml"), []byte("default_approval_mode: manual\ndefault_allow_lead_merge: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	defsB, err := coord.GetPolicyDefaults(ctx, repoB)
	if err != nil {
		t.Fatalf("GetPolicyDefaults repoB: %v", err)
	}
	if defsB.ApprovalMode != protocol.ApprovalManual || defsB.ApprovalModeSource != "repo" ||
		defsB.AllowLeadMerge || defsB.AllowLeadMergeSource != "repo" {
		t.Fatalf("unexpected GetPolicyDefaults repoB: %+v", defsB)
	}
	tB, err := coord.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoB, Title: "Repo B", Goal: "Test repo override", LeadAgent: protocol.AgentCodex,
	})
	if err != nil {
		t.Fatalf("CreateTask repoB: %v", err)
	}
	if tB.Task.LeadApprovalMode != protocol.ApprovalManual || tB.Task.AllowLeadMerge {
		t.Fatalf("expected repo override (manual, false), got %+v", tB.Task)
	}
}
