package swarm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/a1yamino/swarx/internal/profile"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/store"
)

const (
	defaultMonitorInterval  = 60 * time.Second
	defaultWaitTimeout      = 30 * time.Second
	maxTaskRecentActivities = 100
)

var mentionRe = regexp.MustCompile(`@([a-zA-Z0-9][a-zA-Z0-9._-]*)`)

// Coordinator orchestrates tasks, workers, append-only message boards,
// permission approvals, rework escalation, @monitor stall checks, authorized
// merges, swarm_wait, and SSE broadcasts.
type Coordinator struct {
	cfg        Config
	store      *store.Store
	runtime    Runtime
	worktree   WorktreeManager
	events     *EventBus
	waitWindow time.Duration

	baseCtx    context.Context
	baseCancel context.CancelFunc

	mu               sync.Mutex
	closed           bool
	runners          map[string]*workerRunner                         // workerID -> active runner
	reviving         map[string]bool                                  // workerID -> async revival in progress
	workerTokens     map[string]string                                // workerID -> bearer secret
	pendingPerms     map[string]chan protocol.PermissionRequest       // permID -> blocked worker chan
	waitingMerges    map[string]map[string]protocol.MergeConflictInfo // taskID -> workerID -> conflict
	verifiedSHAs     map[string]string                                // workerID -> last verify_pass SHA
	taskActivityAt   map[string]time.Time                             // taskID -> last activity timestamp
	monitorPinged    map[string]bool                                  // taskID -> ping already emitted in current idle window
	activityMu       sync.RWMutex
	recentActivities map[string][]protocol.WorkerActivityEvent // taskID -> bounded recent activity buffer
	monitorStop      chan struct{}
	wg               sync.WaitGroup
}

// New creates a Coordinator backed by cfg.Store.
func New(cfg Config) (*Coordinator, error) {
	if cfg.Store == nil {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "swarm Coordinator requires a non-nil store.Store")
	}
	wt := cfg.Worktree
	if wt == nil {
		wt = sharedOnlyWorktreeManager{}
	}
	waitTimeout := cfg.DefaultWaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = defaultWaitTimeout
	}
	monitorInterval := cfg.MonitorInterval
	if monitorInterval == 0 {
		monitorInterval = defaultMonitorInterval
	}
	cfg.MonitorInterval = monitorInterval

	baseCtx, baseCancel := context.WithCancel(context.Background())

	c := &Coordinator{
		cfg:              cfg,
		store:            cfg.Store,
		runtime:          cfg.Runtime,
		worktree:         wt,
		events:           NewEventBus(),
		waitWindow:       waitTimeout,
		baseCtx:          baseCtx,
		baseCancel:       baseCancel,
		runners:          make(map[string]*workerRunner),
		reviving:         make(map[string]bool),
		workerTokens:     make(map[string]string),
		pendingPerms:     make(map[string]chan protocol.PermissionRequest),
		waitingMerges:    make(map[string]map[string]protocol.MergeConflictInfo),
		verifiedSHAs:     make(map[string]string),
		taskActivityAt:   make(map[string]time.Time),
		monitorPinged:    make(map[string]bool),
		recentActivities: make(map[string][]protocol.WorkerActivityEvent),
		monitorStop:      make(chan struct{}),
	}

	c.rehydrate(context.Background())

	if cfg.MonitorInterval > 0 {
		poll := cfg.MonitorPollInterval
		if poll <= 0 {
			poll = cfg.MonitorInterval / 4
			if poll < 10*time.Millisecond {
				poll = 10 * time.Millisecond
			}
			if poll > 5*time.Second {
				poll = 5 * time.Second
			}
		}
		c.wg.Add(1)
		go c.monitorLoop(poll)
	}

	return c, nil
}

// Events exposes the coordinator's EventBus for SSE subscriptions.
func (c *Coordinator) Events() *EventBus { return c.events }

// Store exposes the underlying SQLite store.
func (c *Coordinator) Store() *store.Store { return c.store }

// Close stops background monitoring, cancels and closes all active worker
// sessions, unblocks waiters, and waits for all goroutines to exit cleanly.
func (c *Coordinator) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.monitorStop)
	c.baseCancel()

	runners := make([]*workerRunner, 0, len(c.runners))
	for _, r := range c.runners {
		runners = append(runners, r)
	}
	c.runners = make(map[string]*workerRunner)
	c.mu.Unlock()

	for _, r := range runners {
		r.stop()
	}
	c.events.Close()
	c.wg.Wait()
	return nil
}

// rehydrate restores in-memory state from SQLite on daemon startup, normalizes
// orphaned worker statuses to stopped so they can be revived on demand, and
// replays unconsumed actionable WaitEvents.
func (c *Coordinator) rehydrate(ctx context.Context) {
	tasks, err := c.store.ListTasks(ctx, store.TaskFilter{})
	if err != nil {
		return
	}

	for _, task := range tasks {
		if task.Status.Terminal() {
			continue
		}

		// 1) Restore persisted waiting_merges into memory.
		merges, err := c.store.ListWaitingMerges(ctx, task.ID)
		waitingMergeWorkers := make(map[string]bool)
		if err == nil && len(merges) > 0 {
			m := make(map[string]protocol.MergeConflictInfo, len(merges))
			for _, info := range merges {
				m[info.WorkerID] = info
				waitingMergeWorkers[info.WorkerID] = true
			}
			c.mu.Lock()
			c.waitingMerges[task.ID] = m
			c.mu.Unlock()
		}

		// 2) Restore verified SHAs and normalize non-durable worker states.
		workers, _ := c.store.ListWorkers(ctx, task.ID)
		workersByID := make(map[string]protocol.Worker, len(workers))
		workersByName := make(map[string]protocol.Worker, len(workers))
		hasVerifier := false
		for _, w := range workers {
			workersByID[w.ID] = w
			workersByName[w.Name] = w
			if w.Role == protocol.RoleVerifier {
				hasVerifier = true
			}
			if strings.TrimSpace(w.VerifiedSHA) != "" {
				c.mu.Lock()
				c.verifiedSHAs[w.ID] = strings.TrimSpace(w.VerifiedSHA)
				c.mu.Unlock()
			}
			switch w.Status {
			case protocol.WorkerIdle:
				_ = c.store.UpdateWorkerStatus(ctx, w.ID, protocol.WorkerStopped, "")
			case protocol.WorkerStarting, protocol.WorkerRunning, protocol.WorkerWaitingPermission:
				_ = c.store.UpdateWorkerStatus(ctx, w.ID, protocol.WorkerStopped, "daemon restarted")
			case protocol.WorkerWaitingClarification:
				// Preserve waiting_clarification; ReplyClarification will revive on demand.
			}
		}

		// 3) Replay unconsumed actionable board posts with seq > task.LeadWaitSeq.
		pendingClars, _ := c.listPendingClarifications(ctx, task.ID)
		pendingClarSeqs := make(map[int64]bool, len(pendingClars))
		for _, pc := range pendingClars {
			pendingClarSeqs[pc.Seq] = true
		}

		leadCursor, _ := c.store.GetMemberCursor(ctx, task.ID, protocol.MemberLead)
		latestBoardSeq, _ := c.store.LatestBoardSeq(ctx, task.ID)
		replaySinceSeq := max(task.LeadWaitSeq, leadCursor.LastProcessedSeq)
		var maxReplayedSeq int64

		posts, _ := c.store.ListBoardPosts(ctx, task.ID, replaySinceSeq, 0)
		for _, p := range posts {
			postCopy := p
			var ev *protocol.WaitEvent

			switch p.Kind {
			case protocol.PostClarification:
				if !pendingClarSeqs[p.Seq] {
					continue
				}
				workerID := metaString(p.Metadata, "worker_id")
				workerName := nonEmpty(metaString(p.Metadata, "worker_name"), p.AuthorID)
				if workerID == "" {
					if w, ok := workersByName[workerName]; ok {
						workerID = w.ID
					}
				}
				ev = &protocol.WaitEvent{
					Type:       protocol.EventClarificationRequested,
					TaskID:     task.ID,
					Seq:        p.Seq,
					Timestamp:  p.CreatedAt,
					Summary:    fmt.Sprintf("worker %s asked @lead: %s", workerName, truncateOneLine(p.Body, 100)),
					WorkerID:   workerID,
					WorkerName: workerName,
					Post:       &postCopy,
				}

			case protocol.PostEscalation:
				targetID := metaString(p.Metadata, "target_worker_id")
				targetName := metaString(p.Metadata, "target_worker_name")
				if targetID == "" && targetName != "" {
					if w, ok := workersByName[targetName]; ok {
						targetID = w.ID
					}
				}
				reworkCount := metaInt(p.Metadata, "rework_count")
				reworkLimit := metaInt(p.Metadata, "rework_limit")
				if reworkLimit <= 0 {
					reworkLimit = task.ReworkLimit
				}
				ev = &protocol.WaitEvent{
					Type:       protocol.EventReworkEscalated,
					TaskID:     task.ID,
					Seq:        p.Seq,
					Timestamp:  p.CreatedAt,
					Summary:    fmt.Sprintf("worker %s hit rework limit (%d/%d); escalated to lead", nonEmpty(targetName, "worker"), reworkCount, reworkLimit),
					WorkerID:   targetID,
					WorkerName: targetName,
					Post:       &postCopy,
					Rework: &protocol.ReworkEscalationInfo{
						WorkerID:       targetID,
						WorkerName:     targetName,
						ReworkCount:    reworkCount,
						ReworkLimit:    reworkLimit,
						LastRefSHA:     p.RefSHA,
						LastFailure:    p.Body,
						VerifierName:   p.AuthorID,
						EscalationPost: p.Seq,
					},
				}

			case protocol.PostMonitorPing:
				if !hasDirectRecipient(p.Recipients, protocol.MemberLead) {
					continue
				}
				ev = &protocol.WaitEvent{
					Type:      protocol.EventMonitorPing,
					TaskID:    task.ID,
					Seq:       p.Seq,
					Timestamp: p.CreatedAt,
					Summary:   p.Body,
					Post:      &postCopy,
				}

			case protocol.PostProgress, protocol.PostReply, protocol.PostBrief:
				if p.AuthorID == protocol.MemberLead || p.AuthorID == protocol.MemberUser {
					continue
				}
				if !hasDirectRecipient(p.Recipients, protocol.MemberLead) {
					continue
				}
				workerID := ""
				if w, ok := workersByName[p.AuthorID]; ok {
					workerID = w.ID
				}
				ev = &protocol.WaitEvent{
					Type:       protocol.EventBoardMessage,
					TaskID:     task.ID,
					Seq:        p.Seq,
					Timestamp:  p.CreatedAt,
					Summary:    fmt.Sprintf("%s -> @lead: %s", p.AuthorID, truncateOneLine(p.Body, 120)),
					WorkerID:   workerID,
					WorkerName: p.AuthorID,
					Post:       &postCopy,
				}

			case protocol.PostVerifyPass:
				targetID := metaString(p.Metadata, "target_worker_id")
				targetName := metaString(p.Metadata, "target_worker_name")
				branchName := metaString(p.Metadata, "branch_name")
				if targetID == "" && targetName != "" {
					if w, ok := workersByName[targetName]; ok {
						targetID = w.ID
					}
				}
				if branchName != "" && waitingMergeWorkers[targetID] {
					continue
				}
				ev = &protocol.WaitEvent{
					Type:       protocol.EventReadyForLead,
					TaskID:     task.ID,
					Seq:        p.Seq,
					Timestamp:  p.CreatedAt,
					Summary:    fmt.Sprintf("verification passed for %s (%s); ready for lead final review", nonEmpty(targetName, "worker"), nonEmpty(p.RefSHA, "shared workspace")),
					WorkerID:   targetID,
					WorkerName: targetName,
					Post:       &postCopy,
					Ready: &protocol.ReadyForLeadInfo{
						WorkerID:   targetID,
						WorkerName: targetName,
						BranchName: branchName,
						HeadSHA:    p.RefSHA,
						Merged:     true,
						Summary:    p.Body,
					},
				}

			case protocol.PostSubmitVerify:
				if hasVerifier || !hasDirectRecipient(p.Recipients, protocol.MemberLead) {
					continue
				}
				authorID := metaString(p.Metadata, "author_worker_id")
				authorName := nonEmpty(metaString(p.Metadata, "author_worker_name"), p.AuthorID)
				branchName := metaString(p.Metadata, "branch_name")
				if authorID == "" {
					if w, ok := workersByName[authorName]; ok {
						authorID = w.ID
					}
				}
				ev = &protocol.WaitEvent{
					Type:       protocol.EventReadyForLead,
					TaskID:     task.ID,
					Seq:        p.Seq,
					Timestamp:  p.CreatedAt,
					Summary:    fmt.Sprintf("worker %s submitted changes (no dedicated verifier); ready for lead review", authorName),
					WorkerID:   authorID,
					WorkerName: authorName,
					Post:       &postCopy,
					Ready: &protocol.ReadyForLeadInfo{
						WorkerID:   authorID,
						WorkerName: authorName,
						BranchName: branchName,
						HeadSHA:    p.RefSHA,
						Merged:     branchName == "",
						Summary:    p.Body,
						Changed:    metaStringSlice(p.Metadata, "changed_files"),
					},
				}
			}

			if ev != nil {
				published := c.events.PublishWaitEvent(*ev)
				if published.Seq > maxReplayedSeq {
					maxReplayedSeq = published.Seq
				}
			}
		}

		// 4) Re-surface durable unresolved blockers (pending permissions and waiting merges)
		// even if the lead saw them before restart, using a seq strictly greater than
		// max(latestBoardSeq, lead_wait_seq, leadCursor.LastProcessedSeq, maxReplayedSeq).
		seqFloor := max(latestBoardSeq, max(task.LeadWaitSeq, max(leadCursor.LastProcessedSeq, maxReplayedSeq)))
		nextSeq := seqFloor + 1

		pendingPerms, _ := c.store.ListPermissionRequests(ctx, task.ID, protocol.DecisionPending)
		for _, perm := range pendingPerms {
			permCopy := perm
			workerName := perm.WorkerID
			if w, ok := workersByID[perm.WorkerID]; ok {
				workerName = w.Name
			}
			published := c.events.PublishWaitEvent(protocol.WaitEvent{
				Type:       protocol.EventPermissionRequested,
				TaskID:     task.ID,
				Seq:        nextSeq,
				Timestamp:  perm.CreatedAt,
				Summary:    fmt.Sprintf("worker %s requested permission for %s (%s)", workerName, perm.ToolName, perm.CommandOrPath),
				WorkerID:   perm.WorkerID,
				WorkerName: workerName,
				Permission: &permCopy,
			})
			nextSeq = published.Seq + 1
		}

		for _, wm := range merges {
			wmCopy := wm
			published := c.events.PublishWaitEvent(protocol.WaitEvent{
				Type:       protocol.EventMergeConflict,
				TaskID:     task.ID,
				Seq:        nextSeq,
				Timestamp:  time.Now().UTC(),
				Summary:    fmt.Sprintf("merge paused (%s) for worker %s branch %s", wm.Reason, wm.WorkerName, wm.BranchName),
				WorkerID:   wm.WorkerID,
				WorkerName: wm.WorkerName,
				Merge:      &wmCopy,
			})
			nextSeq = published.Seq + 1
		}

		// Ensure newly published events after restart strictly exceed persisted cursors.
		c.events.SetMinSeq(task.ID, max(task.LeadWaitSeq, leadCursor.LastProcessedSeq))
	}
}

// --- Workspaces ---

func (c *Coordinator) EnsureWorkspace(ctx context.Context, rootPath string) (protocol.Workspace, error) {
	return c.store.EnsureWorkspace(ctx, rootPath)
}

func (c *Coordinator) ListWorkspaces(ctx context.Context) ([]protocol.Workspace, error) {
	return c.store.ListWorkspaces(ctx)
}

// --- Profiles (explicit authorization, self fallback, LookPath-only) ---

func (c *Coordinator) ListProfiles(ctx context.Context, req protocol.ListProfilesRequest) (protocol.ListProfilesResponse, error) {
	opts, err := c.resolveProfileOptions(ctx, req.WorkspacePath, req.TaskID, req.LeadAgent, req.TaskAllowlist)
	if err != nil {
		return protocol.ListProfilesResponse{}, err
	}
	resolved, err := profile.Resolve(opts)
	if err != nil {
		return protocol.ListProfilesResponse{}, err
	}
	resp := protocol.ListProfilesResponse{
		Profiles: resolved.Profiles,
	}
	if req.IncludeDetect {
		resp.Candidates = resolved.Candidates
	}
	return resp, nil
}

func (c *Coordinator) SetProfile(ctx context.Context, req protocol.SetProfileRequest) (protocol.ProfileView, error) {
	targetPath, err := c.profileFilePath(req.Scope, req.WorkspacePath)
	if err != nil {
		return protocol.ProfileView{}, err
	}
	p := profile.Profile{
		ID:       req.ID,
		Agent:    req.Agent,
		Model:    req.Model,
		Thinking: req.Thinking,
		BestFor:  req.BestFor,
		Fallback: req.Fallback,
	}
	if err := profile.SetProfile(targetPath, p); err != nil {
		return protocol.ProfileView{}, err
	}

	opts, err := c.resolveProfileOptions(ctx, req.WorkspacePath, "", "", nil)
	if err != nil {
		return protocol.ProfileView{}, err
	}
	resolved, err := profile.Resolve(opts)
	if err != nil {
		return protocol.ProfileView{}, err
	}
	for _, view := range resolved.Profiles {
		if view.ID == strings.TrimSpace(req.ID) {
			return view, nil
		}
	}
	// If narrowed out by repo allow_profiles, still return the saved view.
	return protocol.ProfileView{
		ID:       strings.TrimSpace(req.ID),
		Agent:    strings.TrimSpace(req.Agent),
		Model:    strings.TrimSpace(req.Model),
		Thinking: strings.TrimSpace(req.Thinking),
		BestFor:  strings.TrimSpace(req.BestFor),
		Fallback: strings.TrimSpace(req.Fallback),
		Source:   req.Scope,
	}, nil
}

func (c *Coordinator) AllowProfiles(ctx context.Context, req protocol.AllowProfilesRequest) (protocol.ListProfilesResponse, error) {
	if strings.TrimSpace(req.WorkspacePath) == "" {
		return protocol.ListProfilesResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "workspace_path is required for allow_profiles")
	}
	repoPath := profile.RepoConfigPath(req.WorkspacePath)
	if err := profile.SetAllowProfiles(repoPath, req.AllowProfiles); err != nil {
		return protocol.ListProfilesResponse{}, err
	}
	return c.ListProfiles(ctx, protocol.ListProfilesRequest{
		WorkspacePath: req.WorkspacePath,
		IncludeDetect: true,
	})
}

func (c *Coordinator) ValidateProfiles(ctx context.Context, req protocol.ValidateProfilesRequest) (protocol.ValidateProfilesResponse, error) {
	opts, err := c.resolveProfileOptions(ctx, req.WorkspacePath, "", req.LeadAgent, req.TaskAllowlist)
	if err != nil {
		return protocol.ValidateProfilesResponse{}, err
	}
	resolved, err := profile.Resolve(opts)
	if err != nil {
		return protocol.ValidateProfilesResponse{}, err
	}
	if req.IncludeUnlisted {
		resolved.ByID = resolved.AllDefined
	}
	result := resolved.Validate()
	if req.IncludeUnlisted && strings.TrimSpace(req.WorkspacePath) != "" {
		allowlist := append([]string{}, resolved.RepoAllowlist...)
		result.RepoAllowlist = &allowlist
	}
	return result, nil
}

func (c *Coordinator) profileFilePath(scope, workspacePath string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", "global":
		if c.cfg.GlobalProfilesPath != "" {
			return c.cfg.GlobalProfilesPath, nil
		}
		return profile.DefaultGlobalPath()
	case "repo":
		if strings.TrimSpace(workspacePath) == "" {
			return "", protocol.NewError(protocol.ErrInvalidArgument, "workspace_path is required when scope is 'repo'")
		}
		return profile.RepoConfigPath(workspacePath), nil
	default:
		return "", protocol.Errorf(protocol.ErrInvalidArgument, "invalid profile scope %q (expected 'global' or 'repo')", scope)
	}
}

func (c *Coordinator) resolveProfileOptions(
	ctx context.Context,
	workspacePath string,
	taskID string,
	leadAgent string,
	taskAllowlist []string,
) (profile.ResolveOptions, error) {
	if taskID != "" {
		task, err := c.store.GetTask(ctx, taskID)
		if err != nil {
			return profile.ResolveOptions{}, err
		}
		if workspacePath == "" {
			if ws, werr := c.store.GetWorkspace(ctx, task.WorkspaceID); werr == nil {
				workspacePath = ws.RootPath
			}
		}
		if leadAgent == "" {
			leadAgent = task.LeadAgent
		}
		if len(taskAllowlist) == 0 && len(task.AllowedProfiles) > 0 {
			taskAllowlist = task.AllowedProfiles
		}
	}
	return profile.ResolveOptions{
		GlobalPath:    c.cfg.GlobalProfilesPath,
		DisableGlobal: c.cfg.DisableGlobalConfig,
		RepoRoot:      workspacePath,
		LeadAgent:     leadAgent,
		TaskAllowlist: taskAllowlist,
		LookPath:      c.cfg.LookPath,
	}, nil
}

// --- Tasks ---

func (c *Coordinator) CreateTask(ctx context.Context, req protocol.CreateTaskRequest) (protocol.CreateTaskResponse, error) {
	if strings.TrimSpace(req.WorkspacePath) == "" {
		return protocol.CreateTaskResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "workspace_path is required")
	}
	if strings.TrimSpace(req.Title) == "" {
		return protocol.CreateTaskResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "title is required")
	}

	reuseID := strings.TrimSpace(req.ReuseTaskID)
	leadAgent := strings.TrimSpace(req.LeadAgent)
	var (
		reusing  bool
		existing protocol.Task
	)
	if reuseID != "" {
		if t, err := c.store.GetTask(ctx, reuseID); err == nil {
			if leadAgent == "" {
				leadAgent = t.LeadAgent
			}
			if !t.Status.Terminal() {
				if workers, wErr := c.store.ListWorkers(ctx, reuseID); wErr == nil && len(workers) == 0 {
					reusing = true
					existing = t
				}
			}
		}
	}
	if leadAgent == "" {
		return protocol.CreateTaskResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "lead_agent is required")
	}

	ws, err := c.store.EnsureWorkspace(ctx, req.WorkspacePath)
	if err != nil {
		return protocol.CreateTaskResponse{}, err
	}

	conventions := cleanStringList(req.Conventions)
	allowedProfiles := cleanStringList(req.AllowedProfiles)

	// Validate requested task allowlist against configured + synthesized profiles
	// without ever auto-authorizing other local CLIs.
	if len(allowedProfiles) > 0 {
		resolved, err := profile.Resolve(profile.ResolveOptions{
			GlobalPath:    c.cfg.GlobalProfilesPath,
			DisableGlobal: c.cfg.DisableGlobalConfig,
			RepoRoot:      ws.RootPath,
			LeadAgent:     leadAgent,
			LookPath:      c.cfg.LookPath,
		})
		if err != nil {
			return protocol.CreateTaskResponse{}, err
		}
		for _, pid := range allowedProfiles {
			if _, err := resolved.Get(pid); err != nil {
				return protocol.CreateTaskResponse{}, err
			}
		}
	}

	if reusing {
		existing.WorkspaceID = ws.ID
		existing.Title = strings.TrimSpace(req.Title)
		existing.Goal = strings.TrimSpace(req.Goal)
		existing.Conventions = conventions
		existing.AllowedProfiles = allowedProfiles
		if strings.TrimSpace(req.LeadAgent) != "" {
			existing.LeadAgent = leadAgent
		}
		if lp := strings.TrimSpace(req.LeadProfile); lp != "" {
			existing.LeadProfile = lp
		}
		if req.LeadApprovalMode != "" {
			existing.LeadApprovalMode = req.LeadApprovalMode
		}
		existing.AllowLeadMerge = existing.AllowLeadMerge || req.AllowLeadMerge
		if req.WorktreeMode != "" {
			existing.ActiveWorktreeMode = req.WorktreeMode
		}
		if req.ReworkLimit > 0 {
			existing.ReworkLimit = req.ReworkLimit
		}
		existing.Status = protocol.TaskActive
		existing.UpdatedAt = time.Now().UTC()

		if err := c.store.UpdateTaskOnReuse(ctx, existing); err != nil {
			return protocol.CreateTaskResponse{}, err
		}
		_, _ = c.store.MarkRead(ctx, existing.ID, protocol.MemberLead, 0)
		c.touchTaskActivity(existing.ID)
		c.events.PublishStream(protocol.StreamTaskUpdated, existing.ID, existing)
		return protocol.CreateTaskResponse{Task: existing}, nil
	}

	task, err := c.store.CreateTask(ctx, protocol.Task{
		WorkspaceID:        ws.ID,
		Title:              strings.TrimSpace(req.Title),
		Goal:               strings.TrimSpace(req.Goal),
		Conventions:        conventions,
		AllowedProfiles:    allowedProfiles,
		LeadAgent:          leadAgent,
		LeadProfile:        strings.TrimSpace(req.LeadProfile),
		LeadApprovalMode:   req.LeadApprovalMode,
		AllowLeadMerge:     req.AllowLeadMerge,
		Status:             protocol.TaskActive,
		ActiveWorktreeMode: req.WorktreeMode,
		ReworkLimit:        req.ReworkLimit,
	})
	if err != nil {
		return protocol.CreateTaskResponse{}, err
	}

	_, _ = c.store.MarkRead(ctx, task.ID, protocol.MemberLead, 0)
	c.touchTaskActivity(task.ID)
	c.events.PublishStream(protocol.StreamTaskUpdated, task.ID, task)

	return protocol.CreateTaskResponse{Task: task}, nil
}

func cleanStringList(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (c *Coordinator) GetTaskSnapshot(ctx context.Context, taskID string) (protocol.TaskSnapshot, error) {
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.TaskSnapshot{}, err
	}
	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return protocol.TaskSnapshot{}, err
	}
	workers, err := c.store.ListWorkers(ctx, taskID)
	if err != nil {
		return protocol.TaskSnapshot{}, err
	}
	pendingPerms, err := c.store.ListPermissionRequests(ctx, taskID, protocol.DecisionPending)
	if err != nil {
		return protocol.TaskSnapshot{}, err
	}
	latestSeq, err := c.store.LatestBoardSeq(ctx, taskID)
	if err != nil {
		return protocol.TaskSnapshot{}, err
	}
	rawUnreadLead, err := c.store.ListUnreadPosts(ctx, taskID, protocol.MemberLead)
	if err != nil {
		return protocol.TaskSnapshot{}, err
	}
	unreadLeadCount := 0
	for _, p := range rawUnreadLead {
		if p.AuthorID != protocol.MemberLead {
			unreadLeadCount++
		}
	}

	return protocol.TaskSnapshot{
		Task:               task,
		Workspace:          ws,
		Workers:            workers,
		PendingPermissions: pendingPerms,
		RecentActivities:   c.listRecentActivities(taskID),
		LatestBoardSeq:     latestSeq,
		UnreadLeadCount:    unreadLeadCount,
	}, nil
}

// RenameTask updates a task's display title and broadcasts a task_updated event.
func (c *Coordinator) RenameTask(ctx context.Context, taskID, title string) (protocol.Task, error) {
	trimmed := strings.TrimSpace(title)
	if trimmed == "" {
		return protocol.Task{}, protocol.NewError(protocol.ErrInvalidArgument, "task title is required")
	}
	if err := c.store.UpdateTaskTitle(ctx, taskID, trimmed); err != nil {
		return protocol.Task{}, err
	}
	updated, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.Task{}, err
	}
	c.events.PublishStream(protocol.StreamTaskUpdated, taskID, updated)
	return updated, nil
}

func (c *Coordinator) recordWorkerActivity(taskID string, ev protocol.WorkerActivityEvent) {
	if taskID == "" {
		return
	}
	c.activityMu.Lock()
	list := append(c.recentActivities[taskID], ev)
	if len(list) > maxTaskRecentActivities {
		trimmed := make([]protocol.WorkerActivityEvent, maxTaskRecentActivities)
		copy(trimmed, list[len(list)-maxTaskRecentActivities:])
		list = trimmed
	}
	c.recentActivities[taskID] = list
	c.activityMu.Unlock()
}

func (c *Coordinator) listRecentActivities(taskID string) []protocol.WorkerActivityEvent {
	c.activityMu.RLock()
	list := c.recentActivities[taskID]
	if len(list) == 0 {
		c.activityMu.RUnlock()
		return nil
	}
	out := make([]protocol.WorkerActivityEvent, len(list))
	copy(out, list)
	c.activityMu.RUnlock()
	return out
}

func (c *Coordinator) ListTasks(ctx context.Context, workspaceID, workspacePath string, status protocol.TaskStatus) (protocol.ListTasksResponse, error) {
	if workspaceID == "" && strings.TrimSpace(workspacePath) != "" {
		ws, err := c.store.GetWorkspaceByPath(ctx, workspacePath)
		if err != nil {
			if protocol.IsCode(err, protocol.ErrNotFound) {
				return protocol.ListTasksResponse{Tasks: []protocol.Task{}}, nil
			}
			return protocol.ListTasksResponse{}, err
		}
		workspaceID = ws.ID
	}
	tasks, err := c.store.ListTasks(ctx, store.TaskFilter{
		WorkspaceID: workspaceID,
		Status:      status,
	})
	if err != nil {
		return protocol.ListTasksResponse{}, err
	}
	if tasks == nil {
		tasks = []protocol.Task{}
	}
	return protocol.ListTasksResponse{Tasks: tasks}, nil
}

func (c *Coordinator) CompleteTask(ctx context.Context, taskID string, req protocol.CompleteTaskRequest) (protocol.Task, error) {
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.Task{}, err
	}
	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return protocol.Task{}, err
	}

	c.stopAllTaskWorkers(ctx, taskID)

	if workers, err := c.store.ListWorkers(ctx, taskID); err == nil {
		for _, w := range workers {
			if w.BranchName != "" {
				handle := worktreeHandleFromWorker(w, ws.RootPath)
				_ = c.worktree.Cleanup(ctx, ws.RootPath, handle, !req.CleanupForced, req.CleanupForced)
			}
		}
	}

	if err := c.store.UpdateTaskStatus(ctx, taskID, protocol.TaskCompleted); err != nil {
		return protocol.Task{}, err
	}
	if strings.TrimSpace(req.Summary) != "" {
		_, _ = c.store.AppendBoardPost(ctx, protocol.BoardPost{
			TaskID:     taskID,
			AuthorID:   protocol.MemberLead,
			Kind:       protocol.PostProgress,
			Recipients: []string{protocol.MemberAll},
			Body:       "Task completed: " + strings.TrimSpace(req.Summary),
		})
	}
	c.clearTaskTracking(taskID)

	updated, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.Task{}, err
	}
	c.events.PublishStream(protocol.StreamTaskUpdated, taskID, updated)
	return updated, nil
}

func (c *Coordinator) CancelTask(ctx context.Context, taskID string, req protocol.CancelTaskRequest) (protocol.Task, error) {
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.Task{}, err
	}
	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return protocol.Task{}, err
	}

	c.stopAllTaskWorkers(ctx, taskID)

	if req.DiscardWorktrees {
		if workers, err := c.store.ListWorkers(ctx, taskID); err == nil {
			for _, w := range workers {
				if w.BranchName != "" {
					handle := worktreeHandleFromWorker(w, ws.RootPath)
					_ = c.worktree.Cleanup(ctx, ws.RootPath, handle, false, true)
				}
			}
		}
	}

	if err := c.store.UpdateTaskStatus(ctx, taskID, protocol.TaskCancelled); err != nil {
		return protocol.Task{}, err
	}
	c.clearTaskTracking(taskID)

	updated, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.Task{}, err
	}
	c.events.PublishStream(protocol.StreamTaskUpdated, taskID, updated)
	return updated, nil
}

// --- Board, Inbox, Cursor & Wait ---

func (c *Coordinator) ListBoard(ctx context.Context, taskID string, sinceSeq int64, limit int, memberID string) (protocol.ListBoardResponse, error) {
	if _, err := c.store.GetTask(ctx, taskID); err != nil {
		return protocol.ListBoardResponse{}, err
	}
	posts, err := c.store.ListBoardPosts(ctx, taskID, sinceSeq, limit)
	if err != nil {
		return protocol.ListBoardResponse{}, err
	}
	latestSeq, err := c.store.LatestBoardSeq(ctx, taskID)
	if err != nil {
		return protocol.ListBoardResponse{}, err
	}
	if memberID != "" && len(posts) > 0 {
		memberID = c.canonicalMemberID(ctx, taskID, memberID)
		_, _ = c.store.MarkRead(ctx, taskID, memberID, posts[len(posts)-1].Seq)
	}
	if posts == nil {
		posts = []protocol.BoardPost{}
	}
	return protocol.ListBoardResponse{
		TaskID:    taskID,
		Posts:     posts,
		LatestSeq: latestSeq,
	}, nil
}

func (c *Coordinator) PostMessage(ctx context.Context, taskID string, req protocol.PostMessageRequest) (protocol.PostMessageResponse, error) {
	if _, err := c.store.GetTask(ctx, taskID); err != nil {
		return protocol.PostMessageResponse{}, err
	}
	author := strings.TrimSpace(req.AuthorID)
	if author == "" {
		author = protocol.MemberLead
	} else {
		author = c.canonicalMemberID(ctx, taskID, author)
	}
	kind := req.Kind
	if kind == "" {
		kind = protocol.PostProgress
	}
	recipients := c.canonicalizeRecipients(ctx, taskID, author, mergeRecipients(req.Recipients, extractMentions(req.Body)))

	post, err := c.store.AppendBoardPost(ctx, protocol.BoardPost{
		TaskID:     taskID,
		AuthorID:   author,
		Kind:       kind,
		Recipients: recipients,
		RefSHA:     strings.TrimSpace(req.RefSHA),
		Body:       req.Body,
		Metadata:   req.Metadata,
	})
	if err != nil {
		return protocol.PostMessageResponse{}, err
	}

	c.touchTaskActivity(taskID)
	c.events.PublishStream(protocol.StreamBoardPosted, taskID, post)
	c.wakeAddressedWorkers(ctx, taskID, post)

	if author != protocol.MemberLead && author != protocol.MemberUser &&
		(kind == protocol.PostProgress || kind == protocol.PostReply || kind == protocol.PostBrief) &&
		hasDirectRecipient(post.Recipients, protocol.MemberLead) {
		workerID := ""
		if w, werr := c.store.GetWorkerByName(ctx, taskID, post.AuthorID); werr == nil {
			workerID = w.ID
		}
		c.publishWaitEvent(ctx, protocol.WaitEvent{
			Type:       protocol.EventBoardMessage,
			TaskID:     taskID,
			Seq:        post.Seq,
			Timestamp:  post.CreatedAt,
			Summary:    fmt.Sprintf("%s -> @lead: %s", post.AuthorID, truncateOneLine(post.Body, 120)),
			WorkerID:   workerID,
			WorkerName: post.AuthorID,
			Post:       &post,
		})
	}

	return protocol.PostMessageResponse{Post: post}, nil
}

func (c *Coordinator) Inbox(ctx context.Context, taskID, memberID string) (protocol.InboxResponse, error) {
	if _, err := c.store.GetTask(ctx, taskID); err != nil {
		return protocol.InboxResponse{}, err
	}
	if strings.TrimSpace(memberID) == "" {
		memberID = protocol.MemberLead
	} else {
		memberID = c.canonicalMemberID(ctx, taskID, memberID)
	}
	cursor, err := c.store.GetMemberCursor(ctx, taskID, memberID)
	if err != nil {
		return protocol.InboxResponse{}, err
	}
	rawUnread, err := c.store.ListUnreadPosts(ctx, taskID, memberID)
	if err != nil {
		return protocol.InboxResponse{}, err
	}
	var unread []protocol.BoardPost
	for _, p := range rawUnread {
		if p.AuthorID != memberID {
			unread = append(unread, p)
		}
	}
	var pendingClarifications []protocol.BoardPost
	if memberID == protocol.MemberLead || memberID == protocol.MemberUser {
		pendingClarifications, err = c.listPendingClarifications(ctx, taskID)
		if err != nil {
			return protocol.InboxResponse{}, err
		}
	}
	pendingPerms, err := c.store.ListPermissionRequests(ctx, taskID, protocol.DecisionPending)
	if err != nil {
		return protocol.InboxResponse{}, err
	}

	c.mu.Lock()
	var waitingMerge []protocol.MergeConflictInfo
	for _, info := range c.waitingMerges[taskID] {
		waitingMerge = append(waitingMerge, info)
	}
	c.mu.Unlock()

	return protocol.InboxResponse{
		TaskID:                taskID,
		MemberID:              memberID,
		Cursor:                cursor,
		UnreadPosts:           unread,
		PendingClarifications: pendingClarifications,
		PendingPermissions:    pendingPerms,
		WaitingMerge:          waitingMerge,
	}, nil
}

func (c *Coordinator) AckCursor(ctx context.Context, taskID string, req protocol.AckCursorRequest) (protocol.MemberCursor, error) {
	if _, err := c.store.GetTask(ctx, taskID); err != nil {
		return protocol.MemberCursor{}, err
	}
	memberID := strings.TrimSpace(req.MemberID)
	if memberID == "" {
		memberID = protocol.MemberLead
	} else {
		memberID = c.canonicalMemberID(ctx, taskID, memberID)
	}
	var cur protocol.MemberCursor
	var err error
	if req.LastProcessedSeq > 0 {
		cur, err = c.store.MarkProcessed(ctx, taskID, memberID, req.LastProcessedSeq)
		if err != nil {
			return protocol.MemberCursor{}, err
		}
	}
	if req.LastReadSeq > cur.LastReadSeq {
		cur, err = c.store.MarkRead(ctx, taskID, memberID, req.LastReadSeq)
		if err != nil {
			return protocol.MemberCursor{}, err
		}
	}
	if cur.TaskID == "" {
		cur, err = c.store.GetMemberCursor(ctx, taskID, memberID)
	}
	return cur, err
}

// Wait blocks until the first actionable WaitEvent with Seq > effectiveSince arrives
// for taskID, or returns EventHeartbeat after timeout. When sinceSeq <= 0, the
// persisted server-side lead_wait_seq cursor is used so repeated Wait(0) calls
// never re-deliver already consumed events without touching member_cursors.last_read_seq.
func (c *Coordinator) Wait(ctx context.Context, taskID string, sinceSeq int64, timeout time.Duration) (protocol.WaitEvent, error) {
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.WaitEvent{}, err
	}
	if timeout <= 0 {
		timeout = c.waitWindow
	}
	effectiveSince := sinceSeq
	if effectiveSince <= 0 {
		effectiveSince = task.LeadWaitSeq
		if leadCursor, cerr := c.store.GetMemberCursor(ctx, taskID, protocol.MemberLead); cerr == nil && leadCursor.LastProcessedSeq > effectiveSince {
			effectiveSince = leadCursor.LastProcessedSeq
		}
	}
	ev, err := c.events.Wait(ctx, taskID, effectiveSince, timeout)
	if err == nil && ev.Type.NeedsLead() && ev.Seq > 0 {
		_ = c.store.UpdateTaskLeadWaitSeq(context.Background(), taskID, ev.Seq)
	}
	return ev, err
}

// --- Merge & Diff ---

func (c *Coordinator) SetLeadMergeAuthorization(ctx context.Context, taskID string, allow bool) (protocol.Task, error) {
	if err := c.store.UpdateTaskAllowLeadMerge(ctx, taskID, allow); err != nil {
		return protocol.Task{}, err
	}
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.Task{}, err
	}
	c.events.PublishStream(protocol.StreamTaskUpdated, taskID, task)
	return task, nil
}

func (c *Coordinator) MergeWorker(ctx context.Context, taskID string, req protocol.MergeRequest) (protocol.MergeResponse, error) {
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.MergeResponse{}, err
	}
	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return protocol.MergeResponse{}, err
	}

	actor := strings.ToLower(strings.TrimSpace(req.Actor))
	if actor == "" {
		actor = protocol.MemberLead
	}
	// Only an explicit user action may toggle task.AllowLeadMerge.
	if req.AllowLeadFlag != nil {
		if actor != protocol.MemberUser {
			return protocol.MergeResponse{}, protocol.NewError(protocol.ErrMergeNotAuthorized, "only the user may modify allow_lead_merge authorization")
		}
		if err := c.store.UpdateTaskAllowLeadMerge(ctx, taskID, *req.AllowLeadFlag); err != nil {
			return protocol.MergeResponse{}, err
		}
		task.AllowLeadMerge = *req.AllowLeadFlag
	}

	worker, err := c.resolveTargetWorker(ctx, taskID, req.WorkerID, req.WorkerName)
	if err != nil {
		return protocol.MergeResponse{}, err
	}

	handle := worktreeHandleFromWorker(worker, ws.RootPath)
	verifiedSHA := strings.TrimSpace(worker.VerifiedSHA)
	if verifiedSHA == "" {
		c.mu.Lock()
		verifiedSHA = strings.TrimSpace(c.verifiedSHAs[worker.ID])
		c.mu.Unlock()
	}

	hasVerifier := false
	if workers, lerr := c.store.ListWorkers(ctx, taskID); lerr == nil {
		for _, w := range workers {
			if w.Role == protocol.RoleVerifier {
				hasVerifier = true
				break
			}
		}
	}

	expectedSHA := strings.TrimSpace(req.ExpectedSHA)
	if !handle.Shared && hasVerifier && actor != protocol.MemberUser {
		if verifiedSHA == "" {
			return protocol.MergeResponse{}, protocol.Errorf(protocol.ErrConflict, "worker %q changes have not passed independent verification", worker.Name)
		}
		if expectedSHA != "" && expectedSHA != verifiedSHA {
			return protocol.MergeResponse{}, protocol.Errorf(protocol.ErrSHADrift, "expected_sha %q does not match verified SHA %q", expectedSHA, verifiedSHA)
		}
		expectedSHA = verifiedSHA
	} else {
		if expectedSHA == "" {
			expectedSHA = verifiedSHA
		}
		if expectedSHA == "" {
			expectedSHA = worker.HeadSHA
		}
	}

	// Verify SHA anchor before attempting merge.
	if expectedSHA != "" && !handle.Shared {
		if verr := c.worktree.VerifyAnchor(ctx, ws.RootPath, handle, expectedSHA); verr != nil {
			conflict := &protocol.MergeConflictInfo{
				WorkerID:   worker.ID,
				WorkerName: worker.Name,
				BranchName: worker.BranchName,
				BaseSHA:    worker.BaseSHA,
				HeadSHA:    worker.HeadSHA,
				Reason:     "sha_drift",
				Message:    verr.Error(),
			}
			c.recordMergePause(ctx, taskID, worker, conflict)
			return protocol.MergeResponse{
				Merged:        false,
				TaskStatus:    protocol.TaskWaitingMerge,
				BranchName:    worker.BranchName,
				WaitingReason: conflict.Reason,
				Message:       conflict.Message,
			}, nil
		}
	}

	res, err := c.worktree.Merge(ctx, ws.RootPath, WorktreeMergeOptions{
		Handle:         handle,
		ExpectedSHA:    expectedSHA,
		AllowLeadMerge: task.AllowLeadMerge,
		Actor:          actor,
		CleanupAfter:   req.CleanupAfter,
		CommitMessage:  fmt.Sprintf("swarm: merge %s (%s)", worker.Name, worker.BranchName),
	})
	if err != nil {
		return protocol.MergeResponse{}, err
	}

	c.touchTaskActivity(taskID)

	if !res.Merged {
		conflict := res.Conflict
		if conflict == nil {
			conflict = &protocol.MergeConflictInfo{
				WorkerID:        worker.ID,
				WorkerName:      worker.Name,
				BranchName:      worker.BranchName,
				BaseSHA:         worker.BaseSHA,
				HeadSHA:         worker.HeadSHA,
				Reason:          "merge_conflict",
				ConflictedFiles: res.ConflictedFiles,
				Message:         res.Message,
			}
		}
		if conflict.WorkerID == "" {
			conflict.WorkerID = worker.ID
		}
		if conflict.WorkerName == "" {
			conflict.WorkerName = worker.Name
		}
		c.recordMergePause(ctx, taskID, worker, conflict)
		return protocol.MergeResponse{
			Merged:          false,
			TaskStatus:      protocol.TaskWaitingMerge,
			BranchName:      worker.BranchName,
			WaitingReason:   conflict.Reason,
			ConflictedFiles: conflict.ConflictedFiles,
			Message:         conflict.Message,
		}, nil
	}

	// Merge succeeded: clear any waiting_merge entry and notify lead ready.
	c.mu.Lock()
	if m := c.waitingMerges[taskID]; m != nil {
		delete(m, worker.ID)
	}
	c.mu.Unlock()
	_ = c.store.DeleteWaitingMerge(ctx, taskID, worker.ID)
	c.maybeRestoreTaskActive(ctx, taskID)

	msg := strings.TrimSpace(res.Message)
	if !handle.Shared && !hasVerifier && verifiedSHA == "" {
		const note = "(merged without independent verifier)"
		if msg == "" {
			msg = note
		} else if !strings.Contains(msg, note) {
			msg += " " + note
		}
	}

	updatedTask, _ := c.store.GetTask(ctx, taskID)
	c.publishWaitEvent(ctx, protocol.WaitEvent{
		Type:       protocol.EventReadyForLead,
		TaskID:     taskID,
		Timestamp:  time.Now().UTC(),
		Summary:    fmt.Sprintf("worker %s branch %s merged cleanly; ready for final review", worker.Name, worker.BranchName),
		WorkerID:   worker.ID,
		WorkerName: worker.Name,
		Ready: &protocol.ReadyForLeadInfo{
			WorkerID:   worker.ID,
			WorkerName: worker.Name,
			BranchName: worker.BranchName,
			HeadSHA:    res.MergedSHA,
			Merged:     true,
			Summary:    msg,
		},
	})

	return protocol.MergeResponse{
		Merged:     true,
		TaskStatus: updatedTask.Status,
		BranchName: worker.BranchName,
		MergedSHA:  res.MergedSHA,
		Message:    msg,
	}, nil
}

func (c *Coordinator) GetDiff(ctx context.Context, taskID, workerID, workerName string) (protocol.DiffResponse, error) {
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.DiffResponse{}, err
	}
	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return protocol.DiffResponse{}, err
	}

	var workers []protocol.Worker
	if workerID != "" || workerName != "" {
		w, err := c.resolveTargetWorker(ctx, taskID, workerID, workerName)
		if err != nil {
			return protocol.DiffResponse{}, err
		}
		workers = []protocol.Worker{w}
	} else {
		workers, err = c.store.ListWorkers(ctx, taskID)
		if err != nil {
			return protocol.DiffResponse{}, err
		}
	}

	var diffs []protocol.BranchDiff
	if len(workers) == 0 {
		d, err := c.worktree.Diff(ctx, ws.RootPath, WorktreeHandle{
			TaskID: taskID,
			Shared: true,
			Path:   ws.RootPath,
		})
		if err != nil {
			return protocol.DiffResponse{}, err
		}
		diffs = append(diffs, d)
	} else {
		seenShared := false
		for _, w := range workers {
			handle := worktreeHandleFromWorker(w, ws.RootPath)
			if handle.Shared {
				if seenShared {
					continue
				}
				seenShared = true
			}
			d, err := c.worktree.Diff(ctx, ws.RootPath, handle)
			if err != nil {
				return protocol.DiffResponse{}, err
			}
			diffs = append(diffs, d)
		}
	}

	return protocol.DiffResponse{
		TaskID: taskID,
		Diffs:  diffs,
	}, nil
}

func (c *Coordinator) recordMergePause(ctx context.Context, taskID string, worker protocol.Worker, conflict *protocol.MergeConflictInfo) {
	c.mu.Lock()
	if c.waitingMerges[taskID] == nil {
		c.waitingMerges[taskID] = make(map[string]protocol.MergeConflictInfo)
	}
	c.waitingMerges[taskID][worker.ID] = *conflict
	c.mu.Unlock()

	_ = c.store.UpsertWaitingMerge(ctx, taskID, *conflict)
	_ = c.setTaskStatus(ctx, taskID, protocol.TaskWaitingMerge)
	c.publishWaitEvent(ctx, protocol.WaitEvent{
		Type:       protocol.EventMergeConflict,
		TaskID:     taskID,
		Timestamp:  time.Now().UTC(),
		Summary:    fmt.Sprintf("merge paused (%s) for worker %s branch %s", conflict.Reason, worker.Name, worker.BranchName),
		WorkerID:   worker.ID,
		WorkerName: worker.Name,
		Merge:      conflict,
	})
}

// --- @monitor Idle-Stall Detection ---

func (c *Coordinator) monitorLoop(poll time.Duration) {
	defer c.wg.Done()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		select {
		case <-c.monitorStop:
			return
		case <-ticker.C:
			c.checkIdleTasks()
		}
	}
}

func (c *Coordinator) checkIdleTasks() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tasks, err := c.store.ListTasks(ctx, store.TaskFilter{Status: protocol.TaskActive})
	if err != nil {
		return
	}
	now := time.Now().UTC()

	for _, task := range tasks {
		c.mu.Lock()
		if c.monitorPinged[task.ID] {
			c.mu.Unlock()
			continue
		}
		lastAct, tracked := c.taskActivityAt[task.ID]
		if !tracked {
			lastAct = task.UpdatedAt
			c.taskActivityAt[task.ID] = lastAct
		}
		c.mu.Unlock()

		if now.Sub(lastAct) < c.cfg.MonitorInterval {
			continue
		}

		workers, err := c.store.ListWorkers(ctx, task.ID)
		if err != nil || len(workers) == 0 {
			continue
		}
		anyBusy := false
		var summaryParts []string
		for _, w := range workers {
			if w.Status.Active() || w.Status.Blocked() {
				anyBusy = true
				break
			}
			summaryParts = append(summaryParts, fmt.Sprintf("%s=%s", w.Name, w.Status))
		}
		if anyBusy {
			c.touchTaskActivity(task.ID)
			continue
		}

		// Task is still active, has workers, all workers are silent past MonitorInterval.
		// Deduplicate per idle window (do NOT call touchTaskActivity here).
		c.mu.Lock()
		if c.monitorPinged[task.ID] {
			c.mu.Unlock()
			continue
		}
		c.monitorPinged[task.ID] = true
		c.mu.Unlock()

		posts, _ := c.store.ListBoardPosts(ctx, task.ID, 0, 0)
		if verifierName, subPost, ok := findUnverifiedSubmitTarget(posts, workers); ok {
			body := fmt.Sprintf("Task %q has an unverified submission #%d from %s (%s) while members have been silent for %s. @%s please review and report verification.",
				task.Title, subPost.Seq, subPost.AuthorID, nonEmpty(subPost.RefSHA, "workspace"), c.cfg.MonitorInterval.Round(time.Millisecond), verifierName)
			post, err := c.store.AppendBoardPost(ctx, protocol.BoardPost{
				TaskID:     task.ID,
				AuthorID:   protocol.MemberMonitor,
				Kind:       protocol.PostMonitorPing,
				Recipients: []string{verifierName},
				RefSHA:     subPost.RefSHA,
				Body:       body,
			})
			if err == nil {
				c.events.PublishStream(protocol.StreamBoardPosted, task.ID, post)
				c.wakeAddressedWorkers(ctx, task.ID, post)
			}
			continue
		}

		body := fmt.Sprintf("Task %q is active but all members have been silent for %s (%s). Review board/inbox to proceed or complete.",
			task.Title, c.cfg.MonitorInterval.Round(time.Millisecond), strings.Join(summaryParts, ", "))
		post, err := c.store.AppendBoardPost(ctx, protocol.BoardPost{
			TaskID:     task.ID,
			AuthorID:   protocol.MemberMonitor,
			Kind:       protocol.PostMonitorPing,
			Recipients: []string{protocol.MemberLead},
			Body:       body,
		})
		if err == nil {
			c.events.PublishStream(protocol.StreamBoardPosted, task.ID, post)
			c.publishWaitEvent(ctx, protocol.WaitEvent{
				Type:      protocol.EventMonitorPing,
				TaskID:    task.ID,
				Seq:       post.Seq,
				Timestamp: post.CreatedAt,
				Summary:   post.Body,
				Post:      &post,
			})
		}
	}
}

// --- Shared Helpers ---

func (c *Coordinator) touchTaskActivity(taskID string) {
	c.mu.Lock()
	c.taskActivityAt[taskID] = time.Now().UTC()
	delete(c.monitorPinged, taskID)
	c.mu.Unlock()
}

func (c *Coordinator) clearTaskTracking(taskID string) {
	c.mu.Lock()
	delete(c.taskActivityAt, taskID)
	delete(c.monitorPinged, taskID)
	delete(c.waitingMerges, taskID)
	c.mu.Unlock()
	_ = c.store.DeleteTaskWaitingMerges(context.Background(), taskID)
}

func (c *Coordinator) setTaskStatus(ctx context.Context, taskID string, status protocol.TaskStatus) error {
	if err := c.store.UpdateTaskStatus(ctx, taskID, status); err != nil {
		return err
	}
	if updated, err := c.store.GetTask(ctx, taskID); err == nil {
		c.events.PublishStream(protocol.StreamTaskUpdated, taskID, updated)
	}
	return nil
}

func (c *Coordinator) setWorkerStatus(ctx context.Context, taskID, workerID string, status protocol.WorkerStatus, lastErr string) error {
	if err := c.store.UpdateWorkerStatus(ctx, workerID, status, lastErr); err != nil {
		return err
	}
	if updated, err := c.store.GetWorker(ctx, workerID); err == nil {
		c.events.PublishStream(protocol.StreamWorkerUpdated, taskID, updated)
	}
	return nil
}

func (c *Coordinator) maybeRestoreTaskActive(ctx context.Context, taskID string) {
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil || task.Status.Terminal() {
		return
	}
	pendingPerms, err := c.store.ListPermissionRequests(ctx, taskID, protocol.DecisionPending)
	if err == nil && len(pendingPerms) > 0 {
		return
	}
	workers, err := c.store.ListWorkers(ctx, taskID)
	if err == nil {
		for _, w := range workers {
			if w.Status == protocol.WorkerWaitingClarification || w.Status == protocol.WorkerWaitingPermission {
				return
			}
		}
	}
	c.mu.Lock()
	hasWaitingMerge := len(c.waitingMerges[taskID]) > 0
	c.mu.Unlock()
	if hasWaitingMerge {
		if task.Status != protocol.TaskWaitingMerge {
			_ = c.setTaskStatus(ctx, taskID, protocol.TaskWaitingMerge)
		}
		return
	}
	if task.Status == protocol.TaskWaitingConfirmation || task.Status == protocol.TaskWaitingMerge {
		_ = c.setTaskStatus(ctx, taskID, protocol.TaskActive)
	}
}

func (c *Coordinator) publishWaitEvent(ctx context.Context, ev protocol.WaitEvent) protocol.WaitEvent {
	if latest, err := c.store.LatestBoardSeq(ctx, ev.TaskID); err == nil {
		if ev.Seq == 0 {
			// Non-board events (permission_requested, merge_conflict, post-merge
			// ready_for_lead) must strictly exceed LatestBoardSeq so a lead calling
			// Wait(since_seq=LatestBoardSeq) never sleeps past them.
			ev.Seq = latest + 1
		} else if ev.Seq < latest {
			ev.Seq = latest
		}
	}
	return c.events.PublishWaitEvent(ev)
}

func (c *Coordinator) canonicalizeRecipients(ctx context.Context, taskID, author string, recipients []string) []string {
	if len(recipients) == 0 {
		return nil
	}
	workers, _ := c.store.ListWorkers(ctx, taskID)
	byID := make(map[string]protocol.Worker, len(workers))
	byName := make(map[string]protocol.Worker, len(workers))
	for _, w := range workers {
		byID[w.ID] = w
		byName[w.Name] = w
	}

	seen := make(map[string]bool, len(recipients))
	out := make([]string, 0, len(recipients))
	add := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, name)
	}

	for _, r := range recipients {
		trimmed := strings.TrimPrefix(strings.TrimSpace(r), "@")
		if trimmed == "" {
			continue
		}
		if w, ok := byID[trimmed]; ok {
			add(w.Name)
			continue
		}
		if _, ok := byName[trimmed]; ok {
			add(trimmed)
			continue
		}
		var groupRole protocol.WorkerRole
		switch strings.ToLower(trimmed) {
		case "verifiers":
			groupRole = protocol.RoleVerifier
		case "fixers":
			groupRole = protocol.RoleFixer
		case "generals":
			groupRole = protocol.RoleGeneral
		}
		if groupRole != "" {
			for _, w := range workers {
				if w.Role == groupRole && workerStatusRoutable(w.Status) && w.Name != author && w.ID != author {
					add(w.Name)
				}
			}
			continue
		}
		add(trimmed)
	}
	return out
}

func workerStatusRoutable(status protocol.WorkerStatus) bool {
	return status != protocol.WorkerStopped &&
		status != protocol.WorkerFailed &&
		status != protocol.WorkerQuotaExhausted
}

func hasDirectRecipient(recipients []string, name string) bool {
	target := strings.TrimPrefix(strings.TrimSpace(name), "@")
	if target == "" {
		return false
	}
	for _, r := range recipients {
		if strings.TrimPrefix(strings.TrimSpace(r), "@") == target {
			return true
		}
	}
	return false
}

func findUnverifiedSubmitTarget(posts []protocol.BoardPost, workers []protocol.Worker) (string, protocol.BoardPost, bool) {
	workersByName := make(map[string]protocol.Worker, len(workers))
	workersByID := make(map[string]protocol.Worker, len(workers))
	for _, w := range workers {
		workersByName[w.Name] = w
		workersByID[w.ID] = w
	}

	latestSubmit := make(map[string]protocol.BoardPost)
	var authorOrder []string
	for _, p := range posts {
		if p.Kind != protocol.PostSubmitVerify {
			continue
		}
		authorKey := nonEmpty(metaString(p.Metadata, "author_worker_name"), p.AuthorID)
		if _, exists := latestSubmit[authorKey]; !exists {
			authorOrder = append(authorOrder, authorKey)
		}
		latestSubmit[authorKey] = p
	}
	if len(latestSubmit) == 0 {
		return "", protocol.BoardPost{}, false
	}

	for _, authorKey := range authorOrder {
		sub := latestSubmit[authorKey]
		subWorkerID := metaString(sub.Metadata, "author_worker_id")
		if subWorkerID == "" {
			if w, ok := workersByName[authorKey]; ok {
				subWorkerID = w.ID
			}
		}

		verified := false
		for _, p := range posts {
			if p.Seq <= sub.Seq {
				continue
			}
			if p.Kind != protocol.PostVerifyPass && p.Kind != protocol.PostVerifyFail {
				continue
			}
			targetName := metaString(p.Metadata, "target_worker_name")
			targetID := metaString(p.Metadata, "target_worker_id")
			sameWorker := (targetName != "" && targetName == authorKey) ||
				(targetID != "" && subWorkerID != "" && targetID == subWorkerID) ||
				(targetName == "" && targetID == "" && hasDirectRecipient(p.Recipients, authorKey))
			if !sameWorker {
				continue
			}
			if sub.RefSHA != "" && p.RefSHA != "" && p.RefSHA != sub.RefSHA {
				continue
			}
			verified = true
			break
		}
		if verified {
			continue
		}

		for _, recip := range sub.Recipients {
			canon := strings.TrimPrefix(strings.TrimSpace(recip), "@")
			w, ok := workersByName[canon]
			if !ok {
				w, ok = workersByID[canon]
			}
			if ok && w.Role == protocol.RoleVerifier && (w.Status == protocol.WorkerIdle || w.Status == protocol.WorkerStopped) {
				alreadyPinged := false
				for _, p := range posts {
					if p.Seq <= sub.Seq || p.Kind != protocol.PostMonitorPing {
						continue
					}
					if !hasDirectRecipient(p.Recipients, w.Name) {
						continue
					}
					if sub.RefSHA != "" && p.RefSHA != "" && p.RefSHA != sub.RefSHA {
						continue
					}
					alreadyPinged = true
					break
				}
				if alreadyPinged {
					continue
				}
				return w.Name, sub, true
			}
		}
	}
	return "", protocol.BoardPost{}, false
}

func metaString(meta map[string]any, key string) string {
	if len(meta) == 0 {
		return ""
	}
	v, _ := meta[key].(string)
	return strings.TrimSpace(v)
}

func metaInt(meta map[string]any, key string) int {
	if len(meta) == 0 {
		return 0
	}
	switch v := meta[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}

func metaStringSlice(meta map[string]any, key string) []string {
	if len(meta) == 0 {
		return nil
	}
	switch raw := meta[key].(type) {
	case []string:
		return raw
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func (c *Coordinator) canonicalMemberID(ctx context.Context, taskID, memberID string) string {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" || memberID == protocol.MemberLead || memberID == protocol.MemberUser || memberID == protocol.MemberMonitor {
		return memberID
	}
	if w, err := c.store.GetWorker(ctx, memberID); err == nil && w.TaskID == taskID {
		return w.Name
	}
	return memberID
}

func (c *Coordinator) resolveTargetWorker(ctx context.Context, taskID, workerID, workerName string) (protocol.Worker, error) {
	if strings.TrimSpace(workerID) != "" {
		w, err := c.store.GetWorker(ctx, strings.TrimSpace(workerID))
		if err != nil {
			// Also tolerate passing worker name in worker_id field.
			if protocol.IsCode(err, protocol.ErrNotFound) {
				if byName, nerr := c.store.GetWorkerByName(ctx, taskID, strings.TrimSpace(workerID)); nerr == nil {
					return byName, nil
				}
			}
			return protocol.Worker{}, err
		}
		if w.TaskID != taskID {
			return protocol.Worker{}, protocol.Errorf(protocol.ErrNotFound, "worker %q not found in task %q", workerID, taskID)
		}
		return w, nil
	}
	if strings.TrimSpace(workerName) != "" {
		return c.store.GetWorkerByName(ctx, taskID, strings.TrimSpace(workerName))
	}
	workers, err := c.store.ListWorkers(ctx, taskID)
	if err != nil {
		return protocol.Worker{}, err
	}
	var isolated []protocol.Worker
	for _, w := range workers {
		if w.BranchName != "" {
			isolated = append(isolated, w)
		}
	}
	if len(isolated) == 1 {
		return isolated[0], nil
	}
	if len(workers) == 1 {
		return workers[0], nil
	}
	return protocol.Worker{}, protocol.NewError(protocol.ErrInvalidArgument, "worker_id or worker_name is required")
}

func worktreeHandleFromWorker(w protocol.Worker, repoRoot string) WorktreeHandle {
	p := w.WorktreePath
	if p == "" {
		p = filepath.Clean(repoRoot)
	}
	shared := w.BranchName == ""
	mode := protocol.WorktreeOff
	if !shared {
		mode = protocol.WorktreeOn
	}
	return WorktreeHandle{
		TaskID:     w.TaskID,
		WorkerID:   w.ID,
		WorkerName: w.Name,
		Mode:       mode,
		Shared:     shared,
		Path:       p,
		BranchName: w.BranchName,
		BaseSHA:    w.BaseSHA,
		HeadSHA:    w.HeadSHA,
	}
}

func extractMentions(body string) []string {
	matches := mentionRe.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) >= 2 {
			out = append(out, m[1])
		}
	}
	return out
}

func mergeRecipients(explicit, mentioned []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(list []string) {
		for _, r := range list {
			r = strings.TrimPrefix(strings.TrimSpace(r), "@")
			if r == "" || seen[r] {
				continue
			}
			seen[r] = true
			out = append(out, r)
		}
	}
	add(explicit)
	add(mentioned)
	return out
}

func generateSecret() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("tok_%d", time.Now().UTC().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
