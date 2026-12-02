package swarm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/worktree"
)

// IntegrationSnapshot records what a shared-workspace verifier is about to
// test. Its assignment is the explicitly selected board submissions.
func (c *Coordinator) IntegrationSnapshot(ctx context.Context, taskID, verifierID string, req protocol.IntegrationSnapshotRequest) (protocol.PostMessageResponse, error) {
	verifier, root, isGit, err := c.integrationVerifier(ctx, taskID, verifierID)
	if err != nil {
		return protocol.PostMessageResponse{}, err
	}
	seqs := slices.Clone(req.CoveredSubmitSeqs)
	slices.Sort(seqs)
	if len(seqs) == 0 || seqs[0] <= 0 || len(slices.Compact(seqs)) != len(seqs) {
		return protocol.PostMessageResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "covered_submit_seqs must contain distinct positive submit_verify board sequences")
	}
	posts, err := c.store.ListBoardPostsBySeqs(ctx, taskID, seqs)
	if err != nil {
		return protocol.PostMessageResponse{}, err
	}
	if len(posts) != len(seqs) {
		return protocol.PostMessageResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "covered_submit_seqs must refer to existing posts in this task")
	}
	paths := slices.Clone(req.VerifyPaths)
	wholeDirectory := false
	for _, sub := range posts {
		if sub.Kind != protocol.PostSubmitVerify {
			return protocol.PostMessageResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "covered post #%d is not a submit_verify", sub.Seq)
		}
		if metaString(sub.Metadata, "branch_name") != "" {
			return protocol.PostMessageResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "isolated submission #%d requires individual verification", sub.Seq)
		}
		worker, err := c.resolveTargetWorker(ctx, taskID, nonEmpty(metaString(sub.Metadata, "author_worker_id"), sub.AuthorID), "")
		if err != nil {
			return protocol.PostMessageResponse{}, err
		}
		if worker.ID == verifier.ID || worker.Role == protocol.RoleVerifier || !integrationWorkerUsesWorkspace(worker, root) {
			return protocol.PostMessageResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "post #%d must be a submission from a writer in the shared workspace", sub.Seq)
		}
		inputs := metaStringSlice(sub.Metadata, "verify_paths")
		// "." is produced by the server for a whole-directory non-Git submission.
		// Keep external inputs on the normal project-relative validation path.
		if !isGit && slices.Equal(inputs, []string{"."}) {
			wholeDirectory = true
		} else {
			paths = append(paths, inputs...)
		}
	}
	paths, err = normalizeVerifyPaths(paths)
	if err != nil {
		return protocol.PostMessageResponse{}, err
	}
	if wholeDirectory || (!isGit && len(paths) == 0) {
		paths = []string{"."}
	}
	ref, err := workspaceContentAnchor(ctx, root, isGit, paths)
	if err != nil {
		return protocol.PostMessageResponse{}, err
	}
	post, err := c.store.AppendOpenTaskBoardPost(ctx, protocol.BoardPost{
		TaskID: taskID, Kind: protocol.PostIntegrationSnapshot, AuthorID: verifier.Name,
		Body: "Shared workspace integration snapshot", RefSHA: ref,
		Metadata: map[string]any{
			"verifier_worker_id":  verifier.ID,
			"worktree_path":       root,
			"covered_submit_seqs": seqs,
			"verify_paths":        paths,
		},
	})
	if err != nil {
		return protocol.PostMessageResponse{}, err
	}
	c.touchWorkerActivity(taskID, verifier.ID, post.CreatedAt, true)
	c.events.PublishStream(protocol.StreamBoardPosted, taskID, post)
	return protocol.PostMessageResponse{Post: post}, nil
}

func (c *Coordinator) integrationVerifier(ctx context.Context, taskID, verifierID string) (protocol.Worker, string, bool, error) {
	if strings.TrimSpace(verifierID) == "" {
		return protocol.Worker{}, "", false, protocol.NewError(protocol.ErrForbidden, "an independent verifier is required for integration verification")
	}
	verifier, err := c.resolveTargetWorker(ctx, taskID, verifierID, "")
	if err != nil {
		return protocol.Worker{}, "", false, err
	}
	if verifier.Role != protocol.RoleVerifier {
		return protocol.Worker{}, "", false, protocol.NewError(protocol.ErrForbidden, "integration verification requires the verifier role")
	}
	task, err := c.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.Worker{}, "", false, err
	}
	if task.Status.Closed() {
		return protocol.Worker{}, "", false, protocol.Errorf(protocol.ErrConflict, "cannot verify the integration of a %s task", task.Status)
	}
	ws, err := c.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return protocol.Worker{}, "", false, err
	}
	root, isGit, err := integrationWorkspaceRoot(ws.RootPath)
	if err != nil {
		return protocol.Worker{}, "", false, err
	}
	if !integrationWorkerUsesWorkspace(verifier, root) {
		return protocol.Worker{}, "", false, protocol.NewError(protocol.ErrInvalidArgument, "integration verification requires a verifier working in the shared task workspace")
	}
	return verifier, root, isGit, nil
}

func canonicalWorkspacePath(path string) string {
	clean := filepath.Clean(strings.TrimSpace(path))
	if clean == "" || clean == "." {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	return clean
}

func integrationWorkspaceRoot(path string) (string, bool, error) {
	if repo, err := worktree.NewManager(path); err == nil {
		return repo.RepoRoot(), true, nil
	}
	canonical := canonicalWorkspacePath(path)
	if canonical == "" {
		return "", false, protocol.NewError(protocol.ErrInvalidArgument, "integration verification requires a valid shared workspace directory")
	}
	info, err := os.Stat(canonical)
	if err != nil || !info.IsDir() {
		return "", false, protocol.WrapError(protocol.ErrInvalidArgument, "integration verification requires an existing shared workspace directory", err)
	}
	return canonical, false, nil
}

func workspaceContentAnchor(ctx context.Context, root string, isGit bool, paths []string) (string, error) {
	if isGit {
		return worktree.SharedIntegrationAnchor(ctx, root, paths)
	}
	if len(paths) == 0 {
		paths = []string{"."}
	}
	return worktree.SharedInputAnchor(ctx, root, paths)
}

func integrationWorkerUsesWorkspace(worker protocol.Worker, workspace string) bool {
	return worker.BranchName == "" && worker.WorktreePath != "" && canonicalWorkspacePath(worker.WorktreePath) == canonicalWorkspacePath(workspace)
}

func (c *Coordinator) reportIntegrationVerify(ctx context.Context, taskID string, req protocol.ReportVerifyRequest) (protocol.ReportVerifyResponse, error) {
	if req.TargetID != "" || req.RefSHA != "" || req.SubmitPostSeq != 0 {
		return protocol.ReportVerifyResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "integration_snapshot_seq replaces target_id, ref_sha, and submit_post_seq for an integration verdict")
	}
	if strings.TrimSpace(req.Summary) == "" {
		return protocol.ReportVerifyResponse{}, protocol.NewError(protocol.ErrInvalidArgument, "summary is required for an integration verdict")
	}
	verifier, root, isGit, err := c.integrationVerifier(ctx, taskID, req.VerifierID)
	if err != nil {
		return protocol.ReportVerifyResponse{}, err
	}
	snapshot, err := c.store.GetBoardPost(ctx, taskID, req.IntegrationSnapshotSeq)
	if err != nil {
		return protocol.ReportVerifyResponse{}, err
	}
	if snapshot.Kind != protocol.PostIntegrationSnapshot {
		return protocol.ReportVerifyResponse{}, protocol.Errorf(protocol.ErrInvalidArgument, "post #%d is not an integration snapshot", snapshot.Seq)
	}
	if metaString(snapshot.Metadata, "verifier_worker_id") != verifier.ID {
		return protocol.ReportVerifyResponse{}, protocol.Errorf(protocol.ErrForbidden, "integration snapshot #%d belongs to another verifier", snapshot.Seq)
	}
	if err := verifyIntegrationAnchor(ctx, root, isGit, snapshot); err != nil {
		return protocol.ReportVerifyResponse{}, err
	}
	kind := protocol.PostVerifyPass
	if req.Result == protocol.VerifyFail {
		kind = protocol.PostVerifyFail
	}
	metadata := map[string]any{
		"integration_snapshot_seq": snapshot.Seq,
		"covered_submit_seqs":      metaSeqs(snapshot.Metadata, "covered_submit_seqs"),
	}
	if len(req.FailedTests) > 0 {
		metadata["failed_tests"] = req.FailedTests
	}
	if req.ReproSteps != "" {
		metadata["repro_steps"] = req.ReproSteps
	}
	post, err := c.store.AppendOpenTaskBoardPost(ctx, protocol.BoardPost{
		TaskID: taskID, Kind: kind, AuthorID: verifier.Name, Recipients: []string{protocol.MemberLead},
		RefSHA: snapshot.RefSHA, Body: strings.TrimSpace(req.Summary), Metadata: metadata,
	})
	if err != nil {
		return protocol.ReportVerifyResponse{}, err
	}
	c.touchWorkerActivity(taskID, verifier.ID, post.CreatedAt, true)
	c.events.PublishStream(protocol.StreamBoardPosted, taskID, post)
	c.publishWaitEvent(ctx, integrationVerdictEvent(post))
	return protocol.ReportVerifyResponse{Post: post}, nil
}

func integrationVerdictEvent(post protocol.BoardPost) protocol.WaitEvent {
	return protocol.WaitEvent{
		Type: protocol.EventBoardMessage, TaskID: post.TaskID, Seq: post.Seq, Timestamp: post.CreatedAt,
		WorkerName: post.AuthorID, Post: &post,
		Summary: fmt.Sprintf("shared workspace integration %s: %s", post.Kind, truncateOneLine(post.Body, 120)),
	}
}

func verifyIntegrationAnchor(ctx context.Context, root string, isGit bool, snapshot protocol.BoardPost) error {
	if snapshot.RefSHA == "" || canonicalWorkspacePath(metaString(snapshot.Metadata, "worktree_path")) != canonicalWorkspacePath(root) {
		return protocol.NewError(protocol.ErrConflict, "integration verdict has no snapshot for the current workspace; run integration verification again")
	}
	actual, err := workspaceContentAnchor(ctx, root, isGit, metaStringSlice(snapshot.Metadata, "verify_paths"))
	if err != nil {
		return err
	}
	if snapshot.RefSHA != actual {
		return protocol.Errorf(protocol.ErrSHADrift, "shared workspace changed since integration snapshot #%d; take a new snapshot and run verification again", snapshot.Seq).
			WithDetails(map[string]any{"integration_snapshot_seq": snapshot.Seq, "expected_sha": snapshot.RefSHA, "actual_sha": actual})
	}
	return nil
}

type integrationReview struct {
	Verdict  protocol.BoardPost
	Snapshot protocol.BoardPost
}

func (r integrationReview) resolves(sub unverifiedSubmit) bool {
	if sub.Failed && keyForSubmission(sub.Post).assignment > 0 {
		return false
	}
	return r.Verdict.Kind == protocol.PostVerifyPass && r.Snapshot.Seq > sub.VerdictSeq && metaString(sub.Post.Metadata, "branch_name") == "" &&
		slices.Contains(metaSeqs(r.Snapshot.Metadata, "covered_submit_seqs"), sub.Post.Seq)
}

func supersededCoveredSubmits(posts []protocol.BoardPost, covered []int64) []int64 {
	posts = currentRoundPosts(posts)
	seen := make(map[submissionKey]bool)
	var superseded []int64
	for i := len(posts) - 1; i >= 0; i-- {
		p := posts[i]
		if p.Kind != protocol.PostSubmitVerify {
			continue
		}
		key := keyForSubmission(p)
		if seen[key] && slices.Contains(covered, p.Seq) {
			superseded = append(superseded, p.Seq)
		}
		seen[key] = true
	}
	slices.Reverse(superseded)
	return superseded
}

// The newest tested snapshot takes precedence. A later verdict on the same
// snapshot replaces its earlier verdict, even when it changes pass to fail.
func latestIntegrationReview(posts []protocol.BoardPost) integrationReview {
	posts = currentRoundPosts(posts)
	var review integrationReview
	var snapshotSeq int64
	for i := len(posts) - 1; i >= 0; i-- {
		p := posts[i]
		if p.Kind != protocol.PostVerifyPass && p.Kind != protocol.PostVerifyFail {
			continue
		}
		if seq := metaInt64(p.Metadata, "integration_snapshot_seq"); seq > snapshotSeq {
			snapshotSeq = seq
			review.Verdict = p
		}
	}
	if snapshotSeq > 0 {
		idx := slices.IndexFunc(posts, func(p protocol.BoardPost) bool {
			return p.Seq == snapshotSeq && p.Kind == protocol.PostIntegrationSnapshot
		})
		if idx >= 0 {
			review.Snapshot = posts[idx]
		}
	}
	return review
}

func metaSeqs(meta map[string]any, key string) []int64 {
	switch entries := meta[key].(type) {
	case []int64:
		return entries
	case []any:
		seqs := make([]int64, 0, len(entries))
		for _, entry := range entries {
			if seq, ok := entry.(float64); ok {
				seqs = append(seqs, int64(seq))
			}
		}
		return seqs
	default:
		return nil
	}
}
