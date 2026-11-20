package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

type reviewActions struct {
	repliesPending       map[string]bool
	mergeAuthPending     map[string]bool
	mergesPending        map[string]bool
	taskLifecyclePending map[string]bool
	branchDiff           *mergeDiffPreview
}

type mergeDiffPreview struct {
	taskID     string
	workerID   string
	workerName string
	branch     string
	expected   string
	loading    bool
	problem    string
	diffs      []protocol.BranchDiff
}

func inboxClarificationPosts(inbox protocol.InboxResponse) []protocol.BoardPost {
	if inbox.PendingClarifications != nil {
		return inbox.PendingClarifications
	}
	// Older daemons published clarifications through unread_posts only.
	var posts []protocol.BoardPost
	for _, post := range inbox.UnreadPosts {
		if post.Kind == protocol.PostClarification {
			posts = append(posts, post)
		}
	}
	return posts
}

func (w *Workbench) sendClarificationReply(taskID string, post protocol.BoardPost, body string) {
	if w.review.repliesPending[post.ID] || strings.TrimSpace(body) == "" {
		return
	}
	w.review.repliesPending[post.ID] = true
	w.runAction(func(ctx context.Context) {
		_, err := w.client.ReplyClarification(ctx, taskID, protocol.ReplyRequest{
			AuthorID:   protocol.MemberUser,
			ReplyToSeq: post.Seq,
			Body:       strings.TrimSpace(body),
		})
		w.postUI(func() {
			delete(w.review.repliesPending, post.ID)
			if err == nil {
				delete(w.replyDrafts, post.ID)
			}
		})
		if err != nil {
			w.setNotice(fmt.Sprintf("发送答复失败: %v", err))
			return
		}
		w.removeClarificationLocal(taskID, post.ID)
		w.setNotice(fmt.Sprintf("已答复 @%s (#%d)", post.AuthorID, post.Seq))
		_ = w.RefreshTask(ctx, taskID)
	})
}

func (w *Workbench) renderMergeAuthorization(c *ui.Context, task protocol.Task) {
	t := c.Theme()
	label, status := "开启持续代合入", "已关闭"
	if task.AllowLeadMerge {
		label, status = "关闭持续代合入", "已开启"
	}
	ui.Row(c).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
		ui.Text(c, "持续代合入: "+status).FontSize(11).TextColor(t.TextMuted)
		if ui.Button(c.Key("toggle"), label).Padding(2, 8).FontSize(11).Disabled(w.review.mergeAuthPending[task.ID]).Clicked() {
			w.setLeadMergeAuthorization(task.ID, !task.AllowLeadMerge)
		}
	})
}

func (w *Workbench) setLeadMergeAuthorization(taskID string, allow bool) {
	w.review.mergeAuthPending[taskID] = true
	w.runAction(func(ctx context.Context) {
		task, err := w.client.SetLeadMergeAuthorization(ctx, taskID, allow)
		if err != nil {
			w.setNotice(fmt.Sprintf("更新持续代合入失败: %v", err))
		} else {
			w.mu.Lock()
			if snap, ok := w.store.snapshots[taskID]; ok {
				snap.Task.AllowLeadMerge = task.AllowLeadMerge
				w.store.snapshots[taskID] = snap
			}
			for i := range w.store.tasks {
				if w.store.tasks[i].ID == taskID {
					w.store.tasks[i].AllowLeadMerge = task.AllowLeadMerge
					break
				}
			}
			w.mu.Unlock()
			if task.AllowLeadMerge {
				w.setNotice("已开启本任务持续代合入")
			} else {
				w.setNotice("已关闭本任务持续代合入")
			}
		}
		w.postUI(func() { delete(w.review.mergeAuthPending, taskID) })
	})
}

func (w *Workbench) showMergeDiff(taskID string, item protocol.MergeConflictInfo) {
	preview := &mergeDiffPreview{
		taskID:     taskID,
		workerID:   item.WorkerID,
		workerName: item.WorkerName,
		branch:     item.BranchName,
		expected:   item.HeadSHA,
		loading:    true,
	}
	w.review.branchDiff = preview
	w.sideTab = sideTabDiff
	if taskID != "" {
		w.inspectorOverride[taskID] = true
	}
	w.runAction(func(ctx context.Context) {
		resp, err := w.client.GetWorkerDiff(ctx, taskID, item.WorkerID, item.WorkerName)
		w.postUI(func() {
			if w.review.branchDiff != preview {
				return
			}
			preview.loading = false
			if err != nil {
				preview.problem = fmt.Sprintf("读取分支 Diff 失败: %v", err)
				return
			}
			for _, diff := range resp.Diffs {
				matchesWorker := item.WorkerID != "" && diff.WorkerID == item.WorkerID || item.WorkerID == "" && diff.WorkerName == item.WorkerName
				if resp.TaskID != taskID || diff.BranchName != item.BranchName || !matchesWorker {
					continue
				}
				if diff.HeadSHA == "" {
					preview.problem = "无法确认分支提交，请刷新任务后重新查看。"
					return
				}
				if item.HeadSHA != "" && diff.HeadSHA != item.HeadSHA {
					preview.problem = fmt.Sprintf("分支版本已变化，请刷新任务后重新查看。\n待合入提交 %s\n当前提交 %s", item.HeadSHA, diff.HeadSHA)
					return
				}
				preview.diffs = []protocol.BranchDiff{diff}
				return
			}
			preview.problem = "所选分支的 Diff 已不可用。"
		})
	})
}

func (w *Workbench) showWorkerDiff(taskID string, worker protocol.Worker) {
	branch := worker.BranchName
	if branch == "" {
		branch = "@" + worker.Name
	}
	preview := &mergeDiffPreview{
		taskID:     taskID,
		workerID:   worker.ID,
		workerName: worker.Name,
		branch:     branch,
		loading:    true,
	}
	w.review.branchDiff = preview
	w.sideTab = sideTabDiff
	if taskID != "" {
		w.inspectorOverride[taskID] = true
	}
	w.runAction(func(ctx context.Context) {
		resp, err := w.client.GetWorkerDiff(ctx, taskID, worker.ID, worker.Name)
		w.postUI(func() {
			if w.review.branchDiff != preview {
				return
			}
			preview.loading = false
			if err != nil {
				preview.problem = fmt.Sprintf("读取分支 Diff 失败: %v", err)
				return
			}
			var matched []protocol.BranchDiff
			for _, diff := range resp.Diffs {
				if (worker.ID != "" && diff.WorkerID == worker.ID) ||
					(worker.Name != "" && diff.WorkerName == worker.Name) ||
					(worker.BranchName != "" && diff.BranchName == worker.BranchName) {
					matched = append(matched, diff)
				}
			}
			if len(matched) == 0 {
				preview.problem = "所选成员暂无代码变更 Diff。"
				return
			}
			if matched[0].BranchName != "" {
				preview.branch = matched[0].BranchName
			}
			preview.diffs = matched
		})
	})
}

func (w *Workbench) mergeBranch(taskID string, item protocol.MergeConflictInfo, enableLeadMerge bool) {
	key := taskID + "|" + item.WorkerID + "|" + item.BranchName
	if w.review.mergesPending[key] {
		return
	}
	w.review.mergesPending[key] = true
	var allowFlag *bool
	if enableLeadMerge {
		v := true
		allowFlag = &v
	}
	w.runAction(func(ctx context.Context) {
		resp, err := w.client.MergeWorker(ctx, taskID, protocol.MergeRequest{
			WorkerID:      item.WorkerID,
			WorkerName:    item.WorkerName,
			ExpectedSHA:   item.HeadSHA,
			Actor:         protocol.MemberUser,
			CleanupAfter:  true,
			AllowLeadFlag: allowFlag,
		})
		w.postUI(func() {
			delete(w.review.mergesPending, key)
		})
		if err != nil {
			w.setNotice(fmt.Sprintf("合入 %s 失败: %v", item.BranchName, err))
			return
		}
		if resp.Merged {
			msg := fmt.Sprintf("已成功合入分支 %s (%s)", resp.BranchName, shortSHA(resp.MergedSHA))
			if enableLeadMerge {
				msg += "，并已开启持续代合入"
			}
			w.setNotice(msg)
		} else {
			w.setNotice(fmt.Sprintf("合入暂停 (%s): %s", resp.WaitingReason, resp.Message))
		}
		_ = w.RefreshTask(ctx, taskID)
	})
}

func (w *Workbench) sendDiffRejection(taskID, targetWorker, branch, refSHA, reason string) {
	trimmed := strings.TrimSpace(reason)
	if w.diffRejectPending || trimmed == "" || targetWorker == "" {
		return
	}
	w.diffRejectPending = true
	w.runAction(func(ctx context.Context) {
		body := fmt.Sprintf("审阅打回（%s）：%s", branch, trimmed)
		_, err := w.client.PostMessage(ctx, taskID, protocol.PostMessageRequest{
			AuthorID:   protocol.MemberUser,
			Kind:       protocol.PostProgress,
			Recipients: []string{targetWorker},
			RefSHA:     refSHA,
			Body:       body,
		})
		w.postUI(func() {
			w.diffRejectPending = false
			if err == nil {
				w.diffRejectDraft = ""
			}
		})
		if err != nil {
			w.setNotice(fmt.Sprintf("发送打回意见失败: %v", err))
			return
		}
		w.setNotice(fmt.Sprintf("已打回 @%s 修改：%s", targetWorker, truncateRunes(trimmed, 24)))
		_ = w.RefreshTask(ctx, taskID)
	})
}

func (w *Workbench) sendBoardInstruction(taskID, recipient, body string) {
	trimmed := strings.TrimSpace(body)
	if w.boardSending || trimmed == "" {
		return
	}
	target := strings.TrimSpace(strings.TrimPrefix(recipient, "@"))
	if target == "" {
		target = protocol.MemberLead
	}
	w.boardSending = true
	w.runAction(func(ctx context.Context) {
		_, err := w.client.PostMessage(ctx, taskID, protocol.PostMessageRequest{
			AuthorID:   protocol.MemberUser,
			Kind:       protocol.PostProgress,
			Recipients: []string{target},
			Body:       trimmed,
		})
		w.postUI(func() {
			w.boardSending = false
			if err == nil {
				w.boardDraft = ""
			}
		})
		if err != nil {
			w.setNotice(fmt.Sprintf("发送消息板指令失败: %v", err))
			return
		}
		w.setNotice(fmt.Sprintf("已发送指令至 @%s", target))
		_ = w.RefreshTask(ctx, taskID)
	})
}

func (w *Workbench) completeTaskAction(taskID string) {
	if w.review.taskLifecyclePending[taskID] {
		return
	}
	w.review.taskLifecyclePending[taskID] = true
	w.runAction(func(ctx context.Context) {
		task, err := w.client.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{
			Summary: "从桌面工作台确认完工",
		})
		w.postUI(func() {
			delete(w.review.taskLifecyclePending, taskID)
			if err == nil && w.uiTaskID == taskID {
				w.focusedWorkerID = ""
			}
		})
		if err != nil {
			w.setNotice(fmt.Sprintf("标记完工失败: %v", err))
			return
		}
		w.mu.Lock()
		w.store.rememberTask(task)
		if snap, ok := w.store.snapshots[taskID]; ok {
			snap.Task = task
			w.store.snapshots[taskID] = snap
		}
		delete(w.store.escalations, taskID)
		w.mu.Unlock()
		w.setNotice("任务已标记完工：" + task.Title)
		_ = w.RefreshAll(ctx)
	})
}

func (w *Workbench) cancelTaskAction(taskID string) {
	if w.review.taskLifecyclePending[taskID] {
		return
	}
	w.review.taskLifecyclePending[taskID] = true
	w.runAction(func(ctx context.Context) {
		task, err := w.client.CancelTask(ctx, taskID, protocol.CancelTaskRequest{
			Reason: "从桌面工作台取消",
		})
		w.postUI(func() {
			delete(w.review.taskLifecyclePending, taskID)
			if err == nil && w.uiTaskID == taskID {
				w.focusedWorkerID = ""
			}
		})
		if err != nil {
			w.setNotice(fmt.Sprintf("取消任务失败: %v", err))
			return
		}
		w.mu.Lock()
		w.store.rememberTask(task)
		if snap, ok := w.store.snapshots[taskID]; ok {
			snap.Task = task
			w.store.snapshots[taskID] = snap
		}
		delete(w.store.escalations, taskID)
		w.mu.Unlock()
		w.setNotice("任务已取消：" + task.Title)
		_ = w.RefreshAll(ctx)
	})
}

func latestBranchVerification(posts []protocol.BoardPost, diff protocol.BranchDiff) *protocol.BoardPost {
	if diff.WorkerID == "" || diff.HeadSHA == "" {
		return nil
	}
	var latest *protocol.BoardPost
	for i := range posts {
		post := &posts[i]
		workerID, _ := post.Metadata["target_worker_id"].(string)
		if workerID != diff.WorkerID || post.RefSHA != diff.HeadSHA ||
			(post.Kind != protocol.PostVerifyPass && post.Kind != protocol.PostVerifyFail) {
			continue
		}
		if latest == nil || post.Seq > latest.Seq {
			latest = post
		}
	}
	return latest
}

func renderBranchVerification(c *ui.Context, diff protocol.BranchDiff, board []protocol.BoardPost) {
	ui.Text(c, "提交 SHA "+diff.HeadSHA).FontSize(12)
	post := latestBranchVerification(board, diff)
	if post == nil {
		ui.Text(c, "未找到此提交的验证记录。").TextColor(c.Theme().TextMuted).FontSize(12)
		return
	}
	status := "验证通过"
	if post.Kind == protocol.PostVerifyFail {
		status = "验证失败"
	}
	ui.Text(c, status+" · @"+post.AuthorID).Bold().FontSize(12)
	if summary := strings.TrimSpace(post.Body); summary != "" {
		ui.Text(c, summary).FontSize(12)
	}
}
