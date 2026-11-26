package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestTrayCompanionPopoverApproveAndInlineClarify(t *testing.T) {
	daemon := startTestDaemonServer(t)
	now := time.Now().UTC()

	daemon.mu.Lock()
	snap := daemon.snapshots["task_csv"]
	snap.Workers = []protocol.Worker{
		{ID: "w_fixer", TaskID: "task_csv", Name: "fixer", Role: protocol.RoleFixer, Status: protocol.WorkerWaitingPermission},
		{ID: "w_verifier", TaskID: "task_csv", Name: "verifier", Role: protocol.RoleVerifier, Status: protocol.WorkerIdle},
	}
	snap.PendingPermissions = []protocol.PermissionRequest{
		{
			ID:            "perm_tray_1",
			TaskID:        "task_csv",
			WorkerID:      "w_fixer",
			ToolName:      "Bash",
			CommandOrPath: "rm -rf /tmp/swarx-stale-cache",
			Decision:      protocol.DecisionPending,
			Reason:        "需要删除临时缓存目录",
			CreatedAt:     now,
		},
	}
	daemon.snapshots["task_csv"] = snap

	clarifyPost := protocol.BoardPost{
		ID:         "post_clarify_1",
		TaskID:     "task_csv",
		Seq:        12,
		AuthorID:   "verifier",
		Kind:       protocol.PostClarification,
		Recipients: []string{protocol.MemberUser},
		Body:       "是否允许清理旧缓存目录后继续回归？",
		CreatedAt:  now,
	}
	inbox := daemon.inboxes["task_csv"]
	inbox.PendingPermissions = nil
	inbox.PendingClarifications = []protocol.BoardPost{clarifyPost}
	inbox.WaitingMerge = nil
	daemon.inboxes["task_csv"] = inbox
	daemon.boards["task_csv"] = append(daemon.boards["task_csv"], clarifyPost)
	daemon.mu.Unlock()

	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}

	dismissed := false
	opened := false
	wb.SetTrayHooks(
		func() { dismissed = true },
		func(trayWorkbenchTarget) { opened = true },
	)

	tt := ui.NewTester(wb.TrayView, 328, 460)
	waitUI(t, tt, "tray popover displays permission and clarification", func() bool {
		return tt.HasText("2 阻塞") &&
			tt.HasText("rm -rf /tmp/swarx-stale-cache") &&
			tt.HasText("是否允许清理旧缓存目录后继续回归？")
	})

	// Approve redline permission once directly from tray popover.
	if err := tt.Click("允许一次"); err != nil {
		t.Fatalf("click 允许一次: %v", err)
	}
	waitUI(t, tt, "permission approved on daemon", func() bool {
		daemon.mu.Lock()
		req, ok := daemon.approvedPerms["perm_tray_1"]
		daemon.mu.Unlock()
		return ok && req.Decision == protocol.DecisionAllow && req.DecidedBy == protocol.DecidedByUser
	})

	// Type clarification answer inline and send directly from tray popover.
	if err := tt.Click("回复澄清"); err != nil {
		t.Fatalf("focus reply input: %v", err)
	}
	tt.Type("同意清理，继续执行回归")
	if err := tt.Click("发送澄清回复"); err != nil {
		t.Fatalf("click 发送澄清回复: %v", err)
	}
	waitUI(t, tt, "clarification reply sent and tray enters calm empty state", func() bool {
		daemon.mu.Lock()
		replies := append([]protocol.ReplyRequest(nil), daemon.replies...)
		daemon.mu.Unlock()
		matched := false
		for _, r := range replies {
			if r.ReplyToSeq == 12 && r.AuthorID == protocol.MemberUser && r.Body == "同意清理，继续执行回归" {
				matched = true
				break
			}
		}
		return matched && tt.HasText("当前无待处理阻塞")
	})

	// Escape hook dismisses popover cleanly, and Open Workbench triggers callback.
	tt.Key(0, ui.KeyEscape)
	waitUI(t, tt, "escape dismisses tray popover", func() bool { return dismissed })

	if err := tt.Click("打开工作台"); err != nil {
		t.Fatalf("click 打开工作台: %v", err)
	}
	waitUI(t, tt, "open workbench callback invoked", func() bool { return opened })
}

func TestTrayTriageCardsMergeRetryRedlineFocusAndDedup(t *testing.T) {
	daemon := startTestDaemonServer(t)
	now := time.Now().UTC()

	daemon.mu.Lock()
	snap := daemon.snapshots["task_csv"]
	snap.Task.AllowLeadMerge = false
	snap.Task.LeadApprovalMode = protocol.ApprovalManual
	snap.Workers = []protocol.Worker{
		{ID: "w_fixer", TaskID: "task_csv", Name: "fixer", Role: protocol.RoleFixer, Status: protocol.WorkerFailed, LastError: "test suite exited 1"},
	}
	snap.PendingPermissions = []protocol.PermissionRequest{
		{
			ID:            "perm_redline",
			TaskID:        "task_csv",
			WorkerID:      "w_fixer",
			ToolName:      "Bash",
			CommandOrPath: "git push --force origin main",
			MatchedRule:   "deny:git-push-force",
			NonDelegable:  true,
			Decision:      protocol.DecisionPending,
			CreatedAt:     now,
		},
	}
	daemon.snapshots["task_csv"] = snap
	inbox := daemon.inboxes["task_csv"]
	inbox.PendingClarifications = nil
	inbox.WaitingMerge = []protocol.MergeConflictInfo{
		{
			WorkerID:   "w_fixer",
			WorkerName: "fixer",
			BranchName: "swarm/task_csv/fixer",
			HeadSHA:    "9f1c2ab0000001",
			Reason:     "unauthorized",
		},
	}
	daemon.inboxes["task_csv"] = inbox

	snap2 := daemon.snapshots["task_bench"]
	snap2.PendingPermissions = []protocol.PermissionRequest{
		{
			ID:            "perm_bench",
			TaskID:        "task_bench",
			WorkerID:      "w_bench",
			ToolName:      "Bash",
			CommandOrPath: "npm test",
			Decision:      protocol.DecisionPending,
			CreatedAt:     now,
		},
	}
	daemon.snapshots["task_bench"] = snap2
	daemon.mu.Unlock()

	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}

	// Focus task_bench so its perm card pins ahead of task_csv's cards.
	wb.FocusTrayTask("task_bench")
	triage := wb.collectGlobalTrayTriage()
	if len(triage.Perms) != 2 || triage.Perms[0].TaskID != "task_bench" {
		t.Fatalf("expected focused task_bench pinned first, got %+v", triage.Perms)
	}
	wb.FocusTrayTask("")
	wb.mu.Lock()
	snapBench := wb.store.snapshots["task_bench"]
	snapBench.PendingPermissions = nil
	wb.store.snapshots["task_bench"] = snapBench
	wb.store.bump()
	wb.mu.Unlock()

	targets := make(chan trayWorkbenchTarget, 1)
	wb.SetTrayHooks(nil, func(target trayWorkbenchTarget) { targets <- target })
	tt := ui.NewTester(wb.TrayView, 328, 460)
	waitUI(t, tt, "tray displays redline perm, matched rule, merge and failed worker", func() bool {
		_, hasAlways := tt.Access("允许并持续同意")
		return tt.HasText("不可委托红线") &&
			tt.HasText("规则: deny:git-push-force") &&
			!hasAlways &&
			tt.HasText("授权并合入") &&
			tt.HasText("查看 Diff") &&
			tt.HasText("重试")
	})

	if err := tt.Click("查看 Diff"); err != nil {
		t.Fatalf("click 查看 Diff: %v", err)
	}
	select {
	case target := <-targets:
		encoded, err := json.Marshal(target)
		if err != nil {
			t.Fatal(err)
		}
		routed := decodeTrayTarget(string(encoded), "")
		if routed.TaskID != "task_csv" || routed.Merge == nil || routed.Merge.WorkerID != "w_fixer" ||
			routed.Merge.BranchName != "swarm/task_csv/fixer" || routed.Merge.HeadSHA != "9f1c2ab0000001" {
			t.Fatalf("wrong workbench destination for merge preview: %+v (%s)", routed, encoded)
		}
	case <-time.After(time.Second):
		t.Fatal("tray did not forward the selected merge preview")
	}

	// 1-click merge directly from tray.
	if err := tt.Click("授权并合入"); err != nil {
		t.Fatalf("click 授权并合入: %v", err)
	}
	waitUI(t, tt, "tray merge request delivered with AllowLeadFlag=true", func() bool {
		daemon.mu.Lock()
		defer daemon.mu.Unlock()
		return len(daemon.merges) == 1 && daemon.merges[0].AllowLeadFlag != nil && *daemon.merges[0].AllowLeadFlag
	})

	// 1-click retry directly from tray.
	if err := tt.Click("重试"); err != nil {
		t.Fatalf("click 重试: %v", err)
	}
	waitUI(t, tt, "tray worker retry executed", func() bool {
		daemon.mu.Lock()
		defer daemon.mu.Unlock()
		return len(daemon.retriedWorkers) == 1 && daemon.retriedWorkers[0] == "w_fixer"
	})

	// Delegable permission in tray exposes "允许并持续同意".
	wb.mu.Lock()
	snapLocal := wb.store.snapshots["task_csv"]
	snapLocal.PendingPermissions = []protocol.PermissionRequest{
		{
			ID:            "perm_normal",
			TaskID:        "task_csv",
			WorkerID:      "w_fixer",
			ToolName:      "Bash",
			CommandOrPath: "go test ./...",
			MatchedRule:   "ask:external",
			NonDelegable:  false,
			Decision:      protocol.DecisionPending,
			CreatedAt:     now,
		},
	}
	wb.store.snapshots["task_csv"] = snapLocal
	wb.store.bump()
	wb.mu.Unlock()
	waitUI(t, tt, "delegable permission shows allow-always button", func() bool {
		return tt.HasText("允许并持续同意") && tt.HasText("规则: ask:external")
	})

	// Notification deduplication across StreamPermissionUpdated + EventPermissionRequested.
	var delivered []string
	wb.SetCallbacks(nil, func(id, title, subtitle, body string) {
		delivered = append(delivered, id)
	})
	permRaw, _ := json.Marshal(protocol.PermissionRequest{
		ID:            "perm_dedup_1",
		TaskID:        "task_csv",
		ToolName:      "Bash",
		CommandOrPath: "ls",
		Decision:      protocol.DecisionPending,
	})
	wb.HandleStreamEvent(ctx, protocol.StreamEvent{Type: protocol.StreamPermissionUpdated, TaskID: "task_csv", Payload: permRaw})
	wb.notifyWaitEvent(protocol.WaitEvent{
		Type:       protocol.EventPermissionRequested,
		TaskID:     "task_csv",
		Seq:        99,
		WorkerName: "fixer",
		Permission: &protocol.PermissionRequest{ID: "perm_dedup_1", TaskID: "task_csv", ToolName: "Bash", CommandOrPath: "ls"},
	})
	if len(delivered) != 1 {
		t.Fatalf("expected deduplicated single notification for perm_dedup_1, got %d (%v)", len(delivered), delivered)
	}

	// Second-instance tray-only and notification click routing checks.
	if !isTrayOnlySecondInstance([]string{"swarx-gui", "--tray"}) {
		t.Fatal("expected bare --tray second instance to stay tray-only")
	}
	if isTrayOnlySecondInstance([]string{"swarx-gui", "--tray", "--task", "task_csv"}) {
		t.Fatal("expected --task second instance not to stay tray-only")
	}
	if isTrayOnlySecondInstance([]string{"swarx-gui", "--tray", "--open-window"}) {
		t.Fatal("expected --open-window second instance not to stay tray-only")
	}
	if notificationClickOpensWindow(false) {
		t.Fatal("clicking notification when main window is closed must keep main window closed and open tray flyout")
	}
	if !notificationClickOpensWindow(true) {
		t.Fatal("clicking notification when main window is already open should focus main window")
	}
}
