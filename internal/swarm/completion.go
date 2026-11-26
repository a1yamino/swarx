package swarm

import (
	"context"
	"fmt"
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
	if !req.Interrupt && integration.Verdict.Kind == protocol.PostVerifyPass {
		root, isGit, err := integrationWorkspaceRoot(ws.RootPath)
		if err != nil {
			return protocol.Task{}, err
		}
		if err := verifyIntegrationAnchor(ctx, root, isGit, integration.Snapshot); err != nil {
			return protocol.Task{}, err
		}
	}
	checkedAnchors, err := c.verifyCompletionAnchors(ctx, taskID, ws.RootPath, req, posts, integration)
	if err != nil {
		return protocol.Task{}, err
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
		if !req.Interrupt && latestIntegrationReview(posts).Verdict.ID != integration.Verdict.ID {
			return protocol.NewError(protocol.ErrConflict, "the integration verdict changed during completion; read the board and retry")
		}
		return reviewTaskCompletion(req, post, workers, posts, integration, func(sub protocol.CompletionSubmit, worker protocol.Worker) error {
			before := checkedAnchors[sub.Seq]
			if before.ID != worker.ID || before.HeadSHA != worker.HeadSHA ||
				before.WorktreePath != worker.WorktreePath || before.BranchName != worker.BranchName {
				return protocol.Errorf(protocol.ErrSHADrift, "worker @%s changed while checking submission #%d; read the board and retry", worker.Name, sub.Seq)
			}
			return nil
		})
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

// Verify Git before the completion transaction. The transaction rechecks the
// current board and compares each verified worker's persisted worktree handle.
func (c *Coordinator) verifyCompletionAnchors(ctx context.Context, taskID, repoRoot string, req protocol.CompleteTaskRequest, posts []protocol.BoardPost, integration integrationReview) (map[int64]protocol.Worker, error) {
	if len(req.AcceptSubmits) == 0 {
		return nil, nil
	}
	workers, err := c.store.ListWorkers(ctx, taskID)
	if err != nil {
		return nil, err
	}
	checked := make(map[int64]protocol.Worker, len(req.AcceptSubmits))
	err = reviewTaskCompletion(req, &protocol.BoardPost{}, workers, posts, integration, func(sub protocol.CompletionSubmit, worker protocol.Worker) error {
		if worker.HeadSHA != "" && worker.HeadSHA != sub.RefSHA {
			return protocol.Errorf(protocol.ErrSHADrift, "submission #%d ref_sha %q does not match worker @%s head_sha %q", sub.Seq, sub.RefSHA, worker.Name, worker.HeadSHA)
		}
		handle, err := c.verificationHandle(ctx, worker, repoRoot)
		if err != nil {
			return err
		}
		if err := c.worktree.VerifyAnchor(ctx, repoRoot, handle, sub.RefSHA); err != nil {
			return err
		}
		checked[sub.Seq] = worker
		return nil
	})
	return checked, err
}

func reviewTaskCompletion(req protocol.CompleteTaskRequest, post *protocol.BoardPost, workers []protocol.Worker, posts []protocol.BoardPost, integration integrationReview, verifyAnchor func(protocol.CompletionSubmit, protocol.Worker) error) error {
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

	if !req.Interrupt && (len(active) > 0 || len(pending) > 0 || integration.Verdict.Kind == protocol.PostVerifyFail) {
		var blockers []string
		if len(active) > 0 {
			blockers = append(blockers, "members still working or waiting: "+strings.Join(active, ", "))
		}
		if len(pending) > 0 {
			blockers = append(blockers, "unresolved submissions: "+strings.Join(pendingLabels, ", "))
		}
		details := map[string]any{"active_workers": active, "pending_submissions": pending}
		if integration.Verdict.Kind == protocol.PostVerifyFail {
			blockers = append(blockers, fmt.Sprintf("integration verification failed in #%d; resolve the failure and run integration verification again", integration.Verdict.Seq))
			details["integration_verify_post_seq"] = integration.Verdict.Seq
		}
		return protocol.NewError(protocol.ErrConflict, "cannot complete task: "+strings.Join(blockers, "; ")+". Wait for reports or read the listed submissions and record an explicit decision.").WithDetails(details)
	}

	for _, sub := range accepted {
		if sub.RefSHA == "" {
			continue
		}
		idx := slices.IndexFunc(workers, func(w protocol.Worker) bool { return w.Name == sub.Author })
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
