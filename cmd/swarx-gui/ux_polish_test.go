package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/daemon"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/ptyhost"
)

func mustLoadTestGhostty(t *testing.T) {
	t.Helper()
	if err := terminal.Load(); err != nil {
		t.Skipf("libghostty-vt not loadable: %v", err)
	}
}

func TestPermissionFullCommandAndRawParamsCollapsible(t *testing.T) {
	daemon := startTestDaemonServer(t)
	longCmd := "go test -v -count=1 ./internal/... --run TestSomethingVeryLongToVerifyWrappingBehaviorDoesNotTruncateAtAllInPermissionCards"
	daemon.mu.Lock()
	snap := daemon.snapshots["task_csv"]
	snap.PendingPermissions = []protocol.PermissionRequest{
		{
			ID:            "perm_long",
			TaskID:        "task_csv",
			WorkerID:      "w_fixer",
			ToolName:      "bash",
			CommandOrPath: longCmd,
			RawParams:     json.RawMessage(`{"sandbox":"read-only","timeout_ms":15000,"cwd":"/tmp/worktree/fixer"}`),
			MatchedRule:   "ask_external_cmd",
			Decision:      protocol.DecisionPending,
			Reason:        "命令超过常规单行展示长度且包含完整作用域参数",
			CreatedAt:     time.Now().UTC(),
		},
	}
	daemon.snapshots["task_csv"] = snap
	daemon.mu.Unlock()

	client := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(client, "", "")
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(wb.View, 1380, 800)

	waitUI(t, tt, "full wrapped permission command visible", func() bool {
		return tt.HasText(longCmd) && tt.HasText("查看原始参数") && !tt.HasText("15000")
	})

	if err := tt.Click("查看原始参数"); err != nil {
		t.Fatalf("expand raw params: %v", err)
	}
	waitUI(t, tt, "raw params JSON expanded", func() bool {
		return tt.HasText("15000") && tt.HasText("/tmp/worktree/fixer")
	})

	if err := tt.Click("查看原始参数"); err != nil {
		t.Fatalf("collapse raw params: %v", err)
	}
	waitUI(t, tt, "raw params JSON collapsed", func() bool {
		return !tt.HasText("15000")
	})
}

func TestDestructiveConfirmationDialogsCancelAndConfirm(t *testing.T) {
	daemon := startTestDaemonServer(t)
	client := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(client, "", "")
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(wb.View, 1380, 800)
	waitUI(t, tt, "task_csv ready", func() bool {
		return wb.uiTaskID == "task_csv" && tt.HasText("Members")
	})
	if err := tt.Click("Members"); err != nil {
		t.Fatalf("open members tab: %v", err)
	}
	if err := tt.Click("成员 @fixer task_csv"); err != nil {
		t.Fatalf("select fixer: %v", err)
	}

	// 1. Cancel stopping running worker leaves daemon untouched.
	if err := tt.Click("停止 fixer"); err != nil {
		t.Fatalf("click 停止 fixer: %v", err)
	}
	waitUI(t, tt, "stop worker alert shown", func() bool {
		return tt.HasText("确认停止成员？") && tt.HasText("继续运行")
	})
	if err := tt.Click("继续运行"); err != nil {
		t.Fatalf("click 继续运行: %v", err)
	}
	waitUI(t, tt, "stop worker alert dismissed", func() bool {
		return !tt.HasText("确认停止成员？")
	})
	daemon.mu.Lock()
	stoppedN := len(daemon.stoppedWorkers)
	daemon.mu.Unlock()
	if stoppedN != 0 {
		t.Fatalf("expected 0 stop calls when cancelled, got %d", stoppedN)
	}

	// 2. Confirm stopping worker executes StopWorker.
	if err := tt.Click("停止 fixer"); err != nil {
		t.Fatalf("click 停止 fixer again: %v", err)
	}
	waitUI(t, tt, "stop worker confirm dialog shown", func() bool {
		return tt.HasText("确认停止")
	})
	if err := tt.Click("确认停止"); err != nil {
		t.Fatalf("click 确认停止: %v", err)
	}
	waitUI(t, tt, "worker stopped after confirmation", func() bool {
		daemon.mu.Lock()
		defer daemon.mu.Unlock()
		return len(daemon.stoppedWorkers) == 1 && !wb.review.workerOpsPending["w_fixer"]
	})

	// 3. Complete task with unmerged branch warns -> cancel leaves task active.
	if err := tt.Click("审批与合入策略"); err != nil {
		t.Fatalf("open task_csv policy: %v", err)
	}
	if err := tt.Click("标记完工 task_csv"); err != nil {
		t.Fatalf("click 标记完工 task_csv: %v", err)
	}
	waitUI(t, tt, "complete confirmation shown for unmerged branch", func() bool {
		return tt.HasText("确认结束协作？") && tt.HasText("暂不完工")
	})
	if err := tt.Click("暂不完工"); err != nil {
		t.Fatalf("click 暂不完工: %v", err)
	}
	waitUI(t, tt, "complete dialog closed", func() bool {
		return !tt.HasText("确认结束协作？")
	})
	daemon.mu.Lock()
	compN := len(daemon.completedTasks)
	daemon.mu.Unlock()
	if compN != 0 {
		t.Fatalf("expected 0 complete calls when cancelled, got %d", compN)
	}

	// 4. Switch to task_bench -> cancel task -> dismiss then confirm.
	if err := tt.Click("性能基准回归"); err != nil {
		t.Fatalf("select task_bench: %v", err)
	}
	waitUI(t, tt, "task_bench active", func() bool {
		return wb.uiTaskID == "task_bench"
	})
	if !wb.shouldShowInspector() {
		if err := tt.Click("展开侧栏"); err != nil {
			t.Fatalf("show task_bench sidebar: %v", err)
		}
	}
	if err := tt.Click("审批与合入策略"); err != nil {
		t.Fatalf("open task_bench policy: %v", err)
	}
	if err := tt.Click("取消协作 task_bench"); err != nil {
		t.Fatalf("click 取消协作 task_bench: %v", err)
	}
	waitUI(t, tt, "cancel dialog shown", func() bool {
		return tt.HasText("确认取消协作？") && tt.HasText("继续协作")
	})
	if err := tt.Click("继续协作"); err != nil {
		t.Fatalf("click 继续协作: %v", err)
	}
	waitUI(t, tt, "cancel dialog closed", func() bool {
		return !tt.HasText("确认取消协作？")
	})
	daemon.mu.Lock()
	cancelN := len(daemon.cancelledTasks)
	daemon.mu.Unlock()
	if cancelN != 0 {
		t.Fatalf("expected 0 cancel calls when dismissed, got %d", cancelN)
	}
	if err := tt.Click("审批与合入策略"); err != nil {
		t.Fatalf("reopen task_bench policy: %v", err)
	}
	if err := tt.Click("取消协作 task_bench"); err != nil {
		t.Fatalf("click 取消协作 task_bench again: %v", err)
	}
	waitUI(t, tt, "cancel confirm shown", func() bool {
		return tt.HasText("确认取消")
	})
	if err := tt.Click("确认取消"); err != nil {
		t.Fatalf("click 确认取消: %v", err)
	}
	waitUI(t, tt, "task_bench cancelled after confirm", func() bool {
		daemon.mu.Lock()
		defer daemon.mu.Unlock()
		return len(daemon.cancelledTasks) == 1 && daemon.cancelledTasks[0] == "task_bench"
	})
}

func TestKeyboardShortcutsCommandPaletteAndPrefsPersistence(t *testing.T) {
	daemon := startTestDaemonServer(t)
	client := newDaemonClient(daemon.sockPath)
	prefsPath := filepath.Join(t.TempDir(), "gui-prefs.json")

	wb := NewWorkbench(client, "", "")
	wb.EnablePrefs(prefsPath)
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(wb.View, 1380, 800)
	waitUI(t, tt, "workbench ready", func() bool {
		return tt.HasText("修复 CSV 导出") && tt.HasText("性能基准回归")
	})

	// Cmd+K opens palette, typing filters, Enter switches active task.
	tt.Key(ui.Cmd, ui.KeyK)
	waitUI(t, tt, "command palette opened", func() bool {
		return tt.HasText("快速跳转与命令")
	})
	tt.Type("性能")
	waitUI(t, tt, "palette filtered to task_bench", func() bool {
		_, hasOldEntry := tt.Access("执行 修复 CSV 导出 · 去审批")
		return tt.HasText("执行 性能基准回归") && !hasOldEntry
	})
	tt.Key(0, ui.KeyEnter)
	waitUI(t, tt, "Enter switched task via palette", func() bool {
		return !tt.HasText("快速跳转与命令") && wb.uiTaskID == "task_bench"
	})

	tt.Key(ui.Cmd, ui.KeyK)
	tt.Type("新对话")
	waitUI(t, tt, "new conversation command visible", func() bool {
		return tt.HasText("执行 新对话")
	})
	tt.Key(0, ui.KeyEnter)
	waitUI(t, tt, "palette opens the conversation composer", func() bool {
		return wb.page == pageNewTask && tt.HasText("选择 Agent") && !tt.HasText("任务目标")
	})
	tt.Key(0, ui.KeyEscape)
	waitUI(t, tt, "Escape closed the conversation composer", func() bool {
		return wb.page == pageWorkbench
	})

	// Cmd+J jumps straight back to highest-priority blocked task.
	tt.Key(ui.Cmd, ui.KeyJ)
	waitUI(t, tt, "Cmd+J jumped to blocker", func() bool {
		return wb.uiTaskID == "task_csv" && wb.shouldShowInspector()
	})

	// Cmd+\ toggles right inspector closed and open.
	tt.Key(ui.Cmd, ui.KeyBackslash)
	waitUI(t, tt, "Cmd+\\ collapsed inspector", func() bool {
		return !wb.shouldShowInspector() && !tt.HasText("侧栏视图")
	})
	tt.Key(ui.Cmd, ui.KeyBackslash)
	waitUI(t, tt, "Cmd+\\ expanded inspector", func() bool {
		return wb.shouldShowInspector() && tt.HasText("侧栏视图")
	})

	// Cmd+2 / Cmd+1 switches rail tasks.
	tt.Key(ui.Cmd, ui.Key2)
	waitUI(t, tt, "Cmd+2 selected second task", func() bool {
		return wb.uiTaskID == "task_bench"
	})
	tt.Key(ui.Cmd, ui.Key1)
	waitUI(t, tt, "Cmd+1 selected first task", func() bool {
		return wb.uiTaskID == "task_csv"
	})

	// Focus worker -> Escape returns to foreground pane.
	if err := tt.Click("Members"); err != nil {
		t.Fatalf("open members tab: %v", err)
	}
	if err := tt.Click("成员 @fixer task_csv"); err != nil {
		t.Fatalf("click @fixer row: %v", err)
	}
	waitUI(t, tt, "worker focused", func() bool {
		return wb.focusedWorkerID == "w_fixer"
	})
	tt.Key(0, ui.KeyEscape)
	waitUI(t, tt, "Escape cleared worker focus", func() bool {
		return wb.focusedWorkerID == ""
	})

	// Mutate prefs & trigger frame; prefs file persists and reloads into a fresh Workbench.
	wb.railW = 312
	wb.splitW = 544
	wb.quickLaunchTarget = launchTargetShell
	tt.Frame()
	waitUI(t, tt, "prefs persisted on disk", func() bool {
		b, err := os.ReadFile(prefsPath)
		return err == nil && strings.Contains(string(b), "312") && strings.Contains(string(b), "544")
	})

	wb2 := NewWorkbench(client, "", "")
	wb2.EnablePrefs(prefsPath)
	if wb2.railW != 312 || wb2.splitW != 544 || wb2.quickLaunchTarget != launchTargetShell {
		t.Fatalf("expected persisted prefs (312, 544, %q), got (%v, %v, %q)",
			launchTargetShell, wb2.railW, wb2.splitW, wb2.quickLaunchTarget)
	}
}

func TestTaskRenameAndContextMenu(t *testing.T) {
	daemon := startTestDaemonServer(t)
	client := newDaemonClient(daemon.sockPath)
	var copied []string

	wb := NewWorkbench(client, "", "")
	wb.SetShellHooks(nil, nil, nil, func(s string) { copied = append(copied, s) })
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(wb.View, 1380, 800)
	waitUI(t, tt, "initial task loaded", func() bool {
		return tt.HasText("修复 CSV 导出")
	})

	// Open ContextMenu on rail task header -> verify copy command works without blocking UI.
	if err := tt.RightClick("修复 CSV 导出"); err != nil {
		t.Fatalf("right click task card: %v", err)
	}
	if err := tt.ChooseMenuItem("复制终端连接命令"); err != nil {
		t.Fatalf("choose copy attach command from context menu: %v", err)
	}
	if len(copied) != 1 || copied[0] != "swarx attach --task task_csv" {
		t.Fatalf("unexpected copied attach command: %v", copied)
	}

	// Open rename modal from context menu and submit new title via PATCH /v1/tasks/{id}.
	if err := tt.RightClick("修复 CSV 导出"); err != nil {
		t.Fatalf("right click task card for rename: %v", err)
	}
	if err := tt.ChooseMenuItem("重命名对话"); err != nil {
		t.Fatalf("choose rename from context menu: %v", err)
	}
	waitUI(t, tt, "rename modal open", func() bool {
		return tt.HasText("保存名称") && tt.HasText("对话名称")
	})
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("新版 CSV 转义修复")
	if err := tt.Click("保存名称"); err != nil {
		t.Fatalf("click 保存名称: %v", err)
	}
	waitUI(t, tt, "task renamed across daemon and UI", func() bool {
		daemon.mu.Lock()
		snapTitle := daemon.snapshots["task_csv"].Task.Title
		daemon.mu.Unlock()
		return snapTitle == "新版 CSV 转义修复" &&
			wb.uiSnap != nil && wb.uiSnap.Task.Title == "新版 CSV 转义修复" &&
			tt.HasText("新版 CSV 转义修复") &&
			!wb.renameDialog.open
	})
}

func TestNotificationClickRoutingAndRailCacheAndTerminalPool(t *testing.T) {
	mustLoadTestGhostty(t)
	daemon := startTestDaemonServer(t)

	if _, err := daemon.ptyMgr.Start(ptyhost.StartOptions{
		ID:          "pty_csv",
		WorkspaceID: "ws_1",
		TaskID:      "task_csv",
		Command:     "/bin/sh",
		Env:         map[string]string{"PS1": "CSV$ ", "ENV": ""},
		Cols:        80,
		Rows:        24,
	}); err != nil {
		t.Fatalf("start pty_csv: %v", err)
	}
	if _, err := daemon.ptyMgr.Start(ptyhost.StartOptions{
		ID:          "pty_bench",
		WorkspaceID: "ws_1",
		TaskID:      "task_bench",
		Command:     "/bin/sh",
		Env:         map[string]string{"PS1": "BENCH$ ", "ENV": ""},
		Cols:        80,
		Rows:        24,
	}); err != nil {
		t.Fatalf("start pty_bench: %v", err)
	}

	client := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(client, "", "")
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(wb.View, 1380, 800)

	waitUI(t, tt, "csv terminal attached", func() bool {
		return wb.uiTaskID == "task_csv" && wb.uiTerm != nil
	})
	csvTerm := wb.uiTerm

	// Switch to task_bench -> caches task_csv terminal in LRU pool.
	if err := tt.Click("性能基准回归"); err != nil {
		t.Fatalf("click task_bench: %v", err)
	}
	waitUI(t, tt, "bench terminal attached", func() bool {
		return wb.uiTaskID == "task_bench" && wb.uiTerm != nil && wb.uiTerm != csvTerm
	})
	benchTerm := wb.uiTerm

	// Clicking notification for perm:task_csv switches back and reuses exact cached *terminal.Terminal.
	wb.HandleNotificationClick("perm:task_csv")
	waitUI(t, tt, "notification routed to task_csv reusing cached terminal", func() bool {
		return wb.uiTaskID == "task_csv" && wb.uiTerm == csvTerm && wb.shouldShowInspector()
	})

	wb.mu.Lock()
	poolLen := len(wb.store.termPool)
	benchStillCached := wb.store.termPool["task_bench"] != nil && wb.store.termPool["task_bench"].term == benchTerm
	wb.mu.Unlock()
	if poolLen != 2 || !benchStillCached {
		t.Fatalf("expected 2 cached terminals in LRU pool with bench cached, got len=%d bench=%v", poolLen, benchStillCached)
	}

	// Dirty-check cache: repeated idle frames must not rebuild rail/attention queue.
	buildsBefore := wb.railBuildCount
	for i := 0; i < 8; i++ {
		tt.Frame()
	}
	if wb.railBuildCount != buildsBefore {
		t.Fatalf("expected railBuildCount=%d across idle frames, grew to %d", buildsBefore, wb.railBuildCount)
	}

	// DetachPTY closes and clears the entire pool cleanly.
	wb.DetachPTY()
	wb.mu.Lock()
	afterPoolLen := len(wb.store.termPool)
	afterTerm := wb.store.attachedTerm
	wb.mu.Unlock()
	if afterPoolLen != 0 || afterTerm != nil {
		t.Fatalf("expected empty termPool after DetachPTY, got len=%d term=%v", afterPoolLen, afterTerm)
	}
}

func TestPerFileDiffCollapsibleAndStickyHeader(t *testing.T) {
	daemon := startTestDaemonServer(t)
	daemon.mu.Lock()
	daemon.diffs["task_csv"] = []protocol.BranchDiff{
		{
			WorkerID:     "w_fixer",
			WorkerName:   "fixer",
			BranchName:   "swarm/task_csv/fixer",
			BaseSHA:      "1111111",
			HeadSHA:      "9f1c2ab",
			ChangedFiles: []string{"alpha.go", "beta.go"},
			Patch: strings.Join([]string{
				"diff --git a/alpha.go b/alpha.go",
				"--- a/alpha.go",
				"+++ b/alpha.go",
				"@@ -1,2 +1,3 @@",
				"-oldLine()",
				"+newLine1()",
				"+newLine2()",
				"diff --git a/beta.go b/beta.go",
				"--- a/beta.go",
				"+++ b/beta.go",
				"@@ -10,1 +10,2 @@",
				"+betaAdded()",
			}, "\n"),
		},
	}
	daemon.mu.Unlock()

	client := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(client, "", "")
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(wb.View, 1380, 800)

	if err := tt.Click("Diff"); err != nil {
		t.Fatalf("open Diff tab: %v", err)
	}
	waitUI(t, tt, "per-file diff cards and chips rendered", func() bool {
		return tt.HasText("Worktree 分支与 Diff 预览") &&
			tt.HasText("alpha.go (+2/-1)") &&
			tt.HasText("beta.go (+1/-0)") &&
			tt.HasText("newLine1") &&
			tt.HasText("betaAdded")
	})

	// Collapsing alpha.go hides its diff hunk while keeping sticky header & beta.go intact.
	if err := tt.Click(fmt.Sprintf("alpha.go  (+%d / -%d · %d 行)", 2, 1, 7)); err != nil {
		t.Fatalf("collapse alpha.go diff: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	waitUI(t, tt, "alpha.go collapsed cleanly", func() bool {
		return !tt.HasText("newLine1") && tt.HasText("betaAdded") && tt.HasText("前往合入操作")
	})
	if err := tt.Click("alpha.go (+2/-1)"); err != nil {
		t.Fatalf("jump to alpha.go: %v", err)
	}
	waitUI(t, tt, "file link reopened its patch", func() bool { return tt.HasText("newLine1") })

	daemon.mu.Lock()
	updated := daemon.diffs["task_csv"][0]
	updated.Patch = strings.Replace(updated.Patch, "newLine1", "newLine3", 1)
	updated.ChangedFiles = append(updated.ChangedFiles, "notes.txt")
	daemon.diffs["task_csv"][0] = updated
	daemon.mu.Unlock()
	if err := tt.Click("刷新 Diff"); err != nil {
		t.Fatalf("refresh updated diff: %v", err)
	}
	waitUI(t, tt, "same-length patch and file list refreshed", func() bool {
		return tt.HasText("newLine3") && !tt.HasText("newLine1") && tt.HasText("notes.txt")
	})

	if err := tt.Click("查看完整 Diff"); err != nil {
		t.Fatalf("open complete patch: %v", err)
	}
	if err := tt.Click("复制完整 Diff"); err != nil {
		t.Fatalf("copy complete patch: %v", err)
	}
	if got := tt.Clipboard(); got != updated.Patch {
		t.Fatalf("copied incomplete patch: %q", got)
	}
	if err := tt.Click("关闭"); err != nil {
		t.Fatalf("close complete patch: %v", err)
	}
}

// Keep unused-import guards clear when compiling with all test helpers.
var _ = daemon.Config{}
var _ = os.ErrNotExist
var _ = exec.ErrNotFound
