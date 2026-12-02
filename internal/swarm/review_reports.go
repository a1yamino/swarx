package swarm

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

func (c *Coordinator) postReviewReport(ctx context.Context, taskID string, req protocol.PostMessageRequest) (protocol.PostMessageResponse, error) {
	if req.Kind != "" && req.Kind != protocol.PostProgress && req.Kind != protocol.PostReply {
		return protocol.PostMessageResponse{}, protocol.Errorf(protocol.ErrForbidden, "omit kind when sending a review verdict; got %q", req.Kind)
	}
	if req.AssignmentType != "" {
		return protocol.PostMessageResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "assignment_type is for creating an assignment; use assignment_seq to report its result")
	}
	if req.AssignmentSeq <= 0 || !req.Result.Valid() {
		return protocol.PostMessageResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "a review verdict requires a positive assignment_seq and result 'pass' or 'fail'")
	}
	if req.ReviewSeq < 0 {
		return protocol.PostMessageResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "review_seq must be a positive board sequence when supplied")
	}
	if strings.TrimSpace(req.RefSHA) != "" {
		return protocol.PostMessageResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "omit ref_sha; use review_seq to reference the board post that bound the reviewed workspace version")
	}
	body := strings.TrimSpace(req.Body)
	if body == "" {
		return protocol.PostMessageResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "body must summarize the review findings")
	}
	for _, recipient := range req.Recipients {
		if name := strings.TrimSpace(recipient); name != "" && strings.TrimPrefix(name, "@") != protocol.MemberLead {
			return protocol.PostMessageResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "review verdicts go to lead; omit recipients or use lead")
		}
	}
	kind := protocol.PostReviewPass
	if req.Result == protocol.VerifyFail {
		kind = protocol.PostReviewFail
	}
	workerID := strings.TrimSpace(req.AuthorID)
	workspace, err := c.reviewReportWorkspace(ctx, taskID, workerID, req.AssignmentSeq)
	if err != nil {
		return protocol.PostMessageResponse{}, err
	}
	root, ref, err := reviewWorkspaceAnchor(ctx, workspace)
	if err != nil {
		return protocol.PostMessageResponse{}, err
	}
	metadata := make(map[string]any, len(req.Metadata)+5)
	maps.Copy(metadata, req.Metadata)
	metadata["assignment_seq"] = req.AssignmentSeq
	metadata["author_worker_id"] = workerID
	needsRecheck := errors.New("review checkpoint is missing or stale")
	var observedSeq int64
	post, err := c.store.AppendWorkflowPost(ctx, protocol.BoardPost{
		TaskID: taskID, AuthorID: workerID, Kind: kind, Recipients: []string{protocol.MemberLead},
		Body: body, Metadata: metadata,
	}, func(post *protocol.BoardPost, round int, workers []protocol.Worker, posts []protocol.BoardPost) error {
		var reviewer protocol.Worker
		for _, worker := range currentRoundWorkers(round, workers) {
			if worker.ID == workerID {
				reviewer = worker
				break
			}
		}
		if reviewer.ID == "" {
			return protocol.NewError(protocol.ErrForbidden, "only a member of the current task round may report a review verdict")
		}
		posts = currentRoundPosts(posts)
		var assignment protocol.BoardPost
		for _, p := range posts {
			if p.Seq == req.AssignmentSeq {
				assignment = p
				break
			}
		}
		if err := checkReviewAssignment(assignment, workerID, req.AssignmentSeq); err != nil {
			return err
		}
		checkpoint := latestReviewCheckpoint(posts, assignment.Seq)
		observedSeq = checkpoint.Seq
		requestedSeq := req.ReviewSeq
		if requestedSeq == 0 {
			requestedSeq = assignment.Seq
		}
		if checkpoint.Seq != 0 && requestedSeq != checkpoint.Seq {
			return protocol.Errorf(protocol.ErrConflict, "review assignment #%d now uses review_seq=%d. Review the version in that board post before reporting", assignment.Seq, checkpoint.Seq).
				WithDetails(map[string]any{"assignment_seq": assignment.Seq, "review_seq": checkpoint.Seq})
		}
		if checkpoint.Seq == 0 || checkpoint.RefSHA != ref || metaString(checkpoint.Metadata, "worktree_path") != root {
			return needsRecheck
		}
		for _, p := range slices.Backward(posts) {
			if p.Seq <= checkpoint.Seq {
				break
			}
			if !isReviewVerdictForCheckpoint(p, assignment, checkpoint) {
				continue
			}
			if p.Kind == protocol.PostReviewPass {
				return protocol.Errorf(protocol.ErrConflict, "review assignment #%d already passed for this workspace version", req.AssignmentSeq)
			}
			break
		}
		post.AuthorID = reviewer.Name
		bindReviewVersion(post, root, checkpoint.RefSHA)
		post.Metadata["review_seq"] = checkpoint.Seq
		return nil
	})
	if errors.Is(err, needsRecheck) {
		notice, err := c.requestReviewRecheck(ctx, taskID, req.AssignmentSeq, observedSeq, root, ref)
		if err != nil {
			return protocol.PostMessageResponse{}, err
		}
		return protocol.PostMessageResponse{}, protocol.Errorf(protocol.ErrSHADrift, "review assignment #%d had no current workspace version; %s. Review the version in the new board post before reporting", req.AssignmentSeq, notice).
			WithDetails(map[string]any{"assignment_seq": req.AssignmentSeq, "actual_sha": ref})
	}
	if err != nil {
		return protocol.PostMessageResponse{}, err
	}
	c.touchWorkerActivity(taskID, workerID, post.CreatedAt, true)
	c.events.PublishStream(protocol.StreamBoardPosted, taskID, post)
	c.publishWaitEvent(ctx, reviewReportEvent(post))
	return protocol.PostMessageResponse{Post: post}, nil
}

func (c *Coordinator) reviewReportWorkspace(ctx context.Context, taskID, workerID string, seq int64) (string, error) {
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return "", err
	}
	if task.Status.Closed() {
		return "", protocol.Errorf(protocol.ErrConflict, "task %q is already %s", taskID, task.Status)
	}
	worker, err := c.store.GetWorker(ctx, workerID)
	if err != nil && !protocol.IsCode(err, protocol.ErrNotFound) {
		return "", err
	}
	if worker.TaskID != taskID || (worker.Round > 0 && worker.Round != task.Round) {
		return "", protocol.NewError(protocol.ErrForbidden, "only a member of the current task round may report a review verdict")
	}
	assignment, err := c.store.GetBoardPost(ctx, taskID, seq)
	if err != nil && !protocol.IsCode(err, protocol.ErrNotFound) {
		return "", err
	}
	if err := checkReviewAssignment(assignment, workerID, seq); err != nil {
		return "", err
	}
	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	return ws.RootPath, err
}

func checkReviewAssignment(assignment protocol.BoardPost, workerID string, seq int64) error {
	if !isReviewAssignment(assignment) {
		return protocol.Errorf(protocol.ErrInvalidArgument, "board post #%d is not a review assignment in the current task round", seq)
	}
	if metaString(assignment.Metadata, "target_worker_id") != workerID {
		return protocol.Errorf(protocol.ErrForbidden, "review assignment #%d is assigned to another worker", seq)
	}
	return nil
}

func isReviewAssignment(post protocol.BoardPost) bool {
	return post.Kind == protocol.PostAssignment && metaString(post.Metadata, "assignment_type") == string(protocol.AssignmentReview)
}

const reviewPostIDPrefix = "review_"

// The store generates the ID before its workflow check. Keep the marker in the
// server-owned ID because older clients could write arbitrary post metadata.
func bindReviewVersion(post *protocol.BoardPost, root, ref string) {
	post.ID = reviewPostIDPrefix + strings.TrimPrefix(post.ID, reviewPostIDPrefix)
	post.RefSHA = ref
	post.Metadata["worktree_path"] = root
	post.Metadata["review_bound"] = true
}

func hasBoundReviewVersion(post protocol.BoardPost) bool {
	bound, _ := post.Metadata["review_bound"].(bool)
	return bound && strings.HasPrefix(post.ID, reviewPostIDPrefix) && post.RefSHA != "" && metaString(post.Metadata, "worktree_path") != ""
}

func isBoundReviewCheckpoint(post protocol.BoardPost) bool {
	return hasBoundReviewVersion(post) && (isReviewAssignment(post) ||
		post.Kind == protocol.PostMonitorPing && post.AuthorID == protocol.MemberMonitor && metaInt64(post.Metadata, "assignment_seq") > 0)
}

// A recheck replaces the original bound version even if the workspace later
// returns to the original content. It must belong to the current round.
func latestReviewCheckpoint(posts []protocol.BoardPost, assignmentSeq int64) protocol.BoardPost {
	var latest protocol.BoardPost
	for _, p := range currentRoundPosts(posts) {
		if p.Seq == assignmentSeq {
			if !isReviewAssignment(p) {
				break
			}
			latest = p
		} else if latest.Seq != 0 && p.Kind == protocol.PostMonitorPing && isBoundReviewCheckpoint(p) && metaInt64(p.Metadata, "assignment_seq") == assignmentSeq {
			latest = p
		}
	}
	if isBoundReviewCheckpoint(latest) {
		return latest
	}
	return protocol.BoardPost{}
}

func reviewVerdictBound(post protocol.BoardPost) bool {
	return (post.Kind == protocol.PostReviewPass || post.Kind == protocol.PostReviewFail) &&
		hasBoundReviewVersion(post) && metaInt64(post.Metadata, "review_seq") > 0
}

func isReviewVerdictForCheckpoint(verdict, assignment, checkpoint protocol.BoardPost) bool {
	return isBoundReviewCheckpoint(checkpoint) && reviewVerdictBound(verdict) && verdict.Seq > checkpoint.Seq &&
		metaInt64(verdict.Metadata, "assignment_seq") == assignment.Seq && metaInt64(verdict.Metadata, "review_seq") == checkpoint.Seq &&
		metaString(verdict.Metadata, "author_worker_id") == metaString(assignment.Metadata, "target_worker_id") &&
		verdict.RefSHA == checkpoint.RefSHA && metaString(verdict.Metadata, "worktree_path") == metaString(checkpoint.Metadata, "worktree_path")
}

func reviewWorkspaceAnchor(ctx context.Context, workspacePath string) (root, ref string, err error) {
	root, isGit, err := integrationWorkspaceRoot(workspacePath)
	if err != nil {
		return "", "", err
	}
	ref, err = workspaceContentAnchor(ctx, root, isGit, nil)
	return root, ref, err
}

func reviewReportEvent(post protocol.BoardPost) protocol.WaitEvent {
	return protocol.WaitEvent{
		Type: protocol.EventBoardMessage, TaskID: post.TaskID, Seq: post.Seq, Timestamp: post.CreatedAt,
		Summary:  fmt.Sprintf("@%s reported %s for review assignment #%d: %s", post.AuthorID, post.Kind, metaInt64(post.Metadata, "assignment_seq"), truncateOneLine(post.Body, 120)),
		WorkerID: metaString(post.Metadata, "author_worker_id"), WorkerName: post.AuthorID, Post: &post,
	}
}
