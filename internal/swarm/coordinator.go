package swarm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/a1yamino/swarx/internal/profile"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/store"
)

const (
	defaultMonitorInterval        = 60 * time.Second
	defaultWaitTimeout            = 30 * time.Second
	maxWorkerRecentActivities     = 30
	maxActivityChunkTextBytes     = 512
	workerActivityPersistThrottle = 2 * time.Second
)

type recordedActivity struct {
	ev  protocol.WorkerActivityEvent
	seq uint64
}

type workerActivityBuffer struct {
	events       []recordedActivity
	lastChunk    *protocol.WorkerActivityEvent
	lastEventSeq uint64
	lastChunkSeq uint64
}

// Coordinator orchestrates tasks, workers, append-only message boards,
// permission approvals, rework escalation, @monitor stall checks, authorized
// merges, swarm_wait, and SSE broadcasts.
type Coordinator struct {
	catalog    catalogCache
	cfg        Config
	store      *store.Store
	runtime    Runtime
	worktree   WorktreeManager
	events     *EventBus
	waitWindow time.Duration

	baseCtx    context.Context
	baseCancel context.CancelFunc

	conversationMu   sync.Mutex
	conversationWork map[string]int

	mu                  sync.Mutex
	closed              bool
	runners             map[string]*workerRunner                         // workerID -> active runner
	reviving            map[string]bool                                  // workerID -> async revival in progress
	workerTokens        map[string]string                                // workerID -> bearer secret
	pendingPerms        map[string]chan protocol.PermissionRequest       // permID -> blocked worker chan
	waitingMerges       map[string]map[string]protocol.MergeConflictInfo // taskID -> workerID -> conflict
	taskActivityAt      map[string]time.Time                             // taskID -> last activity timestamp
	workerActivityAt    map[string]time.Time                             // workerID -> latest in-memory activity timestamp
	workerPersistedAt   map[string]time.Time                             // workerID -> last SQLite persisted activity timestamp
	workerTask          map[string]string                                // workerID -> taskID
	monitorPinged       map[string]bool                                  // taskID -> lead ping already emitted in current idle window
	monitorSubmitPinged map[string]map[string]bool                       // taskID -> "<seq>:<verifier>" -> pinged
	activityMu          sync.RWMutex
	activitySeq         uint64
	workerActivities    map[string]map[string]*workerActivityBuffer // taskID -> workerKey -> bounded per-worker buffer
	monitorStop         chan struct{}
	wg                  sync.WaitGroup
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
		cfg:                 cfg,
		catalog:             catalogCache{entries: make(map[catalogKey]protocol.ModelCatalog), flights: make(map[catalogKey]*catalogFlight)},
		store:               cfg.Store,
		runtime:             cfg.Runtime,
		worktree:            wt,
		events:              NewEventBus(),
		waitWindow:          waitTimeout,
		baseCtx:             baseCtx,
		baseCancel:          baseCancel,
		conversationWork:    make(map[string]int),
		runners:             make(map[string]*workerRunner),
		reviving:            make(map[string]bool),
		workerTokens:        make(map[string]string),
		pendingPerms:        make(map[string]chan protocol.PermissionRequest),
		waitingMerges:       make(map[string]map[string]protocol.MergeConflictInfo),
		taskActivityAt:      make(map[string]time.Time),
		workerActivityAt:    make(map[string]time.Time),
		workerPersistedAt:   make(map[string]time.Time),
		workerTask:          make(map[string]string),
		monitorPinged:       make(map[string]bool),
		monitorSubmitPinged: make(map[string]map[string]bool),
		workerActivities:    make(map[string]map[string]*workerActivityBuffer),
		monitorStop:         make(chan struct{}),
	}

	if err := c.rehydrate(context.Background()); err != nil {
		baseCancel()
		return nil, fmt.Errorf("restore swarm state: %w", err)
	}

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
func (c *Coordinator) rehydrate(ctx context.Context) error {
	tasks, err := c.store.ListTasks(ctx, store.TaskFilter{})
	if err != nil {
		return err
	}

	for _, task := range tasks {
		if task.Status.Closed() {
			continue
		}

		// Older releases could retain an approval after recording a later rejection.
		workers, err := c.store.ListWorkers(ctx, task.ID)
		if err != nil {
			return err
		}
		workersByID := make(map[string]protocol.Worker, len(workers))
		workersByName := make(map[string]protocol.Worker, len(workers))
		hasVerifier := false
		for _, w := range workers {
			if w.VerifiedSHA != "" {
				last, err := c.store.LatestVerificationKind(ctx, task.ID, w.ID, w.VerifiedSHA)
				if err != nil {
					return err
				}
				if last == protocol.PostVerifyFail || last == protocol.PostSubmitVerify {
					if err := c.store.RevokeWorkerVerification(ctx, task.ID, w.ID); err != nil {
						return err
					}
					w.VerifiedSHA = ""
				}
			}
			workersByID[w.ID] = w
			workersByName[w.Name] = w
			if w.LastActivityAt != nil && !w.LastActivityAt.IsZero() {
				c.mu.Lock()
				c.workerActivityAt[w.ID] = *w.LastActivityAt
				c.workerPersistedAt[w.ID] = *w.LastActivityAt
				c.workerTask[w.ID] = task.ID
				c.mu.Unlock()
			}
			if w.Role == protocol.RoleVerifier {
				hasVerifier = true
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

		// Restore merge pauses after reconciling old verification records.
		merges, err := c.store.ListWaitingMerges(ctx, task.ID)
		waitingMergeWorkers := make(map[string]bool)
		if err != nil {
			return err
		}
		if len(merges) > 0 {
			m := make(map[string]protocol.MergeConflictInfo, len(merges))
			for _, info := range merges {
				m[info.WorkerID] = info
				waitingMergeWorkers[info.WorkerID] = true
			}
			c.mu.Lock()
			c.waitingMerges[task.ID] = m
			c.mu.Unlock()
		}

		if task.Status == protocol.TaskWaitingMerge && len(merges) == 0 {
			c.maybeRestoreTaskActive(ctx, task.ID)
		}

		// Replay unconsumed actionable board posts with seq > task.LeadWaitSeq.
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

			case protocol.PostReviewPass, protocol.PostReviewFail:
				if hasDirectRecipient(p.Recipients, protocol.MemberLead) {
					review := reviewReportEvent(p)
					ev = &review
				}

			case protocol.PostVerifyPass:
				if metaInt64(p.Metadata, "integration_snapshot_seq") > 0 {
					integration := integrationVerdictEvent(p)
					ev = &integration
					break
				}
				targetID := metaString(p.Metadata, "target_worker_id")
				targetName := metaString(p.Metadata, "target_worker_name")
				branchName := metaString(p.Metadata, "branch_name")
				if targetID == "" && targetName != "" {
					if w, ok := workersByName[targetName]; ok {
						targetID = w.ID
					}
				}
				if p.RefSHA != "" && workersByID[targetID].VerifiedSHA != p.RefSHA {
					continue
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

			case protocol.PostVerifyFail:
				if metaInt64(p.Metadata, "integration_snapshot_seq") > 0 {
					integration := integrationVerdictEvent(p)
					ev = &integration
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
	return nil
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
	if req.IncludeModels || req.Refresh {
		resp.Catalogs, err = c.listCatalogs(ctx, opts.RepoRoot, resolved, req.Refresh)
		if err != nil {
			return protocol.ListProfilesResponse{}, err
		}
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
		ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
		if err != nil {
			return profile.ResolveOptions{}, err
		}
		workspacePath = ws.RootPath
		leadAgent = task.LeadAgent
		if len(task.AllowedProfiles) > 0 {
			for _, id := range taskAllowlist {
				if !slices.Contains(task.AllowedProfiles, strings.TrimSpace(id)) {
					return profile.ResolveOptions{}, protocol.Errorf(protocol.ErrProfileNotAllowed, "profile %q is outside this task's allowlist", id)
				}
			}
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
	var existing protocol.Task
	wasCompletedReuse := false
	reusing := reuseID != ""
	if reusing {
		t, err := c.store.GetTask(ctx, reuseID)
		if err != nil {
			return protocol.CreateTaskResponse{}, err
		}
		if t.Status.Terminal() {
			return protocol.CreateTaskResponse{}, protocol.Errorf(protocol.ErrConflict, "cannot reuse %s: task is %s; open a new conversation to start an independent task", reuseID, t.Status)
		}
		workers, err := c.store.ListWorkers(ctx, reuseID)
		if err != nil {
			return protocol.CreateTaskResponse{}, err
		}
		if t.Status == protocol.TaskCompleted {
			for _, w := range workers {
				if w.Status.Active() || w.Status.Blocked() {
					return protocol.CreateTaskResponse{}, protocol.Errorf(protocol.ErrConflict, "cannot reuse %s: member @%s is still %s", reuseID, w.Name, w.Status)
				}
			}
			wasCompletedReuse = true
		} else if len(workers) != 0 {
			return protocol.CreateTaskResponse{}, protocol.Errorf(protocol.ErrConflict, "cannot reuse %s: it already has members; continue with status or open a new conversation for a new task", reuseID)
		}
		existing = t
		if leadAgent == "" {
			leadAgent = t.LeadAgent
		}
		if req.LeadSource != "" {
			existing.LeadOwner = req.LeadSource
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
	if reusing && len(existing.AllowedProfiles) > 0 {
		if len(allowedProfiles) == 0 {
			allowedProfiles = existing.AllowedProfiles
		}
		for _, id := range allowedProfiles {
			if !slices.Contains(existing.AllowedProfiles, id) {
				return protocol.CreateTaskResponse{}, protocol.Errorf(protocol.ErrProfileNotAllowed, "profile %q is outside the existing task allowlist", id)
			}
		}
	}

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
		if req.AllowLeadMerge {
			existing.AllowLeadMerge = true
		} else if req.AllowLeadMergeOverride != nil {
			existing.AllowLeadMerge = *req.AllowLeadMergeOverride
		}
		if req.WorktreeMode != "" {
			existing.ActiveWorktreeMode = req.WorktreeMode
		}
		if req.ReworkLimit > 0 {
			existing.ReworkLimit = req.ReworkLimit
		}
		existing.Status = protocol.TaskActive
		existing.UpdatedAt = time.Now().UTC()

		updatedExisting, err := c.store.UpdateTaskOnReuse(ctx, existing)
		if err != nil {
			return protocol.CreateTaskResponse{}, err
		}
		existing = updatedExisting
		_, _ = c.store.MarkRead(ctx, existing.ID, protocol.MemberLead, 0)
		c.touchTaskActivity(existing.ID)
		c.events.PublishStream(protocol.StreamTaskUpdated, existing.ID, existing)
		if wasCompletedReuse {
			reopenBody := fmt.Sprintf("开始第 %d 轮协作", existing.Round)
			if existing.Goal != "" {
				reopenBody += "\n新目标: " + existing.Goal
			}
			if post, perr := c.store.AppendBoardPost(ctx, protocol.BoardPost{
				TaskID:   existing.ID,
				AuthorID: protocol.MemberLead,
				Kind:     protocol.PostTaskReopened,
				Body:     reopenBody,
				Metadata: map[string]any{
					"round":  existing.Round,
					"reason": "reuse_completed_task",
					"goal":   existing.Goal,
				},
			}); perr == nil {
				c.events.PublishStream(protocol.StreamBoardPosted, existing.ID, post)
			}
		}
		c.warmCatalogs(existing.ID)
		return protocol.CreateTaskResponse{Task: existing}, nil
	}

	eng, err := c.policyForRepo(ws.RootPath)
	if err != nil {
		return protocol.CreateTaskResponse{}, err
	}
	defaults := eng.EffectiveDefaults()
	approvalMode := req.LeadApprovalMode
	if approvalMode == "" {
		approvalMode = defaults.ApprovalMode
	}
	allowLeadMerge := defaults.AllowLeadMerge
	if req.AllowLeadMerge {
		allowLeadMerge = true
	} else if req.AllowLeadMergeOverride != nil {
		allowLeadMerge = *req.AllowLeadMergeOverride
	}

	task, err := c.store.CreateTask(ctx, protocol.Task{
		WorkspaceID:        ws.ID,
		LeadOwner:          req.LeadSource,
		Title:              strings.TrimSpace(req.Title),
		Goal:               strings.TrimSpace(req.Goal),
		Conventions:        conventions,
		AllowedProfiles:    allowedProfiles,
		LeadAgent:          leadAgent,
		LeadProfile:        strings.TrimSpace(req.LeadProfile),
		LeadApprovalMode:   approvalMode,
		AllowLeadMerge:     allowLeadMerge,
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

	c.warmCatalogs(task.ID)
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
	sessionBinding, err := c.store.GetTaskSessionBinding(ctx, taskID)
	if err != nil {
		return protocol.TaskSnapshot{}, err
	}
	workers, err := c.store.ListWorkers(ctx, taskID)
	if err != nil {
		return protocol.TaskSnapshot{}, err
	}
	cursors, err := c.store.ListMemberCursors(ctx, taskID)
	if err != nil {
		return protocol.TaskSnapshot{}, err
	}
	posts, err := c.store.ListBoardPosts(ctx, taskID, 0, 0)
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

	c.mu.Lock()
	memActivity := make(map[string]time.Time, len(workers))
	for _, w := range workers {
		if ts, ok := c.workerActivityAt[w.ID]; ok && !ts.IsZero() {
			memActivity[w.ID] = ts
		}
	}
	waitingMergeByWorker := make(map[string]protocol.MergeConflictInfo, len(c.waitingMerges[taskID]))
	for wid, info := range c.waitingMerges[taskID] {
		waitingMergeByWorker[wid] = info
	}
	c.mu.Unlock()

	workersByID := make(map[string]protocol.Worker, len(workers))
	for i := range workers {
		if ts, ok := memActivity[workers[i].ID]; ok {
			if workers[i].LastActivityAt == nil || ts.After(*workers[i].LastActivityAt) {
				tsCopy := ts
				workers[i].LastActivityAt = &tsCopy
			}
		}
		workersByID[workers[i].ID] = workers[i]
	}

	cursorByMember := make(map[string]protocol.MemberCursor, len(cursors))
	for _, cur := range cursors {
		cursorByMember[cur.MemberID] = cur
	}

	pendingPermByWorker := make(map[string]protocol.PermissionRequest, len(pendingPerms))
	for _, perm := range pendingPerms {
		if _, exists := pendingPermByWorker[perm.WorkerID]; !exists {
			pendingPermByWorker[perm.WorkerID] = perm
		}
	}

	pendingClars := pendingClarifications(posts)
	unverifiedList := findUnverifiedSubmits(posts, workers)
	unverifiedByAuthor := make(map[string]unverifiedSubmit, len(unverifiedList))
	for _, sub := range unverifiedList {
		if sub.AuthorID != "" {
			unverifiedByAuthor[sub.AuthorID] = sub
		}
	}

	workerStates := make([]protocol.WorkerRuntimeState, 0, len(workers))
	for _, w := range workers {
		cur, ok := cursorByMember[w.Name]
		if !ok {
			cur = protocol.MemberCursor{
				TaskID:   taskID,
				MemberID: w.Name,
			}
		}

		assignedVerifier := strings.TrimPrefix(strings.TrimSpace(w.AssignedVerifier), "@")
		if assignedVerifier != "" {
			if vw, ok := workersByID[assignedVerifier]; ok {
				assignedVerifier = vw.Name
			}
		}

		sub, hasUnverified := unverifiedByAuthor[w.ID]
		if assignedVerifier == "" && hasUnverified && sub.VerifierName != "" {
			assignedVerifier = sub.VerifierName
		}

		hasPendingClar := false
		for _, cp := range pendingClars {
			if clarificationMatchesWorker(cp, w.ID, w.Name) {
				hasPendingClar = true
				break
			}
		}

		waitingOn := ""
		switch {
		case w.Status == protocol.WorkerWaitingPermission:
			if perm, exists := pendingPermByWorker[w.ID]; exists && (perm.NonDelegable || task.LeadApprovalMode == protocol.ApprovalManual) {
				waitingOn = protocol.MemberUser
			} else if task.LeadApprovalMode == protocol.ApprovalManual {
				waitingOn = protocol.MemberUser
			} else {
				waitingOn = protocol.MemberLead
			}
		case w.Status == protocol.WorkerWaitingClarification || hasPendingClar:
			waitingOn = protocol.MemberLead
		case hasWaitingMergeForWorker(waitingMergeByWorker, w.ID):
			if waitingMergeByWorker[w.ID].Reason == "unauthorized" {
				waitingOn = protocol.MemberUser
			} else {
				waitingOn = protocol.MemberLead
			}
		case hasUnverified && !task.Status.Closed() && !w.Status.Active():
			waitingOn = nonEmpty(sub.VerifierName, protocol.MemberLead)
		}

		state := protocol.WorkerRuntimeState{
			WorkerID:             w.ID,
			WorkerName:           w.Name,
			LastActivityAt:       w.LastActivityAt,
			LastActivity:         c.latestWorkerActivity(taskID, w.ID, w.Name),
			Cursor:               cur,
			WaitingOn:            waitingOn,
			AssignedVerifierName: assignedVerifier,
		}
		if hasUnverified {
			state.UnverifiedSubmitSeq = sub.Post.Seq
			state.UnverifiedSubmitSHA = sub.Post.RefSHA
		}
		workerStates = append(workerStates, state)
	}

	return protocol.TaskSnapshot{
		Task:               task,
		Workspace:          ws,
		SessionBinding:     sessionBinding,
		Workers:            workers,
		MemberCursors:      cursors,
		WorkerStates:       workerStates,
		PendingAssignments: pendingAssignments(posts),
		PendingPermissions: pendingPerms,
		RecentActivities:   c.listRecentActivities(taskID),
		LatestBoardSeq:     latestSeq,
		UnreadLeadCount:    unreadLeadCount,
	}, nil
}

func hasWaitingMergeForWorker(m map[string]protocol.MergeConflictInfo, workerID string) bool {
	_, ok := m[workerID]
	return ok
}

// BindTaskSession records or replaces the latest external interactive CLI
// session bound to a task and broadcasts a task_updated event.
func (c *Coordinator) BindTaskSession(ctx context.Context, taskID string, req protocol.BindSessionRequest) (protocol.BindSessionResponse, error) {
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.BindSessionResponse{}, err
	}
	provider := strings.TrimSpace(req.Provider)
	if provider == "" {
		return protocol.BindSessionResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "provider is required")
	}
	binding, err := c.store.UpsertTaskSessionBinding(ctx, protocol.SessionBinding{
		TaskID:            task.ID,
		PTYSessionID:      req.PTYSessionID,
		Provider:          provider,
		ExternalSessionID: req.ExternalSessionID,
		Cwd:               req.Cwd,
		ResumeArgv:        req.ResumeArgv,
	})
	if err != nil {
		return protocol.BindSessionResponse{}, err
	}
	c.events.PublishStream(protocol.StreamTaskUpdated, task.ID, task)
	return protocol.BindSessionResponse{Binding: binding}, nil
}

// ClearTaskSessionBinding removes any stored external CLI session binding for
// a task and broadcasts a task_updated event.
func (c *Coordinator) ClearTaskSessionBinding(ctx context.Context, taskID string) error {
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if err := c.store.DeleteTaskSessionBinding(ctx, task.ID); err != nil {
		return err
	}
	c.events.PublishStream(protocol.StreamTaskUpdated, task.ID, task)
	return nil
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

// ReopenTask transitions a completed task back to active, increments its
// collaboration round, appends a task_reopened board post, and returns the
// refreshed TaskSnapshot. If the task is already active/waiting, it returns the
// snapshot without bumping the round.
func (c *Coordinator) ReopenTask(ctx context.Context, taskID string, req protocol.ReopenTaskRequest) (protocol.TaskSnapshot, error) {
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.TaskSnapshot{}, err
	}
	if task.Status.Terminal() {
		return protocol.TaskSnapshot{}, protocol.Errorf(protocol.ErrConflict, "cannot reopen %s task %q", task.Status, taskID)
	}
	wasCompleted := task.Status == protocol.TaskCompleted
	updated, err := c.store.ReopenTask(ctx, taskID, req)
	if err != nil {
		return protocol.TaskSnapshot{}, err
	}
	if wasCompleted {
		reason := strings.TrimSpace(req.Reason)
		goal := strings.TrimSpace(req.Goal)
		body := fmt.Sprintf("开始第 %d 轮协作", updated.Round)
		if reason != "" {
			body += fmt.Sprintf("（%s）", reason)
		}
		if goal != "" {
			body += "\n新目标: " + goal
		}
		meta := map[string]any{"round": updated.Round}
		if reason != "" {
			meta["reason"] = reason
		}
		if goal != "" {
			meta["goal"] = goal
		}
		post, perr := c.store.AppendBoardPost(ctx, protocol.BoardPost{
			TaskID:   taskID,
			AuthorID: protocol.MemberLead,
			Kind:     protocol.PostTaskReopened,
			Body:     body,
			Metadata: meta,
		})
		if perr == nil {
			c.events.PublishStream(protocol.StreamBoardPosted, taskID, post)
		}
		c.touchTaskActivity(taskID)
		c.events.PublishStream(protocol.StreamTaskUpdated, taskID, updated)
	}
	return c.GetTaskSnapshot(ctx, taskID)
}

func isStreamingChunkActivity(kind string) bool {
	return kind == "message_chunk" || kind == "thought_chunk"
}

func truncateActivityChunkText(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 3 {
		return s[len(s)-maxBytes:]
	}
	start := len(s) - (maxBytes - 3)
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return "..." + s[start:]
}

func (c *Coordinator) recordWorkerActivity(taskID string, ev protocol.WorkerActivityEvent) {
	if taskID == "" {
		return
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	workerKey := nonEmpty(strings.TrimSpace(ev.WorkerID), strings.TrimSpace(ev.WorkerName))
	if workerKey == "" {
		workerKey = "_unknown"
	}

	c.activityMu.Lock()
	taskMap := c.workerActivities[taskID]
	if taskMap == nil {
		taskMap = make(map[string]*workerActivityBuffer)
		c.workerActivities[taskID] = taskMap
	}
	buf := taskMap[workerKey]
	if buf == nil {
		buf = &workerActivityBuffer{}
		taskMap[workerKey] = buf
	}
	c.activitySeq++
	seq := c.activitySeq

	if isStreamingChunkActivity(ev.Kind) {
		evCopy := ev
		if buf.lastChunk != nil && buf.lastChunk.Kind == ev.Kind && buf.lastChunkSeq > buf.lastEventSeq {
			evCopy.Text = truncateActivityChunkText(buf.lastChunk.Text+ev.Text, maxActivityChunkTextBytes)
		} else {
			evCopy.Text = truncateActivityChunkText(ev.Text, maxActivityChunkTextBytes)
		}
		buf.lastChunk = &evCopy
		buf.lastChunkSeq = seq
	} else {
		buf.events = append(buf.events, recordedActivity{ev: ev, seq: seq})
		if len(buf.events) > maxWorkerRecentActivities {
			trimmed := make([]recordedActivity, maxWorkerRecentActivities)
			copy(trimmed, buf.events[len(buf.events)-maxWorkerRecentActivities:])
			buf.events = trimmed
		}
		buf.lastEventSeq = seq
	}
	c.activityMu.Unlock()
}

func (c *Coordinator) listRecentActivities(taskID string) []protocol.WorkerActivityEvent {
	c.activityMu.RLock()
	taskMap := c.workerActivities[taskID]
	if len(taskMap) == 0 {
		c.activityMu.RUnlock()
		return nil
	}
	var collected []recordedActivity
	for _, buf := range taskMap {
		collected = append(collected, buf.events...)
		if buf.lastChunk != nil {
			collected = append(collected, recordedActivity{ev: *buf.lastChunk, seq: buf.lastChunkSeq})
		}
	}
	c.activityMu.RUnlock()

	if len(collected) == 0 {
		return nil
	}
	sort.Slice(collected, func(i, j int) bool {
		if !collected[i].ev.Timestamp.Equal(collected[j].ev.Timestamp) {
			return collected[i].ev.Timestamp.Before(collected[j].ev.Timestamp)
		}
		return collected[i].seq < collected[j].seq
	})
	out := make([]protocol.WorkerActivityEvent, len(collected))
	for i, item := range collected {
		out[i] = item.ev
	}
	return out
}

func (c *Coordinator) latestWorkerActivity(taskID, workerID, workerName string) *protocol.WorkerActivityEvent {
	c.activityMu.RLock()
	defer c.activityMu.RUnlock()
	taskMap := c.workerActivities[taskID]
	if len(taskMap) == 0 {
		return nil
	}
	buf := taskMap[workerID]
	if buf == nil && workerName != "" {
		buf = taskMap[workerName]
	}
	if buf == nil {
		return nil
	}
	if buf.lastChunk != nil && buf.lastChunkSeq > buf.lastEventSeq {
		cp := *buf.lastChunk
		return &cp
	}
	if len(buf.events) > 0 {
		cp := buf.events[len(buf.events)-1].ev
		return &cp
	}
	return nil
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

func (c *Coordinator) CancelTask(ctx context.Context, taskID string, req protocol.CancelTaskRequest) (protocol.Task, error) {
	defer c.trackConversationWork(taskID)()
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

// ListBoardBySeqs returns board posts matching the requested positive sequence
// numbers without advancing member_cursors.last_read_seq.
func (c *Coordinator) ListBoardBySeqs(ctx context.Context, taskID string, seqs []int64, memberID string) (protocol.ListBoardResponse, error) {
	if len(seqs) == 0 {
		return protocol.ListBoardResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "seqs must not be empty")
	}
	for _, seq := range seqs {
		if seq <= 0 {
			return protocol.ListBoardResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "board post seq must be positive, got %d", seq)
		}
	}
	if _, err := c.store.GetTask(ctx, taskID); err != nil {
		return protocol.ListBoardResponse{}, err
	}
	posts, err := c.store.ListBoardPostsBySeqs(ctx, taskID, seqs)
	if err != nil {
		return protocol.ListBoardResponse{}, err
	}
	latestSeq, err := c.store.LatestBoardSeq(ctx, taskID)
	if err != nil {
		return protocol.ListBoardResponse{}, err
	}
	if posts == nil {
		posts = []protocol.BoardPost{}
	}
	// Do not advance member_cursors.last_read_seq when inspecting arbitrary old seqs.
	_ = memberID
	return protocol.ListBoardResponse{
		TaskID:    taskID,
		Posts:     posts,
		LatestSeq: latestSeq,
	}, nil
}

func (c *Coordinator) PostMessage(ctx context.Context, taskID string, req protocol.PostMessageRequest) (protocol.PostMessageResponse, error) {
	if req.AssignmentSeq != 0 || req.Result != "" || req.ReviewSeq != 0 {
		return c.postReviewReport(ctx, taskID, req)
	}
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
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
	switch kind {
	case protocol.PostSubmitVerify, protocol.PostIntegrationSnapshot, protocol.PostVerifyPass, protocol.PostVerifyFail, protocol.PostReviewPass, protocol.PostReviewFail, protocol.PostTaskCompleted, protocol.PostTaskReopened:
		return protocol.PostMessageResponse{}, protocol.Errorf(protocol.ErrForbidden, "post kind %q must be created by its dedicated task action", kind)
	case protocol.PostMonitorPing:
		if _, reserved := req.Metadata["review_bound"]; reserved {
			return protocol.PostMessageResponse{}, protocol.NewError(protocol.ErrForbidden, "only Swarx can post a workspace version for a review recheck")
		}
	}
	post := protocol.BoardPost{
		TaskID:     taskID,
		AuthorID:   author,
		Kind:       kind,
		Recipients: req.Recipients,
		RefSHA:     strings.TrimSpace(req.RefSHA),
		Body:       req.Body,
		Metadata:   req.Metadata,
	}
	if kind == protocol.PostAssignment {
		post, err = c.appendAssignment(ctx, task, post, req.AssignmentType)
	} else {
		if req.AssignmentType != "" {
			return protocol.PostMessageResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "assignment_type requires kind=assignment")
		}
		post, err = c.appendOrdinaryBoardMessage(ctx, task, post)
	}
	if err != nil {
		return protocol.PostMessageResponse{}, err
	}

	authorWorkerID := ""
	if author != protocol.MemberLead && author != protocol.MemberUser && author != protocol.MemberMonitor {
		if w, werr := c.store.GetWorkerByName(ctx, taskID, post.AuthorID); werr == nil {
			authorWorkerID = w.ID
		}
	}
	if authorWorkerID != "" {
		c.touchWorkerActivity(taskID, authorWorkerID, post.CreatedAt, true)
	} else {
		c.touchTaskActivity(taskID)
	}
	c.events.PublishStream(protocol.StreamBoardPosted, taskID, post)
	c.wakeAddressedWorkers(ctx, taskID, post)

	if author != protocol.MemberLead && author != protocol.MemberUser &&
		(kind == protocol.PostProgress || kind == protocol.PostReply || kind == protocol.PostBrief) &&
		hasDirectRecipient(post.Recipients, protocol.MemberLead) {
		c.publishWaitEvent(ctx, protocol.WaitEvent{
			Type:       protocol.EventBoardMessage,
			TaskID:     taskID,
			Seq:        post.Seq,
			Timestamp:  post.CreatedAt,
			Summary:    fmt.Sprintf("%s -> @lead: %s", post.AuthorID, truncateOneLine(post.Body, 120)),
			WorkerID:   authorWorkerID,
			WorkerName: post.AuthorID,
			Post:       &post,
		})
	}

	return protocol.PostMessageResponse{Post: post}, nil
}

func (c *Coordinator) appendOrdinaryBoardMessage(ctx context.Context, task protocol.Task, post protocol.BoardPost) (protocol.BoardPost, error) {
	reopen := task.Status == protocol.TaskCompleted && (post.AuthorID == protocol.MemberLead || post.AuthorID == protocol.MemberUser)
	round := task.Round
	if reopen {
		round = max(round, 1) + 1
	}
	if len(post.Recipients) > 0 {
		workers, err := c.store.ListWorkers(ctx, task.ID)
		if err != nil {
			return protocol.BoardPost{}, err
		}
		post.Recipients, err = canonicalizeRecipients(currentRoundWorkers(round, workers), post.AuthorID, post.Recipients)
		if err != nil {
			return protocol.BoardPost{}, err
		}
	}
	if reopen {
		if _, err := c.ReopenTask(ctx, task.ID, protocol.ReopenTaskRequest{Reason: "board_post"}); err != nil {
			return protocol.BoardPost{}, err
		}
	}
	return c.store.AppendBoardPost(ctx, post)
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

// Wait blocks until the first actionable WaitEvent with Seq > effectiveSince arrives
// for taskID, or returns EventHeartbeat after timeout. When sinceSeq <= 0, the
// persisted server-side lead_wait_seq cursor is used so repeated Wait(0) calls
// never re-deliver already consumed events without touching member_cursors.last_read_seq.
func (c *Coordinator) Wait(ctx context.Context, taskID string, sinceSeq int64, timeout time.Duration) (protocol.WaitEvent, error) {
	return c.WaitForLead(ctx, taskID, sinceSeq, timeout, "")
}

func (c *Coordinator) WaitForLead(ctx context.Context, taskID string, sinceSeq int64, timeout time.Duration, owner string) (protocol.WaitEvent, error) {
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
		if owner != "" {
			err = c.store.AdvanceOwnedWait(ctx, taskID, owner, ev.Seq)
		} else {
			err = c.store.UpdateTaskLeadWaitSeq(ctx, taskID, ev.Seq)
		}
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
	defer c.trackConversationWork(taskID)()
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
		workers, err := c.store.ListWorkers(ctx, task.ID)
		if err != nil || len(workers) == 0 {
			continue
		}

		// 1) Independently check all unverified submit_verify posts first so an
		// active or blocked peer worker never masks a silent verifier.
		posts, _ := c.store.ListBoardPosts(ctx, task.ID, 0, 0)
		targets := findUnverifiedSubmitTargets(posts, workers)
		pingedVerifierThisRound := false

		for _, target := range targets {
			verifier := target.Verifier
			verifierLastAct := c.workerEffectiveLastActivity(verifier)
			since := target.Post.CreatedAt
			if verifierLastAct.After(since) {
				since = verifierLastAct
			}
			if now.Sub(since) < c.cfg.MonitorInterval {
				continue
			}
			if !c.markSubmitMonitorPinged(task.ID, target.Post.Seq, verifier.Name) {
				continue
			}

			meta := map[string]any{
				"submit_post_seq":    target.Post.Seq,
				"author_worker_id":   target.AuthorID,
				"author_worker_name": target.AuthorName,
			}
			if wt := metaString(target.Post.Metadata, "worktree_path"); wt != "" {
				meta["worktree_path"] = wt
			}
			body := fmt.Sprintf("Task %q has an unverified submission #%d from %s (%s) while @%s has been silent for %s. @%s please review and report verification.",
				task.Title, target.Post.Seq, target.AuthorName, nonEmpty(target.Post.RefSHA, "workspace"),
				verifier.Name, c.cfg.MonitorInterval.Round(time.Millisecond), verifier.Name)
			post, perr := c.store.AppendBoardPost(ctx, protocol.BoardPost{
				TaskID:     task.ID,
				AuthorID:   protocol.MemberMonitor,
				Kind:       protocol.PostMonitorPing,
				Recipients: []string{verifier.Name},
				RefSHA:     target.Post.RefSHA,
				Body:       body,
				Metadata:   meta,
			})
			if perr == nil {
				pingedVerifierThisRound = true
				c.touchTaskActivity(task.ID)
				c.events.PublishStream(protocol.StreamBoardPosted, task.ID, post)
				c.wakeAddressedWorkers(ctx, task.ID, post)
			}
		}

		// 2) Check whole-task silence only when no worker is active/blocked and no
		// targeted verifier ping was emitted in this round.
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
		if pingedVerifierThisRound {
			continue
		}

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
		if now.Sub(lastAct) < c.cfg.MonitorInterval {
			c.mu.Unlock()
			continue
		}
		c.monitorPinged[task.ID] = true
		c.mu.Unlock()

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

func (c *Coordinator) touchWorkerActivity(taskID, workerID string, at time.Time, persistNow bool) {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	var shouldPersist bool
	c.mu.Lock()
	if taskID != "" {
		if prevTaskAt := c.taskActivityAt[taskID]; prevTaskAt.IsZero() || at.After(prevTaskAt) {
			c.taskActivityAt[taskID] = at
		}
		delete(c.monitorPinged, taskID)
	}
	if workerID != "" && !c.closed {
		if taskID != "" {
			c.workerTask[workerID] = taskID
		}
		if prev := c.workerActivityAt[workerID]; prev.IsZero() || at.After(prev) {
			c.workerActivityAt[workerID] = at
		}
		lastPersisted := c.workerPersistedAt[workerID]
		if lastPersisted.IsZero() || (at.After(lastPersisted) && (persistNow || at.Sub(lastPersisted) >= workerActivityPersistThrottle)) {
			c.workerPersistedAt[workerID] = at
			shouldPersist = true
		}
	}
	c.mu.Unlock()

	if shouldPersist && workerID != "" {
		_ = c.store.UpdateWorkerLastActivity(context.Background(), workerID, at)
	}
}

func (c *Coordinator) workerEffectiveLastActivity(w protocol.Worker) time.Time {
	latest := w.UpdatedAt
	if w.LastActivityAt != nil && w.LastActivityAt.After(latest) {
		latest = *w.LastActivityAt
	}
	c.mu.Lock()
	if mem, ok := c.workerActivityAt[w.ID]; ok && mem.After(latest) {
		latest = mem
	}
	c.mu.Unlock()
	return latest
}

func submitPingKey(submitSeq int64, verifierName string) string {
	return fmt.Sprintf("%d:%s", submitSeq, verifierName)
}

func (c *Coordinator) markSubmitMonitorPinged(taskID string, submitSeq int64, verifierName string) bool {
	key := submitPingKey(submitSeq, verifierName)
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.monitorSubmitPinged[taskID]
	if m == nil {
		m = make(map[string]bool)
		c.monitorSubmitPinged[taskID] = m
	}
	if m[key] {
		return false
	}
	m[key] = true
	return true
}

func (c *Coordinator) clearTaskTracking(taskID string) {
	c.clearTaskMemory(taskID)
	_ = c.store.DeleteTaskWaitingMerges(context.Background(), taskID)
}

func (c *Coordinator) clearTaskMemory(taskID string) {
	c.mu.Lock()
	delete(c.taskActivityAt, taskID)
	delete(c.monitorPinged, taskID)
	delete(c.monitorSubmitPinged, taskID)
	delete(c.waitingMerges, taskID)
	for wid, tid := range c.workerTask {
		if tid == taskID {
			delete(c.workerTask, wid)
			delete(c.workerActivityAt, wid)
			delete(c.workerPersistedAt, wid)
		}
	}
	c.mu.Unlock()

	c.activityMu.Lock()
	delete(c.workerActivities, taskID)
	c.activityMu.Unlock()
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
	if status == protocol.WorkerRunning || status == protocol.WorkerIdle ||
		status == protocol.WorkerWaitingPermission || status == protocol.WorkerWaitingClarification {
		c.touchWorkerActivity(taskID, workerID, time.Now().UTC(), true)
	}
	if updated, err := c.store.GetWorker(ctx, workerID); err == nil {
		c.events.PublishStream(protocol.StreamWorkerUpdated, taskID, updated)
	}
	return nil
}

func (c *Coordinator) maybeRestoreTaskActive(ctx context.Context, taskID string) {
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil || task.Status.Closed() {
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

func canonicalizeRecipients(workers []protocol.Worker, author string, recipients []string) ([]string, error) {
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

	var invalid []string
	for _, r := range recipients {
		raw := strings.TrimSpace(r)
		if raw == "" {
			continue
		}
		trimmed := strings.TrimPrefix(raw, "@")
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
		switch trimmed {
		case protocol.MemberLead, protocol.MemberAll, protocol.MemberUser:
			add(trimmed)
		default:
			invalid = append(invalid, raw)
		}
	}
	if len(invalid) > 0 {
		targets := []string{protocol.MemberLead, protocol.MemberAll, protocol.MemberUser, "verifiers", "fixers", "generals"}
		for _, w := range workers {
			targets = append(targets, w.Name)
		}
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid recipients %q; available recipients: %s", invalid, strings.Join(targets, ", "))
	}
	return out, nil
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

type unverifiedSubmit struct {
	Post         protocol.BoardPost
	AuthorID     string
	AuthorName   string
	VerifierName string
	Failed       bool
	VerdictSeq   int64
}

type unverifiedSubmitTarget struct {
	Verifier   protocol.Worker
	Post       protocol.BoardPost
	AuthorID   string
	AuthorName string
}

func findUnverifiedSubmits(posts []protocol.BoardPost, workers []protocol.Worker) []unverifiedSubmit {
	subs := findReviewSubmits(posts, workers, false)
	integration := latestIntegrationReview(posts)
	return slices.DeleteFunc(subs, integration.resolves)
}

func currentRoundPosts(posts []protocol.BoardPost) []protocol.BoardPost {
	for i := len(posts) - 1; i >= 0; i-- {
		if posts[i].Kind == protocol.PostTaskCompleted || posts[i].Kind == protocol.PostTaskReopened {
			return posts[i+1:]
		}
	}
	return posts
}

func currentRoundWorkers(taskRound int, workers []protocol.Worker) []protocol.Worker {
	if taskRound <= 0 {
		return workers
	}
	out := make([]protocol.Worker, 0, len(workers))
	for _, w := range workers {
		if w.Round <= 0 || w.Round == taskRound {
			out = append(out, w)
		}
	}
	return out
}

func findReviewSubmits(posts []protocol.BoardPost, workers []protocol.Worker, includeFailed bool) []unverifiedSubmit {
	posts = currentRoundPosts(posts)
	workersByName := make(map[string]protocol.Worker, len(workers))
	workersByID := make(map[string]protocol.Worker, len(workers))
	for _, w := range workers {
		workersByName[w.Name] = w
		workersByID[w.ID] = w
	}

	latestSubmit := make(map[submissionKey]protocol.BoardPost)
	acceptedSubmits := make(map[int64]bool)
	var submitOrder []submissionKey
	for _, p := range posts {
		if p.Kind == protocol.PostTaskCompleted {
			if entries, ok := p.Metadata["accepted_submit_seqs"].([]any); ok {
				for _, entry := range entries {
					if number, ok := entry.(float64); ok {
						acceptedSubmits[int64(number)] = true
					}
				}
			}
		}
		if p.Kind != protocol.PostSubmitVerify {
			continue
		}
		key := keyForSubmission(p)
		if _, exists := latestSubmit[key]; !exists {
			submitOrder = append(submitOrder, key)
		}
		latestSubmit[key] = p
	}
	if len(latestSubmit) == 0 {
		return nil
	}

	var out []unverifiedSubmit
	for _, key := range submitOrder {
		sub := latestSubmit[key]
		authorKey := nonEmpty(metaString(sub.Metadata, "author_worker_name"), sub.AuthorID)
		if acceptedSubmits[sub.Seq] {
			continue
		}
		subWorkerID := metaString(sub.Metadata, "author_worker_id")
		if subWorkerID == "" {
			if w, ok := workersByName[authorKey]; ok {
				subWorkerID = w.ID
			}
		}

		verdict := latestSubmissionVerdict(posts, sub, subWorkerID, authorKey)
		if verdict.Kind == protocol.PostVerifyPass || (verdict.Kind == protocol.PostVerifyFail && !includeFailed) {
			continue
		}

		verifierName := ""
		for _, recip := range sub.Recipients {
			canon := strings.TrimPrefix(strings.TrimSpace(recip), "@")
			w, ok := workersByName[canon]
			if !ok {
				w, ok = workersByID[canon]
			}
			if ok && w.Role == protocol.RoleVerifier {
				verifierName = w.Name
				break
			}
		}

		out = append(out, unverifiedSubmit{
			Post:         sub,
			AuthorID:     subWorkerID,
			AuthorName:   authorKey,
			VerifierName: verifierName,
			Failed:       verdict.Kind == protocol.PostVerifyFail,
			VerdictSeq:   verdict.Seq,
		})
	}
	return out
}

// A rejected formal submission requires a new delivery, even if legacy
// history contains a later pass for the same rejected board post.
func latestSubmissionVerdict(posts []protocol.BoardPost, sub protocol.BoardPost, workerID, workerName string) protocol.BoardPost {
	formal := keyForSubmission(sub).assignment > 0
	var verdict protocol.BoardPost
	for _, p := range slices.Backward(posts) {
		if p.Seq <= sub.Seq {
			break
		}
		if (p.Kind != protocol.PostVerifyPass && p.Kind != protocol.PostVerifyFail) || metaInt64(p.Metadata, "integration_snapshot_seq") > 0 {
			continue
		}
		targetName := metaString(p.Metadata, "target_worker_name")
		targetID := metaString(p.Metadata, "target_worker_id")
		if targetID != "" {
			if targetID != workerID {
				continue
			}
		} else if (targetName != "" && targetName != workerName) ||
			(targetName == "" && !hasDirectRecipient(p.Recipients, workerName)) {
			continue
		}
		if reportSeq := metaInt64(p.Metadata, "submit_post_seq"); reportSeq != sub.Seq && (reportSeq > 0 || formal) {
			continue
		}
		if sub.RefSHA != "" && p.RefSHA != "" && p.RefSHA != sub.RefSHA {
			continue
		}
		if !formal || p.Kind == protocol.PostVerifyFail {
			return p
		}
		if verdict.Seq == 0 {
			verdict = p
		}
	}
	return verdict
}

func findUnverifiedSubmitTargets(posts []protocol.BoardPost, workers []protocol.Worker) []unverifiedSubmitTarget {
	unverified := findUnverifiedSubmits(posts, workers)
	if len(unverified) == 0 {
		return nil
	}
	workersByName := make(map[string]protocol.Worker, len(workers))
	workersByID := make(map[string]protocol.Worker, len(workers))
	for _, w := range workers {
		workersByName[w.Name] = w
		workersByID[w.ID] = w
	}

	var targets []unverifiedSubmitTarget
	for _, sub := range unverified {
		seenVerifiers := make(map[string]bool)
		for _, recip := range sub.Post.Recipients {
			canon := strings.TrimPrefix(strings.TrimSpace(recip), "@")
			w, ok := workersByName[canon]
			if !ok {
				w, ok = workersByID[canon]
			}
			if !ok || w.Role != protocol.RoleVerifier || seenVerifiers[w.Name] {
				continue
			}
			seenVerifiers[w.Name] = true
			if w.Status != protocol.WorkerIdle && w.Status != protocol.WorkerStopped {
				continue
			}
			alreadyPinged := false
			for _, p := range posts {
				if p.Seq <= sub.Post.Seq || p.Kind != protocol.PostMonitorPing {
					continue
				}
				if !hasDirectRecipient(p.Recipients, w.Name) {
					continue
				}
				if pingSeq := metaInt64(p.Metadata, "submit_post_seq"); pingSeq > 0 {
					if pingSeq == sub.Post.Seq {
						alreadyPinged = true
						break
					}
					continue
				}
				if sub.Post.RefSHA != "" && p.RefSHA != "" && p.RefSHA != sub.Post.RefSHA {
					continue
				}
				alreadyPinged = true
				break
			}
			if alreadyPinged {
				continue
			}
			targets = append(targets, unverifiedSubmitTarget{
				Verifier:   w,
				Post:       sub.Post,
				AuthorID:   sub.AuthorID,
				AuthorName: sub.AuthorName,
			})
		}
	}
	return targets
}

func metaInt64(meta map[string]any, key string) int64 {
	if len(meta) == 0 {
		return 0
	}
	switch v := meta[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	default:
		return 0
	}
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
	if task, terr := c.store.GetTask(ctx, taskID); terr == nil {
		workers = currentRoundWorkers(task.Round, workers)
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
	p := strings.TrimSpace(w.WorktreePath)
	if p == "" {
		p = filepath.Clean(repoRoot)
	} else {
		p = filepath.Clean(p)
	}
	shared := w.WorkspaceScope() != protocol.WorktreeIsolated
	mode := protocol.WorktreeOff
	if !shared {
		mode = protocol.WorktreeOn
	}
	return WorktreeHandle{
		TaskID:          w.TaskID,
		WorkerID:        w.ID,
		WorkerName:      w.Name,
		Mode:            mode,
		Shared:          shared,
		Path:            p,
		BranchName:      w.BranchName,
		TaskRootGitKind: w.TaskRootGitKind,
		TaskRootBranch:  w.TaskRootBranch,
		BaseSHA:         w.BaseSHA,
		HeadSHA:         w.HeadSHA,
	}
}

func generateSecret() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("tok_%d", time.Now().UTC().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
