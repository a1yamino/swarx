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

func (w *Workbench) collectTriageData(focused *protocol.Worker) triageBundle {
	var b triageBundle
	if w.uiSnap == nil {
		return b
	}
	limit := w.uiSnap.Task.ReworkLimit
	if limit <= 0 {
		limit = protocol.DefaultReworkLimit
	}

	for _, p := range w.pendingPermissions() {
		if focused != nil && p.WorkerID != focused.ID {
			continue
		}
		b.perms = append(b.perms, p)
	}
	for _, post := range w.clarificationPosts() {
		if focused != nil {
			postWorkerID, _ := post.Metadata["worker_id"].(string)
			if post.AuthorID != focused.Name && post.AuthorID != focused.ID && postWorkerID != focused.ID {
				continue
			}
		}
		b.clarifications = append(b.clarifications, post)
	}
	for _, m := range w.uiInbox.WaitingMerge {
		if focused != nil && m.WorkerID != focused.ID && m.WorkerName != focused.Name &&
			(focused.BranchName == "" || m.BranchName != focused.BranchName) {
			continue
		}
		b.merges = append(b.merges, m)
	}
	for _, wk := range w.uiSnap.Workers {
		if focused != nil && wk.ID != focused.ID {
			continue
		}
		if wk.ReworkCount >= limit || wk.Status == protocol.WorkerQuotaExhausted || wk.Status == protocol.WorkerFailed {
			b.interventions = append(b.interventions, wk)
		}
	}

	if !w.uiSnap.Task.Status.Closed() && len(b.interventions) == 0 && focused == nil {
		w.mu.Lock()
		escSeq, escFlagged := w.store.escalations[w.uiSnap.Task.ID]
		w.mu.Unlock()
		boardEsc, _, escBody, boardResolved, resolvedSeq := boardEscalationState(w.uiBoard)
		if boardEsc || (escFlagged && (!boardResolved || (escSeq > 0 && resolvedSeq > 0 && escSeq > resolvedSeq))) {
			if strings.TrimSpace(escBody) != "" {
				b.escalationAlert = strings.TrimSpace(escBody)
			} else {
				b.escalationAlert = "返工达到熔断上限，等待处理"
			}
		}
	}

	b.total = len(b.perms) + len(b.clarifications) + len(b.merges) + len(b.interventions)
	if b.escalationAlert != "" {
		b.total++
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
					{"Graph", "协作拓扑 (Graph · ⌘⇧G)", iconTabGraph},
					{"Members", "成员名册 (Members)", iconTabMembers},
				}
				seg := ui.SegmentedBase(c.Key("side-tab-picker"), &w.sideTab, len(tabs))
				seg.Track.Label("侧栏视图").
					Padding(2).
					Gap(2).
					Radius(7).
					Background(p.SurfaceSubtle).
					Border(1, p.Hairline).
					Shrink(0)
				seg.Track.Children(func() {
					for i, tab := range tabs {
						s := seg.Segment(i)
						active := w.sideTab == i
						hoverBg := ui.Transparent
						fg := t.TextMuted
						switch {
						case active:
							fg = p.ActiveSegmentFg
						case s.Pressed():
							hoverBg = t.SurfacePressed
							fg = t.Text
						case s.Hovered():
							hoverBg = t.SurfaceHover
							fg = t.Text
						}
						hoverBg = swarxAnimateColor(c, s, "seg-bg", hoverBg)
						fg = swarxAnimateColor(c, s, "seg-fg", fg)
						s.Size(26, 20).
							Radius(5).
							Background(hoverBg).
							Label(tab.label).
							Tooltip(tab.tooltip)
						if active {
							s.ZIndex(-1)
						}
						swarxApplyPressScale(c, s)
						s.Children(func() {
							if active {
								shadowAlpha := float32(0.14)
								if p.Dark {
									shadowAlpha = 0.28
								}
								ui.Box(c.Key(fmt.Sprintf("side-tab-pill-%d", i))).
									Absolute().Left(0).Top(0).Right(0).Bottom(0).
									ZIndex(-1).
									Radius(5).
									Background(p.ActiveSegmentBg).
									Shadow(0, 1, 4, 0, ui.RGBA(0, 0, 0, shadowAlpha)).
									PassThrough().
									Transition(ui.ElementTransition{
										Animation: &swarxSpringSnap,
										Match:     sideTabIndicatorMatch{},
									})
							}
							ui.Icon(c, tab.icon).FontSize(12.5).TextColor(fg)
						})
					}
				})
			}

			if triage.total > 0 && w.sideTab != sideTabBoard {
				label := fmt.Sprintf("待办 %d", triage.total)
				ui.Box(c.Key("side-tasks-wrap")).Shrink(0).Transition(swarxBannerTransition()).Children(func() {
					btn := ui.ButtonBase(c.Key("side-tasks")).
						Label(label).
						Padding(2, 7).
						Radius(999).
						Shrink(0)
					bg := p.WarningTint
					if btn.Pressed() || btn.Hovered() {
						bg = t.Warning.Alpha(0.22)
					}
					btn.Background(swarxAnimateColor(c, btn, "triage-pill-bg", bg))
					swarxApplyPressScale(c, btn)
					btn.Children(func() {
						ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
							swarxLED(c, p, ledAttention)
							ui.Text(c, label).FontSize(10.5).FontWeight(600).SingleLine().TextColor(t.Warning).
								ContentTransition(swarxNumericTransition())
						})
					})
					if btn.Clicked() {
						w.openBoardTriage()
					}
				})
			}

			ui.Spacer(c)

			switch w.sideTab {
			case sideTabGraph:
				if swarxIconButton(c.Key("graph-fullscreen"), p, iconMaximize, 22, "全屏查看拓扑图", w.graphFullscreen).Clicked() {
					w.graphFullscreen = !w.graphFullscreen
					if w.graphFullscreen {
						w.graphModalScroll = ui.ScrollState{}
					}
					w.requestRedraw()
				}
			case sideTabMembers:
				if w.uiSnap != nil && !w.uiSnap.Task.Status.Terminal() {
					if swarxIconButton(c.Key("add-member"), p, iconPlus, 22, "派出成员", false).Clicked() {
						w.openMemberComposer()
					}
				}
			case sideTabDiff:
				stats := ComputeDiffStats(w.uiDiffs)
				if !stats.Empty() {
					ui.Row(c.Key("side-diff-stats")).Gap(4).AlignItems(ui.Center).Shrink(0).Children(func() {
						ui.Text(c, fmt.Sprintf("+%d", stats.Added)).Font("monospace").FontSize(10.5).FontWeight(600).TextColor(p.AddedColor).SingleLine().
							ContentTransition(swarxNumericTransition())
						ui.Text(c, fmt.Sprintf("-%d", stats.Deleted)).Font("monospace").FontSize(10.5).FontWeight(600).TextColor(p.DeletedColor).SingleLine().
							ContentTransition(swarxNumericTransition())
					})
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

		w.renderWorkspaceSwarmSwitcher(c, p)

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
				case sideTabGraph:
					w.renderGraphTab(c)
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

func (w *Workbench) renderWorkspaceSwarmSwitcher(c *ui.Context, p swarxPalette) {
	tab := w.activeAgentTab()
	if tab == nil {
		return
	}
	var wsTasks []protocol.Task
	for _, tk := range w.uiTasks {
		if tk.WorkspaceID == tab.WorkspaceID && !tk.Archived {
			wsTasks = append(wsTasks, tk)
		}
	}
	if len(wsTasks) == 0 || (tab.ActiveTaskID != "" && len(wsTasks) <= 1) {
		return
	}
	ui.Column(c.Key("swarm-switcher")).
		FillWidth().
		Padding(6, 10).
		Gap(4).
		Background(p.SurfaceSubtle).
		BorderWidth(0, 0, 1, 0).
		BorderColor(p.Hairline).
		Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				swarxSectionLabel(c, "项目协作切换")
				if tab.ActiveTaskID != "" {
					swarxPill(c.Key("bound-tag"), "当前绑定", p.TabWorking, p.SuccessTint)
				}
			})
			ui.Row(c.Key("swarm-switcher-pills")).Gap(4).Wrap().FillWidth().Children(func() {
				if tab.ActiveTaskID == "" && w.uiTaskID != "" {
					btn, fg := swarxInteractiveChip(c.Key("inspect-project-diff"), p, "查看项目 Diff", false)
					btn.Padding(2, 8).Children(func() {
						ui.Text(c, "项目 Diff").FontSize(10.5).FontWeight(500).SingleLine().TextColor(fg)
					})
					if btn.Clicked() {
						delete(w.inspectTaskChoice, tab.WorkspaceID)
						w.sideTab = sideTabDiff
						w.requestRedraw()
					}
				}
				for _, tk := range wsTasks {
					task := tk
					active := w.uiTaskID == task.ID
					btn, fg := swarxInteractiveChip(c.Key("inspect-task-"+task.ID), p, "查看协作 "+task.Title, active)
					btn.Padding(2, 8).Children(func() {
						ui.Text(c, firstLineClipped(task.Title, 24)).FontSize(10.5).FontWeight(500).SingleLine().TextColor(fg)
					})
					if btn.Clicked() {
						w.inspectTaskChoice[tab.WorkspaceID] = task.ID
						w.sideTab = sideTabBoard
						w.mu.Lock()
						w.store.bump()
						w.mu.Unlock()
						w.runAction(func(ctx context.Context) {
							_ = w.RefreshTask(ctx, task.ID)
						})
						w.requestRedraw()
					}
				}
			})
		})
}

func (w *Workbench) openBoardTriage() {
	w.sideTab = sideTabBoard
	w.boardScroll.Y = 0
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
					w.renderBoardPosts(c, triage.clarifications)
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
	limit := w.uiSnap.Task.ReworkLimit
	if limit <= 0 {
		limit = protocol.DefaultReworkLimit
	}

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
			if w.review.permsPending == nil {
				w.review.permsPending = make(map[string]bool)
			}
			for idx, perm := range triage.perms {
				pr := perm
				pc := c.Key("triage-perm-" + pr.ID)
				permBusy := w.review.permsPending[pr.ID]
				stripe := p.LEDAttention
				if pr.NonDelegable {
					stripe = p.LEDRedline
				}
				card := swarxCard(pc, p).BorderWidth(1, 1, 1, 2.5).BorderColor(stripe).Transition(swarxCardTransition())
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
						if w.permRawOpen == nil {
							w.permRawOpen = make(map[string]*bool)
						}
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
							w.approvePermissionOnce(taskID, pr)
						}
						if !pr.NonDelegable && curMode != protocol.ApprovalAlwaysAllow {
							alwaysBtn := swarxSecondaryButton(pc.Key("allow-always"), p, "允许并持续同意", permBusy).
								Label("允许并持续同意 " + pr.ID)
							if alwaysBtn.Clicked() {
								w.approvePermissionAndAlwaysAllow(taskID, pr)
							}
						}
						denyBtn := swarxSecondaryButton(pc.Key("deny"), p, "", permBusy).
							Label("拒绝 " + pr.ID)
						denyBtn.Children(func() {
							ui.Row(pc).Gap(4).AlignItems(ui.Center).Children(func() {
								ui.Icon(pc, iconClose).FontSize(11.5).TextColor(t.TextMuted)
								ui.Text(pc, "拒绝").FontSize(11).FontWeight(500).SingleLine().TextColor(t.Text)
							})
						})
						if denyBtn.Clicked() {
							w.denyPermission(taskID, pr)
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
				swarxCard(pc, p).BorderWidth(1, 1, 1, 2.5).BorderColor(p.LEDAttention).Transition(swarxCardTransition()).Children(func() {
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
				mergeKey := taskID + "|" + m.WorkerID + "|" + m.BranchName
				merging := w.review.mergesPending[mergeKey]
				hasConflict := len(m.ConflictedFiles) > 0 || m.Reason == "merge_conflict"
				stripe := p.LEDAttention
				if hasConflict {
					stripe = p.LEDRedline
				}
				card := swarxCard(mc, p).BorderWidth(1, 1, 1, 2.5).BorderColor(stripe).Transition(swarxCardTransition())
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
						if swarxPrimaryButton(mc.Key("merge"), p, "仅本次合入", merging).Label("仅本次合入 " + m.BranchName).Clicked() {
							w.mergeBranch(taskID, m, false)
						}
						if !w.uiSnap.Task.AllowLeadMerge {
							if swarxSecondaryButton(mc.Key("merge-allow"), p, "合入并开启持续代合入", merging).Label("合入并开启持续代合入 " + m.BranchName).Clicked() {
								w.mergeBranch(taskID, m, true)
							}
						}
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
				swarxCard(ic, p).BorderWidth(1, 1, 1, 2.5).BorderColor(p.LEDRedline).Transition(swarxCardTransition()).Children(func() {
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
						ui.Column(ic.Key("reason-box")).Padding(6, 9).Radius(6).Background(p.DangerTint).FillWidth().Children(func() {
							ui.Text(ic.Key("reason"), "原因摘要: "+reason).FontSize(11).TextColor(t.Danger).Wrap()
						})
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
				swarxCard(c.Key("triage-esc-alert"), p).BorderWidth(1, 1, 1, 2.5).BorderColor(p.LEDRedline).Transition(swarxCardTransition()).Children(func() {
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

func (w *Workbench) approvePermissionOnce(taskID string, pr protocol.PermissionRequest) {
	if w.review.permsPending == nil {
		w.review.permsPending = make(map[string]bool)
	}
	if w.review.permsPending[pr.ID] {
		return
	}
	w.review.permsPending[pr.ID] = true
	w.removePendingPermissionLocal(taskID, pr.ID)
	w.runAction(func(ctx context.Context) {
		_, err := w.client.ApprovePermission(ctx, taskID, pr.ID, protocol.ApprovePermissionRequest{
			Decision:  protocol.DecisionAllow,
			DecidedBy: protocol.DecidedByUser,
			Reason:    "approved once in desktop workbench",
		})
		w.postUI(func() {
			delete(w.review.permsPending, pr.ID)
		})
		if err != nil {
			w.setNotice(fmt.Sprintf("放行权限失败: %v", err))
			_ = w.RefreshTask(ctx, taskID)
			return
		}
		w.setNotice(fmt.Sprintf("已允许一次: %s", pr.ToolName))
		_ = w.RefreshTask(ctx, taskID)
	})
}

func (w *Workbench) approvePermissionAndAlwaysAllow(taskID string, pr protocol.PermissionRequest) {
	if pr.NonDelegable {
		return
	}
	if w.review.permsPending == nil {
		w.review.permsPending = make(map[string]bool)
	}
	if w.review.permsPending[pr.ID] {
		return
	}
	w.review.permsPending[pr.ID] = true
	w.removePendingPermissionLocal(taskID, pr.ID)
	w.runAction(func(ctx context.Context) {
		_, err := w.client.ApprovePermission(ctx, taskID, pr.ID, protocol.ApprovePermissionRequest{
			Decision:  protocol.DecisionAllow,
			DecidedBy: protocol.DecidedByUser,
			Reason:    "approved and switched to always_allow in desktop workbench",
		})
		if err != nil {
			w.postUI(func() {
				delete(w.review.permsPending, pr.ID)
			})
			w.setNotice(fmt.Sprintf("放行权限失败: %v", err))
			_ = w.RefreshTask(ctx, taskID)
			return
		}
		_, modeErr := w.client.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
			Mode:      protocol.ApprovalAlwaysAllow,
			UpdatedBy: protocol.MemberUser,
		})
		w.postUI(func() {
			delete(w.review.permsPending, pr.ID)
		})
		if modeErr != nil {
			w.setNotice(fmt.Sprintf("已允许 %s，但开启持续同意失败: %v", pr.ToolName, modeErr))
		} else {
			w.setNotice(fmt.Sprintf("已允许 %s 并开启本次协作持续同意", pr.ToolName))
		}
		_ = w.RefreshTask(ctx, taskID)
	})
}

func (w *Workbench) denyPermission(taskID string, pr protocol.PermissionRequest) {
	if w.review.permsPending == nil {
		w.review.permsPending = make(map[string]bool)
	}
	if w.review.permsPending[pr.ID] {
		return
	}
	w.review.permsPending[pr.ID] = true
	w.removePendingPermissionLocal(taskID, pr.ID)
	w.runAction(func(ctx context.Context) {
		_, err := w.client.ApprovePermission(ctx, taskID, pr.ID, protocol.ApprovePermissionRequest{
			Decision:  protocol.DecisionDeny,
			DecidedBy: protocol.DecidedByUser,
			Reason:    "rejected in desktop workbench",
		})
		w.postUI(func() {
			delete(w.review.permsPending, pr.ID)
		})
		if err != nil {
			w.setNotice(fmt.Sprintf("拒绝权限失败: %v", err))
			_ = w.RefreshTask(ctx, taskID)
			return
		}
		w.setNotice(fmt.Sprintf("已拒绝: %s", pr.ToolName))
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
	if w.review.workerOpsPending[wk.ID] {
		return
	}
	w.review.workerOpsPending[wk.ID] = true
	w.runAction(func(ctx context.Context) {
		defer w.postUI(func() {
			delete(w.review.workerOpsPending, wk.ID)
		})
		if _, err := w.client.RetryWorker(ctx, taskID, wk.ID, protocol.RetryWorkerRequest{Prompt: prompt}); err != nil {
			w.setNotice(fmt.Sprintf("重试 @%s 失败: %v", wk.Name, err))
			return
		}
		w.mu.Lock()
		delete(w.store.escalations, taskID)
		w.mu.Unlock()
		if prompt != "" {
			w.setNotice(fmt.Sprintf("已附言触发 @%s 重试", wk.Name))
		} else {
			w.setNotice(fmt.Sprintf("已触发 @%s 重试", wk.Name))
		}
		_ = w.RefreshTask(ctx, taskID)
	})
}

func (w *Workbench) triggerSwitchProfile(taskID string, wk protocol.Worker, targetProfile string) {
	if w.review.workerOpsPending[wk.ID] {
		return
	}
	w.review.workerOpsPending[wk.ID] = true
	w.runAction(func(ctx context.Context) {
		defer w.postUI(func() {
			delete(w.review.workerOpsPending, wk.ID)
		})
		resp, err := w.client.SwitchProfile(ctx, taskID, wk.ID, protocol.SwitchProfileRequest{
			ProfileID: targetProfile,
			Reason:    "switched from workbench",
		})
		if err != nil {
			w.setNotice(fmt.Sprintf("切换 @%s 预设失败: %v", wk.Name, err))
			return
		}
		w.mu.Lock()
		delete(w.store.escalations, taskID)
		w.mu.Unlock()
		w.setNotice(fmt.Sprintf("@%s 已切换至 %s (%s)", wk.Name, targetProfile, resp.Handoff))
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

func memberStatusColor(t *ui.Theme, status protocol.WorkerStatus) ui.Color {
	switch status {
	case protocol.WorkerWaitingPermission, protocol.WorkerWaitingClarification:
		return t.Warning
	case protocol.WorkerFailed, protocol.WorkerQuotaExhausted:
		return t.Danger
	case protocol.WorkerRunning, protocol.WorkerStarting:
		return t.Success
	default:
		return t.TextMuted
	}
}

func memberStatusPillColors(t *ui.Theme, p swarxPalette, status protocol.WorkerStatus) (ui.Color, ui.Color) {
	switch status {
	case protocol.WorkerWaitingPermission, protocol.WorkerWaitingClarification:
		return t.Warning, p.WarningTint
	case protocol.WorkerFailed, protocol.WorkerQuotaExhausted:
		return t.Danger, p.DangerTint
	case protocol.WorkerRunning, protocol.WorkerStarting:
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
			if wk.Status == protocol.WorkerStarting || wk.Status == protocol.WorkerRunning {
				swarxLED(c, p, ledRunning)
			} else {
				swarxLED(c, p, workerLEDState(wk.Status))
			}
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
				ui.Row(c.Key("stats")).Gap(3).AlignItems(ui.Center).Shrink(0).Children(func() {
					ui.Text(c, fmt.Sprintf("+%d", stats.Added)).Font("monospace").FontSize(10.5).TextColor(p.AddedColor).SingleLine().
						ContentTransition(swarxNumericTransition())
					ui.Text(c, fmt.Sprintf("-%d", stats.Deleted)).Font("monospace").FontSize(10.5).TextColor(p.DeletedColor).SingleLine().
						ContentTransition(swarxNumericTransition())
				})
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
				if hasDiff {
					diffBtn := swarxGhostButton(c.Key("diff"), p, "", false).Label("查看成员 Diff "+wk.Name).Padding(3, 7)
					diffBtn.Children(func() {
						ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
							ui.Icon(c, iconTabDiff).FontSize(12).TextColor(t.TextMuted)
							ui.Text(c, "Diff").FontSize(11).TextColor(t.Text).SingleLine()
						})
					})
					if diffBtn.Clicked() {
						w.showWorkerDiff(task.ID, wk)
					}
				}
				if !active {
					return
				}
				stopBtn := swarxGhostButton(c.Key("stop"), p, "", false, busy).Label("停止 "+wk.Name).Padding(3, 7)
				stopBtn.Children(func() {
					ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
						ui.Icon(c, iconStopSquare).FontSize(11.5).TextColor(t.TextMuted)
						ui.Text(c, "停止").FontSize(11).TextColor(t.Text).SingleLine()
					})
				})
				if stopBtn.Clicked() {
					w.requestStopWorker(task.ID, wk)
				}
				retryBtn := swarxGhostButton(c.Key("retry"), p, "", false, busy).Label("重试 "+wk.Name).Padding(3, 7)
				retryBtn.Children(func() {
					ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
						ui.Icon(c, iconRefresh).FontSize(11.5).TextColor(t.TextMuted)
						ui.Text(c, "重试").FontSize(11).TextColor(t.Text).SingleLine()
					})
				})
				if retryBtn.Clicked() {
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
				swBtn := swarxSecondaryButton(c.Key("switch"), p, "", busy).Label("换预设续跑 " + wk.Name)
				swBtn.Children(func() {
					ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
						ui.Icon(c, iconSwitch).FontSize(11.5).TextColor(t.TextMuted)
						ui.Text(c, "换预设续跑").FontSize(11).TextColor(t.Text).SingleLine()
					})
				})
				if swBtn.Clicked() {
					w.triggerSwitchProfile(task.ID, wk, chosen)
				}
			})
		}
	})
}

func (w *Workbench) renderBoardComposer(c *ui.Context, taskID string) {
	t := c.Theme()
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
	ui.Row(c.Key("board-composer")).Padding(8, 10).Gap(6).AlignItems(ui.Center).FillWidth().
		BorderWidth(1, 0, 0, 0).BorderColor(p.Hairline).Children(func() {
		ui.Icon(c, iconTerminal).FontSize(12.5).TextColor(t.TextMuted).Shrink(0)
		ui.Select(c.Key("board-to"), &w.boardRecipient, recipients).Label("消息板收件人")
		draft := w.boardDrafts[taskID]
		in := ui.TextInput(c.Key("board-input-"+taskID), &draft).
			Placeholder("Message @" + w.boardRecipient + "…").
			Label("填写消息板指令").
			Radius(7).
			Disabled(w.boardSending).
			Grow(1)
		w.boardDrafts[taskID] = draft
		sendBtn := swarxPrimaryButton(c.Key("board-send"), p, "", w.boardSending || strings.TrimSpace(draft) == "").
			Label("发送消息板指令").
			Padding(5, 9)
		sendBtn.Children(func() {
			ui.Icon(c, iconSend).FontSize(12).TextColor(p.PrimaryBtnFg)
		})
		if sendBtn.Clicked() || in.Submitted() {
			w.sendBoardInstruction(taskID, w.boardRecipient, draft, func() { delete(w.boardDrafts, taskID) })
		}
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

func boardPostLEDState(kind protocol.PostKind) swarxLEDState {
	switch kind {
	case protocol.PostVerifyPass, protocol.PostReviewPass, protocol.PostTaskCompleted:
		return ledRunning
	case protocol.PostVerifyFail, protocol.PostReviewFail, protocol.PostEscalation:
		return ledRedline
	case protocol.PostClarification, protocol.PostMonitorPing, protocol.PostSubmitVerify, protocol.PostTaskReopened:
		return ledAttention
	default:
		return ledHollow
	}
}

func (w *Workbench) renderBoardPosts(c *ui.Context, pending []protocol.BoardPost) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	if len(w.uiBoard) == 0 {
		swarxEmptyState(c, p, iconTabBoard, "暂无消息", "成员进展、送验与澄清会同步显示在这里。", nil)
		return
	}
	ui.Column(c.Key("board-timeline")).FillWidth().Gap(0).Children(func() {
		for i := len(w.uiBoard) - 1; i >= 0; i-- {
			post := w.uiBoard[i]
			if slices.ContainsFunc(pending, func(p protocol.BoardPost) bool { return p.ID == post.ID }) {
				continue
			}
			if post.Kind == protocol.PostTaskReopened {
				roundNum := int(boardMetaInt64(post.Metadata, "round"))
				divTitle := "开始新一轮协作"
				if roundNum > 0 {
					divTitle = fmt.Sprintf("第 %d 轮协作", roundNum)
				}
				ui.Row(c.Key(fmt.Sprintf("round-div-%d-%s", post.Seq, post.ID))).Gap(8).AlignItems(ui.Center).FillWidth().Padding(8, 4, 4, 4).Children(func() {
					ui.Box(c).Height(1).Grow(1).Background(p.Hairline)
					ui.Text(c, divTitle).FontSize(10.5).FontWeight(600).TextColor(t.Accent).SingleLine()
					ui.Box(c).Height(1).Grow(1).Background(p.Hairline)
				})
			}
			pc := c.Key(fmt.Sprintf("post-%d-%s", post.Seq, post.ID))
			highlighted := post.Seq > 0 && post.Seq == w.highlightedBoardSeq
			row := ui.Row(pc).FillWidth().Gap(8).Padding(6, 4).Radius(6).
				Transition(ui.ElementTransition{
					Colors:    true,
					Animation: &swarxSpringSmooth,
					Enter:     &ui.Motion{Opacity: 0, Y: -6},
				})
			rowBg := ui.Transparent
			if highlighted {
				rowBg = p.AccentTint
				row.BorderWidth(0, 0, 0, 2).BorderColor(p.GraphActive)
			}
			row.Background(rowBg)
			if post.Seq > 0 && post.Seq == w.jumpBoardSeq {
				row.ScrollIntoView(ui.ScrollIntoViewOptions{Block: ui.ScrollStart})
				w.jumpBoardSeq = 0
			}
			row.Children(func() {
				// Left timeline rail node + vertical hairline connector.
				ui.Column(pc.Key("rail")).Width(12).AlignItems(ui.Center).AlignSelf(ui.Stretch).Padding(4, 0, 0, 0).Gap(4).Shrink(0).Children(func() {
					swarxLED(c, p, boardPostLEDState(post.Kind))
					ui.Box(c).Width(1).Grow(1).Background(p.Hairline)
				})
				ui.Column(pc.Key("body")).Gap(4).Grow(1).FillWidth().Children(func() {
					ui.Row(pc.Key("hdr")).Gap(5).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
						if post.Seq > 0 {
							ui.Text(pc.Key("seq"), fmt.Sprintf("#%d", post.Seq)).Font("monospace").FontSize(10.5).FontWeight(600).TextColor(t.TextMuted)
						}
						ui.Icon(pc, agentIconFor(w.workerDriverByIDOrName("", post.AuthorID))).FontSize(11.5).TextColor(t.TextMuted).Shrink(0)
						ui.Text(pc, "@"+post.AuthorID).FontSize(11).FontWeight(600).TextColor(t.Text)
						fg, bg := boardPostKindStyle(t, p, post.Kind)
						swarxPill(pc.Key("kind"), boardPostKindLabel(post.Kind), fg, bg)
						if len(post.Recipients) > 0 {
							ui.Text(pc, "→ @"+strings.Join(post.Recipients, ", @")).FontSize(10.5).TextColor(t.TextMuted)
						}
						if post.RefSHA != "" {
							swarxPill(pc.Key("sha"), "SHA "+shortSHA(post.RefSHA), t.TextMuted, p.SurfaceSubtle)
						}
						if post.Kind == protocol.PostVerifyPass || post.Kind == protocol.PostVerifyFail {
							if submitSeq := boardMetaInt64(post.Metadata, "submit_post_seq"); submitSeq > 0 {
								if swarxGhostButton(pc.Key("jump-submit"), p, fmt.Sprintf("原送验 #%d", submitSeq), false).
									Padding(1, 6).Clicked() {
									w.jumpToBoardPost(submitSeq)
								}
							}
						}
					})
					if post.Kind == protocol.PostSubmitVerify {
						w.renderSubmitVerifyMeta(pc, post.Metadata)
					}
					markdown.View(pc.Key("md"), post.Body, &w.boardMDOpts)
				})
			})
		}
	})
}

func (w *Workbench) renderSubmitVerifyMeta(c *ui.Context, meta map[string]any) {
	wtPath := boardMetaString(meta, "worktree_path")
	samples := boardMetaStringSlice(meta, "sample_paths")
	cmds := boardMetaStringSlice(meta, "verify_commands")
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

func boardMetaInt64(meta map[string]any, key string) int64 {
	if len(meta) == 0 {
		return 0
	}
	switch v := meta[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
		return 0
	default:
		return 0
	}
}

func boardMetaString(meta map[string]any, key string) string {
	if len(meta) == 0 {
		return ""
	}
	v, _ := meta[key].(string)
	return strings.TrimSpace(v)
}

func boardMetaStringSlice(meta map[string]any, key string) []string {
	if len(meta) == 0 {
		return nil
	}
	switch raw := meta[key].(type) {
	case []string:
		var out []string
		for _, item := range raw {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
		return out
	default:
		return nil
	}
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
