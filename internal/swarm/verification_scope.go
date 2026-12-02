package swarm

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

// Paths are literal inputs, including files the worker may create later.
func normalizeVerifyPaths(paths []string) ([]string, error) {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		clean := filepath.ToSlash(filepath.Clean(p))
		if strings.TrimSpace(p) == "" || !filepath.IsLocal(p) || clean == "." || strings.ContainsRune(p, 0) || slices.Contains(strings.Split(filepath.ToSlash(p), "/"), "..") || slices.Contains(strings.Split(clean, "/"), ".git") {
			return nil, protocol.Errorf(protocol.ErrInvalidArgument, "verify_path %q must name a project-relative input file or directory", p)
		}
		out = append(out, clean)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// Only the initial lead assignment sets the scope, never worker-supplied evidence.
func (c *Coordinator) verificationHandle(ctx context.Context, w protocol.Worker, repoRoot string) (WorktreeHandle, error) {
	h := worktreeHandleFromWorker(w, repoRoot)
	if !h.Shared {
		return h, nil
	}
	paths, err := c.store.WorkerVerifyPaths(ctx, w.TaskID, w.ID)
	if err != nil {
		return WorktreeHandle{}, err
	}
	h.VerifyPaths = paths
	return h, nil
}

// Reassigned work uses the scope captured in its own server-authored submission.
func (c *Coordinator) submissionVerificationHandle(ctx context.Context, w protocol.Worker, root string, submitSeq int64) (WorktreeHandle, error) {
	if submitSeq > 0 {
		post, err := c.store.GetBoardPost(ctx, w.TaskID, submitSeq)
		if err != nil {
			return WorktreeHandle{}, err
		}
		if post.Kind == protocol.PostSubmitVerify && metaInt64(post.Metadata, "assignment_seq") > 0 {
			handle := worktreeHandleFromWorker(w, root)
			handle.VerifyPaths = metaStringSlice(post.Metadata, "verify_paths")
			return handle, nil
		}
	}
	return c.verificationHandle(ctx, w, root)
}
