package main

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

type reviewActions struct {
	repliesPending       map[string]bool
	mergeAuthPending     map[string]bool
	mergesPending        map[string]bool
	taskLifecyclePending map[string]bool
	permsPending         map[string]bool
	workerOpsPending     map[string]bool
	branchDiff           *mergeDiffPreview
	completionDialog     completionDialogState
}

type mergeDiffPreview struct {
	taskID, workerID, workerName, branch, expected string
	loading                                        bool
	problem                                        string
	diffs                                          []protocol.BranchDiff
}

func (w *Workbench) mutateStore(fn func()) {
	w.mu.Lock()
	fn()
	w.store.bump()
	w.mu.Unlock()
}

func (w *Workbench) runPending(pending map[string]bool, key string, fn func(context.Context)) {
	if pending[key] {
		return
	}
	pending[key] = true
	w.runAction(func(ctx context.Context) {
		defer w.postUI(func() { delete(pending, key) })
		fn(ctx)
	})
}

func inboxClarificationPosts(inbox protocol.InboxResponse) []protocol.BoardPost {
	if inbox.PendingClarifications != nil {
		return inbox.PendingClarifications
	}
	var posts []protocol.BoardPost
	for _, post := range inbox.UnreadPosts {
		if post.Kind == protocol.PostClarification {
			posts = append(posts, post)
		}
	}
	return posts
}

func (w *Workbench) sendClarificationReply(taskID string, post protocol.BoardPost, body string) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return
	}
	w.runPending(w.review.repliesPending, post.ID, func(ctx context.Context) {
		_, err := w.client.Reply(ctx, taskID, protocol.ReplyRequest{AuthorID: protocol.MemberUser, ReplyToSeq: post.Seq, Body: trimmed})
		if err != nil {
			w.setNotice(fmt.Sprintf("发送答复失败: %v", err))
			return
		}
		w.postUI(func() { delete(w.replyDrafts, post.ID) })
		w.removeClarificationLocal(taskID, post.ID)
		w.setNotice(fmt.Sprintf("已答复 @%s (#%d)", post.AuthorID, post.Seq))
		_ = w.RefreshTask(ctx, taskID)
	})
}

func (w *Workbench) setLeadMergeAuthorization(taskID string, allow bool) {
	w.review.mergeAuthPending[taskID] = true
	w.runAction(func(ctx context.Context) {
		defer w.postUI(func() { delete(w.review.mergeAuthPending, taskID) })
		task, err := w.client.SetLeadMergeAuthorization(ctx, taskID, allow)
		if err != nil {
			w.setNotice(fmt.Sprintf("更新持续代合入失败: %v", err))
			return
		}
		w.mutateStore(func() {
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
		})
		if task.AllowLeadMerge {
			w.setNotice("已开启本次协作持续代合入")
		} else {
			w.setNotice("已关闭本次协作持续代合入")
		}
	})
}

func (w *Workbench) showMergeDiff(taskID string, item protocol.MergeConflictInfo) {
	preview := &mergeDiffPreview{
		taskID: taskID, workerID: item.WorkerID, workerName: item.WorkerName,
		branch: item.BranchName, expected: item.HeadSHA,
	}
	w.openDiffPreview(preview, func(resp *protocol.DiffResponse) {
		for _, diff := range resp.Diffs {
			matchesWorker := item.WorkerID != "" && diff.WorkerID == item.WorkerID || item.WorkerID == "" && diff.WorkerName == item.WorkerName
			if resp.TaskID != taskID || diff.BranchName != item.BranchName || !matchesWorker {
				continue
			}
			if diff.HeadSHA == "" {
				preview.problem = "无法确认分支提交，请刷新后重新查看。"
				return
			}
			if item.HeadSHA != "" && diff.HeadSHA != item.HeadSHA {
				preview.problem = fmt.Sprintf("分支版本已变化，请刷新后重新查看。\n待合入提交 %s\n当前提交 %s", item.HeadSHA, diff.HeadSHA)
				return
			}
			preview.diffs = []protocol.BranchDiff{diff}
			return
		}
		preview.problem = "所选分支的 Diff 已不可用。"
	})
}

func (w *Workbench) showWorkerDiff(taskID string, worker protocol.Worker) {
	preview := &mergeDiffPreview{
		taskID: taskID, workerID: worker.ID, workerName: worker.Name,
		branch: cmp.Or(worker.BranchName, "@"+worker.Name),
	}
	w.openDiffPreview(preview, func(resp *protocol.DiffResponse) {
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
		preview.branch = cmp.Or(matched[0].BranchName, preview.branch)
		preview.diffs = matched
	})
}

func (w *Workbench) openDiffPreview(preview *mergeDiffPreview, apply func(*protocol.DiffResponse)) {
	preview.loading = true
	w.review.branchDiff = preview
	w.sideTab = sideTabDiff
	if preview.taskID != "" {
		w.inspectorOverride[preview.taskID] = true
	}
	w.runAction(func(ctx context.Context) {
		resp, err := w.client.Diff(ctx, preview.taskID, client.DiffOptions{WorkerID: preview.workerID, WorkerName: preview.workerName})
		w.postUI(func() {
			if w.review.branchDiff != preview {
				return
			}
			preview.loading = false
			if err != nil {
				preview.problem = fmt.Sprintf("读取分支 Diff 失败: %v", err)
				return
			}
			apply(resp)
		})
	})
}

func mergeReviewKey(taskID, workerID, branch string) string {
	return taskID + "|" + workerID + "|" + branch
}

func (w *Workbench) renderMergeButtons(c *ui.Context, p swarxPalette, taskID string, merge protocol.MergeConflictInfo, leadAuthorized, inDiff bool) {
	merging := w.review.mergesPending[mergeReviewKey(taskID, merge.WorkerID, merge.BranchName)]
	const once, persist = "仅本次合入", "合入并开启持续代合入"
	onceKey, persistKey, labelPrefix, onceText := "merge", "merge-allow", "", once
	if inDiff {
		onceKey, persistKey, labelPrefix, onceText = "diff-merge-once", "diff-merge-allow", "Diff ", ""
	}
	mergeBtn := swarxPrimaryButton(c.Key(onceKey), p, onceText, merging).Label(labelPrefix + once + " " + merge.BranchName)
	if inDiff {
		mergeBtn.Children(func() {
			ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
				ui.Icon(c, iconGitMerge).FontSize(12).TextColor(p.PrimaryBtnFg)
				ui.Text(c, once).FontSize(11).FontWeight(600).SingleLine().TextColor(p.PrimaryBtnFg)
				ui.Text(c, "⌘↩").Font("monospace").FontSize(10).TextColor(p.PrimaryBtnFg.Alpha(0.68)).SingleLine()
			})
		})
	}
	if mergeBtn.Clicked() {
		w.mergeBranch(taskID, merge, false)
	}
	if !leadAuthorized && swarxSecondaryButton(c.Key(persistKey), p, persist, merging).
		Label(labelPrefix+persist+" "+merge.BranchName).Clicked() {
		w.mergeBranch(taskID, merge, true)
	}
}

func (w *Workbench) mergeBranch(taskID string, item protocol.MergeConflictInfo, enableLeadMerge bool) {
	var allowFlag *bool
	if enableLeadMerge {
		v := true
		allowFlag = &v
	}
	w.runPending(w.review.mergesPending, mergeReviewKey(taskID, item.WorkerID, item.BranchName), func(ctx context.Context) {
		resp, err := w.client.Merge(ctx, taskID, protocol.MergeRequest{
			WorkerID: item.WorkerID, WorkerName: item.WorkerName, ExpectedSHA: item.HeadSHA,
			Actor: protocol.MemberUser, CleanupAfter: true, AllowLeadFlag: allowFlag,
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
			w.setNotice(fmt.Sprintf("合入暂停 (%s): %s", mergeReasonLabel(resp.WaitingReason), resp.Message))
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
		_, err := w.client.PostMessage(ctx, taskID, protocol.PostMessageRequest{
			AuthorID: protocol.MemberUser, Kind: protocol.PostProgress,
			Recipients: []string{targetWorker}, RefSHA: refSHA,
			Body: fmt.Sprintf("审阅打回（%s）：%s", branch, trimmed),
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

func (w *Workbench) sendBoardInstruction(taskID, recipient, body string, onSent func()) {
	trimmed := strings.TrimSpace(body)
	if w.boardSending || trimmed == "" {
		return
	}
	target := cmp.Or(strings.TrimSpace(strings.TrimPrefix(recipient, "@")), protocol.MemberLead)
	w.boardSending = true
	w.runAction(func(ctx context.Context) {
		_, err := w.client.PostMessage(ctx, taskID, protocol.PostMessageRequest{
			AuthorID: protocol.MemberUser, Kind: protocol.PostProgress,
			Recipients: []string{target}, Body: trimmed,
		})
		w.postUI(func() {
			w.boardSending = false
			if err == nil {
				onSent()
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

func (w *Workbench) completeTaskAction(taskID string, req protocol.CompleteTaskRequest) {
	w.runPending(w.review.taskLifecyclePending, taskID, func(ctx context.Context) {
		task, err := w.client.CompleteTask(ctx, taskID, req)
		blockers, blocked := readCompletionBlockers(err)
		w.postUI(func() {
			if err == nil {
				if w.uiTaskID == taskID {
					w.focusedWorkerID = ""
				}
				if w.review.completionDialog.taskID == taskID {
					w.review.completionDialog = completionDialogState{}
				}
			} else if blocked && w.uiTaskID == taskID {
				w.review.completionDialog = completionDialogState{
					open: true, taskID: taskID, blockers: blockers, summary: req.Summary, reason: req.Reason,
				}
			}
		})
		if err != nil {
			if !blocked {
				w.setNotice(fmt.Sprintf("标记完工失败: %v", err))
			}
			return
		}
		w.rememberFinishedTask(taskID, *task)
		w.setNotice("协作已结束：" + task.Title)
		_ = w.RefreshAll(ctx)
	})
}

func (w *Workbench) rememberFinishedTask(taskID string, task protocol.Task) {
	w.mutateStore(func() {
		w.store.rememberTask(task)
		if snap, ok := w.store.snapshots[taskID]; ok {
			snap.Task = task
			w.store.snapshots[taskID] = snap
		}
		delete(w.store.escalations, taskID)
	})
}

func (w *Workbench) cancelTaskAction(taskID string) {
	w.runPending(w.review.taskLifecyclePending, taskID, func(ctx context.Context) {
		task, err := w.client.CancelTask(ctx, taskID, protocol.CancelTaskRequest{Reason: "从桌面工作台取消"})
		if err != nil {
			w.setNotice(fmt.Sprintf("取消协作失败: %v", err))
			return
		}
		w.postUI(func() {
			if w.uiTaskID == taskID {
				w.focusedWorkerID = ""
			}
		})
		w.rememberFinishedTask(taskID, *task)
		w.setNotice("协作已取消：" + task.Title)
		_ = w.RefreshAll(ctx)
	})
}

func (w *Workbench) reopenTaskAction(taskID string) {
	w.runPending(w.review.taskLifecyclePending, taskID, func(ctx context.Context) {
		snap, err := w.client.ReopenTask(ctx, taskID, protocol.ReopenTaskRequest{Reason: "从桌面工作台重开"})
		if err != nil {
			w.setNotice(fmt.Sprintf("重开协作失败: %v", err))
			return
		}
		w.mutateStore(func() {
			w.store.rememberTask(snap.Task)
			w.store.snapshots[taskID] = *snap
		})
		w.setNotice(fmt.Sprintf("已重开协作（第 %d 轮）：%s", snap.Task.Round, snap.Task.Title))
		_ = w.RefreshAll(ctx)
	})
}

func verifyPostMatchesDiff(post protocol.BoardPost, diff protocol.BranchDiff) bool {
	if post.Kind != protocol.PostVerifyPass && post.Kind != protocol.PostVerifyFail {
		return false
	}
	if targetID := post.MetaString("target_worker_id"); diff.WorkerID != "" && targetID != "" {
		if targetID != diff.WorkerID {
			return false
		}
	} else if diff.WorkerName == "" || post.MetaString("target_worker_name") != diff.WorkerName {
		return false
	}
	return strings.TrimSpace(post.RefSHA) == diff.HeadSHA
}

func latestBranchVerification(posts []protocol.BoardPost, diff protocol.BranchDiff) *protocol.BoardPost {
	if (diff.WorkerID == "" && diff.WorkerName == "") || (diff.HeadSHA == "" && diff.WorkerID == "") {
		return nil
	}
	var latest *protocol.BoardPost
	for i := range posts {
		if verifyPostMatchesDiff(posts[i], diff) && (latest == nil || posts[i].Seq > latest.Seq) {
			latest = &posts[i]
		}
	}
	return latest
}

func submitPostMatchesDiff(post protocol.BoardPost, diff protocol.BranchDiff) bool {
	if authorID := cmp.Or(post.MetaString("author_worker_id"), post.MetaString("worker_id")); diff.WorkerID != "" && authorID != "" {
		return authorID == diff.WorkerID
	}
	if diff.WorkerName != "" && (post.AuthorID == diff.WorkerName || post.MetaString("author_worker_name") == diff.WorkerName) {
		return true
	}
	return diff.WorkerID != "" && post.AuthorID == diff.WorkerID
}

func findBranchSubmitPost(posts []protocol.BoardPost, diff protocol.BranchDiff, verifyPost *protocol.BoardPost) (*protocol.BoardPost, int64) {
	if verifyPost != nil {
		if submitSeq := boardMetaInt64(verifyPost, "submit_post_seq"); submitSeq > 0 {
			var bySeq *protocol.BoardPost
			for i := range posts {
				if posts[i].Seq == submitSeq {
					if posts[i].Kind == protocol.PostSubmitVerify {
						return &posts[i], submitSeq
					}
					bySeq = &posts[i]
				}
			}
			return bySeq, submitSeq
		}
	}
	if diff.WorkerID == "" && diff.WorkerName == "" {
		return nil, 0
	}
	var fallback *protocol.BoardPost
	for i := len(posts) - 1; i >= 0; i-- {
		p := &posts[i]
		if p.Kind != protocol.PostSubmitVerify || !submitPostMatchesDiff(*p, diff) {
			continue
		}
		if postSHA := strings.TrimSpace(p.RefSHA); postSHA == diff.HeadSHA {
			return p, p.Seq
		} else if (diff.HeadSHA == "" || postSHA == "") && fallback == nil {
			fallback = p
		}
	}
	if fallback != nil {
		return fallback, fallback.Seq
	}
	return nil, 0
}

func (w *Workbench) renderBranchVerification(c *ui.Context, diff protocol.BranchDiff, board []protocol.BoardPost) {
	t, p := c.Theme(), swarxPaletteOf(c)
	post := latestBranchVerification(board, diff)
	_, submitSeq := findBranchSubmitPost(board, diff, post)
	renderSHA := func() {
		if diff.HeadSHA != "" {
			ui.Text(c, "提交 SHA "+diff.HeadSHA).Font("monospace").FontSize(10).TextColor(t.TextMuted).SingleLine().TruncateMiddle().Grow(1)
		} else {
			ui.Box(c).Grow(1)
		}
	}
	renderJump := func(key, label string, seq int64) {
		if seq > 0 && swarxGhostButton(c.Key(key), p, fmt.Sprintf("%s #%d", label, seq), false).Padding(2, 6).Clicked() {
			w.jumpToBoardPost(seq)
		}
	}
	if post == nil {
		ui.Row(c.Key("verify-none-row")).Padding(6, 10).Radius(8).Background(p.SurfaceSubtle).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
			swarxStatusDot(c, t.TextMuted)
			ui.Text(c, "未找到此提交的验证记录。").TextColor(t.TextMuted).FontSize(11).SingleLine()
			renderSHA()
			renderJump("jump-submit", "查看送验", submitSeq)
		})
		return
	}
	status, fg, bg, icon := "验证通过", t.Success, p.SuccessTint, iconCheck
	if post.Kind == protocol.PostVerifyFail {
		status, fg, bg, icon = "验证失败", t.Danger, p.DangerTint, iconAlert
	}
	ui.Column(c.Key("verify-bar")).Padding(6, 10).Radius(8).Background(bg).Gap(3).FillWidth().Children(func() {
		ui.Row(c.Key("verify-hdr")).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
			ui.Icon(c, icon).FontSize(13).TextColor(fg).Shrink(0)
			ui.Text(c, status+" · @"+post.AuthorID).FontSize(11).FontWeight(600).TextColor(fg).SingleLine()
			renderSHA()
			renderJump("jump-verify", "查看验收", post.Seq)
			renderJump("jump-submit", "查看送验", submitSeq)
		})
		if summary := strings.TrimSpace(post.Body); summary != "" {
			ui.Text(c, summary).FontSize(11).TextColor(t.Text).SingleLine().Ellipsis("…").Tooltip(summary)
		}
	})
}
