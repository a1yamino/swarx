package swarm

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

func (c *Coordinator) appendAssignment(ctx context.Context, task protocol.Task, post protocol.BoardPost, assignmentType protocol.AssignmentType) (protocol.BoardPost, error) {
	if post.AuthorID != protocol.MemberLead {
		return protocol.BoardPost{}, protocol.NewError(protocol.ErrForbidden, "only the foreground lead can post an assignment")
	}
	if !assignmentType.Valid() {
		return protocol.BoardPost{}, protocol.NewError(protocol.ErrInvalidArgument, "assignment_type must be implementation or review")
	}
	if strings.TrimSpace(post.Body) == "" {
		return protocol.BoardPost{}, protocol.NewError(protocol.ErrInvalidArgument, "assignment body is required")
	}
	if len(post.Recipients) != 1 {
		return protocol.BoardPost{}, protocol.NewError(protocol.ErrInvalidArgument, "an assignment requires exactly one recipient")
	}
	target := strings.TrimPrefix(strings.TrimSpace(post.Recipients[0]), "@")
	if target == "" || protocol.IsReservedMemberName(target) {
		return protocol.BoardPost{}, protocol.NewError(protocol.ErrInvalidArgument, "an assignment recipient must be a current worker name or ID")
	}
	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return protocol.BoardPost{}, err
	}
	var reviewRoot, reviewRef string
	if assignmentType == protocol.AssignmentReview {
		reviewRoot, reviewRef, err = reviewWorkspaceAnchor(ctx, ws.RootPath)
		if err != nil {
			return protocol.BoardPost{}, err
		}
	}
	return c.store.AppendWorkflowPost(ctx, post, func(post *protocol.BoardPost, round int, workers []protocol.Worker, posts []protocol.BoardPost) error {
		workers = currentRoundWorkers(round, workers)
		i := slices.IndexFunc(workers, func(w protocol.Worker) bool {
			return w.ID == target
		})
		if i < 0 {
			i = slices.IndexFunc(workers, func(w protocol.Worker) bool {
				return w.Name == target
			})
		}
		if i < 0 {
			return protocol.Errorf(protocol.ErrInvalidArgument, "assignment recipient %q is not a worker in the current round", target)
		}
		worker := workers[i]
		if !worker.Status.Active() && worker.Status != protocol.WorkerIdle {
			return protocol.Errorf(protocol.ErrConflict, "worker @%s is %s. Resolve the blocker or retry the worker before assigning work", worker.Name, worker.Status)
		}
		// An isolated branch has one HEAD. Advancing it before the previous
		// delivery has a verdict would strand that delivery on an older commit.
		if assignmentType == protocol.AssignmentImplementation && worker.WorkspaceScope() == protocol.WorktreeIsolated {
			for _, sub := range findReviewSubmits(posts, workers, true) {
				if sub.AuthorID == worker.ID {
					return protocol.Errorf(protocol.ErrConflict, "verify submission #%d on @%s's branch before assigning its next implementation; send corrections for the existing submission by message", sub.Post.Seq, worker.Name)
				}
			}
		}
		if assignmentType == protocol.AssignmentImplementation {
			if err := checkImplementationWorkspace(posts, workers, worker, ws.RootPath, 0); err != nil {
				return err
			}
		}
		for _, pending := range pendingAssignments(posts) {
			if metaString(pending.Metadata, "target_worker_id") == worker.ID {
				return protocol.Errorf(protocol.ErrConflict, "worker @%s still has pending assignment #%d", worker.Name, pending.Seq)
			}
		}
		post.Recipients = []string{worker.Name}
		post.Metadata = maps.Clone(post.Metadata)
		if post.Metadata == nil {
			post.Metadata = make(map[string]any)
		}
		post.Metadata["assignment_type"] = string(assignmentType)
		post.Metadata["target_worker_id"] = worker.ID
		post.Metadata["target_worker_name"] = worker.Name
		if reviewRoot != "" {
			bindReviewVersion(post, reviewRoot, reviewRef)
		}
		return nil
	})
}

// A shared implementation retains the workspace through dedicated verification
// and takes it back on failure. A lead-routed delivery releases it on submission.
func checkImplementationWorkspace(posts []protocol.BoardPost, workers []protocol.Worker, worker protocol.Worker, root string, assignmentSeq int64) error {
	handle := worktreeHandleFromWorker(worker, root)
	if !handle.Shared {
		return nil
	}
	path := canonicalWorkspacePath(handle.Path)
	usingWorkspace := func(ownerID string) bool {
		return slices.ContainsFunc(workers, func(w protocol.Worker) bool {
			if w.ID != ownerID {
				return false
			}
			owner := worktreeHandleFromWorker(w, root)
			return owner.Shared && canonicalWorkspacePath(owner.Path) == path
		})
	}
	submitted := make(map[int64]bool)
	for _, post := range currentRoundPosts(posts) {
		if post.Kind == protocol.PostSubmitVerify {
			submitted[metaInt64(post.Metadata, "assignment_seq")] = true
		}
	}
	// Older histories may already have granted new work while an earlier
	// delivery needed rework. Let that writer finish and verify first.
	var reworkSeq int64
	for _, pending := range slices.Backward(pendingAssignments(posts)) {
		if metaString(pending.Metadata, "assignment_type") != string(protocol.AssignmentImplementation) ||
			!usingWorkspace(metaString(pending.Metadata, "target_worker_id")) {
			continue
		}
		if !submitted[pending.Seq] {
			if pending.Seq == assignmentSeq {
				return nil
			}
			return protocol.Errorf(protocol.ErrConflict, "assignment #%d has an implementation worker in %q. Wait for its submission or use a worker with an independent worktree", pending.Seq, path)
		}
		if reworkSeq == 0 {
			reworkSeq = pending.Seq
		}
	}
	integration := latestIntegrationReview(posts)
	var waiting unverifiedSubmit
	for _, sub := range findReviewSubmits(posts, workers, true) {
		if keyForSubmission(sub.Post).assignment > 0 && sub.Post.Seq > waiting.Post.Seq && sub.VerifierName != "" &&
			!sub.Failed && usingWorkspace(sub.AuthorID) && !integration.resolves(sub) {
			waiting = sub
		}
	}
	if waiting.Post.Seq > 0 {
		seq := keyForSubmission(waiting.Post).assignment
		if seq == assignmentSeq {
			return nil
		}
		return protocol.Errorf(protocol.ErrConflict, "verify submission #%d for assignment #%d in %q before starting another implementation there", waiting.Post.Seq, seq, path)
	}
	if reworkSeq > 0 && reworkSeq != assignmentSeq {
		return protocol.Errorf(protocol.ErrConflict, "assignment #%d has pending rework in %q. Resubmit that assignment before starting another implementation there", reworkSeq, path)
	}
	return nil
}
