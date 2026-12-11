// Package worktree manages shared workspaces and on-demand isolated Git
// worktrees for Swarx background workers.
//
// Isolated workers always commit to their own branch (`swarm/<task>/<worker>`)
// producing an immutable commit SHA anchor for verification. Merging into the
// main workspace/branch requires explicit authorization (`AllowLeadMerge` or
// `Actor == "user"`), passes SHA drift and dirty-worktree guards, and safely
// aborts without losing user edits on any conflict.
package worktree

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/stillpluto/swarx/internal/protocol"
)

// Machine-readable reasons populated in protocol.MergeConflictInfo.Reason.
const (
	ReasonUnauthorized  = "unauthorized"
	ReasonMergeConflict = "merge_conflict"
	ReasonDirtyWorktree = "dirty_worktree"
	ReasonSHADrift      = "sha_drift"
)

const (
	defaultAuthorName  = "Swarx"
	defaultAuthorEmail = "swarx@local"
)

var invalidRefChars = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

// Option configures a Manager.
type Option func(*Manager)

// WithWorktreeRoot overrides the base directory where on-demand worktree
// checkouts are placed. Keeping this outside the main repository prevents
// untracked directory noise in `git status`.
func WithWorktreeRoot(dir string) Option {
	return func(m *Manager) { m.worktreeRoot = dir }
}

// WithStateDir overrides the base Swarx state directory used to derive per-repo
// worktree directories when WithWorktreeRoot is not explicitly set.
func WithStateDir(dir string) Option {
	return func(m *Manager) { m.stateDir = strings.TrimSpace(dir) }
}

// Manager coordinates workspace and Git worktree operations for a single
// repository root.
type Manager struct {
	repoRoot     string
	worktreeRoot string
	stateDir     string

	mergeMu sync.Mutex
}

// PrepareOptions describes how to prepare a worker's working directory.
type PrepareOptions struct {
	TaskID                string
	WorkerID              string
	WorkerName            string
	Mode                  protocol.WorktreeMode
	ExistingActiveWriters int
}

// Handle identifies a prepared working directory for a worker (either the
// shared repository root or an isolated Git worktree on its own branch).
type Handle struct {
	VerifyPaths     []string                 `json:"verify_paths,omitempty"`
	TaskID          string                   `json:"task_id"`
	WorkerID        string                   `json:"worker_id,omitempty"`
	WorkerName      string                   `json:"worker_name"`
	Mode            protocol.WorktreeMode    `json:"mode"`
	Shared          bool                     `json:"shared"`
	FallbackReason  protocol.WorktreeReason  `json:"fallback_reason,omitempty"`
	Path            string                   `json:"path"`
	BranchName      string                   `json:"branch_name,omitempty"`
	TaskRootGitKind protocol.TaskRootGitKind `json:"task_root_git_kind,omitempty"`
	TaskRootBranch  string                   `json:"task_root_branch,omitempty"`
	BaseSHA         string                   `json:"base_sha"`
	HeadSHA         string                   `json:"head_sha"`
}

// Anchor is the immutable commit snapshot created when a worker submits work
// for verification.
type Anchor struct {
	BranchName   string   `json:"branch_name,omitempty"`
	BaseSHA      string   `json:"base_sha"`
	HeadSHA      string   `json:"head_sha"`
	Committed    bool     `json:"committed"`
	HasChanges   bool     `json:"has_changes"`
	ChangedFiles []string `json:"changed_files,omitempty"`
	Stat         string   `json:"stat,omitempty"`
	PatchSummary string   `json:"patch_summary,omitempty"`
}

// MergeOptions configures an attempt to merge a worker's verified branch into
// the main branch/workspace.
type MergeOptions struct {
	Handle         Handle
	ExpectedSHA    string
	AllowLeadMerge bool
	Actor          string // "user" or "lead" (defaults to "lead")
	CleanupAfter   bool
	CommitMessage  string
}

// MergeResult captures the outcome of a merge attempt. When Merged is false,
// Conflict contains structured context suitable for WaitEvent / waiting_merge.
type MergeResult struct {
	Merged          bool                        `json:"merged"`
	BranchName      string                      `json:"branch_name,omitempty"`
	MergedSHA       string                      `json:"merged_sha,omitempty"`
	FastForward     bool                        `json:"fast_forward,omitempty"`
	CleanedUp       bool                        `json:"cleaned_up,omitempty"`
	Conflict        *protocol.MergeConflictInfo `json:"conflict,omitempty"`
	ConflictedFiles []string                    `json:"conflicted_files,omitempty"`
	Message         string                      `json:"message,omitempty"`
}

// CleanupOptions gates removal of an isolated worktree and its branch.
// At least one of ConfirmedMerged or ExplicitDiscard must be true.
type CleanupOptions struct {
	ConfirmedMerged bool
	ExplicitDiscard bool
}

// NewManager creates a Git worktree Manager bound to repoRoot.
func NewManager(repoRoot string, opts ...Option) (*Manager, error) {
	if strings.TrimSpace(repoRoot) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "repo root path is required")
	}
	abs, err := canonicalPath(repoRoot)
	if err != nil {
		return nil, protocol.WrapError(protocol.ErrInvalidArgument, "resolve repo root", err)
	}
	top, err := revParse(context.Background(), abs, "--show-toplevel")
	if err != nil {
		return nil, protocol.WrapError(protocol.ErrInvalidArgument, "not a git repository", err)
	}
	if resolved, err := canonicalPath(top); err == nil {
		top = resolved
	}

	m := &Manager{repoRoot: top}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	if strings.TrimSpace(m.worktreeRoot) == "" {
		if strings.TrimSpace(m.stateDir) != "" {
			m.worktreeRoot = filepath.Join(m.stateDir, "worktrees", repoSlug(top))
		} else {
			m.worktreeRoot = defaultWorktreeRoot(top)
		}
	}
	return m, nil
}

// RepoRoot returns the canonical repository root path.
func (m *Manager) RepoRoot() string { return m.repoRoot }

// ShouldIsolate determines whether a worker should receive an isolated Git
// worktree based on mode and whether another active writer already exists.
func ShouldIsolate(mode protocol.WorktreeMode, existingActiveWriters int) bool {
	switch mode {
	case protocol.WorktreeOn:
		return true
	case protocol.WorktreeAuto, "":
		return existingActiveWriters > 0
	default:
		return false
	}
}

func branchName(taskID, workerName string) string {
	return fmt.Sprintf("swarm/%s/%s", sanitizeRefSegment(taskID, "task"), sanitizeRefSegment(workerName, "worker"))
}

// MainHeadSHA returns the current HEAD commit SHA of the main repository.
func (m *Manager) MainHeadSHA(ctx context.Context) (string, error) {
	sha, err := revParse(ctx, m.repoRoot, "HEAD")
	if err != nil {
		return "", protocol.WrapError(protocol.ErrInternal, "read main HEAD SHA", err)
	}
	return sha, nil
}

// Prepare returns either a shared workspace Handle or creates an on-demand
// isolated Git worktree checked out on a dedicated branch `swarm/<task>/<worker>`.
func (m *Manager) Prepare(ctx context.Context, opts PrepareOptions) (Handle, error) {
	if strings.TrimSpace(opts.TaskID) == "" || strings.TrimSpace(opts.WorkerName) == "" {
		return Handle{}, protocol.NewError(protocol.ErrInvalidArgument, "task_id and worker_name are required")
	}
	mode := opts.Mode
	if mode == "" {
		mode = protocol.WorktreeAuto
	}
	if !mode.Valid() {
		return Handle{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid worktree mode %q", mode)
	}

	baseSHA, err := revParse(ctx, m.repoRoot, "--verify", "HEAD^{commit}")
	if err != nil {
		return Handle{}, protocol.WrapError(protocol.ErrInvalidArgument, `resolve base ref "HEAD"`, err)
	}

	rootKind, rootBranch := taskRootGitCheckout(ctx, m.repoRoot)
	h := Handle{
		TaskID:          opts.TaskID,
		WorkerID:        opts.WorkerID,
		WorkerName:      opts.WorkerName,
		TaskRootGitKind: rootKind,
		TaskRootBranch:  rootBranch,
		BaseSHA:         baseSHA,
		HeadSHA:         baseSHA,
	}
	if !ShouldIsolate(mode, opts.ExistingActiveWriters) {
		h.Mode, h.Shared, h.Path = protocol.WorktreeOff, true, m.repoRoot
		return h, nil
	}

	branch := branchName(opts.TaskID, opts.WorkerName)
	wtPath := filepath.Join(m.worktreeRoot, sanitizeRefSegment(opts.TaskID, "task"), sanitizeRefSegment(opts.WorkerName, "worker"))
	h.Mode, h.Path, h.BranchName = protocol.WorktreeOn, wtPath, branch
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
		return Handle{}, protocol.WrapError(protocol.ErrInternal, "create worktree parent directory", err)
	}

	// Reuse existing worktree on disk if it is already checked out on this branch.
	if info, statErr := os.Stat(wtPath); statErr == nil && info.IsDir() {
		curBranch, brErr := revParse(ctx, wtPath, "--abbrev-ref", "HEAD")
		curHead, headErr := revParse(ctx, wtPath, "HEAD")
		if brErr == nil && headErr == nil && curBranch == branch {
			h.HeadSHA = curHead
			return h, nil
		}
		return Handle{}, protocol.Errorf(protocol.ErrConflict, "worktree path %q already exists and does not match branch %q", wtPath, branch)
	}

	// Attach an existing branch (e.g. resumed worker without checkout dir) or create a new one.
	if branchExists(ctx, m.repoRoot, branch) {
		if _, err := runGit(ctx, m.repoRoot, "worktree", "add", wtPath, branch); err != nil {
			return Handle{}, protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("attach existing branch %q worktree", branch), err)
		}
		curHead, err := revParse(ctx, wtPath, "HEAD")
		if err != nil {
			return Handle{}, protocol.WrapError(protocol.ErrInternal, "read worktree HEAD SHA", err)
		}
		h.HeadSHA = curHead
		return h, nil
	}
	if _, err := runGit(ctx, m.repoRoot, "worktree", "add", "-b", branch, wtPath, baseSHA); err != nil {
		return Handle{}, protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("create worktree for branch %q", branch), err)
	}
	return h, nil
}

func taskRootGitCheckout(ctx context.Context, repoRoot string) (protocol.TaskRootGitKind, string) {
	out, err := runGit(ctx, repoRoot, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir", "--symbolic-full-name", "HEAD")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if err != nil || len(lines) != 3 || !filepath.IsAbs(lines[0]) || !filepath.IsAbs(lines[1]) {
		return "", ""
	}
	branch, onBranch := strings.CutPrefix(lines[2], "refs/heads/")
	if !onBranch {
		if lines[2] != "HEAD" {
			return "", ""
		}
		branch = ""
	}
	if filepath.Clean(lines[0]) != filepath.Clean(lines[1]) {
		return protocol.TaskRootGitLinkedWorktree, branch
	}
	return protocol.TaskRootGitCheckout, branch
}

// CommitAnchor stages and commits any uncommitted changes in an isolated
// worktree to its dedicated branch, returning an immutable commit SHA anchor.
//
// In shared workspace mode, it does not create a commit on the user's active
// branch; instead it returns a content-hashed anchor (HEAD SHA when clean, or
// HEAD+patch:<hash> when dirty) and working-tree diff summary.
func (m *Manager) CommitAnchor(ctx context.Context, handle Handle, commitMessage string) (Anchor, error) {
	if strings.TrimSpace(handle.Path) == "" {
		return Anchor{}, protocol.NewError(protocol.ErrInvalidArgument, "worktree handle path is required")
	}

	var (
		headSHA    string
		committed  bool
		diffHandle = handle
		err        error
	)

	if handle.Shared {
		if headSHA, err = sharedHandleAnchor(ctx, handle); err != nil {
			return Anchor{}, err
		}
	} else {
		if handle.BranchName != "" {
			curBranch, err := revParse(ctx, handle.Path, "--abbrev-ref", "HEAD")
			if err != nil {
				return Anchor{}, protocol.WrapError(protocol.ErrInternal, "read worktree branch", err)
			}
			if curBranch != handle.BranchName {
				return Anchor{}, protocol.Errorf(protocol.ErrConflict, "worktree is on branch %q, expected %q", curBranch, handle.BranchName)
			}
		}

		dirty, _, err := isDirty(ctx, handle.Path)
		if err != nil {
			return Anchor{}, err
		}
		if dirty {
			if _, err := runGit(ctx, handle.Path, "add", "-A"); err != nil {
				return Anchor{}, protocol.WrapError(protocol.ErrInternal, "stage worktree changes", err)
			}
			msg := strings.TrimSpace(commitMessage)
			if msg == "" {
				msg = fmt.Sprintf("swarm(%s): changes from %s", handle.TaskID, handle.WorkerName)
			}
			if _, err := runGit(ctx, handle.Path, gitCommitArgs("commit", "-m", msg)...); err != nil {
				return Anchor{}, protocol.WrapError(protocol.ErrInternal, "commit worktree changes", err)
			}
			committed = true
		}

		if headSHA, err = revParse(ctx, handle.Path, "HEAD"); err != nil {
			return Anchor{}, protocol.WrapError(protocol.ErrInternal, "read worktree HEAD SHA", err)
		}
		diffHandle.HeadSHA = headSHA
	}

	diff, err := m.Diff(ctx, diffHandle)
	if err != nil {
		return Anchor{}, err
	}
	hasChanges := headSHA != handle.BaseSHA
	branch := handle.BranchName
	if handle.Shared {
		branch = ""
		hasChanges = len(diff.ChangedFiles) > 0 || (len(handle.VerifyPaths) == 0 && headSHA != handle.BaseSHA)
	}
	return Anchor{
		BranchName:   branch,
		BaseSHA:      handle.BaseSHA,
		HeadSHA:      headSHA,
		Committed:    committed,
		HasChanges:   hasChanges,
		ChangedFiles: diff.ChangedFiles,
		Stat:         diff.Stat,
		PatchSummary: truncateSummary(diff.Patch, 4096),
	}, nil
}

// VerifyAnchor checks that the worker branch tip still points to expectedSHA
// and that the worker worktree has no unanchored uncommitted modifications.
func (m *Manager) VerifyAnchor(ctx context.Context, handle Handle, expectedSHA string) error {
	expectedSHA = strings.TrimSpace(expectedSHA)
	if expectedSHA == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "expected SHA is required")
	}
	if handle.Shared {
		if strings.TrimSpace(handle.Path) == "" {
			handle.Path = m.repoRoot
		}
		return VerifySharedAnchor(ctx, handle, expectedSHA)
	}

	if strings.TrimSpace(handle.BranchName) == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "worktree branch name is required")
	}
	branchSHA, err := revParse(ctx, m.repoRoot, "--verify", "refs/heads/"+handle.BranchName)
	if err != nil {
		return protocol.WrapError(protocol.ErrNotFound, fmt.Sprintf("resolve branch %q", handle.BranchName), err)
	}
	if branchSHA != expectedSHA {
		return protocol.Errorf(protocol.ErrSHADrift, "branch %q drifted from verified SHA %s to %s", handle.BranchName, expectedSHA, branchSHA).
			WithDetails(map[string]any{"branch": handle.BranchName, "expected_sha": expectedSHA, "actual_sha": branchSHA})
	}

	if handle.Path != "" {
		if info, err := os.Stat(handle.Path); err == nil && info.IsDir() {
			dirty, dirtyFiles, err := isDirty(ctx, handle.Path)
			if err != nil {
				return err
			}
			if dirty {
				return protocol.Errorf(protocol.ErrSHADrift, "worktree %q has uncommitted modifications after anchor %s", handle.Path, expectedSHA).
					WithDetails(map[string]any{"branch": handle.BranchName, "expected_sha": expectedSHA, "dirty_files": dirtyFiles})
			}
		}
	}
	return nil
}

// Diff returns the diff summary, changed file list, and unified patch for a
// worker handle.
func (m *Manager) Diff(ctx context.Context, handle Handle) (protocol.BranchDiff, error) {
	if strings.TrimSpace(handle.Path) == "" {
		return protocol.BranchDiff{}, protocol.NewError(protocol.ErrInvalidArgument, "worktree handle path is required")
	}
	if handle.Shared {
		headSHA, err := revParse(ctx, handle.Path, "HEAD")
		if err != nil {
			return protocol.BranchDiff{}, protocol.WrapError(protocol.ErrInternal, "read HEAD SHA", err)
		}
		return readSharedDiff(func(args ...string) (string, error) {
			return runGit(ctx, handle.Path, args...)
		}, handle, headSHA, "HEAD")
	}

	headRef := handle.HeadSHA
	if headRef == "" && handle.BranchName != "" {
		headRef, _ = revParse(ctx, m.repoRoot, "--verify", "refs/heads/"+handle.BranchName)
	}
	if headRef == "" {
		headRef, _ = revParse(ctx, handle.Path, "HEAD")
	}
	baseRef := handle.BaseSHA
	if baseRef == "" {
		baseRef = headRef
	}

	diffRange := baseRef + ".." + headRef
	namesOut, err := runGit(ctx, m.repoRoot, "diff", "--name-only", diffRange)
	if err != nil {
		return protocol.BranchDiff{}, protocol.WrapError(protocol.ErrInternal, "compute diff file list", err)
	}
	statOut, err := runGit(ctx, m.repoRoot, "diff", "--stat", diffRange)
	if err != nil {
		return protocol.BranchDiff{}, protocol.WrapError(protocol.ErrInternal, "compute diff stat", err)
	}
	patchOut, err := runGit(ctx, m.repoRoot, "diff", diffRange)
	if err != nil {
		return protocol.BranchDiff{}, protocol.WrapError(protocol.ErrInternal, "compute unified diff", err)
	}

	return protocol.BranchDiff{
		WorkerID:     handle.WorkerID,
		WorkerName:   handle.WorkerName,
		BranchName:   handle.BranchName,
		BaseSHA:      baseRef,
		HeadSHA:      headRef,
		Stat:         strings.TrimSpace(statOut),
		Patch:        patchOut,
		ChangedFiles: splitNonEmptyLines(namesOut),
	}, nil
}

// Merge merges a verified isolated worker branch into the main repository
// branch/workspace ONLY when authorized (`AllowLeadMerge == true` or
// `Actor == "user"`).
//
// If unauthorized, SHA-drifted, main worktree is dirty, or git merge encounters
// a conflict, Merge safely aborts without modifying or losing any user edits,
// keeps the worker worktree and branch intact, and returns both a populated
// MergeResult.Conflict and a structured *protocol.Error.
func (m *Manager) Merge(ctx context.Context, opts MergeOptions) (MergeResult, error) {
	m.mergeMu.Lock()
	defer m.mergeMu.Unlock()

	h := opts.Handle
	if h.Shared {
		headSHA, err := m.MainHeadSHA(ctx)
		if err != nil {
			return MergeResult{}, err
		}
		return MergeResult{Merged: true, MergedSHA: headSHA, Message: "shared workspace already operates directly on main worktree"}, nil
	}
	if strings.TrimSpace(h.BranchName) == "" {
		return MergeResult{}, protocol.NewError(protocol.ErrInvalidArgument, "worktree branch name is required for merge")
	}

	actor := strings.TrimSpace(opts.Actor)
	if actor == "" {
		actor = protocol.MemberLead
	}
	expectedSHA := strings.TrimSpace(opts.ExpectedSHA)
	if expectedSHA == "" {
		expectedSHA = strings.TrimSpace(h.HeadSHA)
	}

	makeConflict := func(reason string, code protocol.ErrorCode, msg string, files []string, actualHead string) (MergeResult, error) {
		if actualHead == "" {
			actualHead = expectedSHA
		}
		info := &protocol.MergeConflictInfo{
			WorkerID:        h.WorkerID,
			WorkerName:      h.WorkerName,
			BranchName:      h.BranchName,
			BaseSHA:         h.BaseSHA,
			HeadSHA:         actualHead,
			Reason:          reason,
			ConflictedFiles: files,
			Message:         msg,
		}
		err := protocol.NewError(code, msg).WithDetails(map[string]any{
			"reason":           reason,
			"branch":           h.BranchName,
			"conflicted_files": files,
		})
		return MergeResult{BranchName: h.BranchName, Conflict: info, ConflictedFiles: files, Message: msg}, err
	}

	// 1. Authorization gate.
	if actor != protocol.MemberUser && !opts.AllowLeadMerge {
		return makeConflict(ReasonUnauthorized, protocol.ErrMergeNotAuthorized,
			fmt.Sprintf("merge of branch %q requires explicit user authorization (allow_lead_merge=false)", h.BranchName),
			nil, expectedSHA)
	}

	// 2. Immutable SHA drift gate.
	if expectedSHA == "" {
		sha, err := revParse(ctx, m.repoRoot, "--verify", "refs/heads/"+h.BranchName)
		if err != nil {
			return MergeResult{}, protocol.WrapError(protocol.ErrNotFound, fmt.Sprintf("resolve branch %q", h.BranchName), err)
		}
		expectedSHA = sha
	}
	if err := m.VerifyAnchor(ctx, h, expectedSHA); err != nil {
		if !protocol.IsCode(err, protocol.ErrSHADrift) {
			return MergeResult{}, err
		}
		actualSHA := expectedSHA
		if sha, revErr := revParse(ctx, m.repoRoot, "--verify", "refs/heads/"+h.BranchName); revErr == nil {
			actualSHA = sha
		}
		var dirtyFiles []string
		var pe *protocol.Error
		if errors.As(err, &pe) && pe.Details != nil {
			dirtyFiles, _ = pe.Details["dirty_files"].([]string)
		}
		return makeConflict(ReasonSHADrift, protocol.ErrSHADrift, err.Error(), dirtyFiles, actualSHA)
	}

	// 3. Dirty main worktree gate.
	dirty, dirtyFiles, err := isDirty(ctx, m.repoRoot)
	if err != nil {
		return MergeResult{}, err
	}
	if dirty {
		return makeConflict(ReasonDirtyWorktree, protocol.ErrDirtyWorktree,
			fmt.Sprintf("main worktree has uncommitted changes (%s); paused safely without touching user edits", strings.Join(dirtyFiles, ", ")),
			dirtyFiles, expectedSHA)
	}

	beforeHead, err := m.MainHeadSHA(ctx)
	if err != nil {
		return MergeResult{}, err
	}

	// 4. Merge using the verified immutable commit SHA directly (no TOCTOU drift).
	mergeMsg := strings.TrimSpace(opts.CommitMessage)
	if mergeMsg == "" {
		mergeMsg = fmt.Sprintf("Merge branch '%s' (verified %s)", h.BranchName, shortSHA(expectedSHA))
	}
	if _, err := runGit(ctx, m.repoRoot, gitCommitArgs("merge", "--no-edit", "-m", mergeMsg, expectedSHA)...); err != nil {
		conflictedOut, _ := runGit(ctx, m.repoRoot, "diff", "--name-only", "--diff-filter=U")
		conflicted := splitNonEmptyLines(conflictedOut)
		_, _ = runGit(ctx, m.repoRoot, "merge", "--abort")
		msg := fmt.Sprintf("merge conflict while merging branch %q into main workspace", h.BranchName)
		if len(conflicted) > 0 {
			msg = fmt.Sprintf("%s (%s)", msg, strings.Join(conflicted, ", "))
		}
		return makeConflict(ReasonMergeConflict, protocol.ErrMergeConflict, msg, conflicted, expectedSHA)
	}

	afterHead, err := m.MainHeadSHA(ctx)
	if err != nil {
		return MergeResult{}, err
	}
	res := MergeResult{
		Merged:      true,
		BranchName:  h.BranchName,
		MergedSHA:   afterHead,
		FastForward: afterHead == expectedSHA && beforeHead != afterHead,
		Message:     fmt.Sprintf("merged branch %q at %s", h.BranchName, shortSHA(afterHead)),
	}
	if opts.CleanupAfter {
		cleanupHandle := h
		cleanupHandle.HeadSHA = expectedSHA
		if err := m.Cleanup(ctx, cleanupHandle, CleanupOptions{ConfirmedMerged: true}); err != nil {
			return res, err
		}
		res.CleanedUp = true
	}
	return res, nil
}

// IsMerged reports whether sha is an ancestor of the main repository's HEAD.
func (m *Manager) IsMerged(ctx context.Context, sha string) (bool, error) {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return false, protocol.NewError(protocol.ErrInvalidArgument, "sha is required")
	}
	if _, err := runGit(ctx, m.repoRoot, "merge-base", "--is-ancestor", sha, "HEAD"); err == nil {
		return true, nil
	} else if gitExited(err, 1) {
		return false, nil
	} else {
		return false, protocol.WrapError(protocol.ErrInternal, "check merge-base ancestry", err)
	}
}

// Cleanup removes an isolated worktree directory and deletes its branch ONLY
// after confirmed merge (verified via git merge-base --is-ancestor) or explicit
// discard. Shared workspace handles are a safe no-op.
func (m *Manager) Cleanup(ctx context.Context, handle Handle, opts CleanupOptions) error {
	if handle.Shared {
		return nil
	}
	if !opts.ConfirmedMerged && !opts.ExplicitDiscard {
		return protocol.NewError(protocol.ErrForbidden, "cannot clean up worktree without confirmed merge or explicit discard")
	}

	if opts.ConfirmedMerged && !opts.ExplicitDiscard {
		if strings.TrimSpace(handle.Path) != "" {
			if info, statErr := os.Stat(handle.Path); statErr == nil && info.IsDir() {
				dirty, dirtyFiles, err := isDirty(ctx, handle.Path)
				if err != nil {
					return err
				}
				if dirty {
					return protocol.Errorf(protocol.ErrConflict, "refusing cleanup: worktree %q has uncommitted changes (%s)", handle.Path, strings.Join(dirtyFiles, ", "))
				}
			}
		}

		var shasToVerify []string
		if strings.TrimSpace(handle.BranchName) != "" && branchExists(ctx, m.repoRoot, handle.BranchName) {
			tip, err := revParse(ctx, m.repoRoot, "--verify", "refs/heads/"+handle.BranchName)
			if err != nil {
				return protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("resolve branch tip %q", handle.BranchName), err)
			}
			if tip != "" {
				shasToVerify = append(shasToVerify, tip)
			}
		}
		if headSHA := strings.TrimSpace(handle.HeadSHA); headSHA != "" && !slices.Contains(shasToVerify, headSHA) {
			shasToVerify = append(shasToVerify, headSHA)
		}
		if len(shasToVerify) == 0 {
			return protocol.NewError(protocol.ErrConflict, "cannot verify merge status: missing branch/head SHA")
		}
		for _, sha := range shasToVerify {
			merged, err := m.IsMerged(ctx, sha)
			if err != nil {
				return err
			}
			if !merged {
				return protocol.Errorf(protocol.ErrConflict, "refusing cleanup: commit %s on branch %q is not merged into main HEAD", shortSHA(sha), handle.BranchName)
			}
		}
	}

	if strings.TrimSpace(handle.Path) != "" {
		if absPath, err := canonicalPath(handle.Path); err == nil && absPath == m.repoRoot {
			return protocol.NewError(protocol.ErrForbidden, "refusing to remove main repository root")
		}
		if _, err := os.Stat(handle.Path); err == nil {
			if _, err := runGit(ctx, m.repoRoot, "worktree", "remove", "--force", handle.Path); err != nil {
				if rmErr := os.RemoveAll(handle.Path); rmErr != nil {
					return protocol.WrapError(protocol.ErrInternal, "remove worktree directory", err)
				}
			}
		}
		_, _ = runGit(ctx, m.repoRoot, "worktree", "prune")
	}

	if strings.TrimSpace(handle.BranchName) != "" && branchExists(ctx, m.repoRoot, handle.BranchName) {
		if _, err := runGit(ctx, m.repoRoot, "branch", "-D", handle.BranchName); err != nil {
			return protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("delete worktree branch %q", handle.BranchName), err)
		}
	}
	return nil
}

func gitCommitArgs(args ...string) []string {
	return append([]string{"-c", "user.name=" + defaultAuthorName, "-c", "user.email=" + defaultAuthorEmail}, args...)
}

func canonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	}
	return filepath.Clean(abs), nil
}

func revParse(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := runGit(ctx, dir, append([]string{"rev-parse"}, args...)...)
	return strings.TrimSpace(out), err
}

func repoSlug(repoRoot string) string {
	sum := sha256.Sum256([]byte(repoRoot))
	return sanitizeRefSegment(filepath.Base(repoRoot), "repo") + "-" + hex.EncodeToString(sum[:4])
}

func defaultWorktreeRoot(repoRoot string) string {
	slug := repoSlug(repoRoot)
	if stateDir := strings.TrimSpace(os.Getenv("SWARX_STATE_DIR")); stateDir != "" {
		return filepath.Join(stateDir, "worktrees", slug)
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" {
		return filepath.Join(xdg, "swarx", "worktrees", slug)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "state", "swarx", "worktrees", slug)
	}
	return filepath.Join(os.TempDir(), "swarx-worktrees", slug)
}

func sanitizeRefSegment(raw, fallback string) string {
	s := strings.Trim(invalidRefChars.ReplaceAllString(strings.TrimSpace(raw), "-"), "-./")
	for strings.Contains(s, "..") {
		s = strings.ReplaceAll(s, "..", "-")
	}
	for strings.HasSuffix(s, ".lock") {
		s = strings.Trim(strings.TrimSuffix(s, ".lock"), "-./")
	}
	if s == "" {
		return fallback
	}
	return s
}

func shortSHA(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

func truncateSummary(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + "\n... (truncated)"
}

func branchExists(ctx context.Context, repoRoot, branch string) bool {
	_, err := runGit(ctx, repoRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

func verificationGitArgs(args, paths []string) []string {
	if len(paths) == 0 {
		return args
	}
	return append(append(append([]string{"--literal-pathspecs"}, args...), "--"), paths...)
}

func isDirty(ctx context.Context, dir string, paths ...string) (bool, []string, error) {
	return readDirtyFiles(func(args ...string) (string, error) {
		return runGit(ctx, dir, args...)
	}, paths)
}

func readDirtyFiles(git func(...string) (string, error), paths []string) (bool, []string, error) {
	out, err := git(verificationGitArgs([]string{"status", "--porcelain"}, paths)...)
	if err != nil {
		return false, nil, protocol.WrapError(protocol.ErrInternal, "check git status", err)
	}
	trimmed := strings.TrimRight(out, "\r\n")
	if trimmed == "" {
		return false, nil, nil
	}
	lines := strings.Split(trimmed, "\n")
	files := make([]string, 0, len(lines))
	for _, line := range lines {
		if len(line) < 4 {
			continue
		}
		path := strings.TrimSpace(line[3:])
		if _, renamed, ok := strings.Cut(path, " -> "); ok {
			path = strings.TrimSpace(renamed)
		}
		if path = strings.Trim(path, `"`); path != "" {
			files = append(files, path)
		}
	}
	return len(files) > 0, files, nil
}

func splitNonEmptyLines(s string) []string {
	trimmed := strings.TrimRight(s, "\r\n")
	if trimmed == "" {
		return nil
	}
	raw := strings.Split(trimmed, "\n")
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		if t := strings.TrimSpace(line); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func sharedWorkspaceAnchor(ctx context.Context, repoPath string) (anchor, headSHA string, err error) {
	headSHA, err = revParse(ctx, repoPath, "HEAD")
	if err != nil {
		return "", "", protocol.WrapError(protocol.ErrInternal, "read shared workspace HEAD", err)
	}
	diffBytes, err := runGitBytes(ctx, repoPath, "diff", "--binary", "--no-ext-diff", "--no-color", "HEAD")
	if err != nil {
		return "", "", protocol.WrapError(protocol.ErrInternal, "read shared workspace diff", err)
	}
	untrackedRaw, err := runGitBytes(ctx, repoPath, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", "", protocol.WrapError(protocol.ErrInternal, "list shared workspace untracked files", err)
	}

	var untracked []string
	for _, entry := range bytes.Split(untrackedRaw, []byte{0}) {
		if len(entry) > 0 {
			untracked = append(untracked, string(entry))
		}
	}
	slices.Sort(untracked)

	if len(diffBytes) == 0 && len(untracked) == 0 {
		return headSHA, headSHA, nil
	}

	hasher := newFramedHasher()
	hasher.writeString(headSHA)
	hasher.h.Write([]byte("\x00diff\x00"))
	hasher.writeBytes(diffBytes)
	hasher.h.Write([]byte("\x00untracked\x00"))
	hasher.writeUint64(uint64(len(untracked)))

	for _, relPath := range untracked {
		fullPath := filepath.Join(repoPath, filepath.FromSlash(relPath))
		info, lstatErr := os.Lstat(fullPath)
		if lstatErr != nil {
			return "", "", protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("stat untracked file %q", relPath), lstatErr)
		}
		var entryType string
		var payload []byte
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, readlinkErr := os.Readlink(fullPath)
			if readlinkErr != nil {
				return "", "", protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("read untracked symlink %q", relPath), readlinkErr)
			}
			entryType, payload = "symlink", []byte(target)
		case info.IsDir():
			entryType = "dir"
		default:
			content, readErr := os.ReadFile(fullPath)
			if readErr != nil {
				return "", "", protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("read untracked file %q", relPath), readErr)
			}
			entryType, payload = "file", content
		}
		hasher.writeString(entryType)
		hasher.writeString(relPath)
		hasher.writeBytes(payload)
	}

	return fmt.Sprintf("%s+patch:%s", headSHA, hasher.sumHex()[:16]), headSHA, nil
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := runGitBytes(ctx, dir, args...)
	return string(out), err
}

func runGitBytes(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	return runGitCommand(cmd)
}

func runGitCommand(cmd *exec.Cmd) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		args := strings.Join(cmd.Args[1:], " ")
		if msg != "" {
			return stdout.Bytes(), fmt.Errorf("git %s: %w: %s", args, err, msg)
		}
		return stdout.Bytes(), fmt.Errorf("git %s: %w", args, err)
	}
	return stdout.Bytes(), nil
}

func gitExited(err error, code int) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == code
}

func readSharedDiff(git func(...string) (string, error), handle Handle, headSHA, revision string) (protocol.BranchDiff, error) {
	stat, err := git(verificationGitArgs([]string{"diff", "--stat", revision}, handle.VerifyPaths)...)
	if err != nil {
		return protocol.BranchDiff{}, err
	}
	patch, err := git(verificationGitArgs([]string{"diff", revision}, handle.VerifyPaths)...)
	if err != nil {
		return protocol.BranchDiff{}, err
	}
	_, dirtyFiles, err := readDirtyFiles(git, handle.VerifyPaths)
	if err != nil {
		return protocol.BranchDiff{}, err
	}
	return protocol.BranchDiff{
		WorkerID:     handle.WorkerID,
		WorkerName:   handle.WorkerName,
		BaseSHA:      handle.BaseSHA,
		HeadSHA:      headSHA,
		Stat:         strings.TrimSpace(stat),
		Patch:        patch,
		ChangedFiles: dirtyFiles,
	}, nil
}
