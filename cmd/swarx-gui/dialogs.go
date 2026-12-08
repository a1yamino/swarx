package main

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

type confirmDialogState struct {
	open                                      bool
	title, message, cancelLabel, confirmLabel string
	onConfirm                                 func()
}

type renameDialogState struct {
	open, busy, needFocus bool
	taskID, tabID         string
	draft, err            string
}

func (w *Workbench) openConfirmDialog(title, message, cancelLabel, confirmLabel string, onConfirm func()) {
	w.confirmDialog = confirmDialogState{open: true, title: title, message: message, cancelLabel: cancelLabel, confirmLabel: confirmLabel, onConfirm: onConfirm}
	w.requestRedraw()
}

func (w *Workbench) renderConfirmDialog(c *ui.Context) {
	if !w.confirmDialog.open {
		return
	}
	d := &w.confirmDialog
	danger := strings.Contains(d.confirmLabel, "删除") || strings.Contains(d.confirmLabel, "取消") || strings.Contains(d.confirmLabel, "停止")
	chosen := swarxGlassAlertDialog(c, "confirm-modal", swarxPaletteOf(c), &d.open, d.title, d.message, d.cancelLabel, d.confirmLabel, danger)
	if chosen == 1 && d.onConfirm != nil {
		fn := d.onConfirm
		d.onConfirm = nil
		fn()
	} else if chosen != -1 {
		d.onConfirm = nil
	}
}

func (w *Workbench) requestCancelTask(taskID, title string) {
	if taskID == "" || w.review.taskLifecyclePending[taskID] {
		return
	}
	msg := fmt.Sprintf("取消协作「%s」将停止所有运行中后台成员，但会保留未合入的 Git worktree 分支供后续检查。", title)
	w.openConfirmDialog("确认取消协作？", msg, "继续协作", "确认取消", func() { w.cancelTaskAction(taskID) })
}

func (w *Workbench) requestStopWorker(taskID string, wk protocol.Worker) {
	if taskID == "" || wk.ID == "" || w.review.workerOpsPending[wk.ID] {
		return
	}
	if wk.Status == protocol.WorkerRunning || wk.Status == protocol.WorkerStarting {
		msg := fmt.Sprintf("成员 @%s 正在%s，立即停止将中断当前工具执行回合。后续仍可重试或换预设续跑。", wk.Name, workerStatusLabel(wk.Status))
		w.openConfirmDialog("确认停止成员？", msg, "继续运行", "确认停止", func() { w.stopWorkerAction(taskID, wk) })
		return
	}
	w.stopWorkerAction(taskID, wk)
}

func (w *Workbench) requestCompleteTask(snap *protocol.TaskSnapshot, inbox protocol.InboxResponse) {
	if snap == nil || w.review.taskLifecyclePending[snap.Task.ID] {
		return
	}
	req := protocol.CompleteTaskRequest{Summary: "从桌面工作台确认完工"}
	if len(inbox.WaitingMerge) > 0 {
		msg := fmt.Sprintf("仍有 %d 个 worktree 分支待合入。完工后可继续检查这些分支。", len(inbox.WaitingMerge))
		w.openConfirmDialog("确认结束协作？", msg, "暂不完工", "继续检查", func() { w.completeTaskAction(snap.Task.ID, req) })
		return
	}
	w.completeTaskAction(snap.Task.ID, req)
}

func (w *Workbench) stopWorkerAction(taskID string, wk protocol.Worker) {
	w.runPending(w.review.workerOpsPending, wk.ID, func(ctx context.Context) {
		if _, err := w.client.StopWorker(ctx, taskID, wk.ID, protocol.StopWorkerRequest{Reason: "stopped from workbench"}); err != nil {
			w.setNotice(fmt.Sprintf("停止 @%s 失败: %v", wk.Name, err))
			return
		}
		w.setNotice(fmt.Sprintf("已停止 @%s", wk.Name))
		_ = w.RefreshTask(ctx, taskID)
	})
}

func (w *Workbench) openRenameDialog(taskID, currentTitle string) {
	if taskID == "" || w.renameDialog.busy {
		return
	}
	w.renameDialog = renameDialogState{open: true, taskID: taskID, draft: currentTitle, needFocus: true}
	w.requestRedraw()
}

func (w *Workbench) openTabRenameDialog(tabID, currentTitle string) {
	if tabID == "" || w.renameDialog.busy {
		return
	}
	w.renameDialog = renameDialogState{open: true, tabID: tabID, draft: currentTitle, needFocus: true}
	w.requestRedraw()
}

func (w *Workbench) updateTabTitle(ctx context.Context, tabID, title string) (string, error) {
	updated, err := w.client.UpdateAgentTab(ctx, tabID, protocol.UpdateAgentTabRequest{CustomTitle: &title})
	if err != nil {
		return "", err
	}
	w.mutateStore(func() {
		for i, tab := range w.store.agentTabs {
			if tab.ID == tabID {
				w.store.agentTabs[i].Title = updated.Title
				w.store.agentTabs[i].CustomTitle = updated.CustomTitle
				w.store.agentTabs[i].BaseTitle = updated.BaseTitle
				w.refreshNativeSessionTitlesLocked()
				break
			}
		}
	})
	w.requestRedraw()
	return updated.CustomTitle, nil
}

func (w *Workbench) resetTabTitle(tabID string) {
	w.runAction(func(ctx context.Context) {
		if _, err := w.updateTabTitle(ctx, tabID, ""); err != nil {
			w.setNotice(fmt.Sprintf("恢复自动命名失败：%v", err))
			return
		}
		w.setNotice("已恢复自动命名")
	})
}

func (w *Workbench) submitRenameDialog() {
	d := &w.renameDialog
	if d.busy {
		return
	}
	title := strings.TrimSpace(d.draft)
	if title == "" {
		d.err = renameFieldLabel(d) + "不能为空"
		return
	}
	tabID, taskID := d.tabID, d.taskID
	d.busy, d.err = true, ""
	w.runAction(func(ctx context.Context) {
		var savedTitle string
		var err error
		if tabID != "" {
			savedTitle, err = w.updateTabTitle(ctx, tabID, title)
		} else {
			savedTitle, err = w.renameTask(ctx, taskID, title)
		}
		if err != nil {
			w.postUI(func() {
				d.busy = false
				d.err = fmt.Sprintf("重命名失败：%v", err)
			})
			return
		}
		w.postUI(func() { w.renameDialog = renameDialogState{} })
		w.setNotice("已重命名为：" + savedTitle)
	})
}

func (w *Workbench) renameTask(ctx context.Context, taskID, title string) (string, error) {
	updated, err := w.client.RenameTask(ctx, taskID, title)
	if err != nil {
		return "", err
	}
	w.mutateStore(func() {
		w.store.rememberTask(*updated)
		if snap, ok := w.store.snapshots[taskID]; ok {
			snap.Task.Title, snap.Task.UpdatedAt = updated.Title, updated.UpdatedAt
			w.store.snapshots[taskID] = snap
		}
	})
	return updated.Title, nil
}

func renameFieldLabel(d *renameDialogState) string {
	if d.tabID != "" {
		return "标签名称"
	}
	return "对话名称"
}

func (w *Workbench) renderRenameDialog(c *ui.Context) {
	if !w.renameDialog.open {
		return
	}
	t, p := c.Theme(), swarxPaletteOf(c)
	swarxGlassModal(c, "rename-modal", p, &w.renameDialog.open, 420, func() {
		d := &w.renameDialog
		label := renameFieldLabel(d)
		heading, placeholder := "重命名对话", "例如：修复 CSV 导出引号转义"
		if d.tabID != "" {
			heading, placeholder = "重命名终端标签", "例如：调试终端"
		}
		ui.Column(c.Key("rename-body")).FillWidth().Padding(16, 18).Gap(10).Children(func() {
			ui.Text(c, heading).FontSize(13).FontWeight(600)
			ui.Column(c).Gap(6).FillWidth().Children(func() {
				swarxSectionLabel(c, label)
				in := ui.TextInput(c.Key("rename-input"), &d.draft).Label(label).Placeholder(placeholder).Disabled(d.busy).FillWidth()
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
	t, p, task := c.Theme(), swarxPaletteOf(c), snap.Task
	mergeText := "手动合入"
	if task.AllowLeadMerge {
		mergeText = "自动合入"
	}
	pillLabel := fmt.Sprintf("策略: %s · %s", approvalModeLabel(task.LeadApprovalMode), mergeText)
	anchor, fg := swarxInteractiveChip(c.Key("policy-pill"), p, "审批与合入策略", w.policyPopoverOpen)
	anchor.Tooltip(pillLabel).Padding(2, 7)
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
				modeDesc := []string{
					"越界/高危权限均暂停挂起，等待你本人手动拍板。",
					"允许前台负责人在审查真实命令与路径后代为放行/拒绝。",
					"除不可委托红线外自动放行并记录审计，适合可信仓库全速推进。",
				}
				ui.Text(c, modeDesc[modeIdx]).FontSize(11).TextColor(t.TextMuted).Wrap()
			})

			ui.Divider(c)
			allowMerge := task.AllowLeadMerge
			ui.Row(c).Gap(10).AlignItems(ui.Center).FillWidth().Children(func() {
				ui.Column(c).Gap(2).Grow(1).Children(func() {
					ui.Text(c, "验证通过自动合入").FontSize(12).FontWeight(600)
					ui.Text(c, "仅在 SHA 未漂移且无冲突时允许负责人代合入。").FontSize(11).TextColor(t.TextMuted).Wrap()
				})
				if ui.Switch(c.Key("merge-auth-switch"), &allowMerge).Label("持续代合入开关").Disabled(w.review.mergeAuthPending[task.ID]).Changed() {
					w.setLeadMergeAuthorization(task.ID, allowMerge)
				}
			})

			ui.Divider(c)
			ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
				busy := w.review.taskLifecyclePending[task.ID]
				if swarxSecondaryButton(c.Key("complete-task"), p, "标记完工", busy).Label("标记完工 "+task.ID).Padding(6, 12).Radius(6).Clicked() {
					w.policyPopoverOpen = false
					w.requestCompleteTask(snap, w.uiInbox)
				}
				if swarxTintedButton(c.Key("cancel-task"), "取消协作", pickColor(busy, t.TextMuted, t.Danger), pickColor(busy, p.SurfaceSubtle, p.DangerTint), 6, 6, 12, busy).
					Label("取消协作 " + task.ID).Clicked() {
					w.policyPopoverOpen = false
					w.requestCancelTask(task.ID, task.Title)
				}
			})
		})
	})
}

var approvalModeOrder = []protocol.ApprovalMode{
	protocol.ApprovalManual,
	protocol.ApprovalLeadDelegated,
	protocol.ApprovalAlwaysAllow,
}

func approvalModeIndex(m protocol.ApprovalMode) int {
	if i := slices.Index(approvalModeOrder, m); i >= 0 {
		return i
	}
	return 0
}

func approvalModeFromIndex(idx int) protocol.ApprovalMode {
	if idx >= 0 && idx < len(approvalModeOrder) {
		return approvalModeOrder[idx]
	}
	return protocol.ApprovalManual
}
