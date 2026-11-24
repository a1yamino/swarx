package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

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

	if !w.uiSnap.Task.Status.Terminal() && len(b.interventions) == 0 && focused == nil {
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

func (w *Workbench) renderSidePanel(c *ui.Context) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	triage := w.collectTriageData(nil)

	ui.Column(c).Fill().BorderWidth(0, 0, 0, 1).BorderColor(p.Hairline).Children(func() {
		swarxHeaderBar(c.Key("side-tabs"), p, func() {
			ui.Segmented(c.Key("side-tab-picker"), &w.sideTab, "Board", "Members", "Diff").
				Label("侧栏视图").
				Shrink(0)
			if triage.total > 0 && w.sideTab != sideTabBoard {
				label := fmt.Sprintf("待办 %d", triage.total)
				btn := ui.ButtonBase(c.Key("side-tasks")).
					Label(label).
					Padding(3, 9).
					Radius(999).
					Shrink(0)
				bg := p.WarningTint
				if btn.Pressed() || btn.Hovered() {
					bg = t.Warning.Alpha(0.22)
				}
				btn.Background(bg).Children(func() {
					ui.Text(c, label).FontSize(11).FontWeight(600).SingleLine().TextColor(t.Warning)
				})
				if btn.Clicked() {
					w.openBoardTriage()
				}
			}
			ui.Spacer(c)
			if w.uiSnap != nil && !w.uiSnap.Task.Status.Terminal() {
				w.renderPolicyControl(c, w.uiSnap)
			}
		})

		ui.Column(c).Grow(1).FillWidth().Children(func() {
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
	if w.uiSnap == nil {
		ui.Text(c, "正在读取对话…").Padding(12).TextColor(t.TextMuted)
		return
	}
	taskID := w.uiSnap.Task.ID
	if !w.uiSnap.Task.Status.Terminal() {
		w.renderBoardComposer(c.Key("board-compose"), taskID)
	}
	ui.Scroll(c.Key("board-scroll-" + taskID)).TrackScroll(&w.boardScroll).Grow(1).FillWidth().Padding(12).Children(func() {
		ui.Column(c.Key("board-content")).Gap(12).FillWidth().Children(func() {
			w.renderTriageSection(c, taskID, triage)
			w.renderBoardPosts(c, triage.clarifications)
		})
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

	ui.Column(c.Key("triage-section")).Gap(8).Padding(0, 0, 4, 0).FillWidth().Children(func() {
		ui.Row(c.Key("triage-hdr")).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
			swarxStatusDot(c, t.Warning)
			swarxSectionLabel(c, fmt.Sprintf("待处理（%d）", triage.total))
		})

		// 1a. Pending permissions.
		if len(triage.perms) > 0 {
			swarxSectionLabel(c, fmt.Sprintf("待确认权限请求（%d）", len(triage.perms)))
			if w.review.permsPending == nil {
				w.review.permsPending = make(map[string]bool)
			}
			for _, perm := range triage.perms {
				pr := perm
				pc := c.Key("triage-perm-" + pr.ID)
				permBusy := w.review.permsPending[pr.ID]
				card := swarxCard(pc, p)
				if pr.NonDelegable {
					card.BorderWidth(1, 1, 1, 3).BorderColor(t.Danger)
				}
				card.Children(func() {
					ui.Row(pc.Key("hdr")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
						ui.Text(pc, pr.ToolName).FontSize(12).FontWeight(600).TextColor(t.Text)
						if wname := w.workerNameByID(pr.WorkerID); wname != "" {
							swarxPill(pc.Key("worker"), "@"+wname, t.TextMuted, p.SurfaceSubtle)
						}
						if pr.MatchedRule != "" {
							ui.Text(pc.Key("rule"), pr.MatchedRule).FontSize(11).TextColor(t.TextMuted)
						}
						if pr.NonDelegable {
							swarxPill(pc.Key("redline"), "不可委托红线", t.Danger, p.DangerTint)
						}
					})
					if strings.TrimSpace(pr.CommandOrPath) != "" {
						ui.Column(pc.Key("cmd-box")).Padding(8, 10).Radius(6).Background(p.SurfaceSubtle).FillWidth().Children(func() {
							ui.Text(pc.Key("cmd"), pr.CommandOrPath).Font("monospace").FontSize(11).TextColor(t.Text).Wrap().Selectable()
						})
					}
					if pr.Reason != "" {
						ui.Text(pc.Key("reason"), pr.Reason).FontSize(11).TextColor(t.TextMuted).Wrap()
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
							ui.Column(pc.Key("raw-box")).Padding(8, 10).Radius(6).Background(p.SurfaceSubtle).FillWidth().Children(func() {
								ui.Text(pc.Key("raw-json"), rawText).Font("monospace").FontSize(10).TextColor(t.TextMuted).Wrap().Selectable()
							})
						})
					}
					ui.Row(pc.Key("actions")).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
						if ui.PrimaryButton(pc.Key("allow"), "允许一次").Label("允许一次 "+pr.ID).Padding(4, 10).FontSize(11).Disabled(permBusy).Clicked() {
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
						if !pr.NonDelegable && curMode != protocol.ApprovalAlwaysAllow {
							if ui.Button(pc.Key("allow-always"), "允许并持续同意").Label("允许并持续同意 "+pr.ID).Padding(4, 10).FontSize(11).Disabled(permBusy).Clicked() {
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
						}
						if swarxGhostButton(pc.Key("deny"), p, "拒绝", false).Label("拒绝 "+pr.ID).Padding(4, 10).Disabled(permBusy).Clicked() {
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
				swarxCard(pc, p).Children(func() {
					ui.Row(pc.Key("hdr")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
						ui.Text(pc.Key("author"), fmt.Sprintf("#%d @%s", postItem.Seq, postItem.AuthorID)).FontSize(12).FontWeight(600).TextColor(t.Text)
						swarxPill(pc.Key("badge"), "待澄清", t.Warning, p.WarningTint)
					})
					ui.Text(pc.Key("body"), postItem.Body).FontSize(12).TextColor(t.Text).Wrap().FillWidth()
					sending := w.review.repliesPending[postItem.ID]
					ui.Row(pc.Key("reply-row")).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
						in := ui.TextInput(pc.Key("input"), &draft).
							Placeholder("输入答复内容，回车发送").
							Label("回复 " + postItem.AuthorID).
							Radius(8).
							Disabled(sending).
							Grow(1)
						w.replyDrafts[postItem.ID] = draft
						if ui.PrimaryButton(pc.Key("send"), "发送答复").Label("发送答复 "+postItem.ID).Padding(4, 10).FontSize(11).Disabled(sending || strings.TrimSpace(draft) == "").Clicked() || in.Submitted() {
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
				card := swarxCard(mc, p)
				if hasConflict {
					card.BorderWidth(1, 1, 1, 3).BorderColor(t.Danger)
				}
				card.Children(func() {
					ui.Row(mc.Key("hdr")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
						ui.Icon(mc.Key("icon"), iconGitBranch).FontSize(13).TextColor(t.TextMuted)
						ui.Text(mc.Key("branch"), m.BranchName).FontSize(12).FontWeight(600).TextColor(t.Text)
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
						if ui.PrimaryButton(mc.Key("merge"), "仅本次合入").Label("仅本次合入 "+m.BranchName).Padding(4, 10).FontSize(11).Disabled(merging).Clicked() {
							w.mergeBranch(taskID, m, false)
						}
						if !w.uiSnap.Task.AllowLeadMerge {
							if ui.Button(mc.Key("merge-allow"), "合入并开启持续代合入").Label("合入并开启持续代合入 "+m.BranchName).Padding(4, 10).FontSize(11).Disabled(merging).Clicked() {
								w.mergeBranch(taskID, m, true)
							}
						}
						if swarxGhostButton(mc.Key("viewdiff"), p, "查看分支 Diff", false).Label("查看分支 Diff "+m.BranchName).Padding(4, 10).Clicked() {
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
				swarxCard(ic, p).BorderWidth(1, 1, 1, 3).BorderColor(t.Danger).Children(func() {
					ui.Row(ic.Key("hdr")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
						ui.Text(ic.Key("name"), "@"+witem.Name).FontSize(12).FontWeight(600).TextColor(t.Text)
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
						ui.Column(ic.Key("reason-box")).Padding(6, 10).Radius(6).Background(p.DangerTint).FillWidth().Children(func() {
							ui.Text(ic.Key("reason"), "原因摘要: "+reason).FontSize(11).TextColor(t.Danger).Wrap()
						})
					}
					guide := w.retryDrafts[witem.ID]
					in := ui.TextInput(ic.Key("guide"), &guide).
						Placeholder("附言指导重试（可选，例如：保留导出签名后重试）").
						Label("干预指导 " + witem.Name).
						Radius(8).
						FillWidth()
					w.retryDrafts[witem.ID] = guide
					ui.Row(ic.Key("actions")).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
						if ui.PrimaryButton(ic.Key("retry"), "附言重试").Label("干预重试 "+witem.Name).Padding(4, 10).FontSize(11).Clicked() || in.Submitted() {
							prompt := strings.TrimSpace(guide)
							w.retryDrafts[witem.ID] = ""
							w.triggerWorkerRetry(taskID, witem, prompt)
						}
						if len(profileIDs) > 0 {
							chosen := w.selectSwitchTarget(witem, profileIDs)
							ui.Select(ic.Key("sel"), &chosen, profileIDs).Label("干预目标预设 " + witem.Name)
							w.switchChoice[witem.ID] = chosen
							targetProfile := chosen
							if ui.Button(ic.Key("switch"), "换预设续跑").Label("干预换预设 "+witem.Name).Padding(4, 10).FontSize(11).Clicked() {
								w.triggerSwitchProfile(taskID, witem, targetProfile)
							}
						}
						if witem.BranchName != "" || !WorkerDiffStats(witem, w.uiDiffs).Empty() {
							if swarxGhostButton(ic.Key("diff"), p, "查看分支 Diff", false).Label("查看干预 Diff "+witem.Name).Padding(4, 10).Clicked() {
								w.showWorkerDiff(taskID, witem)
							}
						}
					})
				})
			}
			if triage.escalationAlert != "" {
				swarxCard(c.Key("triage-esc-alert"), p).BorderWidth(1, 1, 1, 3).BorderColor(t.Danger).Children(func() {
					ui.Row(c.Key("esc-hdr")).Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Icon(c.Key("esc-icon"), iconAlert).FontSize(13).TextColor(t.Danger)
						ui.Text(c, "返工熔断升级").FontSize(12).FontWeight(600).TextColor(t.Danger)
					})
					ui.Text(c, triage.escalationAlert).FontSize(11).TextColor(t.Text).Wrap()
				})
			}
		}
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
		ui.Text(c, "正在读取对话…").Padding(12).TextColor(t.TextMuted)
		return
	}

	task := w.uiSnap.Task
	if !task.Status.Terminal() {
		ui.Row(c.Key("members-tools")).Padding(8, 12).Gap(8).AlignItems(ui.Center).FillWidth().
			BorderWidth(0, 0, 1, 0).BorderColor(p.Hairline).Children(func() {
			swarxSectionLabel(c, fmt.Sprintf("成员 (%d)", len(w.uiSnap.Workers)))
			ui.Spacer(c)
			if swarxGhostButton(c.Key("add-member"), p, "派出成员", false).Clicked() {
				w.openMemberComposer()
			}
		})
	}
	ui.Scroll(c.Key("members-scroll-" + task.ID)).Grow(1).FillWidth().Padding(12).Children(func() {
		ui.Column(c.Key("members-list")).Gap(8).FillWidth().Children(func() {
			if len(w.uiSnap.Workers) == 0 {
				swarxEmptyState(c, p, iconSpark, "尚未派出成员", "点击右上角「派出成员」分配协作角色。", nil)
			}
			for _, wk := range w.uiSnap.Workers {
				w.renderMemberRow(c.Key("member-"+wk.ID), task, wk)
			}
		})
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

	row := ui.ButtonBase(c).
		Label("成员 @"+wk.Name+" "+task.ID).
		Padding(8, 10).
		Radius(8).
		FillWidth()
	switch {
	case selected:
		row.Background(p.SelectionBg)
	case row.Pressed():
		row.Background(t.SurfacePressed)
	case row.Hovered():
		row.Background(t.SurfaceHover)
	default:
		row.Background(p.CardBg).Border(1, p.Hairline)
	}
	row.Children(func() {
		ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
			if wk.Status == protocol.WorkerStarting || wk.Status == protocol.WorkerRunning {
				ui.Spinner(c.Key("running")).FontSize(11).Label("成员运行中")
			} else {
				swarxStatusDot(c, memberStatusColor(t, wk.Status))
			}
			ui.Column(c.Key("identity")).Gap(2).Grow(1).Children(func() {
				ui.Text(c, "@"+wk.Name).FontSize(12).FontWeight(600).TextColor(t.Text).SingleLine()
				sub := workerRoleLabel(wk.Role)
				if selection := wk.SelectionLabel(); selection != "" {
					sub += " · " + selection
				}
				ui.Text(c, sub).FontSize(11).TextColor(t.TextMuted).SingleLine()
			})
			if rtState != nil && rtState.WaitingOn != "" {
				swarxPill(c.Key("waiting"), "等待 @"+rtState.WaitingOn, t.Warning, p.WarningTint)
			}
			fg, bg := memberStatusPillColors(t, p, wk.Status)
			swarxPill(c.Key("status"), workerStatusLabel(wk.Status), fg, bg)
		})
	})
	if row.Clicked() {
		w.focusedWorkerID = wk.ID
		w.boardRecipient = wk.Name
		w.requestRedraw()
	}
	if selected {
		w.renderMemberActions(c, task, wk)
	}
}

func (w *Workbench) renderMemberActions(c *ui.Context, task protocol.Task, wk protocol.Worker) {
	p := swarxPaletteOf(c)
	active := !task.Status.Terminal()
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

	ui.Column(c.Key("actions")).Padding(8, 10).Radius(8).Background(p.SurfaceSubtle).Border(1, p.Hairline).Gap(6).FillWidth().Children(func() {
		if hasTriage || hasDiff || active {
			ui.Row(c.Key("primary-actions")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
				if hasTriage && ui.Button(c.Key("triage"), "处理待办").Padding(3, 8).FontSize(11).Clicked() {
					w.openBoardTriage()
				}
				if hasDiff && swarxGhostButton(c.Key("diff"), p, "查看 Diff", false).Label("查看成员 Diff "+wk.Name).Padding(3, 8).Clicked() {
					w.showWorkerDiff(task.ID, wk)
				}
				if !active {
					return
				}
				if swarxGhostButton(c.Key("stop"), p, "停止", false).Label("停止 "+wk.Name).Padding(3, 8).Disabled(busy).Clicked() {
					w.requestStopWorker(task.ID, wk)
				}
				if ui.Button(c.Key("retry"), "重试").Label("重试 "+wk.Name).Padding(3, 8).FontSize(11).Disabled(busy).Clicked() {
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
				if ui.Button(c.Key("switch"), "换预设续跑").Label("换预设续跑 "+wk.Name).
					Padding(3, 8).FontSize(11).Disabled(busy).Clicked() {
					w.triggerSwitchProfile(task.ID, wk, chosen)
				}
			})
		}
	})
}

func (w *Workbench) renderBoardComposer(c *ui.Context, taskID string) {
	p := swarxPaletteOf(c)
	recipients := []string{protocol.MemberLead, protocol.MemberAll}
	for _, wk := range w.uiSnap.Workers {
		if wk.Name != "" && !slices.Contains(recipients, wk.Name) {
			recipients = append(recipients, wk.Name)
		}
	}
	if !slices.Contains(recipients, w.boardRecipient) {
		w.boardRecipient = protocol.MemberLead
	}
	ui.Row(c.Key("board-composer")).Padding(10, 12).Gap(8).AlignItems(ui.Center).FillWidth().
		BorderWidth(0, 0, 1, 0).BorderColor(p.Hairline).Children(func() {
		ui.Select(c.Key("board-to"), &w.boardRecipient, recipients).Label("消息板收件人")
		draft := w.boardDrafts[taskID]
		in := ui.TextInput(c.Key("board-input-"+taskID), &draft).
			Placeholder("写一条消息…").
			Label("填写消息板指令").
			Radius(8).
			Disabled(w.boardSending).
			Grow(1)
		w.boardDrafts[taskID] = draft
		if ui.PrimaryButton(c.Key("board-send"), "发送").
			Label("发送消息板指令").
			Padding(5, 12).
			FontSize(12).
			Disabled(w.boardSending || strings.TrimSpace(draft) == "").
			Clicked() || in.Submitted() {
			w.sendBoardInstruction(taskID, w.boardRecipient, draft, func() { delete(w.boardDrafts, taskID) })
		}
	})
}

func boardPostKindStyle(t *ui.Theme, p swarxPalette, kind protocol.PostKind) (ui.Color, ui.Color) {
	switch kind {
	case protocol.PostVerifyPass:
		return t.Success, p.SuccessTint
	case protocol.PostVerifyFail, protocol.PostEscalation:
		return t.Danger, p.DangerTint
	case protocol.PostClarification, protocol.PostMonitorPing:
		return t.Warning, p.WarningTint
	case protocol.PostSubmitVerify, protocol.PostBrief:
		return t.Accent, p.AccentTint
	default:
		return t.TextMuted, p.SurfaceSubtle
	}
}

func (w *Workbench) renderBoardPosts(c *ui.Context, pending []protocol.BoardPost) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	if len(w.uiBoard) == 0 {
		swarxEmptyState(c, p, nil, "暂无消息", "成员进展、送验与澄清会同步显示在这里。", nil)
		return
	}
	for i := len(w.uiBoard) - 1; i >= 0; i-- {
		post := w.uiBoard[i]
		if slices.ContainsFunc(pending, func(p protocol.BoardPost) bool { return p.ID == post.ID }) {
			continue
		}
		pc := c.Key(fmt.Sprintf("post-%d-%s", post.Seq, post.ID))
		card := swarxCard(pc, p)
		if post.Seq > 0 && post.Seq == w.highlightedBoardSeq {
			card.Border(1.5, t.Accent)
		}
		if post.Seq > 0 && post.Seq == w.jumpBoardSeq {
			card.ScrollIntoView(ui.ScrollIntoViewOptions{Block: ui.ScrollStart})
			w.jumpBoardSeq = 0
		}
		card.Children(func() {
			ui.Row(pc.Key("hdr")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
				if post.Seq > 0 {
					ui.Text(pc.Key("seq"), fmt.Sprintf("#%d", post.Seq)).FontSize(11).FontWeight(600).TextColor(t.TextMuted)
				}
				ui.Text(pc, "@"+post.AuthorID).FontSize(12).FontWeight(600).TextColor(t.Text)
				fg, bg := boardPostKindStyle(t, p, post.Kind)
				swarxPill(pc.Key("kind"), boardPostKindLabel(post.Kind), fg, bg)
				if len(post.Recipients) > 0 {
					ui.Text(pc, "→ @"+strings.Join(post.Recipients, ", @")).FontSize(11).TextColor(t.TextMuted)
				}
				if post.RefSHA != "" {
					swarxPill(pc.Key("sha"), "SHA "+shortSHA(post.RefSHA), t.TextMuted, p.SurfaceSubtle)
				}
				if post.Kind == protocol.PostVerifyPass || post.Kind == protocol.PostVerifyFail {
					if submitSeq := boardMetaInt64(post.Metadata, "submit_post_seq"); submitSeq > 0 {
						if swarxGhostButton(pc.Key("jump-submit"), p, fmt.Sprintf("原送验 #%d", submitSeq), false).
							Padding(2, 8).Clicked() {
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
	}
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
	ui.Column(c.Key("submit-meta")).Padding(8, 10).Radius(6).Background(p.SurfaceSubtle).Border(1, p.Hairline).Gap(3).FillWidth().Children(func() {
		if wtPath != "" {
			ui.Text(c.Key("wt"), "工作副本: "+wtPath).FontSize(11).TextColor(t.TextMuted).Wrap()
		}
		if len(samples) > 0 {
			ui.Text(c.Key("samples"), "样本: "+strings.Join(samples, ", ")).FontSize(11).TextColor(t.TextMuted).Wrap()
		}
		if len(cmds) > 0 {
			ui.Text(c.Key("cmds"), "复验命令: "+strings.Join(cmds, " ; ")).Font("monospace").FontSize(11).TextColor(t.TextMuted).Wrap()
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
