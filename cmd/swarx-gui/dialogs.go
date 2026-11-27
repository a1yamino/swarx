package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

type confirmDialogState struct {
	open         bool
	title        string
	message      string
	cancelLabel  string
	confirmLabel string
	onConfirm    func()
}

type renameDialogState struct {
	open      bool
	taskID    string
	draft     string
	busy      bool
	err       string
	needFocus bool
}

func (w *Workbench) openConfirmDialog(title, message, cancelLabel, confirmLabel string, onConfirm func()) {
	w.confirmDialog = confirmDialogState{
		open:         true,
		title:        title,
		message:      message,
		cancelLabel:  cancelLabel,
		confirmLabel: confirmLabel,
		onConfirm:    onConfirm,
	}
	w.requestRedraw()
}

func (w *Workbench) renderConfirmDialog(c *ui.Context) {
	if !w.confirmDialog.open {
		return
	}
	p := swarxPaletteOf(c)
	danger := strings.Contains(w.confirmDialog.confirmLabel, "删除") ||
		strings.Contains(w.confirmDialog.confirmLabel, "取消") ||
		strings.Contains(w.confirmDialog.confirmLabel, "停止")
	chosen := swarxGlassAlertDialog(
		c,
		"confirm-modal",
		p,
		&w.confirmDialog.open,
		w.confirmDialog.title,
		w.confirmDialog.message,
		w.confirmDialog.cancelLabel,
		w.confirmDialog.confirmLabel,
		danger,
	)
	if chosen == 1 && w.confirmDialog.onConfirm != nil {
		fn := w.confirmDialog.onConfirm
		w.confirmDialog.onConfirm = nil
		fn()
	} else if chosen != -1 {
		w.confirmDialog.onConfirm = nil
	}
}

func (w *Workbench) requestCancelTask(taskID, title string) {
	if taskID == "" || w.review.taskLifecyclePending[taskID] {
		return
	}
	msg := fmt.Sprintf("取消协作「%s」将停止所有运行中后台成员，但会保留未合入的 Git worktree 分支供后续检查。", title)
	w.openConfirmDialog("确认取消协作？", msg, "继续协作", "确认取消", func() {
		w.cancelTaskAction(taskID)
	})
}

func (w *Workbench) requestStopWorker(taskID string, wk protocol.Worker) {
	if taskID == "" || wk.ID == "" || w.review.workerOpsPending[wk.ID] {
		return
	}
	if wk.Status == protocol.WorkerRunning || wk.Status == protocol.WorkerStarting {
		msg := fmt.Sprintf("成员 @%s 正在%s，立即停止将中断当前工具执行回合。后续仍可重试或换预设续跑。", wk.Name, workerStatusLabel(wk.Status))
		w.openConfirmDialog("确认停止成员？", msg, "继续运行", "确认停止", func() {
			w.stopWorkerAction(taskID, wk)
		})
		return
	}
	w.stopWorkerAction(taskID, wk)
}

func (w *Workbench) requestCompleteTask(snap *protocol.TaskSnapshot, inbox protocol.InboxResponse) {
	if snap == nil {
		return
	}
	taskID := snap.Task.ID
	if w.review.taskLifecyclePending[taskID] {
		return
	}
	req := protocol.CompleteTaskRequest{Summary: "从桌面工作台确认完工"}
	if len(inbox.WaitingMerge) > 0 {
		msg := fmt.Sprintf("仍有 %d 个 worktree 分支待合入。完工后可继续检查这些分支。", len(inbox.WaitingMerge))
		w.openConfirmDialog("确认结束协作？", msg, "暂不完工", "继续检查", func() {
			w.completeTaskAction(taskID, req)
		})
		return
	}
	w.completeTaskAction(taskID, req)
}

func (w *Workbench) stopWorkerAction(taskID string, wk protocol.Worker) {
	if w.review.workerOpsPending[wk.ID] {
		return
	}
	w.review.workerOpsPending[wk.ID] = true
	w.runAction(func(ctx context.Context) {
		_, err := w.client.StopWorker(ctx, taskID, wk.ID, protocol.StopWorkerRequest{
			Reason: "stopped from workbench",
		})
		w.postUI(func() {
			delete(w.review.workerOpsPending, wk.ID)
		})
		if err != nil {
			w.setNotice(fmt.Sprintf("停止 @%s 失败: %v", wk.Name, err))
			return
		}
		w.setNotice(fmt.Sprintf("已停止 @%s", wk.Name))
		_ = w.RefreshTask(ctx, taskID)
	})
}

func (w *Workbench) openRenameDialog(taskID, currentTitle string) {
	if taskID == "" {
		return
	}
	w.renameDialog = renameDialogState{
		open:      true,
		taskID:    taskID,
		draft:     currentTitle,
		needFocus: true,
	}
	w.requestRedraw()
}

func (w *Workbench) submitRenameDialog() {
	d := &w.renameDialog
	if d.busy {
		return
	}
	title := strings.TrimSpace(d.draft)
	if title == "" {
		d.err = "对话名称不能为空"
		return
	}
	taskID := d.taskID
	d.busy = true
	d.err = ""
	w.runAction(func(ctx context.Context) {
		updated, err := w.client.RenameTask(ctx, taskID, title)
		if err != nil {
			w.postUI(func() {
				d.busy = false
				d.err = fmt.Sprintf("重命名失败: %v", err)
			})
			return
		}
		w.mu.Lock()
		w.store.rememberTask(*updated)
		if snap, ok := w.store.snapshots[taskID]; ok {
			snap.Task.Title = updated.Title
			snap.Task.UpdatedAt = updated.UpdatedAt
			w.store.snapshots[taskID] = snap
		}
		w.store.bump()
		w.mu.Unlock()
		w.postUI(func() {
			w.renameDialog = renameDialogState{}
		})
		w.setNotice("已重命名为：" + updated.Title)
	})
}

func (w *Workbench) renderRenameDialog(c *ui.Context) {
	if !w.renameDialog.open {
		return
	}
	t := c.Theme()
	p := swarxPaletteOf(c)
	swarxGlassModal(c, "rename-modal", p, &w.renameDialog.open, 420, func() {
		d := &w.renameDialog
		ui.Column(c.Key("rename-body")).FillWidth().Padding(16, 18).Gap(10).Children(func() {
			ui.Text(c, "重命名对话").FontSize(13).FontWeight(600)
			ui.Column(c).Gap(6).FillWidth().Children(func() {
				swarxSectionLabel(c, "对话名称")
				in := ui.TextInput(c.Key("rename-input"), &d.draft).
					Label("对话名称").
					Placeholder("例如：修复 CSV 导出引号转义").
					Disabled(d.busy).
					FillWidth()
				if d.needFocus {
					in.Focus()
					d.needFocus = false
				}
				if d.err != "" {
					ui.Row(c.Key("rename-err")).FillWidth().Transition(swarxBannerTransition()).Children(func() {
						ui.Text(c, d.err).FontSize(11.5).TextColor(t.Danger).Wrap().Grow(1)
					})
				}
				ui.Row(c).Gap(8).Justify(ui.End).FillWidth().Padding(4, 0, 0, 0).Children(func() {
					if swarxSecondaryButton(c.Key("rename-cancel"), p, "取消", d.busy).Clicked() {
						w.renameDialog.open = false
					}
					saveLabel := "保存名称"
					if d.busy {
						saveLabel = "正在保存…"
					}
					if swarxPrimaryButton(c.Key("rename-save"), p, saveLabel, d.busy).Clicked() || in.Submitted() {
						w.submitRenameDialog()
					}
				})
			})
		})
	})
}

func (w *Workbench) renderPolicyControl(c *ui.Context, snap *protocol.TaskSnapshot) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	task := snap.Task
	mergeText := "手动合入"
	if task.AllowLeadMerge {
		mergeText = "自动合入"
	}
	pillLabel := fmt.Sprintf("策略: %s · %s", approvalModeLabel(task.LeadApprovalMode), mergeText)
	anchor := ui.ButtonBase(c.Key("policy-pill")).
		Label("审批与合入策略").
		Tooltip(pillLabel).
		Padding(2, 7).
		Radius(999).
		Shrink(0)
	bg := p.SurfaceSubtle
	fg := t.TextMuted
	border := p.Hairline
	switch {
	case w.policyPopoverOpen:
		bg = p.SelectionBg
		fg = t.Text
		border = p.BorderStrong
	case anchor.Pressed():
		bg = t.SurfacePressed
		fg = t.Text
	case anchor.Hovered():
		bg = t.SurfaceHover
		fg = t.Text
	}
	bg = swarxAnimateColor(c, anchor, "policy-bg", bg)
	fg = swarxAnimateColor(c, anchor, "policy-fg", fg)
	border = swarxAnimateColor(c, anchor, "policy-border", border)
	anchor.Background(bg).Border(1, border).TextColor(fg)
	swarxApplyPressScale(c, anchor)
	anchor.Children(func() {
		ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
			ui.Icon(c, iconShieldCheck).FontSize(11).TextColor(fg)
			led := ledHollow
			if task.LeadApprovalMode == protocol.ApprovalAlwaysAllow || task.AllowLeadMerge {
				led = ledRunning
			} else if task.LeadApprovalMode == protocol.ApprovalLeadDelegated {
				led = ledAttention
			}
			swarxLED(c, p, led)
			ui.Text(c, pillLabel).FontSize(10.5).FontWeight(500).SingleLine().TextColor(fg)
		})
	})
	if anchor.Clicked() {
		w.policyPopoverOpen = !w.policyPopoverOpen
	}

	swarxGlassPopover(c.Key("policy-popover"), p, anchor, &w.policyPopoverOpen, func() {
		ui.Column(c.Key("policy-pop-body")).Width(336).Padding(14).Gap(10).Children(func() {
			ui.Text(c, "协作设置").FontSize(13).FontWeight(600)
			ui.Column(c).Gap(6).FillWidth().Children(func() {
				swarxSectionLabel(c, "权限审批模式")
				modeIdx := approvalModeIndex(task.LeadApprovalMode)
				if swarxSegmented(c.Key("mode-seg"), p, &modeIdx, policyModeMatch{}, "手动把关", "委托负责人", "持续同意").
					FillEqually().Label("审批模式选择").Changed() {
					w.changeApprovalMode(task.ID, approvalModeFromIndex(modeIdx))
				}
				switch approvalModeFromIndex(modeIdx) {
				case protocol.ApprovalAlwaysAllow:
					ui.Text(c, "除不可委托红线外自动放行并记录审计，适合可信仓库全速推进。").FontSize(11).TextColor(t.TextMuted).Wrap()
				case protocol.ApprovalLeadDelegated:
					ui.Text(c, "允许前台负责人在审查真实命令与路径后代为放行/拒绝。").FontSize(11).TextColor(t.TextMuted).Wrap()
				default:
					ui.Text(c, "越界/高危权限均暂停挂起，等待你本人手动拍板。").FontSize(11).TextColor(t.TextMuted).Wrap()
				}
			})

			ui.Divider(c)
			allowMerge := task.AllowLeadMerge
			ui.Row(c).Gap(10).AlignItems(ui.Center).FillWidth().Children(func() {
				ui.Column(c).Gap(2).Grow(1).Children(func() {
					ui.Text(c, "验证通过自动合入").FontSize(12).FontWeight(600)
					ui.Text(c, "仅在 SHA 未漂移且无冲突时允许负责人代合入。").FontSize(11).TextColor(t.TextMuted).Wrap()
				})
				if ui.Switch(c.Key("merge-auth-switch"), &allowMerge).
					Label("持续代合入开关").
					Disabled(w.review.mergeAuthPending[task.ID]).
					Changed() {
					w.setLeadMergeAuthorization(task.ID, allowMerge)
				}
			})

			ui.Divider(c)
			ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
				busy := w.review.taskLifecyclePending[task.ID]

				completeBtn := ui.ButtonBase(c.Key("complete-task")).
					Label("标记完工 "+task.ID).
					Padding(6, 12).Radius(6).
					Disabled(busy)
				cBg := p.SurfaceSubtle
				cFg := t.Text
				if busy {
					cFg = t.TextMuted
				} else if completeBtn.Pressed() {
					cBg = t.SurfacePressed
				} else if completeBtn.Hovered() {
					cBg = t.SurfaceHover
				}
				cBg = swarxAnimateColor(c, completeBtn, "complete-bg", cBg)
				completeBtn.Background(cBg).Border(1, p.Hairline).TextColor(cFg)
				swarxApplyPressScale(c, completeBtn)
				completeBtn.Children(func() {
					ui.Text(c, "标记完工").FontSize(12).FontWeight(500).SingleLine().TextColor(cFg)
				})
				if completeBtn.Clicked() {
					w.policyPopoverOpen = false
					w.requestCompleteTask(snap, w.uiInbox)
				}

				cancelBtn := ui.ButtonBase(c.Key("cancel-task")).
					Label("取消协作 "+task.ID).
					Padding(6, 12).Radius(6).
					Disabled(busy)
				dBg := p.DangerTint
				dFg := t.Danger
				if busy {
					dFg = t.TextMuted
					dBg = p.SurfaceSubtle
				} else if cancelBtn.Pressed() {
					dBg = t.Danger.Alpha(0.28)
				} else if cancelBtn.Hovered() {
					dBg = t.Danger.Alpha(0.20)
				}
				dBg = swarxAnimateColor(c, cancelBtn, "cancel-bg", dBg)
				cancelBtn.Background(dBg).Border(1, t.Danger.Alpha(0.25)).TextColor(dFg)
				swarxApplyPressScale(c, cancelBtn)
				cancelBtn.Children(func() {
					ui.Text(c, "取消协作").FontSize(12).FontWeight(500).SingleLine().TextColor(dFg)
				})
				if cancelBtn.Clicked() {
					w.policyPopoverOpen = false
					w.requestCancelTask(task.ID, task.Title)
				}
			})
		})
	})
}

func approvalModeIndex(m protocol.ApprovalMode) int {
	switch m {
	case protocol.ApprovalLeadDelegated:
		return 1
	case protocol.ApprovalAlwaysAllow:
		return 2
	default:
		return 0
	}
}

func approvalModeFromIndex(idx int) protocol.ApprovalMode {
	switch idx {
	case 1:
		return protocol.ApprovalLeadDelegated
	case 2:
		return protocol.ApprovalAlwaysAllow
	default:
		return protocol.ApprovalManual
	}
}
