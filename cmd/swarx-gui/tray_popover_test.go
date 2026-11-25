package main

import (
	"context"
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
		func() { opened = true },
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
