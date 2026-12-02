package swarm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

// Derive outstanding work from the same append-only history used by completion.
// A chat reply, idle session or an earlier round cannot discharge an assignment.
func pendingAssignments(posts []protocol.BoardPost) []protocol.BoardPost {
	posts = currentRoundPosts(posts)
	resolved := make(map[int64]protocol.BoardPost)
	for _, p := range posts {
		switch p.Kind {
		case protocol.PostSubmitVerify, protocol.PostReviewPass, protocol.PostReviewFail:
			resolved[metaInt64(p.Metadata, "assignment_seq")] = p
		}
	}
	for _, sub := range findReviewSubmits(posts, nil, true) {
		if seq := keyForSubmission(sub.Post).assignment; seq > 0 && sub.Failed {
			delete(resolved, seq)
		}
	}
	var pending []protocol.BoardPost
	for _, p := range posts {
		if p.Kind != protocol.PostAssignment {
			continue
		}
		outcome := resolved[p.Seq]
		switch protocol.AssignmentType(metaString(p.Metadata, "assignment_type")) {
		case protocol.AssignmentImplementation:
			if outcome.Kind == protocol.PostSubmitVerify {
				continue
			}
		case protocol.AssignmentReview:
			if outcome.Kind == protocol.PostReviewPass && isReviewVerdictForCheckpoint(outcome, p, latestReviewCheckpoint(posts, p.Seq)) {
				continue
			}
		}
		pending = append(pending, p)
	}
	return pending
}

func sameWorkerAnchor(a, b protocol.Worker) bool {
	return a.ID == b.ID && a.HeadSHA == b.HeadSHA &&
		a.WorktreePath == b.WorktreePath && a.BranchName == b.BranchName && a.WorkspaceScope() == b.WorkspaceScope()
}

func assignmentLabels(posts []protocol.BoardPost) string {
	labels := make([]string, 0, len(posts))
	for _, p := range posts {
		labels = append(labels, fmt.Sprintf("#%d @%s (%s)", p.Seq, metaString(p.Metadata, "target_worker_name"), metaString(p.Metadata, "assignment_type")))
	}
	return strings.Join(labels, ", ")
}

// A worker may resubmit the same assignment after a failed verification.
// A previous assignment number never covers the worker's next deliverable.
func checkSubmissionAssignment(posts []protocol.BoardPost, workerID string, seq int64) error {
	if seq < 0 {
		return protocol.NewError(protocol.ErrInvalidArgument, "assignment_seq must be positive when specified")
	}
	var pendingReview, pendingImplementation int64
	for _, p := range slices.Backward(pendingAssignments(posts)) {
		if metaString(p.Metadata, "target_worker_id") != workerID {
			continue
		}
		if metaString(p.Metadata, "assignment_type") == string(protocol.AssignmentReview) {
			pendingReview = p.Seq
			continue
		}
		if seq == p.Seq {
			return nil
		}
		if pendingImplementation == 0 {
			pendingImplementation = p.Seq
		}
	}
	var latestImplementation int64
	for _, p := range slices.Backward(currentRoundPosts(posts)) {
		if p.Kind == protocol.PostAssignment && metaString(p.Metadata, "target_worker_id") == workerID &&
			metaString(p.Metadata, "assignment_type") == string(protocol.AssignmentImplementation) {
			latestImplementation = p.Seq
			break
		}
	}
	if seq > 0 && seq == latestImplementation {
		return nil
	}
	if seq > 0 {
		for _, sub := range findReviewSubmits(posts, nil, true) {
			if sub.AuthorID == workerID && keyForSubmission(sub.Post).assignment == seq &&
				len(sub.Post.Recipients) > 0 && !hasDirectRecipient(sub.Post.Recipients, protocol.MemberLead) {
				return nil
			}
		}
	}
	if pendingImplementation > 0 {
		return protocol.Errorf(protocol.ErrConflict, "worker_submit_verify for the current implementation requires assignment_seq=%d", pendingImplementation)
	}
	if seq == 0 && latestImplementation > 0 {
		return protocol.Errorf(protocol.ErrConflict, "worker_submit_verify for the current implementation requires assignment_seq=%d", latestImplementation)
	}
	if pendingReview != 0 {
		return protocol.Errorf(protocol.ErrConflict, "assignment #%d requires a review. Use worker_post with assignment_seq and result", pendingReview)
	}
	if seq == 0 {
		return nil
	}
	return protocol.Errorf(protocol.ErrInvalidArgument, "assignment #%d is not this worker's current implementation assignment", seq)
}

type submissionKey struct {
	author     string
	assignment int64
}

func keyForSubmission(p protocol.BoardPost) submissionKey {
	seq := metaInt64(p.Metadata, "assignment_seq")
	author := nonEmpty(metaString(p.Metadata, "author_worker_name"), p.AuthorID)
	if seq > 0 {
		author = nonEmpty(metaString(p.Metadata, "author_worker_id"), author)
	}
	return submissionKey{author: author, assignment: seq}
}

// A failed recheck withdraws the earlier pass for the same assignment.
func latestReviewPasses(posts []protocol.BoardPost) map[int64]int64 {
	passes := make(map[int64]int64)
	for _, p := range currentRoundPosts(posts) {
		seq := metaInt64(p.Metadata, "assignment_seq")
		switch p.Kind {
		case protocol.PostReviewPass:
			passes[seq] = p.Seq
		case protocol.PostReviewFail:
			delete(passes, seq)
		}
	}
	return passes
}

// Compare the most recent checkpoint so A → B → A requests a fresh review of A.
func (c *Coordinator) requestReviewRecheck(ctx context.Context, taskID string, assignmentSeq, observedSeq int64, root, currentRef string) (string, error) {
	return c.enqueueReviewRecheck(ctx, taskID, assignmentSeq, observedSeq, root, currentRef, nil)
}

func (c *Coordinator) enqueueReviewRecheck(ctx context.Context, taskID string, assignmentSeq, observedSeq int64, root, currentRef string, check func([]protocol.Worker, []protocol.BoardPost) error) (string, error) {
	alreadyQueued := errors.New("review checkpoint already queued")
	var queuedSeq int64
	var reviewer string
	notice, err := c.store.AppendWorkflowPost(ctx, protocol.BoardPost{
		TaskID: taskID, AuthorID: protocol.MemberMonitor, Kind: protocol.PostMonitorPing,
		Body:     fmt.Sprintf("Recheck assignment #%d in %s. Read the current files, then use worker_post(assignment_seq=%d, review_seq=<this message's sequence>, result=pass|fail, body=...).", assignmentSeq, root, assignmentSeq),
		Metadata: map[string]any{"assignment_seq": assignmentSeq},
	}, func(post *protocol.BoardPost, round int, workers []protocol.Worker, posts []protocol.BoardPost) error {
		if check != nil {
			if err := check(workers, posts); err != nil {
				return err
			}
		}
		posts = currentRoundPosts(posts)
		i := slices.IndexFunc(posts, func(p protocol.BoardPost) bool { return p.Seq == assignmentSeq && isReviewAssignment(p) })
		if i < 0 {
			return protocol.NewError(protocol.ErrConflict, "review assignment no longer belongs to the open round")
		}
		assignment := posts[i]
		roster := currentRoundWorkers(round, workers)
		member := slices.IndexFunc(roster, func(w protocol.Worker) bool { return w.ID == metaString(assignment.Metadata, "target_worker_id") })
		if member < 0 {
			return protocol.NewError(protocol.ErrConflict, "reviewer no longer belongs to the open round")
		}
		w := roster[member]
		reviewer = w.Name
		checkpoint := latestReviewCheckpoint(posts, assignmentSeq)
		if checkpoint.Kind == protocol.PostMonitorPing && checkpoint.RefSHA == currentRef && metaString(checkpoint.Metadata, "worktree_path") == root {
			queuedSeq = checkpoint.Seq
			return alreadyQueued
		}
		if checkpoint.Seq != observedSeq {
			return protocol.NewError(protocol.ErrConflict, "review version changed while requesting a recheck; retry")
		}
		if !w.Status.Active() && w.Status != protocol.WorkerIdle {
			return protocol.Errorf(protocol.ErrConflict, "reviewer @%s is %s. Resume this member to recheck assignment #%d", w.Name, w.Status, assignmentSeq)
		}
		bindReviewVersion(post, root, currentRef)
		post.Recipients = []string{w.Name}
		return nil
	})
	if err == nil {
		c.events.PublishStream(protocol.StreamBoardPosted, taskID, notice)
		c.wakeAddressedWorkers(ctx, taskID, notice)
		queuedSeq = notice.Seq
	} else if !errors.Is(err, alreadyQueued) {
		return "", err
	}
	return fmt.Sprintf("assignment #%d requested @%s to recheck in #%d", assignmentSeq, reviewer, queuedSeq), nil
}
