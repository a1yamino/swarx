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

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func writeFile(t *testing.T, dir, rel, content string) string {
	t.Helper()
	p := filepath.Join(dir, rel)
	testutil.NoError(t, os.WriteFile(p, []byte(content), 0o644), "write "+rel)
	return p
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runGit(context.Background(), dir, args...)
	testutil.NoError(t, err, "git "+strings.Join(args, " "))
	return out
}

func mustPrepare(t *testing.T, mgr *Manager, opts PrepareOptions) Handle {
	t.Helper()
	h, err := mgr.Prepare(context.Background(), opts)
	testutil.NoError(t, err, "Prepare")
	return h
}

func mustCommit(t *testing.T, mgr *Manager, h Handle, msg string) Anchor {
	t.Helper()
	a, err := mgr.CommitAnchor(context.Background(), h, msg)
	testutil.NoError(t, err, "CommitAnchor")
	return a
}

func initTempRepo(t *testing.T) (string, *Manager) {
	t.Helper()
	repoDir, wtBase := t.TempDir(), t.TempDir()
	mustGit(t, repoDir, "init", "-b", "main")
	writeFile(t, repoDir, "README.md", "initial\n")
	writeFile(t, repoDir, "exporter.go", "package csvexport\n// v1\n")
	mustGit(t, repoDir, "add", "-A")
	mustGit(t, repoDir, "-c", "user.name=Test", "-c", "user.email=test@local", "commit", "-m", "initial commit")

	mgr, err := NewManager(repoDir, WithWorktreeRoot(wtBase))
	testutil.NoError(t, err, "NewManager")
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

	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-1", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeAuto})
	if !h.Shared || h.Path != mgr.RepoRoot() || h.BranchName != "" {
		t.Fatalf("unexpected shared handle: %+v", h)
	}
	if h.TaskRootGitKind != protocol.TaskRootGitCheckout || h.TaskRootBranch != "main" {
		t.Fatalf("expected the regular Git checkout on main: %+v", h)
	}

	testutil.NoError(t, mgr.Cleanup(ctx, h, CleanupOptions{ExplicitDiscard: true}), "Cleanup shared")
	if _, err := os.Stat(filepath.Join(repoDir, "README.md")); err != nil {
		t.Fatalf("shared cleanup damaged repo: %v", err)
	}
}

func TestIsolatedBranchCommitVerifyDiffAndAuthorizedMerge(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-42", WorkerID: "w-fixer", WorkerName: "csv-fixer", Mode: protocol.WorktreeOn})
	if h.Shared || h.BranchName != "swarm/task-42/csv-fixer" {
		t.Fatalf("unexpected isolated handle: %+v", h)
	}

	// Main repo must stay completely clean (worktree dir does not pollute main).
	if dirty, files, err := isDirty(ctx, repoDir); err != nil || dirty {
		t.Fatalf("main repo became dirty after Prepare: dirty=%v files=%v err=%v", dirty, files, err)
	}

	fixedContent := "package csvexport\n// v2 fixed\n"
	writeFile(t, h.Path, "exporter.go", fixedContent)

	anchor := mustCommit(t, mgr, h, "fix(csv): escape special characters")
	if !anchor.Committed || !anchor.HasChanges || anchor.HeadSHA == "" || anchor.HeadSHA == anchor.BaseSHA {
		t.Fatalf("unexpected anchor: %+v", anchor)
	}
	if !slices.Equal(anchor.ChangedFiles, []string{"exporter.go"}) {
		t.Fatalf("unexpected changed files: %v", anchor.ChangedFiles)
	}
	if !strings.Contains(anchor.PatchSummary, "// v2 fixed") {
		t.Fatalf("expected patch summary to include fix, got: %q", anchor.PatchSummary)
	}

	if mainBefore, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go")); string(mainBefore) != "package csvexport\n// v1\n" {
		t.Fatalf("main workspace changed prematurely: %q", string(mainBefore))
	}

	// Calling CommitAnchor again when clean is idempotent and preserves SHA.
	if anchor2 := mustCommit(t, mgr, h, "ignored"); anchor2.Committed || anchor2.HeadSHA != anchor.HeadSHA {
		t.Fatalf("expected idempotent anchor, got: %+v", anchor2)
	}

	h.HeadSHA = anchor.HeadSHA
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, anchor.HeadSHA), "VerifyAnchor")

	// Unauthorized lead merge must fail safely and keep worktree & branch.
	unauthRes, unauthErr := mgr.Merge(ctx, MergeOptions{Handle: h, ExpectedSHA: anchor.HeadSHA, Actor: protocol.MemberLead})
	if !protocol.IsCode(unauthErr, protocol.ErrMergeNotAuthorized) || unauthRes.Merged || unauthRes.Conflict == nil || unauthRes.Conflict.Reason != ReasonUnauthorized {
		t.Fatalf("unexpected unauthorized merge: res=%+v err=%v", unauthRes, unauthErr)
	}
	if _, err := os.Stat(h.Path); err != nil {
		t.Fatalf("worktree was removed on unauthorized merge: %v", err)
	}

	// Cleanup before merge must be refused unless ExplicitDiscard is set.
	if err := mgr.Cleanup(ctx, h, CleanupOptions{ConfirmedMerged: true}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict refusing cleanup of unmerged commit, got %v", err)
	}

	// Authorized lead merge succeeds and cleans up when CleanupAfter=true.
	mergeRes, err := mgr.Merge(ctx, MergeOptions{Handle: h, ExpectedSHA: anchor.HeadSHA, AllowLeadMerge: true, Actor: protocol.MemberLead, CleanupAfter: true})
	testutil.NoError(t, err, "authorized Merge")
	if !mergeRes.Merged || !mergeRes.CleanedUp {
		t.Fatalf("expected merged and cleaned up, got: %+v", mergeRes)
	}
	if mainAfter, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go")); string(mainAfter) != fixedContent {
		t.Fatalf("main workspace missing merged content: %q", string(mainAfter))
	}
	if _, err := os.Stat(h.Path); !os.IsNotExist(err) {
		t.Fatalf("expected worktree directory removed after cleanup, err=%v", err)
	}
	if branchExists(ctx, repoDir, h.BranchName) {
		t.Fatalf("expected branch %q deleted after cleanup", h.BranchName)
	}
}

func TestMergeSHADriftBlocked(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-drift", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeOn})
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// verified\n")
	verified := mustCommit(t, mgr, h, "verified commit")

	// Case A: uncommitted dirty modification inside worker worktree after verification.
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// sneaky edit\n")
	resDirty, errDirty := mgr.Merge(ctx, MergeOptions{Handle: h, ExpectedSHA: verified.HeadSHA, AllowLeadMerge: true})
	if !protocol.IsCode(errDirty, protocol.ErrSHADrift) || resDirty.Conflict == nil || resDirty.Conflict.Reason != ReasonSHADrift {
		t.Fatalf("expected sha_drift on dirty worker worktree, got res=%+v err=%v", resDirty, errDirty)
	}

	// Case B: a second commit advances the branch beyond the verified SHA.
	mustCommit(t, mgr, h, "unverified follow-up commit")
	resTip, errTip := mgr.Merge(ctx, MergeOptions{Handle: h, ExpectedSHA: verified.HeadSHA, AllowLeadMerge: true})
	if !protocol.IsCode(errTip, protocol.ErrSHADrift) || resTip.Conflict == nil || resTip.Conflict.Reason != ReasonSHADrift {
		t.Fatalf("expected sha_drift on moved branch tip, got res=%+v err=%v", resTip, errTip)
	}

	if mainContent, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go")); string(mainContent) != "package csvexport\n// v1\n" {
		t.Fatalf("main repo modified despite SHA drift: %q", string(mainContent))
	}
}

func TestMergeDirtyMainWorktreePreservesUserEdits(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-dirty", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeOn})
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// worker fix\n")
	anchor := mustCommit(t, mgr, h, "worker fix")

	userEdit := "package csvexport\n// user WIP do not lose!\n"
	userScratch := "my local notes\n"
	writeFile(t, repoDir, "exporter.go", userEdit)
	writeFile(t, repoDir, "notes.txt", userScratch)

	res, err := mgr.Merge(ctx, MergeOptions{Handle: h, ExpectedSHA: anchor.HeadSHA, AllowLeadMerge: true, Actor: protocol.MemberUser})
	if !protocol.IsCode(err, protocol.ErrDirtyWorktree) || res.Merged || res.Conflict == nil || res.Conflict.Reason != ReasonDirtyWorktree {
		t.Fatalf("unexpected dirty merge result: res=%+v err=%v", res, err)
	}
	if !slices.Contains(res.ConflictedFiles, "exporter.go") || !slices.Contains(res.ConflictedFiles, "notes.txt") {
		t.Fatalf("expected dirty files reported, got: %v", res.ConflictedFiles)
	}

	if gotUserEdit, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go")); string(gotUserEdit) != userEdit {
		t.Fatalf("user modified file was altered: got %q, want %q", string(gotUserEdit), userEdit)
	}
	if gotNotes, _ := os.ReadFile(filepath.Join(repoDir, "notes.txt")); string(gotNotes) != userScratch {
		t.Fatalf("user untracked file was altered: %q", string(gotNotes))
	}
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

	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-conflict", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeOn})
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// worker branch line\n")
	anchor := mustCommit(t, mgr, h, "worker change")

	mainContent := "package csvexport\n// main branch conflicting line\n"
	writeFile(t, repoDir, "exporter.go", mainContent)
	mustGit(t, repoDir, "add", "exporter.go")
	mustGit(t, repoDir, "-c", "user.name=Main", "-c", "user.email=main@local", "commit", "-m", "main conflicting change")
	mainHeadBefore, err := mgr.MainHeadSHA(ctx)
	testutil.NoError(t, err, "MainHeadSHA")

	res, err := mgr.Merge(ctx, MergeOptions{Handle: h, ExpectedSHA: anchor.HeadSHA, AllowLeadMerge: true})
	if !protocol.IsCode(err, protocol.ErrMergeConflict) || res.Merged || res.Conflict == nil || res.Conflict.Reason != ReasonMergeConflict {
		t.Fatalf("unexpected conflict result: res=%+v err=%v", res, err)
	}
	if !slices.Equal(res.ConflictedFiles, []string{"exporter.go"}) {
		t.Fatalf("expected exporter.go in ConflictedFiles, got %v", res.ConflictedFiles)
	}

	if dirty, dirtyFiles, err := isDirty(ctx, repoDir); err != nil || dirty {
		t.Fatalf("main repo left dirty after conflict abort: dirty=%v files=%v err=%v", dirty, dirtyFiles, err)
	}
	if mainHeadAfter, _ := mgr.MainHeadSHA(ctx); mainHeadAfter != mainHeadBefore {
		t.Fatalf("main HEAD moved on aborted merge: %s -> %s", mainHeadBefore, mainHeadAfter)
	}
	if gotMain, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go")); string(gotMain) != mainContent {
		t.Fatalf("main exporter.go corrupted after conflict abort: %q", string(gotMain))
	}

	if err := mgr.Cleanup(ctx, h, CleanupOptions{}); !protocol.IsCode(err, protocol.ErrForbidden) {
		t.Fatalf("expected ErrForbidden when neither ConfirmedMerged nor ExplicitDiscard is set, got %v", err)
	}
	testutil.NoError(t, mgr.Cleanup(ctx, h, CleanupOptions{ExplicitDiscard: true}), "Cleanup ExplicitDiscard")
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

	h1 := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-par", WorkerID: "w-1", WorkerName: "csv", Mode: protocol.WorktreeOn})
	h2 := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-par", WorkerID: "w-2", WorkerName: "json", Mode: protocol.WorktreeAuto, ExistingActiveWriters: 1})
	if h2.Shared {
		t.Fatal("expected second concurrent writer in auto mode to be isolated")
	}

	writeFile(t, h1.Path, "csv.go", "package csvexport\n// csv\n")
	writeFile(t, h2.Path, "json.go", "package csvexport\n// json\n")
	a1 := mustCommit(t, mgr, h1, "add csv.go")
	a2 := mustCommit(t, mgr, h2, "add json.go")

	for _, pair := range []struct {
		h Handle
		a Anchor
	}{{h1, a1}, {h2, a2}} {
		if res, err := mgr.Merge(ctx, MergeOptions{Handle: pair.h, ExpectedSHA: pair.a.HeadSHA, AllowLeadMerge: true, CleanupAfter: true}); err != nil || !res.Merged {
			t.Fatalf("merge %s failed: res=%+v err=%v", pair.h.WorkerName, res, err)
		}
	}
	for _, name := range []string{"csv.go", "json.go"} {
		if _, err := os.Stat(filepath.Join(repoDir, name)); err != nil {
			t.Fatalf("missing %s after merge: %v", name, err)
		}
	}
}

func TestCleanupRejectsStaleMergedHeadSHAWhenBranchHasNewerUnmergedCommit(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)

	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-stale", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeOn})
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// commit 1\n")
	a1 := mustCommit(t, mgr, h, "commit 1")
	h.HeadSHA = a1.HeadSHA
	if res, err := mgr.Merge(ctx, MergeOptions{Handle: h, ExpectedSHA: a1.HeadSHA, AllowLeadMerge: true}); err != nil || !res.Merged {
		t.Fatalf("merge c1 failed: res=%+v err=%v", res, err)
	}

	// Case A: uncommitted dirty edit in worktree after c1 merged.
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// dirty WIP\n")
	if err := mgr.Cleanup(ctx, h, CleanupOptions{ConfirmedMerged: true}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict refusing cleanup with dirty worker worktree, got %v", err)
	}

	// Case B: newer unmerged commit c2 while h.HeadSHA still holds stale merged a1.HeadSHA.
	mustCommit(t, mgr, h, "commit 2 unmerged")
	if err := mgr.Cleanup(ctx, h, CleanupOptions{ConfirmedMerged: true}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict refusing cleanup when branch tip has newer unmerged commit, got %v", err)
	}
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

	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-empty-sha", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeOn})
	writeFile(t, h.Path, "exporter.go", "package csvexport\n// committed\n")
	mustCommit(t, mgr, h, "commit 1")

	writeFile(t, h.Path, "exporter.go", "package csvexport\n// uncommitted dirty\n")
	h.HeadSHA = ""

	res, err := mgr.Merge(ctx, MergeOptions{Handle: h, AllowLeadMerge: true})
	if !protocol.IsCode(err, protocol.ErrSHADrift) || res.Merged || res.Conflict == nil || res.Conflict.Reason != ReasonSHADrift {
		t.Fatalf("expected ErrSHADrift even with empty ExpectedSHA when worker worktree is dirty, got res=%+v err=%v", res, err)
	}
	if mainContent, _ := os.ReadFile(filepath.Join(repoDir, "exporter.go")); string(mainContent) != "package csvexport\n// v1\n" {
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

	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-shared-anchor", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeAuto})
	if !h.Shared {
		t.Fatal("expected shared workspace handle")
	}

	// 1. Clean shared workspace returns plain HEAD SHA.
	cleanAnchor := mustCommit(t, mgr, h, "")
	if cleanAnchor.Committed || cleanAnchor.HasChanges || cleanAnchor.HeadSHA != h.BaseSHA {
		t.Fatalf("expected clean anchor at BaseSHA %q, got %+v", h.BaseSHA, cleanAnchor)
	}
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, cleanAnchor.HeadSHA), "VerifyAnchor clean")

	// 2. Uncommitted tracked edit produces <HEAD>+patch:<16hex> and ignores verification output.
	writeFile(t, repoDir, "exporter.go", "package csvexport\n// v2\n")
	dirtyAnchor := mustCommit(t, mgr, h, "")
	patchPattern := regexp.MustCompile("^" + regexp.QuoteMeta(h.BaseSHA) + `\+patch:[0-9a-f]{16}$`)
	if dirtyAnchor.Committed || !dirtyAnchor.HasChanges || !patchPattern.MatchString(dirtyAnchor.HeadSHA) {
		t.Fatalf("unexpected dirty anchor: %+v", dirtyAnchor)
	}
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, dirtyAnchor.HeadSHA), "VerifyAnchor dirty")

	output, err := NewVerificationOutput(repoDir)
	testutil.NoError(t, err)
	for _, name := range []string{"browser-check.mjs", "screen.png"} {
		testutil.NoError(t, os.WriteFile(filepath.Join(output, name), []byte("evidence"), 0o600))
	}
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, dirtyAnchor.HeadSHA), "verification output invalidated anchor")

	// 3. Modifying tracked file after anchor returns ErrSHADrift; re-anchor passes.
	writeFile(t, repoDir, "exporter.go", "package csvexport\n// v3 sneaky\n")
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, dirtyAnchor.HeadSHA), dirtyAnchor.HeadSHA)
	reanchored := mustCommit(t, mgr, h, "")
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, reanchored.HeadSHA), "VerifyAnchor re-anchored")

	// 4 & 5. Adding and modifying an untracked file (with spaces) triggers ErrSHADrift.
	writeFile(t, repoDir, "extra notes.txt", "draft 1\n")
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, reanchored.HeadSHA), reanchored.HeadSHA)
	withUntracked := mustCommit(t, mgr, h, "")
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, withUntracked.HeadSHA), "VerifyAnchor untracked")

	writeFile(t, repoDir, "extra notes.txt", "draft 2\n")
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, withUntracked.HeadSHA), withUntracked.HeadSHA)
	withModifiedUntracked := mustCommit(t, mgr, h, "")
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, withModifiedUntracked.HeadSHA), "VerifyAnchor modified untracked")

	// 6. Untracked dangling symlink and retargeting trigger ErrSHADrift.
	symlinkPath := filepath.Join(repoDir, "dangling-link")
	testutil.NoError(t, os.Symlink("missing-target-1", symlinkPath), "create dangling symlink")
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, withModifiedUntracked.HeadSHA), withModifiedUntracked.HeadSHA)

	withSymlink := mustCommit(t, mgr, h, "")
	if !patchPattern.MatchString(withSymlink.HeadSHA) {
		t.Fatalf("symlink anchor HeadSHA = %q, want <HEAD>+patch:<16hex>", withSymlink.HeadSHA)
	}
	testutil.NoError(t, mgr.VerifyAnchor(ctx, h, withSymlink.HeadSHA), "VerifyAnchor dangling symlink")

	testutil.NoError(t, os.Remove(symlinkPath), "remove symlink")
	testutil.NoError(t, os.Symlink("missing-target-2", symlinkPath), "recreate symlink")
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, withSymlink.HeadSHA), withSymlink.HeadSHA)

	// 7. Advancing HEAD after a clean anchor also triggers ErrSHADrift.
	mustGit(t, repoDir, "add", "-A")
	mustGit(t, repoDir, "-c", "user.name=Test", "-c", "user.email=test@local", "commit", "-m", "advance head")
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, cleanAnchor.HeadSHA), cleanAnchor.HeadSHA)
}

func TestSharedWorkspaceAnchorHashCollisionResistance(t *testing.T) {
	ctx := context.Background()
	repoDir, mgr := initTempRepo(t)
	h := mustPrepare(t, mgr, PrepareOptions{TaskID: "task-collision", WorkerID: "w-1", WorkerName: "fixer", Mode: protocol.WorktreeAuto})

	// Regression 1: regular file `foo` ("bar") vs symlink `foo -> "bar"` must not collide.
	fooPath := writeFile(t, repoDir, "foo", "bar")
	fileAnchor := mustCommit(t, mgr, h, "")
	testutil.NoError(t, os.Remove(fooPath), "remove foo file")
	testutil.NoError(t, os.Symlink("bar", fooPath), "create foo symlink")
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, fileAnchor.HeadSHA), fileAnchor.HeadSHA)

	if symlinkAnchor := mustCommit(t, mgr, h, ""); symlinkAnchor.HeadSHA == fileAnchor.HeadSHA {
		t.Fatalf("file and symlink produced identical anchor %q", symlinkAnchor.HeadSHA)
	}
	testutil.NoError(t, os.Remove(fooPath), "remove foo symlink")

	// Regression 2: cross-file boundary collision (`a`="foo", `b`="bar" vs `a`="foob\x00bar").
	writeFile(t, repoDir, "a", "foo")
	bPath := writeFile(t, repoDir, "b", "bar")
	twoFileAnchor := mustCommit(t, mgr, h, "")

	testutil.NoError(t, os.Remove(bPath), "remove b")
	writeFile(t, repoDir, "a", "foob\x00bar")
	assertSHADrift(t, mgr.VerifyAnchor(ctx, h, twoFileAnchor.HeadSHA), twoFileAnchor.HeadSHA)

	if oneFileAnchor := mustCommit(t, mgr, h, ""); oneFileAnchor.HeadSHA == twoFileAnchor.HeadSHA {
		t.Fatalf("cross-file boundary collision produced identical anchor %q", oneFileAnchor.HeadSHA)
	}
}

func TestWithStateDirIsolatesWorktreeRoot(t *testing.T) {
	repoDir, _ := initTempRepo(t)
	customState := filepath.Join(t.TempDir(), "isolated-state")
	mgr, err := NewManager(repoDir, WithStateDir(customState))
	testutil.NoError(t, err, "NewManager with WithStateDir")
	wantPrefix := filepath.Join(customState, "worktrees") + string(filepath.Separator)
	if !strings.HasPrefix(mgr.worktreeRoot, wantPrefix) {
		t.Fatalf("expected worktreeRoot under %q, got %q", wantPrefix, mgr.worktreeRoot)
	}
}
