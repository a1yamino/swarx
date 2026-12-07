package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"github.com/a1yamino/swarx/internal/protocol"
)

type triageBundle struct {
	perms           []protocol.PermissionRequest
	clarifications  []protocol.BoardPost
	merges          []protocol.MergeConflictInfo
	interventions   []protocol.Worker
	escalationAlert string
	total           int
}

func taskTriage(task protocol.Task, snap *protocol.TaskSnapshot, inbox protocol.InboxResponse, focused *protocol.Worker) triageBundle {
	var b triageBundle
	for _, pr := range collectPendingPerms(snap, inbox) {
		if focused == nil || pr.WorkerID == focused.ID {
			b.perms = append(b.perms, pr)
		}
	}
	for _, post := range inboxClarificationPosts(inbox) {
		if focused != nil {
			postWorkerID, _ := post.Metadata["worker_id"].(string)
			if post.AuthorID != focused.Name && post.AuthorID != focused.ID && postWorkerID != focused.ID {
				continue
			}
		}
		b.clarifications = append(b.clarifications, post)
	}
	for _, m := range inbox.WaitingMerge {
		if focused == nil || m.WorkerID == focused.ID || m.WorkerName == focused.Name ||
			(focused.BranchName != "" && m.BranchName == focused.BranchName) {
			b.merges = append(b.merges, m)
		}
	}
	if snap != nil {
		limit := taskReworkLimit(task)
		for _, wk := range snap.Workers {
			if (focused == nil || wk.ID == focused.ID) && workerNeedsIntervention(wk, limit) {
				b.interventions = append(b.interventions, wk)
			}
		}
	}
	b.total = len(b.perms) + len(b.clarifications) + len(b.merges) + len(b.interventions)
	return b
}

func (w *Workbench) collectTriageData(focused *protocol.Worker) triageBundle {
	if w.uiSnap == nil {
		return triageBundle{}
	}
	task := w.uiSnap.Task
	b := taskTriage(task, w.uiSnap, w.uiInbox, focused)
	if !task.Status.Closed() && len(b.interventions) == 0 && focused == nil {
		w.mu.Lock()
		escSeq, escFlagged := w.store.escalations[task.ID]
		w.mu.Unlock()
		if body, active := activeBoardEscalation(w.uiBoard, escFlagged, escSeq); active {
			b.escalationAlert = strings.TrimSpace(body)
			if b.escalationAlert == "" {
				b.escalationAlert = "返工达到熔断上限，等待处理"
			}
			b.total++
		}
	}
	return b
}

func (w *Workbench) workerNameByID(workerID string) string {
	if w.uiSnap == nil || workerID == "" {
		return workerID
	}
	for _, wk := range w.uiSnap.Workers {
		if wk.ID == workerID {
			return wk.Name
		}
	}
	return workerID
}

func (w *Workbench) workerDriverByIDOrName(workerID, name string) string {
	if w.uiSnap == nil {
		return name
	}
	for _, wk := range w.uiSnap.Workers {
		if (workerID != "" && wk.ID == workerID) || (name != "" && wk.Name == name) {
			if wk.Driver != "" {
				return wk.Driver
			}
			return wk.ProfileID
		}
	}
	if name == protocol.MemberLead || name == "" {
		return w.uiSnap.Task.LeadAgent
	}
	return name
}

func (w *Workbench) renderSidePanel(c *ui.Context) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	if w.uiTaskID == "" || w.sideTab == sideTabFiles {
		w.renderProjectPanel(c, p)
		return
	}
	triage := w.collectTriageData(nil)
	if w.sideTab != w.prevSideTab {
		if w.sideTab > w.prevSideTab {
			w.sideTabDir = 1
		} else {
			w.sideTabDir = -1
		}
		w.prevSideTab = w.sideTab
	}

	ui.Column(c.Key("side-panel-root")).Fill().Background(p.InspectorBg).Children(func() {
		swarxHeaderBar(c.Key("side-tabs"), p, func() {
			if w.sideTab == sideTabDiff {
				ui.Text(c, "改动").FontSize(12).FontWeight(600)
			} else {
				tabs := []struct {
					label   string
					tooltip string
					icon    *ui.SVG
				}{
					{"Board", "消息板 (Board)", iconTabBoard},
					{"Members", "成员名册 (Members)", iconTabMembers},
				}
				seg := ui.SegmentedBase(c.Key("side-tab-picker"), &w.sideTab, len(tabs))
				swarxSegmentTrack(seg.Track, p, 7).Label("侧栏视图").Children(func() {
					for i, tab := range tabs {
						s := seg.Segment(i)
						active := w.sideTab == i
						s.Size(26, 20).Label(tab.label).Tooltip(tab.tooltip)
						fg := swarxSegmentColors(c, s, p, active, "seg", 5)
						s.Children(func() {
							if active {
								swarxSegmentIndicator(c.Key(fmt.Sprintf("side-tab-pill-%d", i)), p, 5, sideTabIndicatorMatch{})
							}
							ui.Icon(c, tab.icon).FontSize(12.5).TextColor(fg)
						})
					}
				})
			}

			if triage.total > 0 && w.sideTab != sideTabBoard {
				label := fmt.Sprintf("待办 %d", triage.total)
				ui.Box(c.Key("side-tasks-wrap")).Shrink(0).Transition(swarxBannerTransition()).Children(func() {
					btn := swarxTintedButton(c.Key("side-tasks"), "", t.Warning, p.WarningTint, 999, 2, 7).Label(label).Border(0, ui.Transparent)
					btn.Children(func() {
						ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
							swarxLED(c, p, ledAttention)
							ui.Text(c, label).FontSize(10.5).FontWeight(600).SingleLine().TextColor(t.Warning).ContentTransition(swarxNumericTransition())
						})
					})
					if btn.Clicked() {
						w.openBoardTriage()
					}
				})
			}

			ui.Spacer(c)

			switch w.sideTab {
			case sideTabMembers:
				if w.uiSnap != nil && !w.uiSnap.Task.Status.Terminal() {
					if swarxIconButton(c.Key("add-member"), p, iconPlus, 22, "派出成员", false).Clicked() {
						w.openMemberComposer()
					}
				}
			case sideTabDiff:
				if stats := ComputeDiffStats(w.uiDiffs); !stats.Empty() {
					swarxDiffStatsRow(c.Key("side-diff-stats"), p, stats.Added, stats.Deleted, 10.5).Gap(4)
				}
			}

			if w.uiSnap != nil && w.uiSnap.Task.Status == protocol.TaskCompleted {
				busy := w.review.taskLifecyclePending[w.uiSnap.Task.ID]
				if swarxSecondaryButton(c.Key("reopen-task"), p, "重开协作", busy).Clicked() {
					w.reopenTaskAction(w.uiSnap.Task.ID)
				}
			}
			if w.uiSnap != nil && !w.uiSnap.Task.Status.Terminal() {
				w.renderPolicyControl(c, w.uiSnap)
			}
		})

		ui.Column(c).Grow(1).FillWidth().Clip().
			ChildExit(ui.Motion{Opacity: 0, X: -w.sideTabDir * 10}).Children(func() {
			if w.uiSnap == nil {
				ui.Text(c, "正在读取协作…").FontSize(11.5).Padding(12).TextColor(t.TextMuted)
				return
			}
			paneKey := fmt.Sprintf("side-pane-%d", w.sideTab)
			ui.Column(c.Key(paneKey)).Fill().
				Transition(swarxTabPaneTransition(w.sideTabDir)).Children(func() {
				switch w.sideTab {
				case sideTabMembers:
					w.renderMembersTab(c)
				case sideTabDiff:
					w.renderDiffTab(c)
				default:
					w.renderBoardTab(c, triage)
				}
			})
		})
	})
}

func (w *Workbench) openBoardTriage() {
	w.sideTab = sideTabBoard
	w.boardScroll.Y = 0
	w.boardScrollTaskID = w.uiTaskID
	w.boardScrollCount = len(w.uiBoard)
	w.highlightedBoardSeq = 0
	w.jumpBoardSeq = 0
	w.requestRedraw()
}

func (w *Workbench) renderBoardTab(c *ui.Context, triage triageBundle) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	if w.uiSnap == nil {
		ui.Text(c, "正在读取对话…").FontSize(11.5).Padding(12).TextColor(t.TextMuted)
		return
	}
	taskID := w.uiSnap.Task.ID
	ui.Column(c).Fill().Children(func() {
		ui.Box(c).Grow(1).FillWidth().Clip().Children(func() {
			ui.Scroll(c.Key("board-scroll-"+taskID)).TrackScroll(&w.boardScroll).Fill().Padding(10, 12).Children(func() {
				ui.Column(c.Key("board-content")).Gap(12).FillWidth().Children(func() {
					w.renderTriageSection(c, taskID, triage)
					w.renderBoardPostsInternal(c, triage.clarifications, triage.total == 0)
				})
			})
			ui.Box(c).Absolute().Top(0).Left(0).Right(0).Height(12).PassThrough().
				Material(glass.ScrollEdge{Background: p.InspectorBg})
			ui.Box(c).Absolute().Bottom(0).Left(0).Right(0).Height(12).PassThrough().
				Material(glass.ScrollEdge{Bottom: true, Background: p.InspectorBg})
		})
		if !w.uiSnap.Task.Status.Terminal() {
			w.renderBoardComposer(c.Key("board-compose"), taskID)
		}
	})
}

func (w *Workbench) renderTriageSection(c *ui.Context, taskID string, triage triageBundle) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	if triage.total == 0 {
		return
	}

	curMode := w.uiSnap.Task.LeadApprovalMode
	limit := taskReworkLimit(w.uiSnap.Task)

	profileIDs := make([]string, 0, len(w.uiProfiles))
	for _, prof := range availableMemberProfiles(w.uiProfiles) {
		profileIDs = append(profileIDs, prof.ID)
	}

	ui.Column(c.Key("triage-section")).Gap(8).Padding(0, 0, 2, 0).FillWidth().Children(func() {
		ui.Row(c.Key("triage-hdr")).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
			swarxLED(c, p, ledAttention)
			swarxSectionLabel(c, fmt.Sprintf("待处理（%d）", triage.total))
		})

		// 1a. Pending permissions.
		if len(triage.perms) > 0 {
			swarxSectionLabel(c, fmt.Sprintf("待确认权限请求（%d）", len(triage.perms)))
			for idx, perm := range triage.perms {
				pr := perm
				pc := c.Key("triage-perm-" + pr.ID)
				permBusy := w.review.permsPending[pr.ID]
				card := swarxStripeCard(pc, p, pickColor(pr.NonDelegable, p.LEDRedline, p.LEDAttention))
				card.Children(func() {
					ui.Row(pc.Key("hdr")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
						drv := w.workerDriverByIDOrName(pr.WorkerID, "")
						ui.Icon(pc, agentIconFor(drv)).FontSize(12.5).TextColor(t.Text).Shrink(0)
						if wname := w.workerNameByID(pr.WorkerID); wname != "" {
							ui.Text(pc.Key("worker"), "@"+wname).FontSize(11.5).FontWeight(600).TextColor(t.Text).SingleLine()
						} else {
							ui.Text(pc, pr.ToolName).FontSize(11.5).FontWeight(600).TextColor(t.Text).SingleLine()
						}
						ui.Spacer(pc)
						ui.Text(pc.Key("tool"), pr.ToolName).Font("monospace").FontSize(10.5).TextColor(t.TextMuted).SingleLine()
						if pr.MatchedRule != "" {
							ui.Text(pc.Key("rule"), pr.MatchedRule).FontSize(10.5).TextColor(t.TextMuted)
						}
						if pr.NonDelegable {
							swarxPill(pc.Key("redline"), "不可委托红线", t.Danger, p.DangerTint)
						}
					})
					if pr.Reason != "" {
						ui.Text(pc.Key("reason"), pr.Reason).FontSize(11.5).TextColor(t.TextMuted).Wrap()
					}
					if strings.TrimSpace(pr.CommandOrPath) != "" {
						ui.Column(pc.Key("cmd-box")).Padding(7, 9).Radius(6).Background(p.SurfaceSubtle).Border(1, p.Hairline).FillWidth().Children(func() {
							ui.Text(pc.Key("cmd"), pr.CommandOrPath).Font("monospace").FontSize(11).TextColor(t.Text).Wrap().Selectable()
						})
					}
					if len(pr.RawParams) > 0 {
						openPtr := w.permRawOpen[pr.ID]
						if openPtr == nil {
							v := false
							openPtr = &v
							w.permRawOpen[pr.ID] = openPtr
						}
						ui.Collapsible(pc.Key("raw-params"), "查看原始参数", openPtr, func() {
							rawText := string(pr.RawParams)
							var indented bytes.Buffer
							if json.Indent(&indented, pr.RawParams, "", "  ") == nil {
								rawText = indented.String()
							}
							ui.Column(pc.Key("raw-box")).Padding(7, 9).Radius(6).Background(p.SurfaceSubtle).FillWidth().Children(func() {
								ui.Text(pc.Key("raw-json"), rawText).Font("monospace").FontSize(10.5).TextColor(t.TextMuted).Wrap().Selectable()
							})
						})
					}
					ui.Row(pc.Key("actions")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
						allowBtn := swarxPrimaryButton(pc.Key("allow"), p, "", permBusy).
							Label("允许一次 " + pr.ID)
						allowBtn.Children(func() {
							ui.Row(pc).Gap(4).AlignItems(ui.Center).Children(func() {
								ui.Icon(pc, iconCheck).FontSize(12).TextColor(p.PrimaryBtnFg)
								ui.Text(pc, "允许一次").FontSize(11).FontWeight(600).SingleLine().TextColor(p.PrimaryBtnFg)
								if idx == 0 {
									ui.Text(pc, "⌘↩").Font("monospace").FontSize(10).TextColor(p.PrimaryBtnFg.Alpha(0.68)).SingleLine()
								}
							})
						})
						if allowBtn.Clicked() {
							w.decidePermission(taskID, pr, allowOnce)
						}
						if !pr.NonDelegable && curMode != protocol.ApprovalAlwaysAllow {
							alwaysBtn := swarxSecondaryButton(pc.Key("allow-always"), p, "允许并持续同意", permBusy).
								Label("允许并持续同意 " + pr.ID)
							if alwaysBtn.Clicked() {
								w.decidePermission(taskID, pr, allowContinuously)
							}
						}
						if swarxIconLabel(pc, swarxSecondaryButton(pc.Key("deny"), p, "", permBusy), iconClose, 11.5, "拒绝", t.Text, 500).Label("拒绝 " + pr.ID).Clicked() {
							w.decidePermission(taskID, pr, denyRequest)
						}
					})
				})
			}
		}

		// 1b. Pending clarifications.
		if len(triage.clarifications) > 0 {
			swarxSectionLabel(c, fmt.Sprintf("设计/业务澄清问题（%d）", len(triage.clarifications)))
			for _, post := range triage.clarifications {
				postItem := post
				pc := c.Key("triage-clarify-" + postItem.ID)
				draft := w.replyDrafts[postItem.ID]
				swarxStripeCard(pc, p, p.LEDAttention).Children(func() {
					ui.Row(pc.Key("hdr")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
						ui.Icon(pc, agentIconFor(w.workerDriverByIDOrName("", postItem.AuthorID))).FontSize(12).TextColor(t.Text).Shrink(0)
						ui.Text(pc.Key("author"), fmt.Sprintf("#%d @%s", postItem.Seq, postItem.AuthorID)).FontSize(11.5).FontWeight(600).TextColor(t.Text)
						swarxPill(pc.Key("badge"), "待澄清", t.Warning, p.WarningTint)
					})
					ui.Text(pc.Key("body"), postItem.Body).FontSize(11.5).TextColor(t.Text).Wrap().FillWidth()
					sending := w.review.repliesPending[postItem.ID]
					ui.Row(pc.Key("reply-row")).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
						in := ui.TextInput(pc.Key("input"), &draft).
							Placeholder("输入答复内容，回车发送").
							Label("回复 " + postItem.AuthorID).
							Radius(7).
							Disabled(sending).
							Grow(1)
						w.replyDrafts[postItem.ID] = draft
						sendBtn := swarxPrimaryButton(pc.Key("send"), p, "发送答复", sending || strings.TrimSpace(draft) == "").
							Label("发送答复 " + postItem.ID)
						if sendBtn.Clicked() || in.Submitted() {
							w.sendClarificationReply(taskID, postItem, draft)
						}
					})
				})
			}
		}

		// 1c. Waiting worktree merges.
		if len(triage.merges) > 0 {
			swarxSectionLabel(c, fmt.Sprintf("Worktree 分支待合入（%d）", len(triage.merges)))
			for _, item := range triage.merges {
				m := item
				mc := c.Key("triage-merge-" + m.WorkerID + "-" + m.BranchName)
				hasConflict := len(m.ConflictedFiles) > 0 || m.Reason == "merge_conflict"
				card := swarxStripeCard(mc, p, pickColor(hasConflict, p.LEDRedline, p.LEDAttention))
				card.Children(func() {
					ui.Row(mc.Key("hdr")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
						ui.Icon(mc.Key("icon"), iconGitBranch).FontSize(12.5).TextColor(t.TextMuted)
						ui.Text(mc.Key("branch"), m.BranchName).Font("monospace").FontSize(11).FontWeight(600).TextColor(t.Text)
						if hasConflict {
							swarxPill(mc.Key("reason"), mergeReasonLabel(m.Reason), t.Danger, p.DangerTint)
						} else {
							swarxPill(mc.Key("reason"), mergeReasonLabel(m.Reason), t.Warning, p.WarningTint)
						}
						if m.HeadSHA != "" {
							swarxPill(mc.Key("sha"), "SHA "+shortSHA(m.HeadSHA), t.TextMuted, p.SurfaceSubtle)
						}
					})
					if m.Message != "" {
						ui.Text(mc.Key("msg"), m.Message).FontSize(11).TextColor(t.TextMuted).Wrap()
					}
					if len(m.ConflictedFiles) > 0 {
						ui.Text(mc.Key("conflicts"), "冲突文件: "+strings.Join(m.ConflictedFiles, ", ")).FontSize(11).TextColor(t.Danger).Wrap()
					}
					ui.Row(mc.Key("actions")).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
						w.renderMergeButtons(mc, p, taskID, m, w.uiSnap.Task.AllowLeadMerge, false)
						if swarxGhostButton(mc.Key("viewdiff"), p, "查看分支 Diff", false).Label("查看分支 Diff " + m.BranchName).Clicked() {
							w.showMergeDiff(taskID, m)
						}
					})
				})
			}
		}

		// 1d. Circuit-broken / quota-exhausted / failed workers with inline reason.
		if len(triage.interventions) > 0 || triage.escalationAlert != "" {
			swarxSectionLabel(c, "需干预成员")
			for _, wk := range triage.interventions {
				witem := wk
				ic := c.Key("triage-wk-" + witem.ID)
				swarxStripeCard(ic, p, p.LEDRedline).Children(func() {
					ui.Row(ic.Key("hdr")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
						ui.Icon(ic, agentIconFor(witem.Driver)).FontSize(12).TextColor(t.Text).Shrink(0)
						ui.Text(ic.Key("name"), "@"+witem.Name).FontSize(11.5).FontWeight(600).TextColor(t.Text)
						if witem.ReworkCount >= limit {
							swarxPill(ic.Key("rework"), fmt.Sprintf("返工 %d/%d", witem.ReworkCount, limit), t.Danger, p.DangerTint)
						}
						if witem.Status == protocol.WorkerQuotaExhausted {
							swarxPill(ic.Key("quota"), "配额耗尽", t.Danger, p.DangerTint)
						} else if witem.Status == protocol.WorkerFailed {
							swarxPill(ic.Key("failed"), "执行失败", t.Danger, p.DangerTint)
						}
						if witem.ProfileID != "" {
							swarxPill(ic.Key("profile"), witem.ProfileID, t.TextMuted, p.SurfaceSubtle)
						}
					})
					if reason := LatestWorkerFailureSummary(witem, w.uiBoard); reason != "" {
						swarxInlineBanner(ic.Key("reason-box"), "原因摘要: "+reason, t.Danger, p.DangerTint).Padding(6, 9).Radius(6)
					}
					guide := w.retryDrafts[witem.ID]
					in := ui.TextInput(ic.Key("guide"), &guide).
						Placeholder("附言指导重试（可选，例如：保留导出签名后重试）").
						Label("干预指导 " + witem.Name).
						Radius(7).
						FillWidth()
					w.retryDrafts[witem.ID] = guide
					ui.Row(ic.Key("actions")).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
						if swarxPrimaryButton(ic.Key("retry"), p, "附言重试").Label("干预重试 "+witem.Name).Clicked() || in.Submitted() {
							prompt := strings.TrimSpace(guide)
							w.retryDrafts[witem.ID] = ""
							w.triggerWorkerRetry(taskID, witem, prompt)
						}
						if len(profileIDs) > 0 {
							chosen := w.selectSwitchTarget(witem, profileIDs)
							ui.Select(ic.Key("sel"), &chosen, profileIDs).Label("干预目标预设 " + witem.Name)
							w.switchChoice[witem.ID] = chosen
							targetProfile := chosen
							if swarxSecondaryButton(ic.Key("switch"), p, "换预设续跑").Label("干预换预设 " + witem.Name).Clicked() {
								w.triggerSwitchProfile(taskID, witem, targetProfile)
							}
						}
						if witem.BranchName != "" || !WorkerDiffStats(witem, w.uiDiffs).Empty() {
							if swarxGhostButton(ic.Key("diff"), p, "查看分支 Diff", false).Label("查看干预 Diff " + witem.Name).Clicked() {
								w.showWorkerDiff(taskID, witem)
							}
						}
					})
				})
			}
			if triage.escalationAlert != "" {
				swarxStripeCard(c.Key("triage-esc-alert"), p, p.LEDRedline).Children(func() {
					ui.Row(c.Key("esc-hdr")).Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Icon(c.Key("esc-icon"), iconAlert).FontSize(12.5).TextColor(t.Danger)
						ui.Text(c, "返工熔断升级").FontSize(11.5).FontWeight(600).TextColor(t.Danger)
					})
					ui.Text(c, triage.escalationAlert).FontSize(11).TextColor(t.Text).Wrap()
				})
			}
		}
	})
}

type permissionAction uint8

const (
	allowOnce permissionAction = iota
	allowContinuously
	denyRequest
)

func (w *Workbench) decidePermission(taskID string, pr protocol.PermissionRequest, action permissionAction) {
	req := protocol.ApprovePermissionRequest{DecidedBy: protocol.DecidedByUser}
	var success, failure string
	switch action {
	case allowOnce:
		req.Decision, req.Reason = protocol.DecisionAllow, "approved once in desktop workbench"
		success, failure = "已允许一次: %s", "放行权限失败: %v"
	case allowContinuously:
		if pr.NonDelegable {
			return
		}
		req.Decision, req.Reason = protocol.DecisionAllow, "approved and switched to always_allow in desktop workbench"
		success, failure = "已允许 %s 并开启本次协作持续同意", "放行权限失败: %v"
	case denyRequest:
		req.Decision, req.Reason = protocol.DecisionDeny, "rejected in desktop workbench"
		success, failure = "已拒绝: %s", "拒绝权限失败: %v"
	default:
		return
	}
	if w.review.permsPending[pr.ID] {
		return
	}
	w.removePendingPermissionLocal(taskID, pr.ID)
	w.runPending(w.review.permsPending, pr.ID, func(ctx context.Context) {
		message := fmt.Sprintf(success, pr.ToolName)
		if _, err := w.client.ApprovePermission(ctx, taskID, pr.ID, req); err != nil {
			message = fmt.Sprintf(failure, err)
		} else if action == allowContinuously {
			if _, err := w.client.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
				Mode: protocol.ApprovalAlwaysAllow, UpdatedBy: protocol.MemberUser,
			}); err != nil {
				message = fmt.Sprintf("已允许 %s，但开启持续同意失败: %v", pr.ToolName, err)
			}
		}
		w.setNotice(message)
		_ = w.RefreshTask(ctx, taskID)
	})
}

func (w *Workbench) changeApprovalMode(taskID string, targetMode protocol.ApprovalMode) {
	// Apply optimistically so rapid toggles reflect the latest intent immediately;
	// daemon response + RefreshTask reconcile authoritative state.
	w.mu.Lock()
	if snap, ok := w.store.snapshots[taskID]; ok {
		snap.Task.LeadApprovalMode = targetMode
		w.store.snapshots[taskID] = snap
		w.store.bump()
	}
	w.mu.Unlock()
	w.requestRedraw()
	w.runAction(func(ctx context.Context) {
		resp, err := w.client.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
			Mode:      targetMode,
			UpdatedBy: protocol.MemberUser,
		})
		if err != nil {
			w.setNotice(fmt.Sprintf("切换审批模式失败: %v", err))
			_ = w.RefreshTask(ctx, taskID)
			return
		}
		w.mu.Lock()
		if snap, ok := w.store.snapshots[taskID]; ok {
			snap.Task = resp.Task
			w.store.snapshots[taskID] = snap
		}
		msg := fmt.Sprintf("审批模式已切换为 %s（自动处理 %d 项）", approvalModeLabel(resp.Task.LeadApprovalMode), len(resp.AutoResolved))
		w.store.lastNotice = msg
		w.store.pendingToasts = append(w.store.pendingToasts, ui.Toast{ID: msg, Title: msg})
		w.store.bump()
		w.mu.Unlock()
		w.requestRedraw()
		_ = w.RefreshTask(ctx, taskID)
	})
}

func (w *Workbench) selectSwitchTarget(wk protocol.Worker, profileIDs []string) string {
	chosen := w.switchChoice[wk.ID]
	if chosen == "" || !slices.Contains(profileIDs, chosen) {
		chosen = profileIDs[0]
		for _, pid := range profileIDs {
			if pid != wk.ProfileID {
				chosen = pid
				break
			}
		}
		w.switchChoice[wk.ID] = chosen
	}
	return chosen
}

func (w *Workbench) triggerWorkerRetry(taskID string, wk protocol.Worker, prompt string) {
	w.runWorkerIntervention(taskID, wk.ID, func(ctx context.Context) (string, error) {
		if _, err := w.client.RetryWorker(ctx, taskID, wk.ID, protocol.RetryWorkerRequest{Prompt: prompt}); err != nil {
			return "", fmt.Errorf("重试 @%s 失败: %w", wk.Name, err)
		}
		if prompt != "" {
			return fmt.Sprintf("已附言触发 @%s 重试", wk.Name), nil
		}
		return fmt.Sprintf("已触发 @%s 重试", wk.Name), nil
	})
}

func (w *Workbench) triggerSwitchProfile(taskID string, wk protocol.Worker, targetProfile string) {
	w.runWorkerIntervention(taskID, wk.ID, func(ctx context.Context) (string, error) {
		resp, err := w.client.SwitchProfile(ctx, taskID, wk.ID, protocol.SwitchProfileRequest{
			ProfileID: targetProfile,
			Reason:    "switched from workbench",
		})
		if err != nil {
			return "", fmt.Errorf("切换 @%s 预设失败: %w", wk.Name, err)
		}
		return fmt.Sprintf("@%s 已切换至 %s (%s)", wk.Name, targetProfile, resp.Handoff), nil
	})
}

func (w *Workbench) runWorkerIntervention(taskID, workerID string, apply func(context.Context) (string, error)) {
	w.runPending(w.review.workerOpsPending, workerID, func(ctx context.Context) {
		message, err := apply(ctx)
		if err != nil {
			w.setNotice(err.Error())
			return
		}
		w.mu.Lock()
		delete(w.store.escalations, taskID)
		w.mu.Unlock()
		w.setNotice(message)
		_ = w.RefreshTask(ctx, taskID)
	})
}

func (w *Workbench) renderMembersTab(c *ui.Context) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	if w.uiSnap == nil {
		ui.Text(c, "正在读取对话…").FontSize(11.5).Padding(12).TextColor(t.TextMuted)
		return
	}

	task := w.uiSnap.Task
	visibleWorkers := make([]protocol.Worker, 0, len(w.uiSnap.Workers))
	for _, wk := range w.uiSnap.Workers {
		if !w.showHistoryRounds && task.Round > 1 && wk.Round > 0 && wk.Round < task.Round {
			continue
		}
		visibleWorkers = append(visibleWorkers, wk)
	}
	ui.Box(c).Grow(1).FillWidth().Clip().Children(func() {
		ui.Scroll(c.Key("members-scroll-"+task.ID)).Fill().Padding(8, 10).Children(func() {
			ui.Column(c.Key("members-list")).Gap(4).FillWidth().Children(func() {
				if task.Round > 1 {
					ui.Row(c.Key("round-filter")).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
						label := fmt.Sprintf("第 %d 轮成员", task.Round)
						if w.showHistoryRounds {
							label = fmt.Sprintf("全部轮次成员（共 %d 轮）", task.Round)
						}
						ui.Text(c.Key("round-label"), label).FontSize(10.5).TextColor(t.TextMuted).Grow(1).SingleLine()
						toggleLabel := "显示历史轮次"
						if w.showHistoryRounds {
							toggleLabel = "仅看本轮"
						}
						if swarxGhostButton(c.Key("toggle-history-rounds"), p, toggleLabel, w.showHistoryRounds).Padding(2, 7).Clicked() {
							w.showHistoryRounds = !w.showHistoryRounds
							w.requestRedraw()
						}
					})
				}
				if len(visibleWorkers) == 0 {
					var emptyActions func()
					if !task.Status.Terminal() {
						emptyActions = func() {
							if swarxPrimaryButton(c.Key("empty-add-member"), p, "派出成员").Clicked() {
								w.openMemberComposer()
							}
						}
					}
					swarxEmptyState(c, p, iconTabMembers, "尚未派出成员", "点击右上角 + 派出协作角色。", emptyActions)
				}
				for _, wk := range visibleWorkers {
					w.renderMemberRow(c.Key("member-"+wk.ID), task, wk)
				}
			})
		})
		ui.Box(c).Absolute().Top(0).Left(0).Right(0).Height(10).PassThrough().
			Material(glass.ScrollEdge{Background: p.InspectorBg})
		ui.Box(c).Absolute().Bottom(0).Left(0).Right(0).Height(10).PassThrough().
			Material(glass.ScrollEdge{Bottom: true, Background: p.InspectorBg})
	})
}

func (w *Workbench) workerRuntimeState(wk protocol.Worker) *protocol.WorkerRuntimeState {
	if w.uiSnap == nil {
		return nil
	}
	for i := range w.uiSnap.WorkerStates {
		st := &w.uiSnap.WorkerStates[i]
		if st.WorkerID != "" && wk.ID != "" {
			if st.WorkerID == wk.ID {
				return st
			}
			continue
		}
		if wk.Name != "" && st.WorkerName == wk.Name {
			return st
		}
	}
	return nil
}

func memberStatusPillColors(t *ui.Theme, p swarxPalette, status protocol.WorkerStatus) (ui.Color, ui.Color) {
	switch workerPresentation[status].led {
	case ledAttention:
		return t.Warning, p.WarningTint
	case ledRedline:
		return t.Danger, p.DangerTint
	case ledRunning:
		return t.Success, p.SuccessTint
	default:
		return t.TextMuted, p.SurfaceSubtle
	}
}

func (w *Workbench) renderMemberRow(c *ui.Context, task protocol.Task, wk protocol.Worker) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	selected := w.focusedWorkerID == wk.ID
	rtState := w.workerRuntimeState(wk)
	stats := WorkerDiffStats(wk, w.uiDiffs)

	row := ui.ButtonBase(c).
		Label("成员 @"+wk.Name+" "+task.ID).
		Padding(7, 9, 7, 11).
		Radius(7).
		FillWidth()
	bg := ui.Transparent
	switch {
	case selected:
		bg = p.SelectionBg
	case row.Pressed():
		bg = t.SurfacePressed
	case row.Hovered():
		bg = t.SurfaceHover
	}
	row.Background(swarxAnimateColor(c, row, "member-bg", bg))
	swarxApplyRowPress(c, row)
	row.Children(func() {
		if selected {
			ui.Box(c.Key("member-accent-" + wk.ID)).
				Absolute().Left(2).Top(6).Bottom(6).Width(2.5).
				Radius(999).
				Background(t.Accent).
				PassThrough().
				Transition(ui.ElementTransition{
					Animation: &swarxSpringSnap,
					Match:     memberSelectionMatch{},
				})
		}
		ui.Row(c).Gap(7).AlignItems(ui.Center).FillWidth().Children(func() {
			ui.Icon(c, agentIconFor(wk.Driver)).FontSize(13).TextColor(t.Text).Shrink(0)
			swarxLED(c, p, workerPresentation[wk.Status].led)
			ui.Column(c.Key("identity")).Gap(1).Grow(1).Children(func() {
				ui.Row(c.Key("name-row")).Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Text(c, "@"+wk.Name).FontSize(11.5).FontWeight(600).TextColor(t.Text).SingleLine()
					scopeTag := workerWorkspaceLabel(wk)
					if wk.BranchName != "" {
						scopeTag = wk.BranchName
					}
					if scopeTag != "" {
						ui.Text(c, scopeTag).Font("monospace").FontSize(10.5).TextColor(t.TextMuted).SingleLine().TruncateMiddle()
					}
				})
				sub := workerRoleLabel(wk.Role)
				if selection := wk.SelectionLabel(); selection != "" {
					sub += " · " + selection
				}
				ui.Text(c, sub).FontSize(10.5).TextColor(t.TextMuted).SingleLine()
			})
			if rtState != nil && rtState.WaitingOn != "" {
				swarxPill(c.Key("waiting"), "等待 @"+rtState.WaitingOn, t.Warning, p.WarningTint)
			}
			if !stats.Empty() {
				swarxDiffStatsRow(c.Key("stats"), p, stats.Added, stats.Deleted, 10.5)
			}
			fg, bgPill := memberStatusPillColors(t, p, wk.Status)
			swarxPill(c.Key("status"), workerStatusLabel(wk.Status), fg, bgPill)
		})
	})
	if row.Clicked() {
		w.focusedWorkerID = wk.ID
		if wk.Round <= 0 || task.Round <= 0 || wk.Round == task.Round {
			w.boardRecipient = wk.Name
		}
		w.requestRedraw()
	}
	if selected {
		w.renderMemberActions(c, task, wk)
	}
}

func (w *Workbench) renderMemberActions(c *ui.Context, task protocol.Task, wk protocol.Worker) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	active := !task.Status.Closed()
	hasDiff := wk.BranchName != "" || !WorkerDiffStats(wk, w.uiDiffs).Empty()
	hasTriage := w.collectTriageData(&wk).total > 0
	if !active && !hasDiff && !hasTriage {
		return
	}
	busy := w.review.workerOpsPending[wk.ID]
	var profileIDs []string
	if active {
		for _, prof := range availableMemberProfiles(w.uiProfiles) {
			profileIDs = append(profileIDs, prof.ID)
		}
	}

	ui.Column(c.Key("actions-"+wk.ID)).Padding(6, 9).Radius(7).Background(p.SurfaceSubtle).Border(1, p.Hairline).Gap(6).FillWidth().
		Transition(swarxAccordionTransition()).Children(func() {
		if hasTriage || hasDiff || active {
			ui.Row(c.Key("primary-actions")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
				if hasTriage {
					if swarxSecondaryButton(c.Key("triage"), p, "处理待办").Clicked() {
						w.openBoardTriage()
					}
				}
				if hasDiff && swarxIconLabel(c, swarxGhostButton(c.Key("diff"), p, "", false).Padding(3, 7), iconTabDiff, 12, "Diff", t.Text, 400).Label("查看成员 Diff "+wk.Name).Clicked() {
					w.showWorkerDiff(task.ID, wk)
				}
				if !active {
					return
				}
				if swarxIconLabel(c, swarxGhostButton(c.Key("stop"), p, "", false, busy).Padding(3, 7), iconStopSquare, 11.5, "停止", t.Text, 400).Label("停止 "+wk.Name).Clicked() {
					w.requestStopWorker(task.ID, wk)
				}
				if swarxIconLabel(c, swarxGhostButton(c.Key("retry"), p, "", false, busy).Padding(3, 7), iconRefresh, 11.5, "重试", t.Text, 400).Label("重试 "+wk.Name).Clicked() {
					prompt := strings.TrimSpace(w.retryDrafts[wk.ID])
					w.retryDrafts[wk.ID] = ""
					w.triggerWorkerRetry(task.ID, wk, prompt)
				}
			})
		}
		if active && len(profileIDs) > 0 {
			ui.Row(c.Key("profile-actions")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
				chosen := w.selectSwitchTarget(wk, profileIDs)
				ui.Select(c.Key("profile"), &chosen, profileIDs).Label("目标预设 " + wk.Name)
				w.switchChoice[wk.ID] = chosen
				if swarxIconLabel(c, swarxSecondaryButton(c.Key("switch"), p, "", busy), iconSwitch, 11.5, "换预设续跑", t.Text, 400).Label("换预设续跑 " + wk.Name).Clicked() {
					w.triggerSwitchProfile(task.ID, wk, chosen)
				}
			})
		}
	})
}

func (w *Workbench) renderBoardComposer(c *ui.Context, taskID string) {
	p := swarxPaletteOf(c)
	recipients := []string{protocol.MemberLead, protocol.MemberAll}
	for _, wk := range activeRoundWorkers(w.uiSnap) {
		if wk.Name != "" && !slices.Contains(recipients, wk.Name) {
			recipients = append(recipients, wk.Name)
		}
	}
	if !slices.Contains(recipients, w.boardRecipient) {
		w.boardRecipient = protocol.MemberLead
	}
	ui.Column(c.Key("board-composer-wrap")).Padding(8, 10).FillWidth().
		BorderWidth(1, 0, 0, 0).BorderColor(p.Hairline).Background(p.InspectorBg).Children(func() {
		ui.Row(c.Key("board-composer")).Padding(5, 7).Gap(6).AlignItems(ui.Center).FillWidth().
			Radius(10).Background(p.CardBg).Border(1, p.Hairline).Children(func() {
			ui.Select(c.Key("board-to"), &w.boardRecipient, recipients).Label("消息板收件人")
			draft := w.boardDrafts[taskID]
			in := ui.TextInput(c.Key("board-input-"+taskID), &draft).
				Placeholder("发送给 @" + w.boardRecipient + "…").
				Label("填写消息板指令").
				Radius(7).
				Disabled(w.boardSending).
				Grow(1)
			w.boardDrafts[taskID] = draft
			sendBtn := swarxPrimaryButton(c.Key("board-send"), p, "", w.boardSending || strings.TrimSpace(draft) == "").
				Label("发送消息板指令").
				Padding(5, 9).
				Radius(7)
			sendBtn.Children(func() {
				ui.Icon(c, iconSend).FontSize(12).TextColor(p.PrimaryBtnFg)
			})
			if sendBtn.Clicked() || in.Submitted() {
				w.sendBoardInstruction(taskID, w.boardRecipient, draft, func() { delete(w.boardDrafts, taskID) })
			}
		})
	})
}

func boardPostKindStyle(t *ui.Theme, p swarxPalette, kind protocol.PostKind) (ui.Color, ui.Color) {
	switch kind {
	case protocol.PostVerifyPass, protocol.PostReviewPass:
		return t.Success, p.SuccessTint
	case protocol.PostVerifyFail, protocol.PostReviewFail, protocol.PostEscalation:
		return t.Danger, p.DangerTint
	case protocol.PostClarification, protocol.PostMonitorPing:
		return t.Warning, p.WarningTint
	case protocol.PostSubmitVerify, protocol.PostBrief, protocol.PostTaskReopened:
		return t.Accent, p.AccentTint
	default:
		return t.TextMuted, p.SurfaceSubtle
	}
}

func boardPostIsOutgoing(authorID string) bool {
	return authorID == protocol.MemberUser || authorID == protocol.MemberLead
}

func boardPostAuthorLabel(authorID string) string {
	if authorID == protocol.MemberUser {
		return "你"
	}
	return "@" + authorID
}

func boardPostNeedsKindBadge(kind protocol.PostKind) bool {
	switch kind {
	case "", protocol.PostProgress, protocol.PostReply:
		return false
	default:
		return true
	}
}

func (w *Workbench) renderBoardPosts(c *ui.Context, pending []protocol.BoardPost) {
	w.renderBoardPostsInternal(c, pending, true)
}

func (w *Workbench) renderBoardPostsInternal(c *ui.Context, pending []protocol.BoardPost, autoScrollInitial bool) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	if len(w.uiBoard) == 0 {
		swarxEmptyState(c, p, iconTabBoard, "暂无消息", "成员进展、送验与澄清会以聊天消息流同步显示在这里。", nil)
		return
	}
	visible := make([]protocol.BoardPost, 0, len(w.uiBoard))
	for _, post := range w.uiBoard {
		if slices.ContainsFunc(pending, func(item protocol.BoardPost) bool { return item.ID == post.ID }) {
			continue
		}
		visible = append(visible, post)
	}
	if len(visible) == 0 {
		return
	}

	taskID := w.uiTaskID
	if taskID == "" && w.uiSnap != nil {
		taskID = w.uiSnap.Task.ID
	}
	isNewTask := taskID != "" && taskID != w.boardScrollTaskID
	hasNewMsg := taskID != "" && taskID == w.boardScrollTaskID && len(visible) > w.boardScrollCount
	nearBottom := w.boardScroll.MaxY <= 0 || w.boardScroll.Y >= w.boardScroll.MaxY-40
	scrollToBottom := w.jumpBoardSeq == 0 && ((isNewTask && autoScrollInitial) || (hasNewMsg && nearBottom))
	if taskID != "" {
		w.boardScrollTaskID = taskID
		w.boardScrollCount = len(visible)
	}

	ui.Column(c.Key("board-chat")).FillWidth().Gap(8).Children(func() {
		var prevAuthor string
		for idx, post := range visible {
			isLast := idx == len(visible)-1
			if post.Kind == protocol.PostTaskReopened {
				prevAuthor = ""
				roundNum := int(boardMetaInt64(&post, "round"))
				divTitle := "开始新一轮协作"
				if roundNum > 0 {
					divTitle = fmt.Sprintf("第 %d 轮协作", roundNum)
				}
				w.renderBoardSystemDivider(c, p, post, divTitle, t.Accent, p.AccentTint, isLast && scrollToBottom)
				continue
			}
			if post.Kind == protocol.PostMonitorPing {
				prevAuthor = ""
				w.renderBoardSystemDivider(c, p, post, "巡检提醒", t.Warning, p.WarningTint, isLast && scrollToBottom)
				continue
			}

			pc := c.Key(fmt.Sprintf("post-%d-%s", post.Seq, post.ID))
			highlighted := post.Seq > 0 && post.Seq == w.highlightedBoardSeq
			outgoing := boardPostIsOutgoing(post.AuthorID)
			grouped := prevAuthor != "" && prevAuthor == post.AuthorID && !highlighted && !boardPostNeedsKindBadge(post.Kind) && len(post.Recipients) == 0
			prevAuthor = post.AuthorID

			msgWrap := ui.Column(pc).FillWidth().Gap(3).
				Transition(ui.ElementTransition{
					Colors:    true,
					Animation: &swarxSpringSmooth,
					Enter:     &ui.Motion{Opacity: 0, Y: 6},
				})
			if post.Seq > 0 && post.Seq == w.jumpBoardSeq {
				msgWrap.ScrollIntoView(ui.ScrollIntoViewOptions{Block: ui.ScrollStart})
				w.jumpBoardSeq = 0
			} else if isLast && scrollToBottom {
				msgWrap.ScrollIntoView(ui.ScrollIntoViewOptions{Block: ui.ScrollEnd})
			}
			msgWrap.Children(func() {
				if outgoing {
					w.renderOutgoingChatBubble(pc, p, post, highlighted, grouped)
				} else {
					w.renderIncomingChatBubble(pc, p, post, highlighted, grouped)
				}
			})
		}
	})
}

func (w *Workbench) renderBoardSystemDivider(c *ui.Context, p swarxPalette, post protocol.BoardPost, label string, fg, bg ui.Color, scrollEnd bool) {
	t := c.Theme()
	pc := c.Key(fmt.Sprintf("sys-%d-%s", post.Seq, post.ID))
	highlighted := post.Seq > 0 && post.Seq == w.highlightedBoardSeq
	col := ui.Column(pc).FillWidth().Gap(4).Padding(6, 6).AlignItems(ui.Center)
	if highlighted {
		col.Radius(8).Background(p.AccentTint).Border(1.5, t.Accent)
	}
	if post.Seq > 0 && post.Seq == w.jumpBoardSeq {
		col.ScrollIntoView(ui.ScrollIntoViewOptions{Block: ui.ScrollStart})
		w.jumpBoardSeq = 0
	} else if scrollEnd {
		col.ScrollIntoView(ui.ScrollIntoViewOptions{Block: ui.ScrollEnd})
	}
	col.Children(func() {
		ui.Row(pc.Key("line")).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
			ui.Box(pc).Height(1).Grow(1).Background(p.Hairline)
			swarxPill(pc.Key("pill"), label, fg, bg)
			ui.Box(pc).Height(1).Grow(1).Background(p.Hairline)
		})
		if post.Seq > 0 || len(post.Recipients) > 0 || post.RefSHA != "" {
			ui.Row(pc.Key("meta")).Gap(6).Wrap().Justify(ui.Center).AlignItems(ui.Center).FillWidth().Children(func() {
				if post.Seq > 0 {
					ui.Text(pc.Key("seq"), fmt.Sprintf("#%d", post.Seq)).Font("monospace").FontSize(10).TextColor(t.TextMuted)
				}
				if len(post.Recipients) > 0 {
					ui.Text(pc.Key("to"), "→ @"+strings.Join(post.Recipients, ", @")).FontSize(10).TextColor(t.TextMuted)
				}
				if post.RefSHA != "" {
					ui.Text(pc.Key("sha"), "SHA "+shortSHA(post.RefSHA)).Font("monospace").FontSize(10).TextColor(t.Accent)
				}
			})
		}
		if body := strings.TrimSpace(post.Body); body != "" {
			ui.Text(pc.Key("body"), body).FontSize(11).TextColor(t.TextMuted).Wrap()
		}
	})
}

func (w *Workbench) renderOutgoingChatBubble(c *ui.Context, p swarxPalette, post protocol.BoardPost, highlighted, grouped bool) {
	t := c.Theme()
	bubbleBorder := t.Accent.Alpha(0.24)
	if highlighted {
		bubbleBorder = t.Accent
	}
	ui.Column(c.Key("out")).FillWidth().Padding(0, 0, 0, 26).AlignItems(ui.End).Gap(3).Children(func() {
		if !grouped {
			ui.Row(c.Key("hdr")).Gap(5).Wrap().Justify(ui.End).AlignItems(ui.Center).FillWidth().Children(func() {
				if len(post.Recipients) > 0 {
					ui.Text(c.Key("to"), "→ @"+strings.Join(post.Recipients, ", @")).FontSize(10).TextColor(t.TextMuted)
				}
				if boardPostNeedsKindBadge(post.Kind) {
					fg, bg := boardPostKindStyle(t, p, post.Kind)
					swarxPill(c.Key("kind"), boardPostKindLabel(post.Kind), fg, bg)
				}
				ui.Text(c.Key("author"), boardPostAuthorLabel(post.AuthorID)).FontSize(10.5).FontWeight(600).TextColor(t.TextMuted)
				if !post.CreatedAt.IsZero() {
					ui.Text(c.Key("time"), post.CreatedAt.Local().Format("15:04")).Font("monospace").FontSize(10).TextColor(t.TextMuted.Alpha(0.75))
				}
				if post.Seq > 0 {
					ui.Text(c.Key("seq"), fmt.Sprintf("#%d", post.Seq)).Font("monospace").FontSize(10).TextColor(t.TextMuted.Alpha(0.75))
				}
			})
		}
		bubble := ui.Column(c.Key("bubble")).FillWidth().Padding(8, 11).Gap(6).
			Radius(12).Background(p.AccentTint).Border(1, bubbleBorder)
		if highlighted {
			bubble.Border(1.5, t.Accent)
		}
		bubble.Children(func() {
			w.renderChatBubbleContent(c, p, post)
		})
	})
}

func (w *Workbench) renderIncomingChatBubble(c *ui.Context, p swarxPalette, post protocol.BoardPost, highlighted, grouped bool) {
	t := c.Theme()
	kindFg, kindBg := boardPostKindStyle(t, p, post.Kind)
	avatarBg := p.SurfaceSubtle
	avatarFg := t.TextMuted
	if boardPostNeedsKindBadge(post.Kind) {
		avatarBg = kindBg
		avatarFg = kindFg
	}
	bubbleBorder := p.Hairline
	switch post.Kind {
	case protocol.PostVerifyPass, protocol.PostReviewPass:
		bubbleBorder = t.Success.Alpha(0.32)
	case protocol.PostVerifyFail, protocol.PostReviewFail, protocol.PostEscalation:
		bubbleBorder = t.Danger.Alpha(0.36)
	case protocol.PostClarification:
		bubbleBorder = t.Warning.Alpha(0.36)
	}

	ui.Row(c.Key("in")).FillWidth().Gap(8).AlignItems(ui.Start).Padding(0, 14, 0, 0).Children(func() {
		if grouped {
			ui.Box(c.Key("avatar-spacer")).Width(24).Shrink(0)
		} else {
			ui.Row(c.Key("avatar")).Size(24, 24).Radius(999).Background(avatarBg).Border(1, p.Hairline).
				Justify(ui.Center).AlignItems(ui.Center).Shrink(0).Margin(2, 0, 0, 0).Children(func() {
				ui.Icon(c, agentIconFor(w.workerDriverByIDOrName("", post.AuthorID))).FontSize(12).TextColor(avatarFg)
			})
		}
		ui.Column(c.Key("col")).Grow(1).MinWidth(0).Gap(3).Children(func() {
			if !grouped {
				ui.Row(c.Key("hdr")).Gap(5).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
					ui.Text(c.Key("author"), boardPostAuthorLabel(post.AuthorID)).FontSize(11).FontWeight(600).TextColor(t.Text)
					if boardPostNeedsKindBadge(post.Kind) {
						swarxPill(c.Key("kind"), boardPostKindLabel(post.Kind), kindFg, kindBg)
					}
					if len(post.Recipients) > 0 {
						ui.Text(c.Key("to"), "→ @"+strings.Join(post.Recipients, ", @")).FontSize(10).TextColor(t.TextMuted)
					}
					if !post.CreatedAt.IsZero() {
						ui.Text(c.Key("time"), post.CreatedAt.Local().Format("15:04")).Font("monospace").FontSize(10).TextColor(t.TextMuted.Alpha(0.75))
					}
					if post.Seq > 0 {
						ui.Text(c.Key("seq"), fmt.Sprintf("#%d", post.Seq)).Font("monospace").FontSize(10).TextColor(t.TextMuted.Alpha(0.75))
					}
				})
			}
			bubble := ui.Column(c.Key("bubble")).FillWidth().Padding(8, 11).Gap(6).
				Radius(12).Background(p.CardBg).Border(1, bubbleBorder)
			if highlighted {
				bubble.Background(p.AccentTint).Border(1.5, t.Accent)
			}
			bubble.Children(func() {
				w.renderChatBubbleContent(c, p, post)
			})
		})
	})
}

func (w *Workbench) renderChatBubbleContent(c *ui.Context, p swarxPalette, post protocol.BoardPost) {
	t := c.Theme()
	submitSeq := int64(0)
	if post.Kind == protocol.PostVerifyPass || post.Kind == protocol.PostVerifyFail {
		submitSeq = boardMetaInt64(&post, "submit_post_seq")
	}
	if post.RefSHA != "" || submitSeq > 0 {
		ui.Row(c.Key("meta-row")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
			if post.RefSHA != "" {
				swarxPill(c.Key("sha"), "SHA "+shortSHA(post.RefSHA), t.TextMuted, p.SurfaceSubtle)
			}
			if submitSeq > 0 {
				if swarxGhostButton(c.Key("jump-submit"), p, fmt.Sprintf("原送验 #%d", submitSeq), false).
					Padding(1, 6).Clicked() {
					w.jumpToBoardPost(submitSeq)
				}
			}
		})
	}
	if post.Kind == protocol.PostSubmitVerify {
		w.renderSubmitVerifyMeta(c, post)
	}
	markdown.View(c.Key("md"), post.Body, &w.boardMDOpts)
}

func (w *Workbench) renderSubmitVerifyMeta(c *ui.Context, post protocol.BoardPost) {
	wtPath := post.MetaString("worktree_path")
	samples := trimmedLabels(post.MetaStrings("sample_paths"))
	cmds := trimmedLabels(post.MetaStrings("verify_commands"))
	if wtPath == "" && len(samples) == 0 && len(cmds) == 0 {
		return
	}
	t := c.Theme()
	p := swarxPaletteOf(c)
	ui.Column(c.Key("submit-meta")).Padding(6, 9).Radius(6).Background(p.SurfaceSubtle).Border(1, p.Hairline).Gap(2).FillWidth().Children(func() {
		if wtPath != "" {
			ui.Text(c.Key("wt"), "工作副本: "+wtPath).FontSize(10.5).TextColor(t.TextMuted).Wrap()
		}
		if len(samples) > 0 {
			ui.Text(c.Key("samples"), "样本: "+strings.Join(samples, ", ")).FontSize(10.5).TextColor(t.TextMuted).Wrap()
		}
		if len(cmds) > 0 {
			ui.Text(c.Key("cmds"), "复验命令: "+strings.Join(cmds, " ; ")).Font("monospace").FontSize(10.5).TextColor(t.TextMuted).Wrap()
		}
	})
}

func boardMetaInt64(post *protocol.BoardPost, key string) int64 {
	if number, ok := post.Metadata[key].(json.Number); ok {
		n, err := number.Int64()
		if err != nil {
			return 0
		}
		return n
	}
	return post.MetaInt64(key)
}

func trimmedLabels(items []string) []string {
	var labels []string
	for _, item := range items {
		if label := strings.TrimSpace(item); label != "" {
			labels = append(labels, label)
		}
	}
	return labels
}

func boardPostMatchesWorker(p protocol.BoardPost, wk protocol.Worker) bool {
	if p.AuthorID == wk.Name || p.AuthorID == wk.ID {
		return true
	}
	for _, r := range p.Recipients {
		if r == wk.Name || r == wk.ID || r == protocol.MemberAll {
			return true
		}
	}
	if targetID, _ := p.Metadata["target_worker_id"].(string); targetID == wk.ID {
		return true
	}
	if workerID, _ := p.Metadata["worker_id"].(string); workerID == wk.ID {
		return true
	}
	return false
}
