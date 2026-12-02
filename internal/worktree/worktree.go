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
	"encoding/binary"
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

	"github.com/a1yamino/swarx/internal/protocol"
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
	return func(m *Manager) {
		m.worktreeRoot = dir
	}
}

// WithStateDir overrides the base Swarx state directory used to derive per-repo
// worktree directories when WithWorktreeRoot is not explicitly set.
func WithStateDir(dir string) Option {
	return func(m *Manager) {
		m.stateDir = strings.TrimSpace(dir)
	}
}

// WithAuthor overrides the fallback git commit author used when the repository
// has no local/global user.name or user.email configured.
func WithAuthor(name, email string) Option {
	return func(m *Manager) {
		if strings.TrimSpace(name) != "" {
			m.authorName = strings.TrimSpace(name)
		}
		if strings.TrimSpace(email) != "" {
			m.authorEmail = strings.TrimSpace(email)
		}
	}
}

// Manager coordinates workspace and Git worktree operations for a single
// repository root.
type Manager struct {
	repoRoot     string
	worktreeRoot string
	stateDir     string
	authorName   string
	authorEmail  string

	mergeMu sync.Mutex
}

// PrepareOptions describes how to prepare a worker's working directory.
type PrepareOptions struct {
	TaskID                string
	WorkerID              string
	WorkerName            string
	Mode                  protocol.WorktreeMode
	ExistingActiveWriters int
	BaseRef               string // optional; defaults to main repo HEAD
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
	abs, err := filepath.Abs(repoRoot)
	if err != nil {
		return nil, protocol.WrapError(protocol.ErrInvalidArgument, "resolve repo root", err)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}

	top, err := runGit(context.Background(), abs, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, protocol.WrapError(protocol.ErrInvalidArgument, "not a git repository", err)
	}
	top = strings.TrimSpace(top)
	if resolved, err := filepath.EvalSymlinks(top); err == nil {
		top = resolved
	}

	m := &Manager{
		repoRoot:    top,
		authorName:  defaultAuthorName,
		authorEmail: defaultAuthorEmail,
	}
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
func (m *Manager) RepoRoot() string {
	return m.repoRoot
}

// WorktreeRoot returns the base directory where isolated worktrees are created.
func (m *Manager) WorktreeRoot() string {
	return m.worktreeRoot
}

// ShouldIsolate determines whether a worker should receive an isolated Git
// worktree based on mode and whether another active writer already exists.
func ShouldIsolate(mode protocol.WorktreeMode, existingActiveWriters int) bool {
	switch mode {
	case protocol.WorktreeOn:
		return true
	case protocol.WorktreeOff:
		return false
	case protocol.WorktreeAuto, "":
		return existingActiveWriters > 0
	default:
		return false
	}
}

// BranchName computes the deterministic worker branch name:
// `swarm/<task>/<worker>`.
func BranchName(taskID, workerName string) string {
	return fmt.Sprintf("swarm/%s/%s", sanitizeRefSegment(taskID, "task"), sanitizeRefSegment(workerName, "worker"))
}

// MainHeadSHA returns the current HEAD commit SHA of the main repository.
func (m *Manager) MainHeadSHA(ctx context.Context) (string, error) {
	out, err := runGit(ctx, m.repoRoot, "rev-parse", "HEAD")
	if err != nil {
		return "", protocol.WrapError(protocol.ErrInternal, "read main HEAD SHA", err)
	}
	return strings.TrimSpace(out), nil
}

// IsMainDirty reports whether the main working tree has any uncommitted or
// untracked changes, along with the list of affected paths.
func (m *Manager) IsMainDirty(ctx context.Context) (bool, []string, error) {
	return isDirty(ctx, m.repoRoot)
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

	baseRef := strings.TrimSpace(opts.BaseRef)
	if baseRef == "" {
		baseRef = "HEAD"
	}
	baseSHA, err := runGit(ctx, m.repoRoot, "rev-parse", "--verify", baseRef+"^{commit}")
	if err != nil {
		return Handle{}, protocol.WrapError(protocol.ErrInvalidArgument, fmt.Sprintf("resolve base ref %q", baseRef), err)
	}
	baseSHA = strings.TrimSpace(baseSHA)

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
		h.Mode = protocol.WorktreeOff
		h.Shared = true
		h.Path = m.repoRoot
		return h, nil
	}

	branch := BranchName(opts.TaskID, opts.WorkerName)
	wtPath := filepath.Join(
		m.worktreeRoot,
		sanitizeRefSegment(opts.TaskID, "task"),
		sanitizeRefSegment(opts.WorkerName, "worker"),
	)
	h.Mode = protocol.WorktreeOn
	h.Path = wtPath
	h.BranchName = branch
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
		return Handle{}, protocol.WrapError(protocol.ErrInternal, "create worktree parent directory", err)
	}

	// If this worktree already exists on disk for the same branch, reuse it.
	if info, statErr := os.Stat(wtPath); statErr == nil && info.IsDir() {
		curBranch, brErr := runGit(ctx, wtPath, "rev-parse", "--abbrev-ref", "HEAD")
		curHead, headErr := runGit(ctx, wtPath, "rev-parse", "HEAD")
		if brErr == nil && headErr == nil && strings.TrimSpace(curBranch) == branch {
			h.HeadSHA = strings.TrimSpace(curHead)
			return h, nil
		}
		return Handle{}, protocol.Errorf(protocol.ErrConflict, "worktree path %q already exists and does not match branch %q", wtPath, branch)
	}

	// Check if branch already exists (e.g., resumed worker without checkout dir).
	if branchExists(ctx, m.repoRoot, branch) {
		if _, err := runGit(ctx, m.repoRoot, "worktree", "add", wtPath, branch); err != nil {
			return Handle{}, protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("attach existing branch %q worktree", branch), err)
		}
		curHead, err := runGit(ctx, wtPath, "rev-parse", "HEAD")
		if err != nil {
			return Handle{}, protocol.WrapError(protocol.ErrInternal, "read worktree HEAD SHA", err)
		}
		h.HeadSHA = strings.TrimSpace(curHead)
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
	if handle.Shared {
		anchor, err := sharedHandleAnchor(ctx, handle)
		if err != nil {
			return Anchor{}, err
		}
		diff, err := m.Diff(ctx, handle)
		if err != nil {
			return Anchor{}, err
		}
		return Anchor{
			BaseSHA:      handle.BaseSHA,
			HeadSHA:      anchor,
			Committed:    false,
			HasChanges:   len(diff.ChangedFiles) > 0 || (len(handle.VerifyPaths) == 0 && anchor != handle.BaseSHA),
			ChangedFiles: diff.ChangedFiles,
			Stat:         diff.Stat,
			PatchSummary: truncateSummary(diff.Patch, 4096),
		}, nil
	}

	if handle.BranchName != "" {
		curBranch, err := runGit(ctx, handle.Path, "rev-parse", "--abbrev-ref", "HEAD")
		if err != nil {
			return Anchor{}, protocol.WrapError(protocol.ErrInternal, "read worktree branch", err)
		}
		if strings.TrimSpace(curBranch) != handle.BranchName {
			return Anchor{}, protocol.Errorf(protocol.ErrConflict, "worktree is on branch %q, expected %q", strings.TrimSpace(curBranch), handle.BranchName)
		}
	}

	dirty, _, err := isDirty(ctx, handle.Path)
	if err != nil {
		return Anchor{}, err
	}

	committed := false
	if dirty {
		if _, err := runGit(ctx, handle.Path, "add", "-A"); err != nil {
			return Anchor{}, protocol.WrapError(protocol.ErrInternal, "stage worktree changes", err)
		}
		msg := strings.TrimSpace(commitMessage)
		if msg == "" {
			msg = fmt.Sprintf("swarm(%s): changes from %s", handle.TaskID, handle.WorkerName)
		}
		args := m.gitCommitArgs("commit", "-m", msg)
		if _, err := runGit(ctx, handle.Path, args...); err != nil {
			return Anchor{}, protocol.WrapError(protocol.ErrInternal, "commit worktree changes", err)
		}
		committed = true
	}

	headSHA, err := runGit(ctx, handle.Path, "rev-parse", "HEAD")
	if err != nil {
		return Anchor{}, protocol.WrapError(protocol.ErrInternal, "read worktree HEAD SHA", err)
	}
	headSHA = strings.TrimSpace(headSHA)

	updatedHandle := handle
	updatedHandle.HeadSHA = headSHA
	diff, err := m.Diff(ctx, updatedHandle)
	if err != nil {
		return Anchor{}, err
	}

	return Anchor{
		BranchName:   handle.BranchName,
		BaseSHA:      handle.BaseSHA,
		HeadSHA:      headSHA,
		Committed:    committed,
		HasChanges:   headSHA != handle.BaseSHA,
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
		repoPath := strings.TrimSpace(handle.Path)
		if repoPath == "" {
			repoPath = m.repoRoot
		}
		handle.Path = repoPath
		return VerifySharedAnchor(ctx, handle, expectedSHA)
	}

	if strings.TrimSpace(handle.BranchName) == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "worktree branch name is required")
	}
	branchSHA, err := runGit(ctx, m.repoRoot, "rev-parse", "--verify", "refs/heads/"+handle.BranchName)
	if err != nil {
		return protocol.WrapError(protocol.ErrNotFound, fmt.Sprintf("resolve branch %q", handle.BranchName), err)
	}
	branchSHA = strings.TrimSpace(branchSHA)
	if branchSHA != expectedSHA {
		return protocol.Errorf(protocol.ErrSHADrift, "branch %q drifted from verified SHA %s to %s", handle.BranchName, expectedSHA, branchSHA).
			WithDetails(map[string]any{
				"branch":       handle.BranchName,
				"expected_sha": expectedSHA,
				"actual_sha":   branchSHA,
			})
	}

	if handle.Path != "" {
		if info, err := os.Stat(handle.Path); err == nil && info.IsDir() {
			dirty, dirtyFiles, err := isDirty(ctx, handle.Path)
			if err != nil {
				return err
			}
			if dirty {
				return protocol.Errorf(protocol.ErrSHADrift, "worktree %q has uncommitted modifications after anchor %s", handle.Path, expectedSHA).
					WithDetails(map[string]any{
						"branch":       handle.BranchName,
						"expected_sha": expectedSHA,
						"dirty_files":  dirtyFiles,
					})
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
		headSHA, err := runGit(ctx, handle.Path, "rev-parse", "HEAD")
		if err != nil {
			return protocol.BranchDiff{}, protocol.WrapError(protocol.ErrInternal, "read HEAD SHA", err)
		}
		headSHA = strings.TrimSpace(headSHA)
		stat, err := runGit(ctx, handle.Path, verificationGitArgs([]string{"diff", "--stat", "HEAD"}, handle.VerifyPaths)...)
		if err != nil {
			return protocol.BranchDiff{}, err
		}
		patch, err := runGit(ctx, handle.Path, verificationGitArgs([]string{"diff", "HEAD"}, handle.VerifyPaths)...)
		if err != nil {
			return protocol.BranchDiff{}, err
		}
		_, dirtyFiles, err := isDirty(ctx, handle.Path, handle.VerifyPaths...)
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

	headRef := handle.HeadSHA
	if headRef == "" && handle.BranchName != "" {
		if out, err := runGit(ctx, m.repoRoot, "rev-parse", "--verify", "refs/heads/"+handle.BranchName); err == nil {
			headRef = strings.TrimSpace(out)
		}
	}
	if headRef == "" {
		if out, err := runGit(ctx, handle.Path, "rev-parse", "HEAD"); err == nil {
			headRef = strings.TrimSpace(out)
		}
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
		return MergeResult{
			Merged:    true,
			MergedSHA: headSHA,
			Message:   "shared workspace already operates directly on main worktree",
		}, nil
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
		head := actualHead
		if head == "" {
			head = expectedSHA
		}
		info := &protocol.MergeConflictInfo{
			WorkerID:        h.WorkerID,
			WorkerName:      h.WorkerName,
			BranchName:      h.BranchName,
			BaseSHA:         h.BaseSHA,
			HeadSHA:         head,
			Reason:          reason,
			ConflictedFiles: files,
			Message:         msg,
		}
		err := protocol.NewError(code, msg).WithDetails(map[string]any{
			"reason":           reason,
			"branch":           h.BranchName,
			"conflicted_files": files,
		})
		return MergeResult{
			Merged:          false,
			BranchName:      h.BranchName,
			Conflict:        info,
			ConflictedFiles: files,
			Message:         msg,
		}, err
	}

	// 1. Authorization gate: lead can merge ONLY when allow_lead_merge is explicitly true.
	if actor != protocol.MemberUser && !opts.AllowLeadMerge {
		return makeConflict(
			ReasonUnauthorized,
			protocol.ErrMergeNotAuthorized,
			fmt.Sprintf("merge of branch %q requires explicit user authorization (allow_lead_merge=false)", h.BranchName),
			nil,
			expectedSHA,
		)
	}

	// 2. Immutable SHA drift gate: resolve expectedSHA if omitted, then ALWAYS
	// verify anchor (catching both moved branch tips and dirty worker worktrees).
	if expectedSHA == "" {
		out, err := runGit(ctx, m.repoRoot, "rev-parse", "--verify", "refs/heads/"+h.BranchName)
		if err != nil {
			return MergeResult{}, protocol.WrapError(protocol.ErrNotFound, fmt.Sprintf("resolve branch %q", h.BranchName), err)
		}
		expectedSHA = strings.TrimSpace(out)
	}
	if err := m.VerifyAnchor(ctx, h, expectedSHA); err != nil {
		if !protocol.IsCode(err, protocol.ErrSHADrift) {
			return MergeResult{}, err
		}
		actualSHA := expectedSHA
		if out, revErr := runGit(ctx, m.repoRoot, "rev-parse", "--verify", "refs/heads/"+h.BranchName); revErr == nil {
			actualSHA = strings.TrimSpace(out)
		}
		var dirtyFiles []string
		var pe *protocol.Error
		if errors.As(err, &pe) && pe.Details != nil {
			if df, ok := pe.Details["dirty_files"].([]string); ok {
				dirtyFiles = df
			}
		}
		return makeConflict(ReasonSHADrift, protocol.ErrSHADrift, err.Error(), dirtyFiles, actualSHA)
	}

	// 3. Dirty main worktree gate: never touch or jeopardize uncommitted user edits.
	dirty, dirtyFiles, err := isDirty(ctx, m.repoRoot)
	if err != nil {
		return MergeResult{}, err
	}
	if dirty {
		return makeConflict(
			ReasonDirtyWorktree,
			protocol.ErrDirtyWorktree,
			fmt.Sprintf("main worktree has uncommitted changes (%s); paused safely without touching user edits", strings.Join(dirtyFiles, ", ")),
			dirtyFiles,
			expectedSHA,
		)
	}

	// Record main HEAD before merge to detect fast-forward vs merge commit.
	beforeHead, err := m.MainHeadSHA(ctx)
	if err != nil {
		return MergeResult{}, err
	}

	// 4. Attempt clean merge in the main repository using the verified immutable
	// commit SHA directly (preventing TOCTOU drift between verify and merge).
	mergeMsg := strings.TrimSpace(opts.CommitMessage)
	if mergeMsg == "" {
		mergeMsg = fmt.Sprintf("Merge branch '%s' (verified %s)", h.BranchName, shortSHA(expectedSHA))
	}
	mergeArgs := m.gitCommitArgs("merge", "--no-edit", "-m", mergeMsg, expectedSHA)
	if _, err := runGit(ctx, m.repoRoot, mergeArgs...); err != nil {
		conflictedOut, _ := runGit(ctx, m.repoRoot, "diff", "--name-only", "--diff-filter=U")
		conflicted := splitNonEmptyLines(conflictedOut)
		// Abort immediately to restore the main working tree to its exact pre-merge state.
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
	fastForward := afterHead == expectedSHA && beforeHead != afterHead

	res := MergeResult{
		Merged:      true,
		BranchName:  h.BranchName,
		MergedSHA:   afterHead,
		FastForward: fastForward,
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
	cmd := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", sha, "HEAD")
	cmd.Dir = m.repoRoot
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, protocol.WrapError(protocol.ErrInternal, "check merge-base ancestry", err)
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
			tipOut, err := runGit(ctx, m.repoRoot, "rev-parse", "--verify", "refs/heads/"+handle.BranchName)
			if err != nil {
				return protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("resolve branch tip %q", handle.BranchName), err)
			}
			if tip := strings.TrimSpace(tipOut); tip != "" {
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
		// Guard against ever deleting the main repo root.
		absPath, _ := filepath.Abs(handle.Path)
		if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
			absPath = resolved
		}
		if absPath == m.repoRoot {
			return protocol.NewError(protocol.ErrForbidden, "refusing to remove main repository root")
		}
		if _, err := os.Stat(handle.Path); err == nil {
			if _, err := runGit(ctx, m.repoRoot, "worktree", "remove", "--force", handle.Path); err != nil {
				// Fallback if git lost track of the checkout directory.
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

func (m *Manager) gitCommitArgs(args ...string) []string {
	prefix := []string{
		"-c", "user.name=" + m.authorName,
		"-c", "user.email=" + m.authorEmail,
	}
	return append(prefix, args...)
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
	s := strings.TrimSpace(raw)
	s = invalidRefChars.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-./")
	for strings.Contains(s, "..") {
		s = strings.ReplaceAll(s, "..", "-")
	}
	for strings.HasSuffix(s, ".lock") {
		s = strings.TrimSuffix(s, ".lock")
		s = strings.Trim(s, "-./")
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
	scoped := append([]string{"--literal-pathspecs"}, args...)
	return append(append(scoped, "--"), paths...)
}

func isDirty(ctx context.Context, dir string, paths ...string) (bool, []string, error) {
	out, err := runGit(ctx, dir, verificationGitArgs([]string{"status", "--porcelain"}, paths)...)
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
		if idx := strings.Index(path, " -> "); idx >= 0 {
			path = strings.TrimSpace(path[idx+4:])
		}
		path = strings.Trim(path, `"`)
		if path != "" {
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

func sharedWorkspaceAnchor(ctx context.Context, repoPath string) (anchor string, headSHA string, err error) {
	headBytes, err := runGitBytes(ctx, repoPath, "rev-parse", "HEAD")
	if err != nil {
		return "", "", protocol.WrapError(protocol.ErrInternal, "read shared workspace HEAD", err)
	}
	headSHA = strings.TrimSpace(string(headBytes))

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
		if len(entry) == 0 {
			continue
		}
		untracked = append(untracked, string(entry))
	}
	slices.Sort(untracked)

	if len(diffBytes) == 0 && len(untracked) == 0 {
		return headSHA, headSHA, nil
	}

	sumHash := sha256.New()
	var lenBuf [8]byte
	writeChunk := func(data []byte) {
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(data)))
		sumHash.Write(lenBuf[:])
		sumHash.Write(data)
	}

	writeChunk([]byte(headSHA))
	sumHash.Write([]byte("\x00diff\x00"))
	writeChunk(diffBytes)
	sumHash.Write([]byte("\x00untracked\x00"))
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(untracked)))
	sumHash.Write(lenBuf[:])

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
			entryType = "symlink"
			payload = []byte(target)
		case info.IsDir():
			entryType = "dir"
		default:
			content, readErr := os.ReadFile(fullPath)
			if readErr != nil {
				return "", "", protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("read untracked file %q", relPath), readErr)
			}
			entryType = "file"
			payload = content
		}

		writeChunk([]byte(entryType))
		writeChunk([]byte(relPath))
		writeChunk(payload)
	}

	sum := sumHash.Sum(nil)
	anchor = fmt.Sprintf("%s+patch:%s", headSHA, hex.EncodeToString(sum)[:16])
	return anchor, headSHA, nil
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := runGitBytes(ctx, dir, args...)
	return string(out), err
}

func runGitBytes(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	// Prevent git from prompting interactively on stdin.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return stdout.Bytes(), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return stdout.Bytes(), fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}
