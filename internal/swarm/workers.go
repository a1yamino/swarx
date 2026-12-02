package swarm

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/a1yamino/swarx/internal/profile"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/store"
	"github.com/a1yamino/swarx/internal/worktree"
)

type workerRunner struct {
	coord    *Coordinator
	taskID   string
	workerID string
	name     string

	ctx    context.Context
	cancel context.CancelFunc
	wakeCh chan struct{}
	done   chan struct{}

	mu                      sync.Mutex
	session                 WorkerSession
	initPrompt              string
	initBriefSeq            int64
	profile                 profile.Profile
	resumeID                string
	workingDir              string
	workerToken             string
	needsVerificationOutput bool
}

func (r *workerRunner) wake() {
	select {
	case r.wakeCh <- struct{}{}:
	default:
	}
}

func (r *workerRunner) stop() {
	r.cancel()
	r.mu.Lock()
	sess := r.session
	r.mu.Unlock()
	if sess != nil {
		_ = sess.Cancel(context.Background())
		_ = sess.Close()
	}
	<-r.done
}

// --- Worker Lifecycle ---

func (c *Coordinator) SpawnWorker(ctx context.Context, taskID string, req protocol.SpawnWorkerRequest) (protocol.SpawnWorkerResponse, error) {
	defer c.trackConversationWork(taskID)()
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.SpawnWorkerResponse{}, err
	}
	if task.Status.Terminal() {
		return protocol.SpawnWorkerResponse{}, protocol.Errorf(protocol.ErrConflict, "cannot spawn worker on %s task %q", task.Status, taskID)
	}
	if task.Status == protocol.TaskCompleted {
		snap, rerr := c.ReopenTask(ctx, taskID, protocol.ReopenTaskRequest{Reason: "spawn_worker"})
		if rerr != nil {
			return protocol.SpawnWorkerResponse{}, rerr
		}
		task = snap.Task
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return protocol.SpawnWorkerResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "worker name is required")
	}
	if protocol.IsReservedMemberName(name) {
		return protocol.SpawnWorkerResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "worker name %q is reserved", name)
	}
	role := req.Role
	if role == "" {
		role = protocol.RoleGeneral
	}
	if !role.Valid() {
		return protocol.SpawnWorkerResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid worker role %q", role)
	}

	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return protocol.SpawnWorkerResponse{}, err
	}

	verifyPaths, err := normalizeVerifyPaths(req.VerifyPaths)
	if err != nil {
		return protocol.SpawnWorkerResponse{}, err
	}

	// Enforce 3-layer profile allowlist (never auto-invoking unauthorized CLIs).
	opts, err := c.resolveProfileOptions(ctx, ws.RootPath, taskID, task.LeadAgent, task.AllowedProfiles)
	if err != nil {
		return protocol.SpawnWorkerResponse{}, err
	}
	resolved, err := profile.Resolve(opts)
	if err != nil {
		return protocol.SpawnWorkerResponse{}, err
	}
	prof, err := c.resolveSelection(ctx, ws.RootPath, resolved, req)
	if err != nil {
		return protocol.SpawnWorkerResponse{}, err
	}

	foregroundModel := ""
	if isSynthesizedSelf(prof) {
		foregroundModel = strings.TrimSpace(req.ForegroundModel)
	}

	existingWorkers, err := c.store.ListWorkers(ctx, taskID)
	if err != nil {
		return protocol.SpawnWorkerResponse{}, err
	}
	activeWriters := 0
	for _, w := range existingWorkers {
		if w.Round > 0 && task.Round > 0 && w.Round < task.Round {
			continue
		}
		if w.Role != protocol.RoleVerifier && w.Status != protocol.WorkerStopped && w.Status != protocol.WorkerFailed {
			activeWriters++
		}
	}

	wtMode := req.Worktree
	if wtMode == "" {
		wtMode = task.ActiveWorktreeMode
	}
	if !wtMode.Valid() {
		return protocol.SpawnWorkerResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid worktree mode %q", wtMode)
	}
	// A verifier is a reader/tester rather than a parallel writer: under
	// WorktreeAuto (when not explicitly forced via req.Worktree), keep it on
	// the shared workspace so it sees a single shared-workspace fixer's edits.
	shareVerifier := role == protocol.RoleVerifier && req.Worktree == "" && wtMode == protocol.WorktreeAuto
	prepareMode := wtMode
	if shareVerifier {
		prepareMode = protocol.WorktreeOff
	}

	initialStatus := protocol.WorkerIdle
	if c.runtime != nil {
		initialStatus = protocol.WorkerStarting
	}

	assignedVerifier := strings.TrimPrefix(strings.TrimSpace(req.Verifier), "@")
	if assignedVerifier != "" {
		for _, w := range existingWorkers {
			if w.ID == assignedVerifier {
				assignedVerifier = w.Name
				break
			}
		}
	}

	newWorker := protocol.Worker{
		TaskID:            taskID,
		Round:             task.Round,
		Name:              name,
		Role:              role,
		ProfileID:         prof.ID,
		Driver:            prof.Agent,
		ForegroundModel:   foregroundModel,
		AssignedVerifier:  assignedVerifier,
		WorktreeRequested: req.Worktree,
		WorktreeMode:      wtMode,
		Status:            initialStatus,
	}
	if prof.ID == "" {
		newWorker.Model = prof.Model
		newWorker.Thinking = prof.Thinking
	}
	worker, err := c.store.CreateWorker(ctx, newWorker)
	if err != nil {
		return protocol.SpawnWorkerResponse{}, err
	}

	handle, err := c.worktree.Prepare(ctx, ws.RootPath, WorktreePrepareOptions{
		TaskID:                taskID,
		WorkerID:              worker.ID,
		WorkerName:            worker.Name,
		Mode:                  prepareMode,
		ExistingActiveWriters: activeWriters,
	})
	if err != nil {
		_ = c.setWorkerStatus(ctx, taskID, worker.ID, protocol.WorkerFailed, err.Error())
		return protocol.SpawnWorkerResponse{}, err
	}

	worker.WorktreePath = handle.Path
	worker.BranchName = handle.BranchName
	worker.TaskRootGitKind = handle.TaskRootGitKind
	worker.TaskRootBranch = handle.TaskRootBranch
	worker.BaseSHA = handle.BaseSHA
	worker.HeadSHA = handle.HeadSHA
	worker.WorktreeScope = protocol.WorktreeIsolated
	if handle.Shared {
		worker.WorktreeScope = protocol.WorktreeShared
	}
	switch {
	case shareVerifier:
		worker.WorktreeReason = protocol.WorktreeReasonAutoVerifier
	case handle.Shared && worktree.ShouldIsolate(prepareMode, activeWriters):
		worker.WorktreeReason = handle.FallbackReason
	case wtMode == protocol.WorktreeOn:
		worker.WorktreeReason = protocol.WorktreeReasonModeOn
	case wtMode == protocol.WorktreeOff:
		worker.WorktreeReason = protocol.WorktreeReasonModeOff
	case handle.Shared:
		worker.WorktreeReason = protocol.WorktreeReasonAutoNoWriters
	default:
		worker.WorktreeReason = protocol.WorktreeReasonAutoOtherWriter
	}
	if err := c.store.SetWorkerWorkspace(ctx, worker); err != nil {
		return protocol.SpawnWorkerResponse{}, err
	}

	token := generateSecret()
	c.mu.Lock()
	c.workerTokens[worker.ID] = token
	c.mu.Unlock()

	preBriefSeq, _ := c.store.LatestBoardSeq(ctx, taskID)
	if preBriefSeq > 0 {
		if _, err := c.store.MarkProcessed(ctx, taskID, worker.Name, preBriefSeq); err != nil {
			return protocol.SpawnWorkerResponse{}, err
		}
		if task.Round > 1 {
			_, _ = c.store.MarkRead(ctx, taskID, worker.Name, preBriefSeq)
		}
	}

	briefBody := strings.TrimSpace(req.Brief)
	if briefBody == "" {
		briefBody = fmt.Sprintf("Assigned role %s for task %q.", role, task.Title)
	}
	var assignmentMetadata map[string]any
	if len(verifyPaths) > 0 {
		assignmentMetadata = map[string]any{"verify_paths": verifyPaths}
	}
	briefPost, err := c.store.AppendBoardPost(ctx, protocol.BoardPost{
		ID:         store.WorkerAssignmentID(worker.ID),
		TaskID:     taskID,
		AuthorID:   protocol.MemberLead,
		Kind:       protocol.PostBrief,
		Recipients: []string{worker.Name},
		Body:       briefBody,
		Metadata:   assignmentMetadata,
	})
	if err != nil {
		return protocol.SpawnWorkerResponse{}, err
	}

	c.touchTaskActivity(taskID)
	c.events.PublishStream(protocol.StreamBoardPosted, taskID, briefPost)
	c.events.PublishStream(protocol.StreamWorkerUpdated, taskID, worker)

	if c.runtime != nil {
		roster, rerr := c.store.ListWorkers(ctx, taskID)
		if rerr != nil || len(roster) == 0 {
			roster = append(existingWorkers, worker)
		}
		initialPrompt := buildInitialWorkerPrompt(task, worker, briefPost, roster)
		c.launchWorkerRunner(worker, prof, "", initialPrompt, briefPost.Seq, nil, token)
	}

	return protocol.SpawnWorkerResponse{
		Worker:    worker,
		BriefPost: &briefPost,
	}, nil
}

func isSynthesizedSelf(prof profile.Profile) bool {
	return prof.ID == "self" && prof.Source == "synthesized"
}

func (c *Coordinator) StopWorker(ctx context.Context, taskID, workerID string, req protocol.StopWorkerRequest) (protocol.WorkerActionResponse, error) {
	defer c.trackConversationWork(taskID)()
	worker, err := c.resolveTargetWorker(ctx, taskID, workerID, "")
	if err != nil {
		return protocol.WorkerActionResponse{}, err
	}
	c.stopWorkerRunner(worker.ID)
	if err := c.setWorkerStatus(ctx, taskID, worker.ID, protocol.WorkerStopped, strings.TrimSpace(req.Reason)); err != nil {
		return protocol.WorkerActionResponse{}, err
	}
	updated, err := c.store.GetWorker(ctx, worker.ID)
	if err != nil {
		return protocol.WorkerActionResponse{}, err
	}
	c.maybeRestoreTaskActive(ctx, taskID)
	return protocol.WorkerActionResponse{Worker: updated}, nil
}

func (c *Coordinator) RetryWorker(ctx context.Context, taskID, workerID string, req protocol.RetryWorkerRequest) (protocol.WorkerActionResponse, error) {
	defer c.trackConversationWork(taskID)()
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.WorkerActionResponse{}, err
	}
	if task.Status.Terminal() {
		return protocol.WorkerActionResponse{}, protocol.Errorf(protocol.ErrConflict, "cannot retry worker on %s task %q", task.Status, taskID)
	}
	wasCompleted := task.Status == protocol.TaskCompleted
	if wasCompleted {
		snap, rerr := c.ReopenTask(ctx, taskID, protocol.ReopenTaskRequest{Reason: "retry_worker"})
		if rerr != nil {
			return protocol.WorkerActionResponse{}, rerr
		}
		task = snap.Task
	}
	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return protocol.WorkerActionResponse{}, err
	}
	worker, err := c.resolveTargetWorker(ctx, taskID, workerID, "")
	if err != nil {
		return protocol.WorkerActionResponse{}, err
	}
	if wasCompleted && task.Round > 0 && worker.Round < task.Round {
		if uerr := c.store.UpdateWorkerRound(ctx, worker.ID, task.Round); uerr != nil {
			return protocol.WorkerActionResponse{}, uerr
		}
		worker.Round = task.Round
	}

	opts, err := c.resolveProfileOptions(ctx, ws.RootPath, taskID, task.LeadAgent, task.AllowedProfiles)
	if err != nil {
		return protocol.WorkerActionResponse{}, err
	}
	resolved, err := profile.Resolve(opts)
	if err != nil {
		return protocol.WorkerActionResponse{}, err
	}
	prof, err := c.storedSelection(ctx, ws.RootPath, resolved, worker)
	if err != nil {
		return protocol.WorkerActionResponse{}, err
	}

	return c.resumeOrSwitchWorker(ctx, task, ws, worker, prof, strings.TrimSpace(req.Prompt), "retry")
}

func (c *Coordinator) SwitchWorkerProfile(ctx context.Context, taskID, workerID string, req protocol.SwitchProfileRequest) (protocol.WorkerActionResponse, error) {
	defer c.trackConversationWork(taskID)()
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.WorkerActionResponse{}, err
	}
	if task.Status.Terminal() {
		return protocol.WorkerActionResponse{}, protocol.Errorf(protocol.ErrConflict, "cannot switch worker profile on %s task %q", task.Status, taskID)
	}
	wasCompleted := task.Status == protocol.TaskCompleted
	if wasCompleted {
		snap, rerr := c.ReopenTask(ctx, taskID, protocol.ReopenTaskRequest{Reason: "switch_profile"})
		if rerr != nil {
			return protocol.WorkerActionResponse{}, rerr
		}
		task = snap.Task
	}
	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return protocol.WorkerActionResponse{}, err
	}
	worker, err := c.resolveTargetWorker(ctx, taskID, workerID, "")
	if err != nil {
		return protocol.WorkerActionResponse{}, err
	}
	if wasCompleted && task.Round > 0 && worker.Round < task.Round {
		if uerr := c.store.UpdateWorkerRound(ctx, worker.ID, task.Round); uerr != nil {
			return protocol.WorkerActionResponse{}, uerr
		}
		worker.Round = task.Round
	}

	opts, err := c.resolveProfileOptions(ctx, ws.RootPath, taskID, task.LeadAgent, task.AllowedProfiles)
	if err != nil {
		return protocol.WorkerActionResponse{}, err
	}
	resolved, err := profile.Resolve(opts)
	if err != nil {
		return protocol.WorkerActionResponse{}, err
	}
	newProf, err := getAuthorizedProfile(resolved, req.ProfileID)
	if err != nil {
		return protocol.WorkerActionResponse{}, err
	}

	return c.resumeOrSwitchWorker(ctx, task, ws, worker, newProf, "", strings.TrimSpace(req.Reason))
}

func (c *Coordinator) resumeOrSwitchWorker(
	ctx context.Context,
	task protocol.Task,
	ws protocol.Workspace,
	worker protocol.Worker,
	targetProf profile.Profile,
	extraPrompt string,
	reason string,
) (protocol.WorkerActionResponse, error) {
	// Stop any active runner for this worker cleanly before re-opening.
	c.stopWorkerRunner(worker.ID)

	profileChanged := targetProf.ID != worker.ProfileID || targetProf.Agent != worker.Driver
	clearBinding := worker.ForegroundModel != "" && (profileChanged || !isSynthesizedSelf(targetProf))
	if clearBinding {
		worker.ForegroundModel = ""
	}
	// A restored session can retain its last model or thinking level. Clear
	// explicit bindings in a fresh session when switching to a driver default.
	needsDefaultModel := targetProf.Model == "" && (clearBinding || ((targetProf.Agent == protocol.AgentCodex || targetProf.Agent == protocol.AgentPi) && profileChanged))
	needsDefaultThinking := targetProf.Agent == protocol.AgentPi && profileChanged && targetProf.Thinking == ""
	canLoad := targetProf.Agent == worker.Driver && worker.NativeSessionID != "" && !needsDefaultModel && !needsDefaultThinking && !(profileChanged && worker.Model != "")
	handoff := "context_injection"

	c.mu.Lock()
	token := c.workerTokens[worker.ID]
	if token == "" {
		token = generateSecret()
		c.workerTokens[worker.ID] = token
	}
	c.mu.Unlock()

	cwd := worker.WorktreePath
	if cwd == "" {
		cwd = ws.RootPath
	}

	var preOpened WorkerSession
	var resumeID string
	var promptText string

	if c.runtime != nil {
		// Same driver: prefer cross-process session/load first; fall back to
		// context injection if session/load is unsupported or fails.
		if canLoad {
			sess, openErr := c.openSessionForWorker(ctx, worker, targetProf, cwd, worker.NativeSessionID, token)
			if openErr == nil {
				preOpened = sess
				resumeID = sess.NativeSessionID()
				if resumeID == "" {
					resumeID = worker.NativeSessionID
				}
				handoff = "session_load"
				if extraPrompt != "" {
					promptText = extraPrompt
				} else {
					promptText = fmt.Sprintf("Resumed session (%s). Continue your assigned task where you left off.", nonEmpty(reason, "resume"))
				}
			}
		}

		// Cross-profile / cross-driver OR session/load fallback: open fresh session
		// and inject task goal, conventions, key board history, and latest diff!
		if preOpened == nil {
			sess, openErr := c.openSessionForWorker(ctx, worker, targetProf, cwd, "", token)
			if openErr != nil {
				_ = c.setWorkerStatus(ctx, task.ID, worker.ID, protocol.WorkerFailed, openErr.Error())
				return protocol.WorkerActionResponse{}, openErr
			}
			preOpened = sess
			resumeID = sess.NativeSessionID()
			handoff = "context_injection"
			promptText = c.buildHandoffPrompt(ctx, task, ws, worker, targetProf, reason, extraPrompt)
		}
	} else if canLoad {
		handoff = "session_load"
		resumeID = worker.NativeSessionID
	}

	if err := c.store.UpdateWorkerSession(ctx, worker.ID, resumeID, targetProf.ID, targetProf.Agent, worker.ForegroundModel); err != nil {
		if preOpened != nil {
			_ = preOpened.Close()
		}
		return protocol.WorkerActionResponse{}, err
	}

	nextStatus := protocol.WorkerIdle
	if c.runtime != nil {
		nextStatus = protocol.WorkerRunning
	}
	if err := c.setWorkerStatus(ctx, task.ID, worker.ID, nextStatus, ""); err != nil {
		if preOpened != nil {
			_ = preOpened.Close()
		}
		return protocol.WorkerActionResponse{}, err
	}

	updated, err := c.store.GetWorker(ctx, worker.ID)
	if err != nil {
		if preOpened != nil {
			_ = preOpened.Close()
		}
		return protocol.WorkerActionResponse{}, err
	}
	c.touchTaskActivity(task.ID)

	if c.runtime != nil {
		c.launchWorkerRunner(updated, targetProf, resumeID, promptText, 0, preOpened, token)
	}

	return protocol.WorkerActionResponse{
		Worker:  updated,
		Resumed: true,
		Handoff: handoff,
	}, nil
}

// --- Verification & Rework Circuit-Breaker State Machine ---

// SubmitVerify commits a worker's isolated branch (capturing an immutable HEAD
// SHA anchor), records a submit_verify post, and wakes verifier(s).
func (c *Coordinator) SubmitVerify(ctx context.Context, taskID string, req protocol.SubmitVerifyRequest) (protocol.SubmitVerifyResponse, error) {
	defer c.trackConversationWork(taskID)()
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.SubmitVerifyResponse{}, err
	}
	if task.Status.Closed() {
		return protocol.SubmitVerifyResponse{}, protocol.Errorf(protocol.ErrConflict, "cannot submit changes to a %s task", task.Status)
	}
	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return protocol.SubmitVerifyResponse{}, err
	}
	worker, err := c.resolveTargetWorker(ctx, taskID, req.WorkerID, "")
	if err != nil {
		return protocol.SubmitVerifyResponse{}, err
	}

	if worker.Round != task.Round {
		return protocol.SubmitVerifyResponse{}, protocol.NewError(protocol.ErrConflict, "submission belongs to a previous collaboration round")
	}
	posts, err := c.store.ListBoardPosts(ctx, taskID, 0, 0)
	if err != nil {
		return protocol.SubmitVerifyResponse{}, err
	}
	if err := checkSubmissionAssignment(posts, worker.ID, req.AssignmentSeq); err != nil {
		return protocol.SubmitVerifyResponse{}, err
	}

	if req.AssignmentSeq != 0 && len(req.Verifiers) != 0 {
		return protocol.SubmitVerifyResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "omit verifiers on a formal implementation submission; Swarx routes it to the assigned verifier, an available verifier, or the lead")
	}
	// Determine target verifier recipients (normalizing worker IDs -> names and expanding role groups).
	workers, err := c.store.ListWorkers(ctx, taskID)
	if err != nil {
		return protocol.SubmitVerifyResponse{}, err
	}
	workers = currentRoundWorkers(task.Round, workers)
	if err := checkImplementationWorkspace(posts, workers, worker, ws.RootPath, req.AssignmentSeq); err != nil {
		return protocol.SubmitVerifyResponse{}, err
	}
	recipients, err := canonicalizeRecipients(workers, worker.Name, req.Verifiers)
	if err != nil {
		return protocol.SubmitVerifyResponse{}, err
	}
	hasVerifier := len(recipients) > 0
	if !hasVerifier {
		var activeVerifiers []protocol.Worker
		var nonVerifiers []protocol.Worker
		for _, w := range workers {
			if w.Role == protocol.RoleVerifier {
				if w.ID != worker.ID && workerStatusRoutable(w.Status) {
					activeVerifiers = append(activeVerifiers, w)
				}
			} else {
				nonVerifiers = append(nonVerifiers, w)
			}
		}

		// 1) Prefer worker's assigned_verifier if present and not stopped.
		if assigned := strings.TrimPrefix(strings.TrimSpace(worker.AssignedVerifier), "@"); assigned != "" {
			for _, v := range activeVerifiers {
				if v.Name == assigned || v.ID == assigned {
					recipients = []string{v.Name}
					hasVerifier = true
					break
				}
			}
		}
		// 2) Single active verifier -> route directly to it.
		if !hasVerifier && len(activeVerifiers) == 1 {
			recipients = []string{activeVerifiers[0].Name}
			hasVerifier = true
		}
		// 3) Multiple active verifiers -> deterministically pick 1 by worker index in non-verifiers.
		if !hasVerifier && len(activeVerifiers) > 1 {
			idx := 0
			for i, nw := range nonVerifiers {
				if nw.ID == worker.ID {
					idx = i
					break
				}
			}
			chosen := activeVerifiers[idx%len(activeVerifiers)]
			recipients = []string{chosen.Name}
			hasVerifier = true
		}
	}
	if len(recipients) == 0 {
		recipients = []string{protocol.MemberLead}
	}

	handle, err := c.verificationHandle(ctx, worker, ws.RootPath)
	if err != nil {
		return protocol.SubmitVerifyResponse{}, err
	}
	if req.AssignmentSeq > 0 && handle.Shared {
		// This deliverable may own different files from the original spawn brief.
		_, isGit, err := integrationWorkspaceRoot(handle.Path)
		if err != nil {
			return protocol.SubmitVerifyResponse{}, err
		}
		handle.VerifyPaths = nil
		if !isGit {
			handle.VerifyPaths = []string{"."}
		}
	}
	commitMsg := strings.TrimSpace(req.CommitMessage)
	if commitMsg == "" {
		commitMsg = fmt.Sprintf("swarm(%s): %s", worker.Name, truncateOneLine(req.Summary, 72))
	}

	anchor, err := c.worktree.CommitAndAnchor(ctx, ws.RootPath, handle, commitMsg)
	if err != nil {
		return protocol.SubmitVerifyResponse{}, err
	}

	refSHA := strings.TrimSpace(anchor.HeadSHA)
	if refSHA == "" {
		refSHA = strings.TrimSpace(req.RefSHA)
	}
	if refSHA == "" {
		refSHA = worker.HeadSHA
	}
	branchName := anchor.BranchName
	if branchName == "" {
		branchName = worker.BranchName
	}
	baseSHA := anchor.BaseSHA
	if baseSHA == "" {
		baseSHA = worker.BaseSHA
	}

	worker.WorktreePath = handle.Path
	worker.BranchName = branchName
	worker.BaseSHA = baseSHA
	worker.HeadSHA = refSHA
	worker.VerifiedSHA = ""

	meta := map[string]any{
		"author_worker_id":   worker.ID,
		"author_worker_name": worker.Name,
		"branch_name":        branchName,
		"worktree_path":      handle.Path,
	}
	if req.AssignmentSeq > 0 {
		meta["assignment_seq"] = req.AssignmentSeq
	}
	if len(handle.VerifyPaths) > 0 {
		meta["verify_paths"] = handle.VerifyPaths
	}
	if len(anchor.ChangedFiles) > 0 {
		meta["changed_files"] = anchor.ChangedFiles
	}
	if samplePaths := cleanStringList(req.SamplePaths); len(samplePaths) > 0 {
		meta["sample_paths"] = samplePaths
	}
	if verifyCommands := cleanStringList(req.VerifyCommands); len(verifyCommands) > 0 {
		meta["verify_commands"] = verifyCommands
	}
	if anchor.Stat != "" {
		meta["stat"] = anchor.Stat
	}
	patchSummary := nonEmpty(anchor.PatchSummary, req.PatchSummary)
	if patchSummary != "" {
		meta["patch_summary"] = patchSummary
	}

	post, err := c.store.AppendSubmission(ctx, protocol.BoardPost{
		TaskID:     taskID,
		AuthorID:   worker.Name,
		Kind:       protocol.PostSubmitVerify,
		Recipients: recipients,
		RefSHA:     refSHA,
		Body:       strings.TrimSpace(req.Summary),
		Metadata:   meta,
	}, worker, func(workers []protocol.Worker, posts []protocol.BoardPost) error {
		if err := checkSubmissionAssignment(posts, worker.ID, req.AssignmentSeq); err != nil {
			return err
		}
		return checkImplementationWorkspace(posts, currentRoundWorkers(worker.Round, workers), worker, ws.RootPath, req.AssignmentSeq)
	})
	if err != nil {
		return protocol.SubmitVerifyResponse{}, err
	}

	c.mu.Lock()
	delete(c.waitingMerges[taskID], worker.ID)
	c.mu.Unlock()

	c.touchWorkerActivity(taskID, worker.ID, post.CreatedAt, true)
	c.events.PublishStream(protocol.StreamWorkerUpdated, taskID, worker)
	c.events.PublishStream(protocol.StreamBoardPosted, taskID, post)
	c.wakeAddressedWorkers(ctx, taskID, post)

	if !hasVerifier {
		c.publishWaitEvent(ctx, protocol.WaitEvent{
			Type:       protocol.EventReadyForLead,
			TaskID:     taskID,
			Seq:        post.Seq,
			Timestamp:  time.Now().UTC(),
			Summary:    fmt.Sprintf("worker %s submitted changes (no dedicated verifier); ready for lead review", worker.Name),
			WorkerID:   worker.ID,
			WorkerName: worker.Name,
			Post:       &post,
			Ready: &protocol.ReadyForLeadInfo{
				WorkerID:   worker.ID,
				WorkerName: worker.Name,
				BranchName: branchName,
				HeadSHA:    refSHA,
				Merged:     branchName == "",
				Summary:    req.Summary,
				Changed:    anchor.ChangedFiles,
			},
		})
	}

	return protocol.SubmitVerifyResponse{
		Worker: worker,
		RefSHA: refSHA,
		Post:   post,
	}, nil
}

// ReportVerify processes a verifier's pass/fail verdict against an immutable
// commit SHA, automatically waking the original author on failure, tripping
// the rework circuit-breaker at task.ReworkLimit (default 3), and attempting
// authorized merge (or pausing cleanly in waiting_merge) on pass.
func (c *Coordinator) ReportVerify(ctx context.Context, taskID string, req protocol.ReportVerifyRequest) (protocol.ReportVerifyResponse, error) {
	if !req.Result.Valid() {
		return protocol.ReportVerifyResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "result must be 'pass' or 'fail', got %q", req.Result)
	}
	if req.IntegrationSnapshotSeq < 0 {
		return protocol.ReportVerifyResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "integration_snapshot_seq must be positive")
	}
	if req.IntegrationSnapshotSeq > 0 {
		return c.reportIntegrationVerify(ctx, taskID, req)
	}
	if req.SubmitPostSeq < 0 {
		return protocol.ReportVerifyResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "submit_post_seq must be non-negative")
	}
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.ReportVerifyResponse{}, err
	}
	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return protocol.ReportVerifyResponse{}, err
	}
	target, err := c.resolveTargetWorker(ctx, taskID, req.TargetID, "")
	if err != nil {
		return protocol.ReportVerifyResponse{}, err
	}

	verifierAuthor := strings.TrimSpace(req.VerifierID)
	verifierWorkerID := ""
	if verifierAuthor != "" {
		if vw, err := c.resolveTargetWorker(ctx, taskID, verifierAuthor, ""); err == nil {
			if vw.ID == target.ID {
				return protocol.ReportVerifyResponse{}, protocol.Errorf(protocol.ErrForbidden, "worker %q cannot verify its own changes", target.Name)
			}
			if vw.Role != protocol.RoleVerifier {
				return protocol.ReportVerifyResponse{}, protocol.Errorf(protocol.ErrForbidden, "worker %q (role %q) is not authorized to report verification; verifier role required", vw.Name, vw.Role)
			}
			verifierAuthor = vw.Name
			verifierWorkerID = vw.ID
		} else if verifierAuthor == target.ID || verifierAuthor == target.Name {
			return protocol.ReportVerifyResponse{}, protocol.Errorf(protocol.ErrForbidden, "worker %q cannot verify its own changes", target.Name)
		}
	} else {
		verifierAuthor = "verifier"
	}

	// Verify immutable SHA anchor is provided and has not drifted since submit_verify.
	refSHA := strings.TrimSpace(req.RefSHA)
	if refSHA == "" && (target.BranchName != "" || target.HeadSHA != "") {
		return protocol.ReportVerifyResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "ref_sha is required when verifying anchored worker %q", target.Name)
	}
	if target.HeadSHA != "" && refSHA != "" && target.HeadSHA != refSHA {
		return protocol.ReportVerifyResponse{}, protocol.Errorf(protocol.ErrSHADrift, "verification ref_sha %q does not match worker %q head_sha %q", refSHA, target.Name, target.HeadSHA)
	}
	submitSeq := req.SubmitPostSeq
	var submission protocol.BoardPost
	if submitSeq > 0 {
		subPost, err := c.store.GetBoardPost(ctx, taskID, submitSeq)
		if err != nil {
			return protocol.ReportVerifyResponse{}, err
		}
		if subPost.Kind != protocol.PostSubmitVerify {
			return protocol.ReportVerifyResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "board post #%d is %q, expected %q", subPost.Seq, subPost.Kind, protocol.PostSubmitVerify)
		}
		if !submitPostMatchesWorker(subPost, target) {
			return protocol.ReportVerifyResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "submit_verify post #%d does not belong to worker %q", subPost.Seq, target.Name)
		}
		subSHA := strings.TrimSpace(subPost.RefSHA)
		if refSHA != "" && subSHA != "" && subSHA != refSHA {
			return protocol.ReportVerifyResponse{}, protocol.Errorf(protocol.ErrSHADrift, "submit_verify #%d ref_sha %q does not match verification ref_sha %q", subPost.Seq, subSHA, refSHA)
		}
		submission = subPost
	} else {
		posts, err := c.store.ListBoardPosts(ctx, taskID, 0, 0)
		if err != nil {
			return protocol.ReportVerifyResponse{}, err
		}
		for _, p := range slices.Backward(currentRoundPosts(posts)) {
			if p.Kind == protocol.PostSubmitVerify && submitPostMatchesWorker(p, target) && strings.TrimSpace(p.RefSHA) == refSHA {
				submitSeq = p.Seq
				submission = p
				break
			}
		}
	}
	assignmentSeq := keyForSubmission(submission).assignment
	var checkReport func(int, []protocol.Worker, []protocol.BoardPost) error
	if assignmentSeq > 0 {
		checkReport = func(round int, workers []protocol.Worker, posts []protocol.BoardPost) error {
			if target.Round != round {
				return protocol.NewError(protocol.ErrConflict, "submission belongs to a previous collaboration round")
			}
			i := slices.IndexFunc(workers, func(w protocol.Worker) bool { return w.ID == target.ID })
			if i < 0 || !sameWorkerAnchor(target, workers[i]) {
				return protocol.Errorf(protocol.ErrSHADrift, "worker @%s changed while checking submission #%d; read the board and retry", target.Name, submitSeq)
			}
			for _, p := range slices.Backward(currentRoundPosts(posts)) {
				if p.Kind != protocol.PostSubmitVerify || keyForSubmission(p) != keyForSubmission(submission) {
					continue
				}
				if p.Seq != submitSeq {
					break
				}
				if req.Result == protocol.VerifyFail {
					return checkImplementationWorkspace(posts, currentRoundWorkers(round, workers), target, ws.RootPath, assignmentSeq)
				}
				if latestSubmissionVerdict(posts, submission, target.ID, target.Name).Kind == protocol.PostVerifyFail {
					return protocol.Errorf(protocol.ErrConflict, "submission #%d was rejected; @%s must resubmit assignment #%d before it can pass", submitSeq, target.Name, assignmentSeq)
				}
				return nil
			}
			return protocol.Errorf(protocol.ErrConflict, "submission #%d is no longer the current delivery for assignment #%d; read the board and verify its latest submission", submitSeq, assignmentSeq)
		}
	}

	if refSHA != "" {
		handle, err := c.submissionVerificationHandle(ctx, target, ws.RootPath, submitSeq)
		if err != nil {
			return protocol.ReportVerifyResponse{}, err
		}
		if err := c.worktree.VerifyAnchor(ctx, ws.RootPath, handle, refSHA); err != nil {
			return protocol.ReportVerifyResponse{}, err
		}
	}

	if verifierWorkerID != "" {
		c.touchWorkerActivity(taskID, verifierWorkerID, time.Now().UTC(), true)
	} else {
		c.touchTaskActivity(taskID)
	}

	if req.Result == protocol.VerifyFail {
		limit := task.ReworkLimit
		if limit <= 0 {
			limit = protocol.DefaultReworkLimit
		}

		bodyParts := []string{strings.TrimSpace(req.Summary)}
		if len(req.FailedTests) > 0 {
			bodyParts = append(bodyParts, "Failed tests: "+strings.Join(req.FailedTests, ", "))
		}
		if strings.TrimSpace(req.ReproSteps) != "" {
			bodyParts = append(bodyParts, "Repro steps: "+strings.TrimSpace(req.ReproSteps))
		}
		failBody := strings.Join(bodyParts, "\n")

		meta := map[string]any{
			"target_worker_id":   target.ID,
			"target_worker_name": target.Name,
			"rework_limit":       limit,
		}
		if submitSeq > 0 {
			meta["submit_post_seq"] = submitSeq
		}
		if assignmentSeq > 0 {
			meta["assignment_seq"] = assignmentSeq
		}
		if len(req.FailedTests) > 0 {
			meta["failed_tests"] = req.FailedTests
		}
		if strings.TrimSpace(req.ReproSteps) != "" {
			meta["repro_steps"] = strings.TrimSpace(req.ReproSteps)
		}

		failPost, reworkCount, err := c.store.AppendVerificationReport(ctx, target.ID, protocol.BoardPost{
			TaskID:     taskID,
			AuthorID:   verifierAuthor,
			Kind:       protocol.PostVerifyFail,
			Recipients: []string{target.Name},
			RefSHA:     refSHA,
			Body:       failBody,
			Metadata:   meta,
		}, checkReport)
		if err != nil {
			return protocol.ReportVerifyResponse{}, err
		}
		c.mu.Lock()
		delete(c.waitingMerges[taskID], target.ID)
		c.mu.Unlock()
		c.events.PublishStream(protocol.StreamBoardPosted, taskID, failPost)
		if updatedTarget, gerr := c.store.GetWorker(ctx, target.ID); gerr == nil {
			c.events.PublishStream(protocol.StreamWorkerUpdated, taskID, updatedTarget)
		}

		if reworkCount >= limit {
			escBody := fmt.Sprintf("Rework circuit breaker tripped for worker %s (%d/%d failures on %s).\nLatest failure:\n%s",
				target.Name, reworkCount, limit, nonEmpty(refSHA, "workspace"), failBody)
			escPost, err := c.store.AppendBoardPost(ctx, protocol.BoardPost{
				TaskID:     taskID,
				AuthorID:   verifierAuthor,
				Kind:       protocol.PostEscalation,
				Recipients: []string{protocol.MemberLead},
				RefSHA:     refSHA,
				Body:       escBody,
				Metadata:   failPost.Metadata,
			})
			if err != nil {
				return protocol.ReportVerifyResponse{}, err
			}
			_ = c.setTaskStatus(ctx, taskID, protocol.TaskWaitingConfirmation)
			c.events.PublishStream(protocol.StreamBoardPosted, taskID, escPost)
			c.publishWaitEvent(ctx, protocol.WaitEvent{
				Type:       protocol.EventReworkEscalated,
				TaskID:     taskID,
				Seq:        escPost.Seq,
				Timestamp:  time.Now().UTC(),
				Summary:    fmt.Sprintf("worker %s hit rework limit (%d/%d); escalated to lead", target.Name, reworkCount, limit),
				WorkerID:   target.ID,
				WorkerName: target.Name,
				Post:       &escPost,
				Rework: &protocol.ReworkEscalationInfo{
					WorkerID:       target.ID,
					WorkerName:     target.Name,
					ReworkCount:    reworkCount,
					ReworkLimit:    limit,
					LastRefSHA:     refSHA,
					LastFailure:    failBody,
					VerifierName:   verifierAuthor,
					EscalationPost: escPost.Seq,
				},
			})

			return protocol.ReportVerifyResponse{
				Post:       escPost,
				Escalated:  true,
				ReworkNum:  reworkCount,
				TaskStatus: protocol.TaskWaitingConfirmation,
			}, nil
		}

		if task.Status == protocol.TaskWaitingMerge {
			c.maybeRestoreTaskActive(ctx, taskID)
			if updatedTask, err := c.store.GetTask(ctx, taskID); err == nil {
				task = updatedTask
			}
		}

		// Below circuit-breaker limit: automatically wake original author!
		c.wakeAddressedWorkers(ctx, taskID, failPost)

		return protocol.ReportVerifyResponse{
			Post:       failPost,
			Escalated:  false,
			ReworkNum:  reworkCount,
			TaskStatus: task.Status,
		}, nil
	}

	passMeta := map[string]any{
		"target_worker_id":   target.ID,
		"target_worker_name": target.Name,
		"branch_name":        target.BranchName,
	}
	if submitSeq > 0 {
		passMeta["submit_post_seq"] = submitSeq
	}
	if assignmentSeq > 0 {
		passMeta["assignment_seq"] = assignmentSeq
	}
	passPost, _, err := c.store.AppendVerificationReport(ctx, target.ID, protocol.BoardPost{
		TaskID:     taskID,
		AuthorID:   verifierAuthor,
		Kind:       protocol.PostVerifyPass,
		Recipients: []string{protocol.MemberLead},
		RefSHA:     refSHA,
		Body:       strings.TrimSpace(req.Summary),
		Metadata:   passMeta,
	}, checkReport)
	if err != nil {
		return protocol.ReportVerifyResponse{}, err
	}
	if updatedTarget, err := c.store.GetWorker(ctx, target.ID); err == nil {
		c.events.PublishStream(protocol.StreamWorkerUpdated, taskID, updatedTarget)
	}
	c.events.PublishStream(protocol.StreamBoardPosted, taskID, passPost)

	if target.BranchName != "" {
		// Isolated worktree branch: attempt authorized lead merge (which safely
		// pauses in waiting_merge with MergeConflictInfo if unauthorized,
		// conflicted, dirty, or drifted).
		mergeResp, merr := c.MergeWorker(ctx, taskID, protocol.MergeRequest{
			WorkerID:    target.ID,
			ExpectedSHA: refSHA,
			Actor:       protocol.MemberLead,
		})
		if merr != nil {
			return protocol.ReportVerifyResponse{}, merr
		}
		return protocol.ReportVerifyResponse{
			Post:       passPost,
			Escalated:  false,
			TaskStatus: mergeResp.TaskStatus,
		}, nil
	}

	// Shared workspace: verification passed -> immediately ready for lead!
	c.publishWaitEvent(ctx, protocol.WaitEvent{
		Type:       protocol.EventReadyForLead,
		TaskID:     taskID,
		Seq:        passPost.Seq,
		Timestamp:  time.Now().UTC(),
		Summary:    fmt.Sprintf("verification passed for %s (%s); ready for lead final review", target.Name, nonEmpty(refSHA, "shared workspace")),
		WorkerID:   target.ID,
		WorkerName: target.Name,
		Post:       &passPost,
		Ready: &protocol.ReadyForLeadInfo{
			WorkerID:   target.ID,
			WorkerName: target.Name,
			HeadSHA:    refSHA,
			Merged:     true,
			Summary:    req.Summary,
		},
	})

	return protocol.ReportVerifyResponse{
		Post:       passPost,
		Escalated:  false,
		TaskStatus: task.Status,
	}, nil
}

// --- Clarifications ---

// AskLead raises a design/business clarification question to @lead, moves ONLY
// the asking worker to waiting_clarification, and emits clarification_requested
// to swarm_wait and SSE.
func (c *Coordinator) AskLead(ctx context.Context, taskID string, req protocol.AskLeadRequest) (protocol.PostMessageResponse, error) {
	if strings.TrimSpace(req.Question) == "" {
		return protocol.PostMessageResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "question is required")
	}
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.PostMessageResponse{}, err
	}
	worker, err := c.resolveTargetWorker(ctx, taskID, req.WorkerID, "")
	if err != nil {
		return protocol.PostMessageResponse{}, err
	}

	var bodyParts []string
	bodyParts = append(bodyParts, strings.TrimSpace(req.Question))
	if len(req.Options) > 0 {
		bodyParts = append(bodyParts, "Options: "+strings.Join(req.Options, " | "))
	}
	if strings.TrimSpace(req.Context) != "" {
		bodyParts = append(bodyParts, "Context: "+strings.TrimSpace(req.Context))
	}

	meta := map[string]any{
		"worker_id":   worker.ID,
		"worker_name": worker.Name,
	}
	if len(req.Options) > 0 {
		meta["options"] = req.Options
	}
	if strings.TrimSpace(req.Context) != "" {
		meta["context"] = strings.TrimSpace(req.Context)
	}

	post, err := c.store.AppendBoardPost(ctx, protocol.BoardPost{
		TaskID:     taskID,
		AuthorID:   worker.Name,
		Kind:       protocol.PostClarification,
		Recipients: []string{protocol.MemberLead},
		Body:       strings.Join(bodyParts, "\n"),
		Metadata:   meta,
	})
	if err != nil {
		return protocol.PostMessageResponse{}, err
	}

	_ = c.setWorkerStatus(ctx, taskID, worker.ID, protocol.WorkerWaitingClarification, "")
	if task.Status == protocol.TaskActive {
		_ = c.setTaskStatus(ctx, taskID, protocol.TaskWaitingConfirmation)
	}

	c.touchWorkerActivity(taskID, worker.ID, post.CreatedAt, true)
	c.events.PublishStream(protocol.StreamBoardPosted, taskID, post)
	c.publishWaitEvent(ctx, protocol.WaitEvent{
		Type:       protocol.EventClarificationRequested,
		TaskID:     taskID,
		Seq:        post.Seq,
		Timestamp:  time.Now().UTC(),
		Summary:    fmt.Sprintf("worker %s asked @lead: %s", worker.Name, truncateOneLine(req.Question, 100)),
		WorkerID:   worker.ID,
		WorkerName: worker.Name,
		Post:       &post,
	})

	return protocol.PostMessageResponse{Post: post}, nil
}

// ReplyClarification records the answer and wakes a blocked worker once all of
// that worker's pending questions have been answered.
func (c *Coordinator) ReplyClarification(ctx context.Context, taskID string, req protocol.ReplyRequest) (protocol.PostMessageResponse, error) {
	if strings.TrimSpace(req.Body) == "" {
		return protocol.PostMessageResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "reply body is required")
	}
	if _, err := c.store.GetTask(ctx, taskID); err != nil {
		return protocol.PostMessageResponse{}, err
	}
	author := strings.TrimSpace(req.AuthorID)
	if author == "" {
		author = protocol.MemberLead
	}
	if author != protocol.MemberLead && author != protocol.MemberUser {
		return protocol.PostMessageResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "clarification reply author must be lead or user")
	}
	if req.ReplyToSeq < 0 {
		return protocol.PostMessageResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "reply_to_seq must be positive")
	}

	var target protocol.Worker
	var err error
	var question protocol.BoardPost
	if req.ReplyToSeq > 0 {
		question, err = c.store.GetBoardPost(ctx, taskID, req.ReplyToSeq)
		if err != nil {
			return protocol.PostMessageResponse{}, err
		}
		if question.Kind != protocol.PostClarification {
			return protocol.PostMessageResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "board post #%d is not a clarification", question.Seq)
		}
	}
	if strings.TrimSpace(req.WorkerID) != "" || strings.TrimSpace(req.WorkerName) != "" {
		target, err = c.resolveTargetWorker(ctx, taskID, req.WorkerID, req.WorkerName)
		if err != nil {
			return protocol.PostMessageResponse{}, err
		}
	} else if question.Seq > 0 {
		target, err = c.resolveTargetWorker(ctx, taskID, question.AuthorID, "")
		if err != nil {
			return protocol.PostMessageResponse{}, err
		}
	} else {
		// Fall back to the single worker currently waiting for clarification.
		workers, lerr := c.store.ListWorkers(ctx, taskID)
		if lerr != nil {
			return protocol.PostMessageResponse{}, lerr
		}
		var waiting []protocol.Worker
		for _, w := range workers {
			if w.Status == protocol.WorkerWaitingClarification {
				waiting = append(waiting, w)
			}
		}
		if len(waiting) == 1 {
			target = waiting[0]
		} else {
			return protocol.PostMessageResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "worker_id, worker_name, or reply_to_seq is required")
		}
	}

	if question.Seq > 0 && !clarificationMatchesWorker(question, target.ID, target.Name) {
		return protocol.PostMessageResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "clarification #%d belongs to another worker", question.Seq)
	}
	meta := map[string]any{
		"target_worker_id":   target.ID,
		"target_worker_name": target.Name,
	}
	if req.ReplyToSeq > 0 {
		meta["reply_to_seq"] = req.ReplyToSeq
	}

	post, err := c.store.AppendBoardPost(ctx, protocol.BoardPost{
		TaskID:     taskID,
		AuthorID:   author,
		Kind:       protocol.PostReply,
		Recipients: []string{target.Name},
		Body:       strings.TrimSpace(req.Body),
		Metadata:   meta,
	})
	if err != nil {
		return protocol.PostMessageResponse{}, err
	}

	pending, err := c.workerHasPendingClarifications(ctx, taskID, target.ID, target.Name)
	canResume := err == nil && !pending
	if canResume {
		if target.Status == protocol.WorkerWaitingClarification {
			_ = c.setWorkerStatus(ctx, taskID, target.ID, protocol.WorkerIdle, "")
		}
		c.maybeRestoreTaskActive(ctx, taskID)
	}
	c.touchTaskActivity(taskID)
	c.events.PublishStream(protocol.StreamBoardPosted, taskID, post)
	if canResume {
		c.wakeAddressedWorkers(ctx, taskID, post)
	}

	return protocol.PostMessageResponse{Post: post}, nil
}

// --- Background Worker Runner & Anti-Duplicate Wakeup ---

func (c *Coordinator) launchWorkerRunner(
	worker protocol.Worker,
	prof profile.Profile,
	resumeID string,
	initPrompt string,
	initBriefSeq int64,
	preOpened WorkerSession,
	token string,
) {
	rctx, cancel := context.WithCancel(context.Background())
	runner := &workerRunner{
		coord:                   c,
		taskID:                  worker.TaskID,
		workerID:                worker.ID,
		name:                    worker.Name,
		ctx:                     rctx,
		cancel:                  cancel,
		wakeCh:                  make(chan struct{}, 1),
		done:                    make(chan struct{}),
		session:                 preOpened,
		initPrompt:              initPrompt,
		initBriefSeq:            initBriefSeq,
		profile:                 prof,
		resumeID:                resumeID,
		workingDir:              worker.WorktreePath,
		workerToken:             token,
		needsVerificationOutput: worker.Role == protocol.RoleVerifier && worker.BranchName == "",
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		cancel()
		if preOpened != nil {
			_ = preOpened.Close()
		}
		close(runner.done)
		return
	}
	old := c.runners[worker.ID]
	c.runners[worker.ID] = runner
	c.mu.Unlock()

	if old != nil {
		old.stop()
	}

	c.wg.Add(1)
	go runner.run()
}

func (c *Coordinator) stopWorkerRunner(workerID string) {
	c.mu.Lock()
	r, ok := c.runners[workerID]
	if ok {
		delete(c.runners, workerID)
	}
	c.mu.Unlock()
	if ok && r != nil {
		r.stop()
	}
}

func (c *Coordinator) stopAllTaskWorkers(ctx context.Context, taskID string) {
	workers, err := c.store.ListWorkers(ctx, taskID)
	if err != nil {
		return
	}
	for _, w := range workers {
		c.stopWorkerRunner(w.ID)
		if w.Status.Active() || w.Status.Blocked() {
			_ = c.setWorkerStatus(ctx, taskID, w.ID, protocol.WorkerStopped, "task ended")
		}
	}
}

func (c *Coordinator) openSessionForWorker(
	ctx context.Context,
	worker protocol.Worker,
	prof profile.Profile,
	cwd string,
	resumeSessionID string,
	workerToken string,
) (WorkerSession, error) {
	var mcpServers []MCPServerConfig
	if c.cfg.WorkerMCPConfig != nil {
		mcpServers = c.cfg.WorkerMCPConfig(worker.TaskID, worker.ID, workerToken)
	}
	return c.runtime.OpenSession(ctx, SessionConfig{
		TaskID:          worker.TaskID,
		WorkerID:        worker.ID,
		WorkerName:      worker.Name,
		Profile:         prof,
		ForegroundModel: worker.ForegroundModel,
		Cwd:             cwd,
		OnCatalog:       func(entry protocol.ModelCatalog) error { return c.saveCatalog(ctx, filepath.Clean(cwd), entry) },
		ResumeSessionID: resumeSessionID,
		MCPServers:      mcpServers,
		OnActivity: func(ev protocol.WorkerActivityEvent) {
			if ev.TaskID == "" {
				ev.TaskID = worker.TaskID
			}
			if ev.WorkerID == "" {
				ev.WorkerID = worker.ID
			}
			if ev.WorkerName == "" {
				ev.WorkerName = worker.Name
			}
			if ev.Timestamp.IsZero() {
				ev.Timestamp = time.Now().UTC()
			}
			c.touchWorkerActivity(worker.TaskID, worker.ID, ev.Timestamp, !isStreamingChunkActivity(ev.Kind))
			c.recordWorkerActivity(worker.TaskID, ev)
			c.events.PublishStream(protocol.StreamWorkerActivity, worker.TaskID, ev)
		},
		OnPermission: func(pctx context.Context, prompt PermissionPrompt) (bool, error) {
			perm, err := c.EvaluateWorkerPermission(pctx, worker.TaskID, worker.ID, prompt)
			if err != nil {
				return false, err
			}
			return perm.Decision == protocol.DecisionAllow, nil
		},
	})
}

// The buffered signal also covers posts arriving between the board check and parking.
func (r *workerRunner) waitForWake() {
	select {
	case <-r.wakeCh:
	case <-r.ctx.Done():
	}
}

func (r *workerRunner) run() {
	defer r.coord.wg.Done()
	defer close(r.done)
	defer func() {
		r.mu.Lock()
		sess := r.session
		r.session = nil
		r.mu.Unlock()
		if sess != nil {
			_ = sess.Close()
		}
		r.coord.mu.Lock()
		if cur, ok := r.coord.runners[r.workerID]; ok && cur == r {
			delete(r.coord.runners, r.workerID)
		}
		r.coord.mu.Unlock()
	}()

	// Open session lazily if not pre-opened by SwitchWorkerProfile/RetryWorker.
	r.mu.Lock()
	sess := r.session
	r.mu.Unlock()

	if sess == nil {
		w, err := r.coord.store.GetWorker(r.ctx, r.workerID)
		if err != nil {
			return
		}
		opened, err := r.coord.openSessionForWorker(r.ctx, w, r.profile, r.workingDir, r.resumeID, r.workerToken)
		if err != nil {
			if r.ctx.Err() != nil {
				return
			}
			r.handleTurnError(err)
			return
		}
		r.mu.Lock()
		r.session = opened
		sess = opened
		r.mu.Unlock()

		if nativeID := opened.NativeSessionID(); nativeID != "" {
			_ = r.coord.store.UpdateWorkerSession(context.Background(), r.workerID, nativeID, r.profile.ID, r.profile.Agent, w.ForegroundModel)
		}
	}

	firstTurn := true
	for {
		if r.ctx.Err() != nil {
			return
		}

		// A notification can already be buffered when the worker asks a question.
		// Check before reading the board so the resumed prompt includes the final reply.
		if !firstTurn {
			pending, err := r.coord.workerHasPendingClarifications(r.ctx, r.taskID, r.workerID, r.name)
			if err != nil {
				if r.ctx.Err() == nil {
					r.handleTurnError(err)
				}
				return
			}
			if pending {
				r.waitForWake()
				continue
			}
		}

		posts, err := r.coord.store.ListUnprocessedAddressedPosts(r.ctx, r.taskID, r.name)
		if err != nil {
			if r.ctx.Err() != nil {
				return
			}
			r.handleTurnError(err)
			return
		}

		var promptText string
		var maxSeq int64
		if len(posts) > 0 {
			maxSeq = posts[len(posts)-1].Seq
			_, _ = r.coord.store.MarkRead(r.ctx, r.taskID, r.name, maxSeq)
		}

		if firstTurn && strings.TrimSpace(r.initPrompt) != "" {
			firstTurn = false
			promptText = r.initPrompt
			// Append EVERY unprocessed post not already embedded as r.initBriefSeq
			// so prior @all posts and pending verify_fail/reply posts on resume
			// are NEVER silently dropped and marked processed.
			var extraPosts []protocol.BoardPost
			for _, p := range posts {
				if r.initBriefSeq > 0 && p.Seq == r.initBriefSeq {
					continue
				}
				extraPosts = append(extraPosts, p)
			}
			if len(extraPosts) > 0 {
				promptText += "\n\nAdditional messages:\n" + formatPostsForPrompt(extraPosts)
			}
		} else {
			firstTurn = false
			if len(posts) == 0 {
				// Nothing pending: park without consuming tokens until woken.
				r.waitForWake()
				continue
			}
			promptText = formatPostsForPrompt(posts)
		}

		if r.needsVerificationOutput {
			dir, err := worktree.NewVerificationOutput(r.workingDir)
			if err != nil {
				r.handleTurnError(err)
				return
			}
			_ = r.coord.store.UpdateWorkerVerificationOutputDir(context.Background(), r.workerID, dir)
			promptText += fmt.Sprintf("\n\nVerification output directory: %q. Write temporary check scripts, screenshots and logs there (it is cleaned up on normal task completion; copy any requested deliverables to their target path). Include the paths of retained evidence in your report. Changes to deliverable source, dependencies or committed tests require a fresh submission before acceptance.", dir)
			r.needsVerificationOutput = false
		}

		r.coord.touchWorkerActivity(r.taskID, r.workerID, time.Now().UTC(), true)
		if err := r.coord.setWorkerStatus(r.ctx, r.taskID, r.workerID, protocol.WorkerRunning, ""); err != nil {
			r.handleTurnError(err)
			return
		}

		_, err = sess.Prompt(r.ctx, promptText)
		if err != nil {
			if r.ctx.Err() != nil {
				return
			}
			r.handleTurnError(err)
			return
		}

		// Mark posts processed ONLY after the turn completes so crashes/errors
		// do not lose unprocessed wakeups, and completed posts never re-wake!
		if maxSeq > 0 {
			_, _ = r.coord.store.MarkProcessed(context.Background(), r.taskID, r.name, maxSeq)
		}

		r.coord.touchWorkerActivity(r.taskID, r.workerID, time.Now().UTC(), true)
		// Only transition to idle if the worker wasn't paused for clarification
		// or stopped externally during its turn.
		if w, gerr := r.coord.store.GetWorker(context.Background(), r.workerID); gerr == nil {
			if w.Status == protocol.WorkerRunning || w.Status == protocol.WorkerStarting {
				_ = r.coord.setWorkerStatus(context.Background(), r.taskID, r.workerID, protocol.WorkerIdle, "")
			}
		}
	}
}

func (r *workerRunner) handleTurnError(err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	status := protocol.WorkerFailed
	if protocol.IsCode(err, protocol.ErrQuotaExhausted) {
		status = protocol.WorkerQuotaExhausted
	}
	_ = r.coord.setWorkerStatus(context.Background(), r.taskID, r.workerID, status, err.Error())
}

// wakeAddressedWorkers wakes any worker in taskID that has unprocessed posts
// addressed to it (or @all), preventing duplicate wakeups via member_cursors.
// Workers without a live runner are revived asynchronously when appropriate:
// stopped/quota_exhausted only on direct @name mentions (not @all), and
// idle/running on any addressed post (waiting_clarification resumes only via
// ReplyClarification once all pending clarifications are answered).
func (c *Coordinator) wakeAddressedWorkers(ctx context.Context, taskID string, post protocol.BoardPost) {
	if len(post.Recipients) == 0 {
		return
	}
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil || task.Status.Closed() {
		return
	}
	workers, err := c.store.ListWorkers(ctx, taskID)
	if err != nil {
		return
	}
	for _, w := range currentRoundWorkers(task.Round, workers) {
		if !hasDirectRecipient(post.Recipients, protocol.MemberAll) && !hasDirectRecipient(post.Recipients, w.Name) {
			continue
		}
		if w.Name == post.AuthorID || w.ID == post.AuthorID {
			continue
		}
		if w.Status == protocol.WorkerFailed || w.Status == protocol.WorkerWaitingClarification {
			continue
		}
		unprocessed, err := c.store.ListUnprocessedAddressedPosts(ctx, taskID, w.Name)
		if err != nil || len(unprocessed) == 0 {
			continue
		}
		c.mu.Lock()
		runner, ok := c.runners[w.ID]
		c.mu.Unlock()
		if ok && runner != nil {
			runner.wake()
			continue
		}
		switch w.Status {
		case protocol.WorkerStopped, protocol.WorkerQuotaExhausted:
			if hasDirectRecipient(post.Recipients, w.Name) {
				c.reviveWorkerAsync(taskID, w.ID, "mentioned_on_board")
			}
		case protocol.WorkerIdle, protocol.WorkerRunning:
			c.reviveWorkerAsync(taskID, w.ID, "addressed_on_board")
		}
	}
}

func (c *Coordinator) reviveWorkerAsync(taskID, workerID, reason string) {
	if c.runtime == nil || taskID == "" || workerID == "" {
		return
	}
	c.mu.Lock()
	if c.closed || c.reviving[workerID] || c.runners[workerID] != nil {
		c.mu.Unlock()
		return
	}
	c.reviving[workerID] = true
	c.wg.Add(1)
	c.mu.Unlock()

	go func() {
		defer c.wg.Done()
		defer func() {
			c.mu.Lock()
			delete(c.reviving, workerID)
			c.mu.Unlock()
		}()
		rctx, cancel := context.WithTimeout(c.baseCtx, 30*time.Second)
		defer cancel()
		_ = c.reviveWorker(rctx, taskID, workerID, reason)
	}()
}

func (c *Coordinator) reviveWorker(ctx context.Context, taskID, workerID, reason string) error {
	defer c.trackConversationWork(taskID)()
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil || task.Status.Closed() {
		return err
	}
	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return err
	}
	worker, err := c.resolveTargetWorker(ctx, taskID, workerID, "")
	if err != nil {
		return err
	}
	opts, err := c.resolveProfileOptions(ctx, ws.RootPath, taskID, task.LeadAgent, task.AllowedProfiles)
	if err != nil {
		return err
	}
	resolved, err := profile.Resolve(opts)
	if err != nil {
		return err
	}
	prof, err := c.storedSelection(ctx, ws.RootPath, resolved, worker)
	if err != nil {
		return err
	}
	_, err = c.resumeOrSwitchWorker(ctx, task, ws, worker, prof, "", nonEmpty(reason, "revive"))
	return err
}

// --- Prompt & Context Handoff Builders ---

func submitPostMatchesWorker(post protocol.BoardPost, target protocol.Worker) bool {
	authorID := metaString(post.Metadata, "author_worker_id")
	authorName := metaString(post.Metadata, "author_worker_name")
	if authorID != "" && authorID != target.ID {
		return false
	}
	if authorName != "" && authorName != target.Name {
		return false
	}
	if authorID == "" && authorName == "" {
		return post.AuthorID == target.Name || post.AuthorID == target.ID
	}
	return true
}

const integrationHandoff = "- For a shared-workspace integration assignment (Git or non-Git directory), read the named submissions and call worker_integration_snapshot with their covered_submit_seqs before running tests. Include any extra Git-ignored or newly built integration outputs through verify_paths. Run tests against the snapshot's worktree_path, then use worker_report_verify with integration_snapshot_seq, result, and summary. If the snapshot has drifted, take a new snapshot and rerun the tests. This is the entire handoff for an integration assignment.\n"

const reviewAssignmentHandoff = "- For a board post of kind assignment with assignment_type=review, inspect the changes and run the requested checks in its worktree_path, which is the foreground task workspace. Report with worker_post using the assignment's #seq as assignment_seq, result set to pass or fail, and body summarizing your evidence. Swarx routes the verdict to lead. On recheck, keep assignment_seq and use the recheck post's #seq as review_seq. Review the version referenced by the assignment or recheck. If the workspace has changed, ask lead for a new recheck before reporting.\n"

func buildInitialWorkerPrompt(task protocol.Task, worker protocol.Worker, brief protocol.BoardPost, roster []protocol.Worker) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are background worker @%s (role: %s) in Swarx task %q.\n", worker.Name, worker.Role, task.Title)
	if task.Goal != "" {
		fmt.Fprintf(&b, "Task Goal: %s\n", task.Goal)
	}
	if len(task.Conventions) > 0 {
		b.WriteString("Conventions:\n")
		for _, conv := range task.Conventions {
			fmt.Fprintf(&b, "- %s\n", conv)
		}
	}
	if worker.BranchName != "" {
		fmt.Fprintf(&b, "Workspace: isolated git worktree %s (branch %s).\n", worker.WorktreePath, worker.BranchName)
	} else {
		fmt.Fprintf(&b, "Workspace: shared directory %s.\n", worker.WorktreePath)
		if paths := metaStringSlice(brief.Metadata, "verify_paths"); len(paths) > 0 {
			fmt.Fprintf(&b, "Verification inputs: %q\n", paths)
		}
	}
	if worker.AssignedVerifier != "" {
		fmt.Fprintf(&b, "Assigned Verifier: @%s\n", worker.AssignedVerifier)
	}

	b.WriteString("\nTeam Roster:\n")
	b.WriteString("- @lead (coordinator)\n")
	roster = currentRoundWorkers(task.Round, roster)
	if len(roster) == 0 {
		roster = []protocol.Worker{worker}
	}
	for _, m := range roster {
		selfMark := ""
		if m.ID == worker.ID || m.Name == worker.Name {
			selfMark = " [you]"
		}
		if m.AssignedVerifier != "" {
			fmt.Fprintf(&b, "- @%s (role: %s, status: %s, paired_verifier: @%s)%s\n", m.Name, m.Role, m.Status, m.AssignedVerifier, selfMark)
		} else {
			fmt.Fprintf(&b, "- @%s (role: %s, status: %s)%s\n", m.Name, m.Role, m.Status, selfMark)
		}
	}

	b.WriteString("\nWorker MCP Tools (do NOT spawn private subagents; some runtimes expose these with a server prefix such as mcp__swarx__worker_*):\n")
	b.WriteString("- worker_post: post coordination messages, replies, or formal verdicts on review assignments.\n")
	b.WriteString("- worker_submit_verify: commit/anchor your work and request verification (include sample_paths and verify_commands when applicable).\n")
	b.WriteString("- worker_report_verify: (verifier role only) report pass or fail for an individual submission or an integration snapshot.\n")
	b.WriteString("- worker_ask_lead: ask @lead for clarification when blocked on requirements or design.\n")
	b.WriteString("- worker_read_board: read board history via since_seq/limit or targeted seqs (use seqs to inspect specific #seq posts without advancing your unread cursor).\n")
	b.WriteString("- worker_diff: inspect branch/worktree diffs.\n")

	b.WriteString("\nMessaging & Cost Discipline:\n")
	b.WriteString("- For ordinary worker_post messages, only recipients controls routing. Body @names are plain text. Omit recipients for a board-only note.\n")
	b.WriteString("- When another actor must finish work first, agree who will address you on completion and return from this turn. An addressed board post wakes you; do not sleep or poll the workspace for a handoff.\n")
	b.WriteString("- Do NOT use @all for progress updates or routine chatter.\n")
	b.WriteString("- Do NOT send greetings, acknowledgements, or \"on it\" replies; post only actionable results or blockers.\n")
	b.WriteString("- Address ONLY the next actor who must act next.\n")
	b.WriteString("- Address @lead ONLY when delivering final work with no dedicated verifier, or when blocked/escalating.\n")
	b.WriteString("- Refer to earlier posts by #seq (e.g. #4) rather than quoting them; fetch missing old posts with worker_read_board(seqs=[...]).\n")

	b.WriteString("\nHandoff Workflow:\n")
	b.WriteString(reviewAssignmentHandoff)
	if worker.Role == protocol.RoleVerifier {
		if worker.BranchName == "" {
			b.WriteString(integrationHandoff)
		}
		b.WriteString("- For an individual verification assignment, inspect the submitted worktree_path, ref_sha, sample_paths, verify_commands, and #seq from wakeup messages (or use worker_diff / worker_read_board).\n")
		b.WriteString("- Run independent verification in the submitted worktree/workspace.\n")
		b.WriteString("- Report your verdict via worker_report_verify (passing target_id, ref_sha, submit_post_seq, result, summary, and failed_tests/repro_steps on fail).\n")
		b.WriteString("- The runtime wakes the author on fail and handles merge/lead notification on pass; do not add extra @ chatter afterwards.\n\n")
	} else {
		b.WriteString("- For implementation work, make the changes and run local tests in your workspace.\n")
		b.WriteString("- When ready for review, call worker_submit_verify with summary (and sample_paths / verify_commands when useful for reproduction).\n")
		b.WriteString("- If verification fails, fix the reported issues and call worker_submit_verify again; if blocked on decisions, call worker_ask_lead.\n")
		b.WriteString("- Notify @lead directly ONLY if there is no verifier on the team or you hit a blocker.\n\n")
	}

	fmt.Fprintf(&b, "Assignment (#%d):\n%s\n", brief.Seq, brief.Body)
	return b.String()
}

func (c *Coordinator) buildHandoffPrompt(
	ctx context.Context,
	task protocol.Task,
	ws protocol.Workspace,
	worker protocol.Worker,
	newProf profile.Profile,
	reason string,
	extraPrompt string,
) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Context handoff for worker @%s (role: %s) continuing on profile %q (agent: %s).\n", worker.Name, worker.Role, newProf.ID, newProf.Agent)
	if reason != "" {
		fmt.Fprintf(&b, "Handoff reason: %s\n", reason)
	}
	if worker.LastError != "" {
		fmt.Fprintf(&b, "Previous error: %s\n", worker.LastError)
	}
	fmt.Fprintf(&b, "Task: %s\nGoal: %s\n", task.Title, task.Goal)
	if len(task.Conventions) > 0 {
		b.WriteString("Conventions:\n")
		for _, conv := range task.Conventions {
			fmt.Fprintf(&b, "- %s\n", conv)
		}
	}
	if worker.BranchName != "" {
		fmt.Fprintf(&b, "Worktree: %s (branch %s, head %s)\n", worker.WorktreePath, worker.BranchName, worker.HeadSHA)
	} else if worker.Role == protocol.RoleVerifier {
		b.WriteString(integrationHandoff)
	}

	b.WriteString("For ordinary worker_post messages, set recipients to wake only the next actor. Body @names are plain text.\n")
	b.WriteString(reviewAssignmentHandoff)

	if worker.Round == task.Round || worker.Round <= 0 || task.Round <= 0 {
		if posts, err := c.store.ListBoardPosts(ctx, task.ID, 0, 0); err == nil {
			writeHandoffBoard(&b, currentRoundPosts(posts), worker)
		} else {
			b.WriteString("\nBoard history could not be loaded. Read the board before continuing.\n")
		}
	}

	// Include latest diff summary if available.
	if diff, err := c.worktree.Diff(ctx, ws.RootPath, worktreeHandleFromWorker(worker, ws.RootPath)); err == nil {
		if diff.Stat != "" || diff.Patch != "" {
			b.WriteString("\nLatest diff summary:\n")
			if diff.Stat != "" {
				b.WriteString(truncatePromptBlock(diff.Stat, 1200) + "\n")
			}
			if diff.Patch != "" {
				b.WriteString(truncatePromptBlock(diff.Patch, 4000) + "\n")
			}
		}
	}

	if extraPrompt != "" {
		fmt.Fprintf(&b, "\nAdditional instructions:\n%s\n", extraPrompt)
	}
	b.WriteString("\nDo NOT spawn private subagents. Continue from the current repository state.\n")
	return b.String()
}

func formatPostsForPrompt(posts []protocol.BoardPost) string {
	var b strings.Builder
	b.WriteString("New board messages addressed to you:\n")
	for _, p := range posts {
		fmt.Fprintf(&b, "- #%d [%s] from %s", p.Seq, p.Kind, p.AuthorID)
		if p.RefSHA != "" {
			fmt.Fprintf(&b, " (ref_sha=%s)", p.RefSHA)
		}
		b.WriteString(":\n")
		if p.Kind == protocol.PostAssignment {
			fmt.Fprintf(&b, "  assignment_type: %s\n", metaString(p.Metadata, "assignment_type"))
			if metaString(p.Metadata, "assignment_type") == string(protocol.AssignmentImplementation) {
				fmt.Fprintf(&b, "  Deliver this assignment with worker_submit_verify(assignment_seq=%d, summary=...).\n", p.Seq)
			} else {
				fmt.Fprintf(&b, "  Report with worker_post(assignment_seq=%d, result=pass|fail, body=...).\n", p.Seq)
			}
		}
		if assignmentSeq := metaInt64(p.Metadata, "assignment_seq"); assignmentSeq > 0 {
			fmt.Fprintf(&b, "  assignment_seq: #%d\n", assignmentSeq)
			if p.Kind == protocol.PostMonitorPing && isBoundReviewCheckpoint(p) {
				fmt.Fprintf(&b, "  Report with worker_post(assignment_seq=%d, review_seq=%d, result=pass|fail, body=...).\n", assignmentSeq, p.Seq)
			}
		}
		if reviewSeq := metaInt64(p.Metadata, "review_seq"); reviewSeq > 0 {
			fmt.Fprintf(&b, "  review_seq: #%d\n", reviewSeq)
		}
		if authorID := metaString(p.Metadata, "author_worker_id"); authorID != "" {
			fmt.Fprintf(&b, "  author_worker_id: %s\n", authorID)
		}
		if authorName := metaString(p.Metadata, "author_worker_name"); authorName != "" && authorName != p.AuthorID {
			fmt.Fprintf(&b, "  author_worker_name: %s\n", authorName)
		}
		if targetID := metaString(p.Metadata, "target_worker_id"); targetID != "" {
			fmt.Fprintf(&b, "  target_worker_id: %s\n", targetID)
		}
		if targetName := metaString(p.Metadata, "target_worker_name"); targetName != "" {
			fmt.Fprintf(&b, "  target_worker_name: %s\n", targetName)
		}
		if branch := metaString(p.Metadata, "branch_name"); branch != "" {
			fmt.Fprintf(&b, "  branch_name: %s\n", branch)
		}
		if wtPath := metaString(p.Metadata, "worktree_path"); wtPath != "" {
			fmt.Fprintf(&b, "  worktree_path: %s\n", wtPath)
		}
		if submitSeq := metaInt64(p.Metadata, "submit_post_seq"); submitSeq > 0 {
			fmt.Fprintf(&b, "  submit_post_seq: #%d\n", submitSeq)
		}
		if assignmentSeq := metaInt64(p.Metadata, "assignment_seq"); p.Kind == protocol.PostVerifyFail && assignmentSeq > 0 {
			fmt.Fprintf(&b, "  Resubmit this implementation with worker_submit_verify(assignment_seq=%d, summary=...).\n", assignmentSeq)
		}
		if replySeq := metaInt64(p.Metadata, "reply_to_seq"); replySeq > 0 {
			fmt.Fprintf(&b, "  reply_to_seq: #%d\n", replySeq)
		}
		if files := metaStringSlice(p.Metadata, "changed_files"); len(files) > 0 {
			fmt.Fprintf(&b, "  changed_files: %s\n", strings.Join(files, ", "))
		}
		if paths := metaStringSlice(p.Metadata, "verify_paths"); len(paths) > 0 {
			fmt.Fprintf(&b, "  verify_paths: %q\n", paths)
		}
		if samples := metaStringSlice(p.Metadata, "sample_paths"); len(samples) > 0 {
			fmt.Fprintf(&b, "  sample_paths: %s\n", strings.Join(samples, ", "))
		}
		if cmds := metaStringSlice(p.Metadata, "verify_commands"); len(cmds) > 0 {
			fmt.Fprintf(&b, "  verify_commands: %s\n", strings.Join(cmds, "; "))
		}
		if stat := strings.TrimSpace(metaString(p.Metadata, "stat")); stat != "" {
			fmt.Fprintf(&b, "  stat: %s\n", truncatePromptBlock(stat, 600))
		}
		if patch := strings.TrimSpace(metaString(p.Metadata, "patch_summary")); patch != "" {
			fmt.Fprintf(&b, "  patch_summary: %s\n", truncatePromptBlock(patch, 1200))
		}
		fmt.Fprintf(&b, "%s\n", p.Body)
	}
	return b.String()
}

func truncatePromptBlock(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const suffix = "... (truncated)"
	if maxBytes <= len(suffix) {
		return utf8Prefix(s, maxBytes)
	}
	return strings.TrimRight(utf8Prefix(s, maxBytes-len(suffix)), " \t\r\n") + suffix
}

func utf8Prefix(s string, limit int) string {
	for limit > 0 && limit < len(s) && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

func truncateOneLine(s string, max int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	if max <= 3 {
		return utf8Prefix(s, max)
	}
	return utf8Prefix(s, max-3) + "..."
}

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
