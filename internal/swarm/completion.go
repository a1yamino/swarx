package swarm

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/worktree"
)

func (c *Coordinator) CompleteTask(ctx context.Context, taskID string, req protocol.CompleteTaskRequest) (protocol.Task, error) {
	defer c.trackConversationWork(taskID)()
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Interrupt || len(req.AcceptSubmits) > 0 {
		if req.Reason == "" {
			return protocol.Task{}, protocol.NewError(protocol.ErrInvalidArgument, "reason is required when accepting submissions or interrupting completion")
		}
	} else if req.Reason != "" {
		return protocol.Task{}, protocol.NewError(protocol.ErrInvalidArgument, "reason requires accept_submits or interrupt")
	}
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.Task{}, err
	}
	if task.Status == protocol.TaskCompleted {
		return task, nil
	}
	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return protocol.Task{}, err
	}
	posts, err := c.store.ListBoardPosts(ctx, taskID, 0, 0)
	if err != nil {
		return protocol.Task{}, err
	}
	integration := latestIntegrationReview(posts)
	checkedAnchors, err := c.verifyCompletionAnchors(ctx, taskID, ws.RootPath, req, posts, integration)
	if err != nil {
		return protocol.Task{}, err
	}
	if !req.Interrupt && integration.Verdict.Kind == protocol.PostVerifyPass {
		root, isGit, err := integrationWorkspaceRoot(ws.RootPath)
		if err != nil {
			return protocol.Task{}, err
		}
		if err := verifyIntegrationAnchor(ctx, root, isGit, integration.Snapshot); err != nil {
			return protocol.Task{}, err
		}
	}
	reviewIDs := latestReviewPasses(posts)
	var reviewCheckpoints map[int64]int64
	if !req.Interrupt {
		reviewCheckpoints, err = c.checkReviewsForCompletion(ctx, taskID, ws.RootPath, posts, req)
		if err != nil {
			return protocol.Task{}, err
		}
	}

	body := "Task completed"
	if summary := strings.TrimSpace(req.Summary); summary != "" {
		body += ": " + summary
	}
	post, workers, err := c.store.CompleteTask(ctx, protocol.BoardPost{
		TaskID: taskID, AuthorID: protocol.MemberLead, Kind: protocol.PostTaskCompleted,
		Recipients: []string{protocol.MemberAll}, Body: body,
	}, func(post *protocol.BoardPost, workers []protocol.Worker, posts []protocol.BoardPost) error {
		post.Body = body
		post.Metadata = nil
		for seq, checkpoint := range reviewCheckpoints {
			if latestReviewCheckpoint(posts, seq).Seq != checkpoint {
				return protocol.NewError(protocol.ErrConflict, "review version changed during completion; retry after rechecking the workspace")
			}
		}
		if !req.Interrupt && !maps.Equal(reviewIDs, latestReviewPasses(posts)) {
			return protocol.NewError(protocol.ErrConflict, "assignment reviews changed during completion; read the board and retry")
		}
		if !req.Interrupt && latestIntegrationReview(posts).Verdict.ID != integration.Verdict.ID {
			return protocol.NewError(protocol.ErrConflict, "the integration verdict changed during completion; read the board and retry")
		}
		covering := completionWorkspaceAnchors(req, posts, workers, ws.RootPath, integration)
		coverage := make(map[int64]int64)
		if err := reviewTaskCompletion(req, post, workers, posts, integration, func(sub protocol.CompletionSubmit, worker protocol.Worker) error {
			before := checkedAnchors[sub.Seq]
			anchor := covering[sub.Seq]
			if !sameWorkerAnchor(before.submitter, worker) || before.coveringSeq != anchor.Seq {
				return protocol.Errorf(protocol.ErrSHADrift, "worker @%s changed while checking submission #%d; read the board and retry", worker.Name, sub.Seq)
			}
			if anchor.Seq > 0 {
				i := slices.IndexFunc(workers, func(w protocol.Worker) bool { return w.ID == before.anchorWorker.ID })
				if i < 0 || !sameWorkerAnchor(before.anchorWorker, workers[i]) {
					return protocol.Errorf(protocol.ErrSHADrift, "workspace anchor #%d changed while checking submission #%d; read the board and retry", anchor.Seq, sub.Seq)
				}
				coverage[sub.Seq] = anchor.Seq
			}
			return nil
		}); err != nil {
			return err
		}
		if len(coverage) > 0 {
			post.Metadata["accepted_submit_anchor_seqs"] = coverage
		}
		return nil
	})
	if err != nil {
		return protocol.Task{}, err
	}
	c.events.PublishStream(protocol.StreamBoardPosted, taskID, post)

	for _, w := range workers {
		c.stopWorkerRunner(w.ID)
		if w.Status.Active() || w.Status.Blocked() || w.Status == protocol.WorkerIdle {
			w.Status = protocol.WorkerStopped
			w.UpdatedAt = post.CreatedAt
			c.events.PublishStream(protocol.StreamWorkerUpdated, taskID, w)
		}
		if w.BranchName != "" {
			handle := worktreeHandleFromWorker(w, ws.RootPath)
			_ = c.worktree.Cleanup(ctx, ws.RootPath, handle, !req.CleanupForced, req.CleanupForced)
		}
		if !req.Interrupt && w.VerificationOutputDir != "" {
			_ = worktree.CleanupVerificationOutput(ws.RootPath, w.VerificationOutputDir)
		}
	}
	c.clearTaskTracking(taskID)

	updated, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.Task{}, err
	}
	c.events.PublishStream(protocol.StreamTaskUpdated, taskID, updated)
	return updated, nil
}

// Queue only reviews of the final candidate. Both the initial preflight and
// the write transaction reject outstanding implementation work or bad accepts.
func (c *Coordinator) checkReviewsForCompletion(ctx context.Context, taskID, workspace string, posts []protocol.BoardPost, req protocol.CompleteTaskRequest) (map[int64]int64, error) {
	posts = currentRoundPosts(posts)
	versions := make(map[int64]int64)
	var root, ref string
	var stale []string
	for _, assignment := range posts {
		if !isReviewAssignment(assignment) {
			continue
		}
		if ref == "" {
			var err error
			root, ref, err = reviewWorkspaceAnchor(ctx, workspace)
			if err != nil {
				return nil, err
			}
		}
		seq := assignment.Seq
		checkpoint := latestReviewCheckpoint(posts, seq)
		versions[seq] = checkpoint.Seq
		if checkpoint.RefSHA == ref && metaString(checkpoint.Metadata, "worktree_path") == root {
			continue
		}
		notification, err := c.enqueueReviewRecheck(ctx, taskID, seq, checkpoint.Seq, root, ref, func(workers []protocol.Worker, current []protocol.BoardPost) error {
			return evaluateTaskCompletion(req, &protocol.BoardPost{}, workers, current, latestIntegrationReview(current), pendingImplementations(current), nil)
		})
		if err != nil {
			return nil, err
		}
		stale = append(stale, notification)
	}
	if len(stale) > 0 {
		return nil, protocol.NewError(protocol.ErrSHADrift, "reviewed workspace changed: "+strings.Join(stale, ", ")).WithDetails(map[string]any{"stale_reviews": stale, "actual_sha": ref})
	}
	return versions, nil
}

func pendingImplementations(posts []protocol.BoardPost) []protocol.BoardPost {
	return slices.DeleteFunc(pendingAssignments(posts), isReviewAssignment)
}

// Verify Git before the completion transaction. The transaction rechecks the
// current board and compares each verified worker's persisted worktree handle.
func (c *Coordinator) verifyCompletionAnchors(ctx context.Context, taskID, repoRoot string, req protocol.CompleteTaskRequest, posts []protocol.BoardPost, integration integrationReview) (map[int64]checkedCompletionAnchor, error) {
	workers, err := c.store.ListWorkers(ctx, taskID)
	if err != nil {
		return nil, err
	}
	covering := completionWorkspaceAnchors(req, posts, workers, repoRoot, integration)
	checked := make(map[int64]checkedCompletionAnchor, len(req.AcceptSubmits))
	verified := make(map[int64]bool)
	err = evaluateTaskCompletion(req, &protocol.BoardPost{}, workers, posts, integration, pendingImplementations(posts), func(sub protocol.CompletionSubmit, worker protocol.Worker) error {
		acceptedSeq := sub.Seq
		check := checkedCompletionAnchor{submitter: worker}
		if anchor := covering[sub.Seq]; anchor.Seq > 0 {
			anchorWorkerID := metaString(anchor.Metadata, "author_worker_id")
			i := slices.IndexFunc(workers, func(w protocol.Worker) bool { return w.ID == anchorWorkerID })
			if i < 0 {
				return protocol.Errorf(protocol.ErrConflict, "cannot find the worker for workspace anchor #%d", anchor.Seq)
			}
			worker = workers[i]
			check.coveringSeq = anchor.Seq
			check.anchorWorker = worker
			sub.Seq, sub.RefSHA = anchor.Seq, anchor.RefSHA
		}
		if !verified[sub.Seq] {
			handle, err := c.submissionVerificationHandle(ctx, worker, repoRoot, sub.Seq)
			if err != nil {
				return err
			}
			// A scoped shared delivery still has its own verifiable inputs
			// when the worker's latest submission uses a different scope.
			if !(handle.Shared && len(handle.VerifyPaths) > 0) && worker.HeadSHA != "" && worker.HeadSHA != sub.RefSHA {
				return protocol.Errorf(protocol.ErrSHADrift, "submission #%d ref_sha %q does not match worker @%s head_sha %q", sub.Seq, sub.RefSHA, worker.Name, worker.HeadSHA)
			}
			if err := c.worktree.VerifyAnchor(ctx, repoRoot, handle, sub.RefSHA); err != nil {
				return err
			}
			verified[sub.Seq] = true
		}
		checked[acceptedSeq] = check
		return nil
	})
	return checked, err
}

type checkedCompletionAnchor struct {
	submitter    protocol.Worker
	anchorWorker protocol.Worker
	coveringSeq  int64
}

// The latest accepted or verified full shared submission is the live anchor
// for earlier explicitly accepted submissions in that same workspace.
func completionWorkspaceAnchors(req protocol.CompleteTaskRequest, posts []protocol.BoardPost, workers []protocol.Worker, root string, integration integrationReview) map[int64]protocol.BoardPost {
	if len(req.AcceptSubmits) == 0 {
		return nil
	}
	posts = currentRoundPosts(posts)
	workersByID := make(map[string]protocol.Worker, len(workers))
	for _, w := range workers {
		workersByID[w.ID] = w
	}
	latest := make(map[string]protocol.BoardPost)
	var covered map[int64]protocol.BoardPost
	for _, post := range slices.Backward(posts) {
		worker := workersByID[metaString(post.Metadata, "author_worker_id")]
		path := metaString(post.Metadata, "worktree_path")
		paths := metaStringSlice(post.Metadata, "verify_paths")
		if post.Kind != protocol.PostSubmitVerify || post.RefSHA == "" ||
			worker.ID == "" || !worktreeHandleFromWorker(worker, root).Shared || !integrationWorkerUsesWorkspace(worker, path) ||
			metaString(post.Metadata, "branch_name") != "" || (len(paths) > 0 && !slices.Equal(paths, []string{"."})) {
			continue
		}
		if len(paths) == 0 && strings.HasPrefix(post.RefSHA, "scope:") {
			continue // Older scoped deliveries may have recorded their paths only in the brief.
		}
		path = canonicalWorkspacePath(path)
		newest := latest[path]
		if newest.Seq == 0 {
			if keyForSubmission(post).assignment > 0 {
				latest[path] = post
			}
			continue
		}
		// A Git-wide patch anchor does not include Git-ignored paths
		// captured by a whole-directory input anchor.
		if !slices.Contains(req.AcceptSubmits, post.Seq) || !slices.Equal(paths, metaStringSlice(newest.Metadata, "verify_paths")) {
			continue
		}
		newestWorker := workersByID[metaString(newest.Metadata, "author_worker_id")]
		verdict := latestSubmissionVerdict(posts, newest, newestWorker.ID, newestWorker.Name)
		if slices.Contains(req.AcceptSubmits, newest.Seq) || verdict.Kind == protocol.PostVerifyPass ||
			(!req.Interrupt && integration.resolves(unverifiedSubmit{Post: newest, Failed: verdict.Kind == protocol.PostVerifyFail, VerdictSeq: verdict.Seq})) {
			if covered == nil {
				covered = make(map[int64]protocol.BoardPost)
			}
			covered[post.Seq] = newest
		}
	}
	return covered
}

func reviewTaskCompletion(req protocol.CompleteTaskRequest, post *protocol.BoardPost, workers []protocol.Worker, posts []protocol.BoardPost, integration integrationReview, verifyAnchor func(protocol.CompletionSubmit, protocol.Worker) error) error {
	return evaluateTaskCompletion(req, post, workers, posts, integration, pendingAssignments(posts), verifyAnchor)
}

func evaluateTaskCompletion(req protocol.CompleteTaskRequest, post *protocol.BoardPost, workers []protocol.Worker, posts []protocol.BoardPost, integration integrationReview, assignments []protocol.BoardPost, verifyAnchor func(protocol.CompletionSubmit, protocol.Worker) error) error {
	var active []string
	for _, w := range workers {
		if w.Status.Active() || w.Status.Blocked() {
			active = append(active, fmt.Sprintf("@%s (%s)", w.Name, w.Status))
		}
	}
	accept := make(map[int64]bool, len(req.AcceptSubmits))
	for _, seq := range req.AcceptSubmits {
		if seq <= 0 || accept[seq] {
			return protocol.Errorf(protocol.ErrInvalidArgument, "accept_submits must contain distinct positive board sequences, got #%d", seq)
		}
		accept[seq] = true
	}

	var accepted, pending []protocol.CompletionSubmit
	acceptedWorkerIDs := make(map[int64]string)
	var pendingLabels []string
	for _, sub := range findReviewSubmits(posts, workers, true) {
		if !req.Interrupt && integration.resolves(sub) {
			continue
		}
		entry := protocol.CompletionSubmit{
			Seq: sub.Post.Seq, Author: sub.AuthorName, RefSHA: sub.Post.RefSHA,
			Verifier: sub.VerifierName, Failed: sub.Failed,
			LeadCanAccept: sub.VerifierName == "" && !sub.Failed && hasDirectRecipient(sub.Post.Recipients, protocol.MemberLead),
		}
		if accept[entry.Seq] && entry.LeadCanAccept {
			accepted = append(accepted, entry)
			acceptedWorkerIDs[entry.Seq] = sub.AuthorID
			delete(accept, entry.Seq)
			continue
		}
		pending = append(pending, entry)
		pendingLabels = append(pendingLabels, fmt.Sprintf("#%d @%s", entry.Seq, entry.Author))
	}
	for _, seq := range req.AcceptSubmits {
		if accept[seq] {
			return protocol.Errorf(protocol.ErrInvalidArgument, "#%d is not a pending submission routed to the lead without a dedicated verifier; read the current board before completing", seq)
		}
	}

	if !req.Interrupt && (len(active) > 0 || len(pending) > 0 || len(assignments) > 0 || integration.Verdict.Kind == protocol.PostVerifyFail) {
		var blockers []string
		if len(active) > 0 {
			blockers = append(blockers, "members still working or waiting: "+strings.Join(active, ", "))
		}
		if len(pending) > 0 {
			blockers = append(blockers, "unresolved submissions: "+strings.Join(pendingLabels, ", "))
		}
		details := map[string]any{"active_workers": active, "pending_submissions": pending}
		if len(assignments) > 0 {
			blockers = append(blockers, "outstanding assignments: "+assignmentLabels(assignments)+". Submit the implementation or record a passing review for the indicated assignment")
			details["pending_assignments"] = assignments
		}
		if integration.Verdict.Kind == protocol.PostVerifyFail {
			blockers = append(blockers, fmt.Sprintf("integration verification failed in #%d; resolve the failure and run integration verification again", integration.Verdict.Seq))
			details["integration_verify_post_seq"] = integration.Verdict.Seq
		}
		return protocol.NewError(protocol.ErrConflict, "cannot complete task: "+strings.Join(blockers, "; ")+". Wait for reports or read the listed submissions and record an explicit decision.").WithDetails(details)
	}

	for _, sub := range accepted {
		if sub.RefSHA == "" || verifyAnchor == nil {
			continue
		}
		workerID := acceptedWorkerIDs[sub.Seq]
		idx := slices.IndexFunc(workers, func(w protocol.Worker) bool {
			if workerID != "" {
				return w.ID == workerID
			}
			return w.Name == sub.Author
		})
		if idx == -1 {
			return protocol.Errorf(protocol.ErrConflict, "cannot find worker @%s for submission #%d", sub.Author, sub.Seq)
		}
		if err := verifyAnchor(sub, workers[idx]); err != nil {
			return err
		}
	}

	if len(accepted) > 0 || req.Interrupt {
		post.Metadata = map[string]any{
			"accepted_submissions":   accepted,
			"interrupted":            req.Interrupt,
			"active_workers":         active,
			"unresolved_submissions": pending,
			"reason":                 req.Reason,
		}
		if len(accepted) > 0 {
			var seqs []int64
			var labels []string
			for _, entry := range accepted {
				seqs = append(seqs, entry.Seq)
				labels = append(labels, fmt.Sprintf("#%d @%s", entry.Seq, entry.Author))
			}
			post.Metadata["accepted_submit_seqs"] = seqs
			post.Body += "\nLead accepted submissions " + strings.Join(labels, ", ") + "."
		}
		if req.Interrupt {
			post.Body += "\nLead explicitly ended the task with interruption."
			if len(assignments) > 0 {
				post.Metadata["pending_assignments"] = assignments
				post.Body += "\nOutstanding assignments: " + assignmentLabels(assignments)
			}
			if len(active) > 0 {
				post.Body += "\nMembers working or waiting: " + strings.Join(active, ", ")
			}
			if len(pendingLabels) > 0 {
				post.Body += "\nUnresolved submissions: " + strings.Join(pendingLabels, ", ")
			}
		}
		post.Body += "\nReason: " + req.Reason
	}
	if !req.Interrupt && integration.Verdict.Kind == protocol.PostVerifyPass {
		if post.Metadata == nil {
			post.Metadata = map[string]any{}
		}
		coverage := metaSeqs(integration.Snapshot.Metadata, "covered_submit_seqs")
		post.Metadata["integration_verify_post_seq"] = integration.Verdict.Seq
		post.Metadata["covered_submit_seqs"] = coverage
		if superseded := supersededCoveredSubmits(posts, coverage); len(superseded) > 0 {
			post.Metadata["superseded_submit_seqs"] = superseded
		}
		post.Body += fmt.Sprintf("\nShared workspace integration verified in #%d.", integration.Verdict.Seq)
	}
	return nil
}
