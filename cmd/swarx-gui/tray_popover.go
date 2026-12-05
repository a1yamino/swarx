package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

type trayItem[T any] struct {
	*protocol.Task
	value T
}

type trayPermission struct {
	protocol.PermissionRequest
	workerName string
}

type trayIntervention struct {
	protocol.Worker
	altProfileID string
	reason       string
}

type trayTriageSnapshot struct {
	Connected       bool
	ActiveTaskCount int
	Perms           []trayItem[trayPermission]
	Clarifications  []trayItem[protocol.BoardPost]
	Merges          []trayItem[protocol.MergeConflictInfo]
	Interventions   []trayItem[trayIntervention]
	Total           int
}

func (w *Workbench) dismissTrayPopover() {
	w.mu.Lock()
	fn := w.trayDismissFn
	w.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (w *Workbench) openWorkbenchFromTray(target trayWorkbenchTarget) {
	w.mu.Lock()
	fn := w.trayOpenWorkbenchFn
	w.mu.Unlock()
	if fn != nil {
		fn(target)
	}
}

func (w *Workbench) collectGlobalTrayTriage() trayTriageSnapshot {
	w.mu.Lock()
	defer w.mu.Unlock()

	out := trayTriageSnapshot{Connected: w.store.connected}
	tasks := w.store.tasks
	if focus := w.trayFocusTaskID; focus != "" {
		index := slices.IndexFunc(tasks, func(task protocol.Task) bool { return task.ID == focus })
		if index > 0 {
			tasks = slices.Concat(tasks[index:index+1], tasks[:index], tasks[index+1:])
		}
	}
	baseProfiles := availableMemberProfiles(w.store.baseProfiles)
	for _, task := range tasks {
		if task.Archived || task.Status.Closed() {
			continue
		}
		out.ActiveTaskCount++
		task.Title = strings.TrimSpace(task.Title)
		if task.Title == "" {
			task.Title = task.ID
		}
		var snap *protocol.TaskSnapshot
		workerNames := make(map[string]string)
		if snapshot, ok := w.store.snapshots[task.ID]; ok {
			snap = &snapshot
			for _, wk := range snapshot.Workers {
				workerNames[wk.ID] = wk.Name
			}
		}
		triage := taskTriage(task, snap, w.store.inboxes[task.ID], nil)
		for _, pr := range triage.perms {
			if w.review.permsPending[pr.ID] {
				continue
			}
			name := workerNames[pr.WorkerID]
			if name == "" {
				name = pr.WorkerID
			}
			out.Perms = append(out.Perms, trayItem[trayPermission]{&task, trayPermission{pr, name}})
		}
		for _, post := range triage.clarifications {
			if !w.review.repliesPending[post.ID] {
				out.Clarifications = append(out.Clarifications, trayItem[protocol.BoardPost]{&task, post})
			}
		}
		for _, merge := range triage.merges {
			if !w.review.mergesPending[mergeReviewKey(task.ID, merge.WorkerID, merge.BranchName)] {
				out.Merges = append(out.Merges, trayItem[protocol.MergeConflictInfo]{&task, merge})
			}
		}
		if len(triage.interventions) == 0 {
			continue
		}
		profiles := availableMemberProfiles(w.store.profiles[task.ID].items)
		if len(profiles) == 0 {
			profiles = baseProfiles
		}
		for _, worker := range triage.interventions {
			if w.review.workerOpsPending[worker.ID] {
				continue
			}
			item := trayIntervention{Worker: worker, reason: LatestWorkerFailureSummary(worker, w.store.boards[task.ID])}
			if item.reason == "" {
				item.reason = strings.TrimSpace(worker.LastError)
			}
			if i := slices.IndexFunc(profiles, func(p protocol.ProfileView) bool { return p.ID != "" && p.ID != worker.ProfileID }); i >= 0 {
				item.altProfileID = profiles[i].ID
			}
			out.Interventions = append(out.Interventions, trayItem[trayIntervention]{&task, item})
		}
	}
	out.Total = len(out.Perms) + len(out.Clarifications) + len(out.Merges) + len(out.Interventions)
	return out
}

// TrayView renders the B1 328px menu bar companion popover sharing Workbench's
// store and triage actions as a single source of truth.
func (w *Workbench) TrayView(c *ui.Context) {
	w.applyUIActions()
	w.syncUIState()
	w.pushOSChrome()

	p := applySwarxTheme(c)
	t := c.Theme()
	c.OnWindowShortcut(0, ui.KeyEscape, func() { w.dismissTrayPopover() })

	triage := w.collectGlobalTrayTriage()

	headerLED := ledRunning
	switch {
	case !triage.Connected || len(triage.Interventions) > 0:
		headerLED = ledRedline
	case triage.Total > 0:
		headerLED = ledAttention
	}

	root := ui.Column(c.Key("tray-root")).Width(328).Gap(0)
	if !c.Vibrancy() || c.Preferences().ReduceTransparency {
		root.Background(p.GlassBg).Border(1, p.BorderStrong)
	}
	root.Children(func() {
		// Top bar (30px).
		ui.Row(c.Key("tray-header")).Height(swarxHeaderHeight).Padding(0, 12).Gap(7).
			AlignItems(ui.Center).FillWidth().BorderWidth(0, 0, 1, 0).BorderColor(p.Hairline).Children(func() {
			swarxLED(c, p, headerLED)
			ui.Text(c, "Swarx").FontSize(12).FontWeight(600).TextColor(t.Text).SingleLine()
			if triage.Total > 0 {
				badgeFg := p.LEDAttention
				badgeBg := p.WarningTint
				if len(triage.Interventions) > 0 {
					badgeFg = p.LEDRedline
					badgeBg = p.DangerTint
				}
				ui.Row(c.Key("tray-block-pill")).AlignItems(ui.Center).Padding(2, 7).Radius(999).Background(badgeBg).Shrink(0).
					Transition(swarxBannerTransition()).Children(func() {
					ui.Text(c, fmt.Sprintf("%d 阻塞", triage.Total)).FontSize(10.5).FontWeight(500).SingleLine().TextColor(badgeFg).
						ContentTransition(swarxNumericTransition())
				})
			}
			ui.Spacer(c)
			escBtn := ui.ButtonBase(c.Key("tray-esc")).Label("关闭菜单栏浮层").
				Padding(2, 6).Radius(5).Border(1, p.Hairline)
			escBg := p.SurfaceSubtle
			if escBtn.Pressed() {
				escBg = t.SurfacePressed
			} else if escBtn.Hovered() {
				escBg = t.SurfaceHover
			}
			escBtn.Background(swarxAnimateColor(c, escBtn, "esc-bg", escBg))
			swarxApplyPressScale(c, escBtn)
			escBtn.Children(func() {
				ui.Text(c, "Esc").Font("monospace").FontSize(10.5).TextColor(t.TextMuted).SingleLine()
			})
			if escBtn.Clicked() {
				w.dismissTrayPopover()
			}
		})

		// Triage feed or calm empty state.
		ui.Scroll(c.Key("tray-scroll")).MaxHeight(368).FillWidth().Padding(0).Children(func() {
			ui.Column(c.Key("tray-list")).Gap(0).FillWidth().Children(func() {
				if triage.Total == 0 {
					ui.Column(c.Key("tray-calm")).Padding(18, 12).Gap(6).FillWidth().AlignItems(ui.Center).Children(func() {
						ui.Icon(c, iconSwarxHive).FontSize(22).TextColor(t.TextMuted)
						ui.Text(c, "当前无待处理阻塞").FontSize(12).FontWeight(600).TextColor(t.Text)
						ui.Text(c, fmt.Sprintf("活跃对话 %d", triage.ActiveTaskCount)).FontSize(11).TextColor(t.TextMuted)
					})
					return
				}

				for _, item := range triage.Interventions {
					it := item
					w.renderTrayWorkerCard(c.Key("tray-wk-"+it.ID+"-"+it.value.ID), p, it)
				}
				for _, item := range triage.Perms {
					it := item
					w.renderTrayPermCard(c.Key("tray-perm-"+it.value.ID), p, it)
				}
				for _, item := range triage.Clarifications {
					it := item
					w.renderTrayClarifyCard(c.Key("tray-clarify-"+it.value.ID), p, it)
				}
				for _, item := range triage.Merges {
					it := item
					w.renderTrayMergeCard(c.Key("tray-merge-"+it.ID+"-"+it.value.BranchName), p, it)
				}
			})
		})

		// Footer (28px).
		ui.Row(c.Key("tray-footer")).Height(28).Padding(0, 12).Gap(6).
			AlignItems(ui.Center).FillWidth().BorderWidth(1, 0, 0, 0).BorderColor(p.Hairline).Children(func() {
			connLED := ledRunning
			connText := "daemon 已连接"
			if !triage.Connected {
				connLED = ledRedline
				connText = "daemon 未连接"
			}
			swarxLED(c, p, connLED)
			ui.Text(c, connText).FontSize(10.5).TextColor(t.TextMuted).SingleLine().Grow(1)
			openBtn := ui.ButtonBase(c.Key("tray-open-workbench")).Label("打开工作台").
				Padding(2, 7).Gap(4).Radius(5)
			openBg := ui.Transparent
			if openBtn.Pressed() {
				openBg = t.SurfacePressed
			} else if openBtn.Hovered() {
				openBg = t.SurfaceHover
			}
			openBtn.Background(swarxAnimateColor(c, openBtn, "open-wb-bg", openBg))
			swarxApplyPressScale(c, openBtn)
			openBtn.Children(func() {
				ui.Icon(c, iconExternal).FontSize(11).TextColor(t.TextMuted)
				ui.Text(c, "打开工作台").FontSize(11).FontWeight(500).TextColor(t.Text).SingleLine()
			})
			if openBtn.Clicked() {
				w.openWorkbenchFromTray(trayWorkbenchTarget{})
			}
		})
	})
}

func renderTrayCard(c *ui.Context, p swarxPalette, stripe ui.Color, title, secondary string, badge, content func()) {
	t := c.Theme()
	ui.Row(c).FillWidth().BorderWidth(0, 0, 1, 0).BorderColor(p.Hairline).Transition(swarxCardTransition()).Children(func() {
		ui.Box(c).Width(2.5).FillHeight().Background(stripe).Shrink(0)
		ui.Column(c).Grow(1).Padding(10, 12).Gap(6).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
				ui.Text(c, title).FontSize(11.5).FontWeight(600).TextColor(t.Text).SingleLine().TruncateMiddle().Grow(1)
				if secondary != "" {
					ui.Text(c, secondary).FontSize(10.5).TextColor(t.TextMuted).SingleLine()
				}
				if badge != nil {
					badge()
				}
			})
			content()
		})
	})
}

func renderTrayActions(c *ui.Context, content func()) {
	ui.Row(c).Gap(6).Wrap().Justify(ui.End).FillWidth().Children(content)
}

func (w *Workbench) renderTrayPermCard(c *ui.Context, p swarxPalette, item trayItem[trayPermission]) {
	t := c.Theme()
	worker := ""
	if item.value.workerName != "" {
		worker = "@" + item.value.workerName
	}
	renderTrayCard(c, p, p.LEDAttention, item.Title, worker, func() {
		if item.value.NonDelegable {
			swarxPill(c.Key("redline"), "不可委托红线", t.Danger, p.DangerTint)
		}
	}, func() {
		if item.value.MatchedRule != "" {
			ui.Text(c.Key("rule"), "规则: "+item.value.MatchedRule).FontSize(10).TextColor(t.TextMuted).SingleLine().TruncateMiddle()
		}
		cmdText := strings.TrimSpace(item.value.CommandOrPath)
		if cmdText == "" {
			cmdText = strings.TrimSpace(item.value.Reason)
		}
		if item.value.ToolName != "" && !strings.Contains(cmdText, item.value.ToolName) {
			if cmdText != "" {
				cmdText = item.value.ToolName + ": " + cmdText
			} else {
				cmdText = item.value.ToolName
			}
		}
		ui.Column(c).FillWidth().Padding(5, 8).Radius(6).Background(p.SurfaceSubtle).Border(1, p.Hairline).Children(func() {
			ui.Text(c, firstLineClipped(cmdText, 76)).Font("monospace").FontSize(10.5).TextColor(t.Text).SingleLine().TruncateMiddle()
		})
		renderTrayActions(c, func() {
			if swarxSecondaryButton(c.Key("deny"), p, "拒绝").Padding(3, 9).Clicked() {
				w.decidePermission(item.ID, item.value.PermissionRequest, denyRequest)
			}
			if !item.value.NonDelegable && item.LeadApprovalMode != protocol.ApprovalAlwaysAllow {
				if swarxSecondaryButton(c.Key("allow-always"), p, "允许并持续同意").Padding(3, 8).Clicked() {
					w.decidePermission(item.ID, item.value.PermissionRequest, allowContinuously)
				}
			}
			if swarxPrimaryButton(c.Key("allow"), p, "允许一次").Padding(3, 9).Clicked() {
				w.decidePermission(item.ID, item.value.PermissionRequest, allowOnce)
			}
		})
	})
}

func (w *Workbench) renderTrayClarifyCard(c *ui.Context, p swarxPalette, item trayItem[protocol.BoardPost]) {
	t := c.Theme()
	renderTrayCard(c, p, t.Warning, item.Title, "@"+item.value.AuthorID, nil, func() {
		ui.Text(c, strings.TrimSpace(item.value.Body)).FontSize(11).TextColor(t.TextMuted).Wrap()

		draft := w.trayReplyDrafts[item.value.ID]
		submitReply := func() {
			trimmed := strings.TrimSpace(w.trayReplyDrafts[item.value.ID])
			if trimmed == "" {
				return
			}
			delete(w.trayReplyDrafts, item.value.ID)
			w.sendClarificationReply(item.ID, item.value, trimmed)
		}
		ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
			in := ui.TextInput(c.Key("input"), &draft).
				Label("回复澄清").
				Placeholder("输入回复并发送…").
				FontSize(11).
				Grow(1)
			if in.Changed() {
				w.trayReplyDrafts[item.value.ID] = draft
			}
			if in.Submitted() {
				submitReply()
			}
			sendBtn := swarxPrimaryButton(c.Key("send"), p, "").Label("发送澄清回复").Padding(5, 8)
			sendBtn.Children(func() {
				ui.Icon(c, iconSend).FontSize(12).TextColor(p.PrimaryBtnFg)
			})
			if sendBtn.Clicked() {
				submitReply()
			}
		})
	})
}

func (w *Workbench) renderTrayMergeCard(c *ui.Context, p swarxPalette, item trayItem[protocol.MergeConflictInfo]) {
	t := c.Theme()
	hasConflict := len(item.value.ConflictedFiles) > 0 ||
		item.value.Reason == "merge_conflict" ||
		item.value.Reason == "dirty_worktree" ||
		item.value.Reason == "sha_drift"
	stripe := p.LEDAttention
	if hasConflict {
		stripe = p.LEDRedline
	}
	branchText := item.value.BranchName
	if branchText == "" {
		branchText = item.value.WorkerName
	}
	renderTrayCard(c, p, stripe, item.Title, "", func() {
		swarxPill(c.Key("reason"), mergeReasonLabel(item.value.Reason), t.Warning, p.WarningTint)
	}, func() {
		ui.Text(c, "等待合入 · "+branchText).Font("monospace").FontSize(10.5).TextColor(t.TextMuted).SingleLine().TruncateMiddle()
		renderTrayActions(c, func() {
			if swarxSecondaryButton(c.Key("diff-merge"), p, "查看 Diff").Padding(3, 8).Clicked() {
				w.openWorkbenchFromTray(trayWorkbenchTarget{
					TaskID: item.ID,
					Merge: &protocol.MergeConflictInfo{
						WorkerID: item.value.WorkerID, WorkerName: item.value.WorkerName,
						BranchName: item.value.BranchName, HeadSHA: item.value.HeadSHA,
					},
				})
			}
			if !hasConflict {
				mergeLabel := "立即合入"
				enableLead := !item.AllowLeadMerge
				if enableLead {
					mergeLabel = "授权并合入"
				}
				if swarxPrimaryButton(c.Key("quick-merge"), p, mergeLabel).Padding(3, 8).Clicked() {
					w.mergeBranch(item.ID, item.value, enableLead)
				}
			} else if swarxSecondaryButton(c.Key("inspect-merge"), p, "定位审阅").Padding(3, 8).Clicked() {
				tab := sideTabDiff
				w.openWorkbenchFromTray(trayWorkbenchTarget{TaskID: item.ID, Tab: &tab})
			}
		})
	})
}

func (w *Workbench) renderTrayWorkerCard(c *ui.Context, p swarxPalette, item trayItem[trayIntervention]) {
	t := c.Theme()
	renderTrayCard(c, p, p.LEDRedline, item.Title, "@"+item.value.Name, func() {
		badge := workerStatusLabel(item.value.Status)
		if limit := taskReworkLimit(*item.Task); item.value.ReworkCount >= limit {
			badge = fmt.Sprintf("返工 %d/%d", item.value.ReworkCount, limit)
		}
		swarxPill(c.Key("status"), badge, t.Danger, p.DangerTint)
	}, func() {
		if item.value.reason != "" {
			ui.Text(c, firstLineClipped(item.value.reason, 76)).FontSize(10.5).TextColor(t.TextMuted).Wrap()
		}
		renderTrayActions(c, func() {
			if swarxSecondaryButton(c.Key("open-wk"), p, "打开工作台").Padding(3, 8).Clicked() {
				tab := sideTabMembers
				w.openWorkbenchFromTray(trayWorkbenchTarget{TaskID: item.ID, Tab: &tab, WorkerID: item.value.Worker.ID})
			}
			if item.value.altProfileID != "" {
				if swarxSecondaryButton(c.Key("switch-wk"), p, "切至 "+item.value.altProfileID).Padding(3, 8).Clicked() {
					w.triggerSwitchProfile(item.ID, item.value.Worker, item.value.altProfileID)
				}
			}
			if swarxPrimaryButton(c.Key("retry-wk"), p, "重试").Padding(3, 8).Clicked() {
				w.triggerWorkerRetry(item.ID, item.value.Worker, "")
			}
		})
	})
}
