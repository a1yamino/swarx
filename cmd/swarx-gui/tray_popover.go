package main

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

type trayPermItem struct {
	TaskID     string
	TaskTitle  string
	WorkerName string
	Perm       protocol.PermissionRequest
}

type trayClarifyItem struct {
	TaskID    string
	TaskTitle string
	Post      protocol.BoardPost
}

type trayMergeItem struct {
	TaskID    string
	TaskTitle string
	Merge     protocol.MergeConflictInfo
}

type trayTriageSnapshot struct {
	Connected       bool
	ActiveTaskCount int
	Perms           []trayPermItem
	Clarifications  []trayClarifyItem
	Merges          []trayMergeItem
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

func (w *Workbench) openWorkbenchFromTray() {
	w.mu.Lock()
	fn := w.trayOpenWorkbenchFn
	w.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (w *Workbench) collectGlobalTrayTriage() trayTriageSnapshot {
	var out trayTriageSnapshot
	w.mu.Lock()
	out.Connected = w.store.connected
	for _, task := range w.store.tasks {
		if task.Archived || task.Status.Terminal() {
			continue
		}
		out.ActiveTaskCount++
		title := strings.TrimSpace(task.Title)
		if title == "" {
			title = task.ID
		}
		var snapPtr *protocol.TaskSnapshot
		workerNames := make(map[string]string)
		if snap, ok := w.store.snapshots[task.ID]; ok {
			snapCopy := snap
			snapPtr = &snapCopy
			for _, wk := range snap.Workers {
				workerNames[wk.ID] = wk.Name
			}
		}
		inbox := w.store.inboxes[task.ID]

		for _, pr := range collectPendingPerms(snapPtr, inbox) {
			wName := workerNames[pr.WorkerID]
			if wName == "" {
				wName = pr.WorkerID
			}
			out.Perms = append(out.Perms, trayPermItem{
				TaskID:     task.ID,
				TaskTitle:  title,
				WorkerName: wName,
				Perm:       pr,
			})
		}
		for _, post := range inboxClarificationPosts(inbox) {
			out.Clarifications = append(out.Clarifications, trayClarifyItem{
				TaskID:    task.ID,
				TaskTitle: title,
				Post:      post,
			})
		}
		for _, m := range inbox.WaitingMerge {
			out.Merges = append(out.Merges, trayMergeItem{
				TaskID:    task.ID,
				TaskTitle: title,
				Merge:     m,
			})
		}
	}
	w.mu.Unlock()

	if len(out.Perms) > 0 && len(w.review.permsPending) > 0 {
		filtered := out.Perms[:0]
		for _, item := range out.Perms {
			if !w.review.permsPending[item.Perm.ID] {
				filtered = append(filtered, item)
			}
		}
		out.Perms = filtered
	}
	if len(out.Clarifications) > 0 && len(w.review.repliesPending) > 0 {
		filtered := out.Clarifications[:0]
		for _, item := range out.Clarifications {
			if !w.review.repliesPending[item.Post.ID] {
				filtered = append(filtered, item)
			}
		}
		out.Clarifications = filtered
	}

	out.Total = len(out.Perms) + len(out.Clarifications) + len(out.Merges)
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

	if w.trayReplyDrafts == nil {
		w.trayReplyDrafts = make(map[string]string)
	}
	triage := w.collectGlobalTrayTriage()

	headerLED := ledRunning
	switch {
	case len(triage.Perms) > 0:
		headerLED = ledRedline
	case triage.Total > 0:
		headerLED = ledAttention
	case !triage.Connected:
		headerLED = ledRedline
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
				if len(triage.Perms) > 0 {
					badgeFg = p.LEDRedline
					badgeBg = p.DangerTint
				}
				swarxPill(c, fmt.Sprintf("%d 阻塞", triage.Total), badgeFg, badgeBg)
			}
			ui.Spacer(c)
			escBtn := ui.ButtonBase(c.Key("tray-esc")).Label("关闭菜单栏浮层").
				Padding(2, 6).Radius(5).Background(p.SurfaceSubtle).Border(1, p.Hairline)
			if escBtn.Hovered() {
				escBtn.Background(t.SurfaceHover)
			}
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
						ui.Icon(c, iconSwarxConstellation).FontSize(22).TextColor(t.TextMuted)
						ui.Text(c, "当前无待处理阻塞").FontSize(12).FontWeight(600).TextColor(t.Text)
						ui.Text(c, fmt.Sprintf("活跃对话 %d", triage.ActiveTaskCount)).FontSize(11).TextColor(t.TextMuted)
					})
					return
				}

				for _, item := range triage.Perms {
					it := item
					w.renderTrayPermCard(c.Key("tray-perm-"+it.Perm.ID), p, it)
				}
				for _, item := range triage.Clarifications {
					it := item
					w.renderTrayClarifyCard(c.Key("tray-clarify-"+it.Post.ID), p, it)
				}
				for _, item := range triage.Merges {
					it := item
					w.renderTrayMergeCard(c.Key("tray-merge-"+it.TaskID+"-"+it.Merge.BranchName), p, it)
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
			if openBtn.Hovered() {
				openBtn.Background(t.SurfaceHover)
			}
			openBtn.Children(func() {
				ui.Icon(c, iconExternal).FontSize(11).TextColor(t.TextMuted)
				ui.Text(c, "打开工作台").FontSize(11).FontWeight(500).TextColor(t.Text).SingleLine()
			})
			if openBtn.Clicked() {
				w.openWorkbenchFromTray()
			}
		})
	})
}

func (w *Workbench) renderTrayPermCard(c *ui.Context, p swarxPalette, item trayPermItem) {
	t := c.Theme()
	ui.Row(c).FillWidth().BorderWidth(0, 0, 1, 0).BorderColor(p.Hairline).Children(func() {
		ui.Box(c).Width(2.5).FillHeight().Background(t.Danger).Shrink(0)
		ui.Column(c).Grow(1).Padding(10, 12).Gap(6).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
				ui.Text(c, item.TaskTitle).FontSize(11.5).FontWeight(600).TextColor(t.Text).SingleLine().TruncateMiddle().Grow(1)
				if item.WorkerName != "" {
					ui.Text(c, "@"+item.WorkerName).FontSize(10.5).TextColor(t.TextMuted).SingleLine()
				}
			})
			cmdText := strings.TrimSpace(item.Perm.CommandOrPath)
			if cmdText == "" {
				cmdText = strings.TrimSpace(item.Perm.Reason)
			}
			if item.Perm.ToolName != "" && !strings.Contains(cmdText, item.Perm.ToolName) {
				if cmdText != "" {
					cmdText = item.Perm.ToolName + ": " + cmdText
				} else {
					cmdText = item.Perm.ToolName
				}
			}
			ui.Column(c).FillWidth().Padding(5, 8).Radius(6).Background(p.SurfaceSubtle).Border(1, p.Hairline).Children(func() {
				ui.Text(c, firstLineClipped(cmdText, 76)).Font("monospace").FontSize(10.5).TextColor(t.Text).SingleLine().TruncateMiddle()
			})
			ui.Row(c).Gap(6).Justify(ui.End).FillWidth().Children(func() {
				if swarxSecondaryButton(c.Key("deny"), p, "拒绝").Padding(3, 9).Clicked() {
					w.denyPermission(item.TaskID, item.Perm)
				}
				if swarxPrimaryButton(c.Key("allow"), p, "允许一次").Padding(3, 9).Clicked() {
					w.approvePermissionOnce(item.TaskID, item.Perm)
				}
			})
		})
	})
}

func (w *Workbench) renderTrayClarifyCard(c *ui.Context, p swarxPalette, item trayClarifyItem) {
	t := c.Theme()
	ui.Row(c).FillWidth().BorderWidth(0, 0, 1, 0).BorderColor(p.Hairline).Children(func() {
		ui.Box(c).Width(2.5).FillHeight().Background(t.Warning).Shrink(0)
		ui.Column(c).Grow(1).Padding(10, 12).Gap(6).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
				ui.Text(c, item.TaskTitle).FontSize(11.5).FontWeight(600).TextColor(t.Text).SingleLine().TruncateMiddle().Grow(1)
				ui.Text(c, "@"+item.Post.AuthorID).FontSize(10.5).TextColor(t.TextMuted).SingleLine()
			})
			ui.Text(c, strings.TrimSpace(item.Post.Body)).FontSize(11).TextColor(t.TextMuted).Wrap()

			draft := w.trayReplyDrafts[item.Post.ID]
			submitReply := func() {
				trimmed := strings.TrimSpace(w.trayReplyDrafts[item.Post.ID])
				if trimmed == "" {
					return
				}
				delete(w.trayReplyDrafts, item.Post.ID)
				w.sendClarificationReply(item.TaskID, item.Post, trimmed)
			}
			ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
				in := ui.TextInput(c.Key("input"), &draft).
					Label("回复澄清").
					Placeholder("输入回复并发送…").
					FontSize(11).
					Grow(1)
				if in.Changed() {
					w.trayReplyDrafts[item.Post.ID] = draft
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
	})
}

func (w *Workbench) renderTrayMergeCard(c *ui.Context, p swarxPalette, item trayMergeItem) {
	t := c.Theme()
	ui.Row(c).FillWidth().BorderWidth(0, 0, 1, 0).BorderColor(p.Hairline).Children(func() {
		ui.Box(c).Width(2.5).FillHeight().Background(t.Warning).Shrink(0)
		ui.Row(c).Grow(1).Padding(10, 12).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Gap(2).Grow(1).Children(func() {
				ui.Text(c, item.TaskTitle).FontSize(11.5).FontWeight(600).TextColor(t.Text).SingleLine().TruncateMiddle()
				branchText := item.Merge.BranchName
				if branchText == "" {
					branchText = item.Merge.WorkerName
				}
				ui.Text(c, "等待合入 · "+branchText).Font("monospace").FontSize(10.5).TextColor(t.TextMuted).SingleLine().TruncateMiddle()
			})
			if swarxSecondaryButton(c.Key("inspect-merge"), p, "定位审阅").Padding(3, 8).Clicked() {
				w.selectTask(item.TaskID)
				w.sideTab = sideTabDiff
				w.openWorkbenchFromTray()
			}
		})
	})
}
