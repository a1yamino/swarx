package swarm

import (
	"context"
	"fmt"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

func (c *Coordinator) CompleteTask(ctx context.Context, taskID string, req protocol.CompleteTaskRequest) (protocol.Task, error) {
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
		return reviewTaskCompletion(req, post, workers, posts)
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
	}
	c.clearTaskTracking(taskID)

	updated, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.Task{}, err
	}
	c.events.PublishStream(protocol.StreamTaskUpdated, taskID, updated)
	return updated, nil
}

func reviewTaskCompletion(req protocol.CompleteTaskRequest, post *protocol.BoardPost, workers []protocol.Worker, posts []protocol.BoardPost) error {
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

	if !req.Interrupt && (len(active) > 0 || len(pending) > 0) {
		var blockers []string
		if len(active) > 0 {
			blockers = append(blockers, "members still working or waiting: "+strings.Join(active, ", "))
		}
		if len(pending) > 0 {
			blockers = append(blockers, "unresolved submissions: "+strings.Join(pendingLabels, ", "))
		}
		return protocol.NewError(protocol.ErrConflict, "cannot complete task: "+strings.Join(blockers, "; ")+". Wait for reports or read the listed submissions and record an explicit decision.").
			WithDetails(map[string]any{"active_workers": active, "pending_submissions": pending})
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
	return nil
}
