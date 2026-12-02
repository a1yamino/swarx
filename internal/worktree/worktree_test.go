package worktree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/a1yamino/swarx/internal/protocol"
)

func initTempRepo(t *testing.T) (string, *Manager) {
	t.Helper()
	ctx := context.Background()

	repoDir := t.TempDir()
	wtBase := t.TempDir()

	if _, err := runGit(ctx, repoDir, "init", "-b", "main"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("initial\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "exporter.go"), []byte("package csvexport\n// v1\n"), 0o644); err != nil {
		t.Fatalf("write exporter.go: %v", err)
	}
	if _, err := runGit(ctx, repoDir, "add", "-A"); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if _, err := runGit(ctx, repoDir, "-c", "user.name=Test", "-c", "user.email=test@local", "commit", "-m", "initial commit"); err != nil {
		t.Fatalf("git commit: %v", err)
	}

	mgr, err := NewManager(repoDir, WithWorktreeRoot(wtBase))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return repoDir, mgr
}

func TestShouldIsolateModes(t *testing.T) {
	if ShouldIsolate(protocol.WorktreeOff, 5) {
		t.Fatal("WorktreeOff must not isolate even with active writers")
	}
	if !ShouldIsolate(protocol.WorktreeOn, 0) {
		t.Fatal("WorktreeOn must always isolate")
	}
	if ShouldIsolate(protocol.WorktreeAuto, 0) {
		t.Fatal("WorktreeAuto with 0 existing writers should share workspace")
	}
	if !ShouldIsolate(protocol.WorktreeAuto, 1) {
		t.Fatal("WorktreeAuto with >=1 existing writer must isolate")
	}
}

func TestSharedWorkspacePrepareAndCleanupNoop(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h, err := mgr.Prepare(ctx, PrepareOptions{
		TaskID:                "task-1",
		WorkerID:              "w-1",
		WorkerName:            "fixer",
		Mode:                  protocol.WorktreeAuto,
		ExistingActiveWriters: 0,
	})
	if err != nil {
		t.Fatalf("Prepare shared: %v", err)
	}
	if !h.Shared || h.Path != mgr.RepoRoot() || h.BranchName != "" {
		t.Fatalf("unexpected shared handle: %+v", h)
	}
	if h.TaskRootGitKind != protocol.TaskRootGitCheckout || h.TaskRootBranch != "main" {
		t.Fatalf("expected the regular Git checkout on main: %+v", h)
	}

	// Cleanup on shared handle must be a safe no-op and never remove the repo.
	if err := mgr.Cleanup(ctx, h, CleanupOptions{ExplicitDiscard: true}); err != nil {
		t.Fatalf("Cleanup shared: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "README.md")); err != nil {
		t.Fatalf("shared cleanup damaged repo: %v", err)
	}
}

func TestIsolatedBranchCommitVerifyDiffAndAuthorizedMerge(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h, err := mgr.Prepare(ctx, PrepareOptions{
		TaskID:     "task-42",
		WorkerID:   "w-fixer",
		WorkerName: "csv-fixer",
		Mode:       protocol.WorktreeOn,
	})
	if err != nil {
		t.Fatalf("Prepare isolated: %v", err)
	}
	if h.Shared {
		t.Fatal("expected isolated worktree")
	}
	if h.BranchName != "swarm/task-42/csv-fixer" {
		t.Fatalf("unexpected branch name: %q", h.BranchName)
	}

	// Main repo must stay completely clean (worktree dir does not pollute main).
	dirty, files, err := mgr.IsMainDirty(ctx)
	if err != nil || dirty {
		t.Fatalf("main repo became dirty after Prepare: dirty=%v files=%v err=%v", dirty, files, err)
	}

	// Edit a file inside the worker worktree.
	fixedContent := "package csvexport\n// v2 fixed\n"
	if err := os.WriteFile(filepath.Join(h.Path, "exporter.go"), []byte(fixedContent), 0o644); err != nil {
		t.Fatalf("write worktree file: %v", err)
	}

	// Commit to worker's independent branch and obtain immutable SHA anchor.
	anchor, err := mgr.CommitAnchor(ctx, h, "fix(csv): escape special characters")
	if err != nil {
		t.Fatalf("CommitAnchor: %v", err)
	}
	if !anchor.Committed || !anchor.HasChanges || anchor.HeadSHA == "" || anchor.HeadSHA == anchor.BaseSHA {
		t.Fatalf("unexpected anchor: %+v", anchor)
	}
	if !slices.Equal(anchor.ChangedFiles, []string{"exporter.go"}) {
		t.Fatalf("unexpected changed files: %v", anchor.ChangedFiles)
	}
	if !strings.Contains(anchor.PatchSummary, "// v2 fixed") {
		t.Fatalf("expected patch summary to include fix, got: %q", anchor.PatchSummary)
	}

	// Main workspace still has old content before merge.
	mainBefore, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go"))
	if string(mainBefore) != "package csvexport\n// v1\n" {
		t.Fatalf("main workspace changed prematurely: %q", string(mainBefore))
	}

	// Calling CommitAnchor again when clean is idempotent and preserves SHA.
	anchor2, err := mgr.CommitAnchor(ctx, h, "ignored")
	if err != nil {
		t.Fatalf("second CommitAnchor: %v", err)
	}
	if anchor2.Committed || anchor2.HeadSHA != anchor.HeadSHA {
		t.Fatalf("expected idempotent anchor, got: %+v", anchor2)
	}

	h.HeadSHA = anchor.HeadSHA
	if err := mgr.VerifyAnchor(ctx, h, anchor.HeadSHA); err != nil {
		t.Fatalf("VerifyAnchor failed on valid anchor: %v", err)
	}

	// Unauthorized lead merge must fail safely and keep worktree & branch.
	unauthRes, unauthErr := mgr.Merge(ctx, MergeOptions{
		Handle:         h,
		ExpectedSHA:    anchor.HeadSHA,
		AllowLeadMerge: false,
		Actor:          protocol.MemberLead,
	})
	if !protocol.IsCode(unauthErr, protocol.ErrMergeNotAuthorized) {
		t.Fatalf("expected ErrMergeNotAuthorized, got %v", unauthErr)
	}
	if unauthRes.Merged || unauthRes.Conflict == nil || unauthRes.Conflict.Reason != ReasonUnauthorized {
		t.Fatalf("unexpected unauthorized merge result: %+v", unauthRes)
	}
	if _, err := os.Stat(h.Path); err != nil {
		t.Fatalf("worktree was removed on unauthorized merge: %v", err)
	}

	// Cleanup before merge must be refused unless ExplicitDiscard is set.
	if err := mgr.Cleanup(ctx, h, CleanupOptions{ConfirmedMerged: true}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict refusing cleanup of unmerged commit, got: %v", err)
	}

	// Authorized lead merge succeeds and cleans up when CleanupAfter=true.
	mergeRes, err := mgr.Merge(ctx, MergeOptions{
		Handle:         h,
		ExpectedSHA:    anchor.HeadSHA,
		AllowLeadMerge: true,
		Actor:          protocol.MemberLead,
		CleanupAfter:   true,
	})
	if err != nil {
		t.Fatalf("authorized Merge failed: %v", err)
	}
	if !mergeRes.Merged || !mergeRes.CleanedUp {
		t.Fatalf("expected merged and cleaned up, got: %+v", mergeRes)
	}

	mainAfter, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go"))
	if string(mainAfter) != fixedContent {
		t.Fatalf("main workspace missing merged content: %q", string(mainAfter))
	}
	if _, err := os.Stat(h.Path); !os.IsNotExist(err) {
		t.Fatalf("expected worktree directory to be removed after cleanup, err=%v", err)
	}
	if branchExists(ctx, repoDir, h.BranchName) {
		t.Fatalf("expected branch %q to be deleted after cleanup", h.BranchName)
	}
}

func TestMergeSHADriftBlocked(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h, err := mgr.Prepare(ctx, PrepareOptions{
		TaskID:     "task-drift",
		WorkerID:   "w-1",
		WorkerName: "fixer",
		Mode:       protocol.WorktreeOn,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if err := os.WriteFile(filepath.Join(h.Path, "exporter.go"), []byte("package csvexport\n// verified\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	verified, err := mgr.CommitAnchor(ctx, h, "verified commit")
	if err != nil {
		t.Fatalf("CommitAnchor: %v", err)
	}

	// Case A: uncommitted dirty modification inside worker worktree after verification.
	if err := os.WriteFile(filepath.Join(h.Path, "exporter.go"), []byte("package csvexport\n// sneaky edit\n"), 0o644); err != nil {
		t.Fatalf("write dirty edit: %v", err)
	}
	resDirty, errDirty := mgr.Merge(ctx, MergeOptions{
		Handle:         h,
		ExpectedSHA:    verified.HeadSHA,
		AllowLeadMerge: true,
	})
	if !protocol.IsCode(errDirty, protocol.ErrSHADrift) || resDirty.Conflict == nil || resDirty.Conflict.Reason != ReasonSHADrift {
		t.Fatalf("expected sha_drift on dirty worker worktree, got res=%+v err=%v", resDirty, errDirty)
	}

	// Case B: a second commit advances the branch beyond the verified SHA.
	if _, err := mgr.CommitAnchor(ctx, h, "unverified follow-up commit"); err != nil {
		t.Fatalf("second CommitAnchor: %v", err)
	}
	resTip, errTip := mgr.Merge(ctx, MergeOptions{
		Handle:         h,
		ExpectedSHA:    verified.HeadSHA,
		AllowLeadMerge: true,
	})
	if !protocol.IsCode(errTip, protocol.ErrSHADrift) || resTip.Conflict == nil || resTip.Conflict.Reason != ReasonSHADrift {
		t.Fatalf("expected sha_drift on moved branch tip, got res=%+v err=%v", resTip, errTip)
	}

	// Main repo must remain untouched.
	mainContent, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go"))
	if string(mainContent) != "package csvexport\n// v1\n" {
		t.Fatalf("main repo modified despite SHA drift: %q", string(mainContent))
	}
}

func TestMergeDirtyMainWorktreePreservesUserEdits(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h, err := mgr.Prepare(ctx, PrepareOptions{
		TaskID:     "task-dirty",
		WorkerID:   "w-1",
		WorkerName: "fixer",
		Mode:       protocol.WorktreeOn,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if err := os.WriteFile(filepath.Join(h.Path, "exporter.go"), []byte("package csvexport\n// worker fix\n"), 0o644); err != nil {
		t.Fatalf("write worker file: %v", err)
	}
	anchor, err := mgr.CommitAnchor(ctx, h, "worker fix")
	if err != nil {
		t.Fatalf("CommitAnchor: %v", err)
	}

	// User has uncommitted edits in main worktree (both modified tracked file and untracked file).
	userEdit := "package csvexport\n// user WIP do not lose!\n"
	if err := os.WriteFile(filepath.Join(repoDir, "exporter.go"), []byte(userEdit), 0o644); err != nil {
		t.Fatalf("write user WIP: %v", err)
	}
	userScratch := "my local notes\n"
	if err := os.WriteFile(filepath.Join(repoDir, "notes.txt"), []byte(userScratch), 0o644); err != nil {
		t.Fatalf("write untracked notes: %v", err)
	}

	res, err := mgr.Merge(ctx, MergeOptions{
		Handle:         h,
		ExpectedSHA:    anchor.HeadSHA,
		AllowLeadMerge: true,
		Actor:          protocol.MemberUser,
	})
	if !protocol.IsCode(err, protocol.ErrDirtyWorktree) {
		t.Fatalf("expected ErrDirtyWorktree, got %v", err)
	}
	if res.Merged || res.Conflict == nil || res.Conflict.Reason != ReasonDirtyWorktree {
		t.Fatalf("unexpected dirty merge result: %+v", res)
	}
	if !slices.Contains(res.ConflictedFiles, "exporter.go") || !slices.Contains(res.ConflictedFiles, "notes.txt") {
		t.Fatalf("expected dirty files reported, got: %v", res.ConflictedFiles)
	}

	// Verify zero bytes of user uncommitted edits were lost or modified.
	gotUserEdit, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go"))
	if string(gotUserEdit) != userEdit {
		t.Fatalf("user modified file was altered!\n got: %q\nwant: %q", string(gotUserEdit), userEdit)
	}
	gotNotes, _ := os.ReadFile(filepath.Join(repoDir, "notes.txt"))
	if string(gotNotes) != userScratch {
		t.Fatalf("user untracked file was altered: %q", string(gotNotes))
	}

	// Worker worktree and branch remain preserved.
	if !branchExists(ctx, repoDir, h.BranchName) {
		t.Fatal("worker branch was unexpectedly removed")
	}
	if _, err := os.Stat(h.Path); err != nil {
		t.Fatalf("worker worktree was unexpectedly removed: %v", err)
	}
}

func TestMergeConflictAbortsCleanlyAndPreservesWorktree(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h, err := mgr.Prepare(ctx, PrepareOptions{
		TaskID:     "task-conflict",
		WorkerID:   "w-1",
		WorkerName: "fixer",
		Mode:       protocol.WorktreeOn,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	// Worker modifies exporter.go on its branch.
	if err := os.WriteFile(filepath.Join(h.Path, "exporter.go"), []byte("package csvexport\n// worker branch line\n"), 0o644); err != nil {
		t.Fatalf("write worker file: %v", err)
	}
	anchor, err := mgr.CommitAnchor(ctx, h, "worker change")
	if err != nil {
		t.Fatalf("CommitAnchor: %v", err)
	}

	// Meanwhile main commits a conflicting edit to the exact same line.
	mainContent := "package csvexport\n// main branch conflicting line\n"
	if err := os.WriteFile(filepath.Join(repoDir, "exporter.go"), []byte(mainContent), 0o644); err != nil {
		t.Fatalf("write main conflicting file: %v", err)
	}
	if _, err := runGit(ctx, repoDir, "add", "exporter.go"); err != nil {
		t.Fatalf("git add main: %v", err)
	}
	if _, err := runGit(ctx, repoDir, "-c", "user.name=Main", "-c", "user.email=main@local", "commit", "-m", "main conflicting change"); err != nil {
		t.Fatalf("git commit main: %v", err)
	}
	mainHeadBefore, err := mgr.MainHeadSHA(ctx)
	if err != nil {
		t.Fatalf("MainHeadSHA: %v", err)
	}

	res, err := mgr.Merge(ctx, MergeOptions{
		Handle:         h,
		ExpectedSHA:    anchor.HeadSHA,
		AllowLeadMerge: true,
	})
	if !protocol.IsCode(err, protocol.ErrMergeConflict) {
		t.Fatalf("expected ErrMergeConflict, got %v", err)
	}
	if res.Merged || res.Conflict == nil || res.Conflict.Reason != ReasonMergeConflict {
		t.Fatalf("unexpected conflict result: %+v", res)
	}
	if !slices.Equal(res.ConflictedFiles, []string{"exporter.go"}) {
		t.Fatalf("expected exporter.go in ConflictedFiles, got %v", res.ConflictedFiles)
	}

	// Main repo must be completely clean (merge aborted, no conflict markers, HEAD unchanged).
	dirty, dirtyFiles, err := mgr.IsMainDirty(ctx)
	if err != nil || dirty {
		t.Fatalf("main repo left dirty after conflict abort: dirty=%v files=%v err=%v", dirty, dirtyFiles, err)
	}
	mainHeadAfter, _ := mgr.MainHeadSHA(ctx)
	if mainHeadAfter != mainHeadBefore {
		t.Fatalf("main HEAD moved on aborted merge: %s -> %s", mainHeadBefore, mainHeadAfter)
	}
	gotMain, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go"))
	if string(gotMain) != mainContent {
		t.Fatalf("main exporter.go corrupted after conflict abort: %q", string(gotMain))
	}

	// Explicit discard cleans up unmerged branch and worktree cleanly.
	if err := mgr.Cleanup(ctx, h, CleanupOptions{}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("expected ErrForbidden when neither ConfirmedMerged nor ExplicitDiscard is set, got %v", err)
	}
	if err := mgr.Cleanup(ctx, h, CleanupOptions{ExplicitDiscard: true}); err != nil {
		t.Fatalf("Cleanup ExplicitDiscard failed: %v", err)
	}
	if branchExists(ctx, repoDir, h.BranchName) {
		t.Fatal("branch still exists after ExplicitDiscard")
	}
	if _, err := os.Stat(h.Path); !os.IsNotExist(err) {
		t.Fatalf("worktree path still exists after ExplicitDiscard: %v", err)
	}
}

func TestParallelWorkersNonConflictingSequentialMerge(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h1, err := mgr.Prepare(ctx, PrepareOptions{
		TaskID:     "task-par",
		WorkerID:   "w-1",
		WorkerName: "csv",
		Mode:       protocol.WorktreeOn,
	})
	if err != nil {
		t.Fatalf("Prepare w1: %v", err)
	}
	h2, err := mgr.Prepare(ctx, PrepareOptions{
		TaskID:                "task-par",
		WorkerID:              "w-2",
		WorkerName:            "json",
		Mode:                  protocol.WorktreeAuto,
		ExistingActiveWriters: 1,
	})
	if err != nil {
		t.Fatalf("Prepare w2: %v", err)
	}
	if h2.Shared {
		t.Fatal("expected second concurrent writer in auto mode to be isolated")
	}

	if err := os.WriteFile(filepath.Join(h1.Path, "csv.go"), []byte("package csvexport\n// csv\n"), 0o644); err != nil {
		t.Fatalf("write csv.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(h2.Path, "json.go"), []byte("package csvexport\n// json\n"), 0o644); err != nil {
		t.Fatalf("write json.go: %v", err)
	}

	a1, err := mgr.CommitAnchor(ctx, h1, "add csv.go")
	if err != nil {
		t.Fatalf("CommitAnchor w1: %v", err)
	}
	a2, err := mgr.CommitAnchor(ctx, h2, "add json.go")
	if err != nil {
		t.Fatalf("CommitAnchor w2: %v", err)
	}

	// Merge worker 1 (fast-forward) then worker 2 (true merge commit).
	if res, err := mgr.Merge(ctx, MergeOptions{Handle: h1, ExpectedSHA: a1.HeadSHA, AllowLeadMerge: true, CleanupAfter: true}); err != nil || !res.Merged {
		t.Fatalf("merge w1 failed: res=%+v err=%v", res, err)
	}
	if res, err := mgr.Merge(ctx, MergeOptions{Handle: h2, ExpectedSHA: a2.HeadSHA, AllowLeadMerge: true, CleanupAfter: true}); err != nil || !res.Merged {
		t.Fatalf("merge w2 failed: res=%+v err=%v", res, err)
	}

	if _, err := os.Stat(filepath.Join(repoDir, "csv.go")); err != nil {
		t.Fatalf("missing csv.go after merge: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "json.go")); err != nil {
		t.Fatalf("missing json.go after merge: %v", err)
	}
}

func TestCleanupRejectsStaleMergedHeadSHAWhenBranchHasNewerUnmergedCommit(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h, err := mgr.Prepare(ctx, PrepareOptions{
		TaskID:     "task-stale",
		WorkerID:   "w-1",
		WorkerName: "fixer",
		Mode:       protocol.WorktreeOn,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	// Commit 1 and merge it into main (without cleanup yet).
	if err := os.WriteFile(filepath.Join(h.Path, "exporter.go"), []byte("package csvexport\n// commit 1\n"), 0o644); err != nil {
		t.Fatalf("write c1: %v", err)
	}
	a1, err := mgr.CommitAnchor(ctx, h, "commit 1")
	if err != nil {
		t.Fatalf("CommitAnchor c1: %v", err)
	}
	h.HeadSHA = a1.HeadSHA
	if res, err := mgr.Merge(ctx, MergeOptions{
		Handle:         h,
		ExpectedSHA:    a1.HeadSHA,
		AllowLeadMerge: true,
		CleanupAfter:   false,
	}); err != nil || !res.Merged {
		t.Fatalf("merge c1 failed: res=%+v err=%v", res, err)
	}

	// Case A: worker makes uncommitted dirty edit in worktree after c1 merged.
	if err := os.WriteFile(filepath.Join(h.Path, "exporter.go"), []byte("package csvexport\n// dirty WIP\n"), 0o644); err != nil {
		t.Fatalf("write dirty WIP: %v", err)
	}
	if err := mgr.Cleanup(ctx, h, CleanupOptions{ConfirmedMerged: true}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict refusing cleanup with dirty worker worktree, got %v", err)
	}

	// Case B: worker commits c2 on the same branch while h.HeadSHA still holds stale merged a1.HeadSHA.
	if _, err := mgr.CommitAnchor(ctx, h, "commit 2 unmerged"); err != nil {
		t.Fatalf("CommitAnchor c2: %v", err)
	}
	if err := mgr.Cleanup(ctx, h, CleanupOptions{ConfirmedMerged: true}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict refusing cleanup when branch tip has newer unmerged commit, got %v", err)
	}

	// Both branch and worktree must remain intact so unmerged work is not lost.
	if !branchExists(ctx, repoDir, h.BranchName) {
		t.Fatal("branch with unmerged commit was deleted!")
	}
	if _, err := os.Stat(h.Path); err != nil {
		t.Fatalf("worktree with unmerged commit was deleted: %v", err)
	}
}

func TestMergeWithEmptyExpectedSHAStillChecksDirtyWorkerWorktree(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h, err := mgr.Prepare(ctx, PrepareOptions{
		TaskID:     "task-empty-sha",
		WorkerID:   "w-1",
		WorkerName: "fixer",
		Mode:       protocol.WorktreeOn,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if err := os.WriteFile(filepath.Join(h.Path, "exporter.go"), []byte("package csvexport\n// committed\n"), 0o644); err != nil {
		t.Fatalf("write committed: %v", err)
	}
	if _, err := mgr.CommitAnchor(ctx, h, "commit 1"); err != nil {
		t.Fatalf("CommitAnchor: %v", err)
	}

	// Leave an uncommitted dirty modification inside the worker worktree, and
	// clear both Handle.HeadSHA and MergeOptions.ExpectedSHA.
	if err := os.WriteFile(filepath.Join(h.Path, "exporter.go"), []byte("package csvexport\n// uncommitted dirty\n"), 0o644); err != nil {
		t.Fatalf("write dirty: %v", err)
	}
	h.HeadSHA = ""

	res, err := mgr.Merge(ctx, MergeOptions{
		Handle:         h,
		ExpectedSHA:    "",
		AllowLeadMerge: true,
	})
	if !protocol.IsCode(err, protocol.ErrSHADrift) || res.Merged || res.Conflict == nil || res.Conflict.Reason != ReasonSHADrift {
		t.Fatalf("expected ErrSHADrift even with empty ExpectedSHA when worker worktree is dirty, got res=%+v err=%v", res, err)
	}

	// Main repo must remain unmodified.
	mainContent, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go"))
	if string(mainContent) != "package csvexport\n// v1\n" {
		t.Fatalf("main repo changed unexpectedly: %q", string(mainContent))
	}
}

func assertSHADrift(t *testing.T, err error, expectedAnchor string) {
	t.Helper()
	if !protocol.IsCode(err, protocol.ErrSHADrift) {
		t.Fatalf("expected ErrSHADrift, got %v", err)
	}
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Details == nil {
		t.Fatalf("expected structured protocol.Error with details, got %T: %v", err, err)
	}
	if gotExpected, _ := pe.Details["expected_sha"].(string); gotExpected != expectedAnchor {
		t.Fatalf("expected_sha detail = %q, want %q", gotExpected, expectedAnchor)
	}
	if gotActual, _ := pe.Details["actual_sha"].(string); gotActual == "" || gotActual == expectedAnchor {
		t.Fatalf("actual_sha detail = %q, want non-empty value distinct from %q", gotActual, expectedAnchor)
	}
}

func TestSharedWorkspaceAnchorAndDriftDetection(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h, err := mgr.Prepare(ctx, PrepareOptions{
		TaskID:                "task-shared-anchor",
		WorkerID:              "w-1",
		WorkerName:            "fixer",
		Mode:                  protocol.WorktreeAuto,
		ExistingActiveWriters: 0,
	})
	if err != nil {
		t.Fatalf("Prepare shared: %v", err)
	}
	if !h.Shared {
		t.Fatal("expected shared workspace handle")
	}

	// 1. Clean shared workspace returns plain HEAD SHA.
	cleanAnchor, err := mgr.CommitAnchor(ctx, h, "")
	if err != nil {
		t.Fatalf("CommitAnchor clean: %v", err)
	}
	if cleanAnchor.Committed || cleanAnchor.HasChanges {
		t.Fatalf("expected uncommitted clean anchor, got %+v", cleanAnchor)
	}
	if cleanAnchor.HeadSHA != h.BaseSHA {
		t.Fatalf("clean anchor HeadSHA = %q, want plain HEAD %q", cleanAnchor.HeadSHA, h.BaseSHA)
	}
	if err := mgr.VerifyAnchor(ctx, h, cleanAnchor.HeadSHA); err != nil {
		t.Fatalf("VerifyAnchor clean failed: %v", err)
	}

	// 2. Uncommitted tracked edit produces <HEAD>+patch:<16hex> and passes VerifyAnchor while unchanged.
	if err := os.WriteFile(filepath.Join(repoDir, "exporter.go"), []byte("package csvexport\n// v2\n"), 0o644); err != nil {
		t.Fatalf("write tracked edit: %v", err)
	}
	dirtyAnchor, err := mgr.CommitAnchor(ctx, h, "")
	if err != nil {
		t.Fatalf("CommitAnchor dirty: %v", err)
	}
	if dirtyAnchor.Committed || !dirtyAnchor.HasChanges {
		t.Fatalf("expected HasChanges=true Committed=false, got %+v", dirtyAnchor)
	}
	patchPattern := regexp.MustCompile("^" + regexp.QuoteMeta(h.BaseSHA) + `\+patch:[0-9a-f]{16}$`)
	if !patchPattern.MatchString(dirtyAnchor.HeadSHA) {
		t.Fatalf("dirty anchor HeadSHA = %q, want <HEAD>+patch:<16hex>", dirtyAnchor.HeadSHA)
	}
	if err := mgr.VerifyAnchor(ctx, h, dirtyAnchor.HeadSHA); err != nil {
		t.Fatalf("VerifyAnchor failed on unchanged dirty workspace: %v", err)
	}

	// Independent evidence generated after submission stays outside the anchor.
	output, err := NewVerificationOutput(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"browser-check.mjs", "screen.png"} {
		if err := os.WriteFile(filepath.Join(output, name), []byte("evidence"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := mgr.VerifyAnchor(ctx, h, dirtyAnchor.HeadSHA); err != nil {
		t.Fatalf("verification output invalidated the submitted workspace: %v", err)
	}

	// 3. Modifying tracked file after anchor must return ErrSHADrift.
	if err := os.WriteFile(filepath.Join(repoDir, "exporter.go"), []byte("package csvexport\n// v3 sneaky\n"), 0o644); err != nil {
		t.Fatalf("modify tracked file post-anchor: %v", err)
	}
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, dirtyAnchor.HeadSHA), dirtyAnchor.HeadSHA)

	// Re-anchor and verify passes.
	reanchored, err := mgr.CommitAnchor(ctx, h, "")
	if err != nil {
		t.Fatalf("re-anchor after tracked edit: %v", err)
	}
	if err := mgr.VerifyAnchor(ctx, h, reanchored.HeadSHA); err != nil {
		t.Fatalf("VerifyAnchor after re-anchor failed: %v", err)
	}

	// 4. Adding an untracked file (with spaces in filename) must return ErrSHADrift.
	untrackedPath := filepath.Join(repoDir, "extra notes.txt")
	if err := os.WriteFile(untrackedPath, []byte("draft 1\n"), 0o644); err != nil {
		t.Fatalf("write untracked file: %v", err)
	}
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, reanchored.HeadSHA), reanchored.HeadSHA)

	withUntracked, err := mgr.CommitAnchor(ctx, h, "")
	if err != nil {
		t.Fatalf("CommitAnchor with untracked file: %v", err)
	}
	if err := mgr.VerifyAnchor(ctx, h, withUntracked.HeadSHA); err != nil {
		t.Fatalf("VerifyAnchor with untracked file failed: %v", err)
	}

	// 5. Modifying the untracked file must return ErrSHADrift.
	if err := os.WriteFile(untrackedPath, []byte("draft 2\n"), 0o644); err != nil {
		t.Fatalf("modify untracked file: %v", err)
	}
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, withUntracked.HeadSHA), withUntracked.HeadSHA)

	withModifiedUntracked, err := mgr.CommitAnchor(ctx, h, "")
	if err != nil {
		t.Fatalf("CommitAnchor after modifying untracked file: %v", err)
	}
	if err := mgr.VerifyAnchor(ctx, h, withModifiedUntracked.HeadSHA); err != nil {
		t.Fatalf("VerifyAnchor after re-anchoring untracked file failed: %v", err)
	}

	// 6. Adding an untracked symlink (dangling target) must return ErrSHADrift and re-anchor cleanly.
	symlinkPath := filepath.Join(repoDir, "dangling-link")
	if err := os.Symlink("missing-target-1", symlinkPath); err != nil {
		t.Fatalf("create dangling symlink: %v", err)
	}
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, withModifiedUntracked.HeadSHA), withModifiedUntracked.HeadSHA)

	withSymlink, err := mgr.CommitAnchor(ctx, h, "")
	if err != nil {
		t.Fatalf("CommitAnchor with dangling symlink: %v", err)
	}
	if !patchPattern.MatchString(withSymlink.HeadSHA) {
		t.Fatalf("symlink anchor HeadSHA = %q, want <HEAD>+patch:<16hex>", withSymlink.HeadSHA)
	}
	if err := mgr.VerifyAnchor(ctx, h, withSymlink.HeadSHA); err != nil {
		t.Fatalf("VerifyAnchor with dangling symlink failed: %v", err)
	}

	// Changing symlink target must return ErrSHADrift.
	if err := os.Remove(symlinkPath); err != nil {
		t.Fatalf("remove symlink: %v", err)
	}
	if err := os.Symlink("missing-target-2", symlinkPath); err != nil {
		t.Fatalf("recreate symlink with new target: %v", err)
	}
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, withSymlink.HeadSHA), withSymlink.HeadSHA)

	// 7. Advancing HEAD after a clean anchor must also return ErrSHADrift.
	if _, err := runGit(ctx, repoDir, "add", "-A"); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if _, err := runGit(ctx, repoDir, "-c", "user.name=Test", "-c", "user.email=test@local", "commit", "-m", "advance head"); err != nil {
		t.Fatalf("git commit: %v", err)
	}
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, cleanAnchor.HeadSHA), cleanAnchor.HeadSHA)
}

func TestSharedWorkspaceAnchorHashCollisionResistance(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h, err := mgr.Prepare(ctx, PrepareOptions{
		TaskID:                "task-collision",
		WorkerID:              "w-1",
		WorkerName:            "fixer",
		Mode:                  protocol.WorktreeAuto,
		ExistingActiveWriters: 0,
	})
	if err != nil {
		t.Fatalf("Prepare shared: %v", err)
	}

	// Regression 1: replacing an untracked regular file `foo` ("bar") with a
	// symlink `foo -> "bar"` must not collide and must trigger ErrSHADrift.
	fooPath := filepath.Join(repoDir, "foo")
	if err := os.WriteFile(fooPath, []byte("bar"), 0o644); err != nil {
		t.Fatalf("write foo file: %v", err)
	}
	fileAnchor, err := mgr.CommitAnchor(ctx, h, "")
	if err != nil {
		t.Fatalf("CommitAnchor foo file: %v", err)
	}
	if err := os.Remove(fooPath); err != nil {
		t.Fatalf("remove foo file: %v", err)
	}
	if err := os.Symlink("bar", fooPath); err != nil {
		t.Fatalf("create foo symlink: %v", err)
	}
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, fileAnchor.HeadSHA), fileAnchor.HeadSHA)

	symlinkAnchor, err := mgr.CommitAnchor(ctx, h, "")
	if err != nil {
		t.Fatalf("CommitAnchor foo symlink: %v", err)
	}
	if symlinkAnchor.HeadSHA == fileAnchor.HeadSHA {
		t.Fatalf("file and symlink produced identical anchor %q", symlinkAnchor.HeadSHA)
	}
	if err := os.Remove(fooPath); err != nil {
		t.Fatalf("remove foo symlink: %v", err)
	}

	// Regression 2: cross-file boundary collision (`a`="foo" + `b`="bar" vs
	// single file `a`="foob\x00bar") must produce distinct anchors and trigger ErrSHADrift.
	aPath := filepath.Join(repoDir, "a")
	bPath := filepath.Join(repoDir, "b")
	if err := os.WriteFile(aPath, []byte("foo"), 0o644); err != nil {
		t.Fatalf("write a: %v", err)
	}
	if err := os.WriteFile(bPath, []byte("bar"), 0o644); err != nil {
		t.Fatalf("write b: %v", err)
	}
	twoFileAnchor, err := mgr.CommitAnchor(ctx, h, "")
	if err != nil {
		t.Fatalf("CommitAnchor two files: %v", err)
	}

	if err := os.Remove(bPath); err != nil {
		t.Fatalf("remove b: %v", err)
	}
	if err := os.WriteFile(aPath, []byte("foob\x00bar"), 0o644); err != nil {
		t.Fatalf("rewrite a with boundary payload: %v", err)
	}
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, twoFileAnchor.HeadSHA), twoFileAnchor.HeadSHA)

	oneFileAnchor, err := mgr.CommitAnchor(ctx, h, "")
	if err != nil {
		t.Fatalf("CommitAnchor one file: %v", err)
	}
	if oneFileAnchor.HeadSHA == twoFileAnchor.HeadSHA {
		t.Fatalf("cross-file boundary collision produced identical anchor %q", oneFileAnchor.HeadSHA)
	}
}

func TestWithStateDirIsolatesWorktreeRoot(t *testing.T) {
	repoDir, _ := initTempRepo(t)
	customState := filepath.Join(t.TempDir(), "isolated-state")
	mgr, err := NewManager(repoDir, WithStateDir(customState))
	if err != nil {
		t.Fatalf("NewManager with WithStateDir: %v", err)
	}
	wantPrefix := filepath.Join(customState, "worktrees") + string(filepath.Separator)
	if !strings.HasPrefix(mgr.WorktreeRoot(), wantPrefix) {
		t.Fatalf("expected WorktreeRoot under %q, got %q", wantPrefix, mgr.WorktreeRoot())
	}
}
