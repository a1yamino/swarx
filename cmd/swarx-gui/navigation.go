package main

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

type workbenchPage int

const (
	pageWorkbench workbenchPage = iota
	pageNewTask
	pageMember
	pageProfiles
)

// postUI transfers a background result to the next native UI frame.
func (w *Workbench) postUI(update func()) {
	w.mu.Lock()
	w.uiActions = append(w.uiActions, update)
	w.mu.Unlock()
	w.requestRedraw()
}

func (w *Workbench) applyUIActions() {
	w.mu.Lock()
	actions := w.uiActions
	w.uiActions = nil
	w.mu.Unlock()
	for _, apply := range actions {
		apply()
	}
}

func (w *Workbench) showProfiles(workspace, lead string) {
	w.cmdPalette.open = false
	w.policyPopoverOpen = false
	w.profileBack = w.page
	w.page = pageProfiles
	w.openProfileEditor(workspace, lead)
}

func (w *Workbench) openWorkspaceProfiles() {
	if w.uiSnap != nil {
		w.showProfiles(w.uiSnap.Workspace.RootPath, w.uiSnap.Task.LeadAgent)
	} else {
		w.showProfiles(w.workspaceDir, "")
	}
}

func (w *Workbench) closePage() {
	if w.page == pageProfiles {
		w.page = w.profileBack
	} else {
		w.page = pageWorkbench
	}
	w.requestRedraw()
}

// HandleNotificationClick routes desktop notification clicks directly to the
// originating task and target triage panel.
func (w *Workbench) HandleNotificationClick(notificationID string) {
	taskID := ""
	targetTab := sideTabBoard

	switch {
	case strings.HasPrefix(notificationID, "perm:"):
		taskID = strings.TrimPrefix(notificationID, "perm:")
		targetTab = sideTabBoard
	case strings.HasPrefix(notificationID, "clarify:"):
		taskID = strings.TrimPrefix(notificationID, "clarify:")
		targetTab = sideTabBoard
	case strings.HasPrefix(notificationID, "rework:"):
		taskID = strings.TrimPrefix(notificationID, "rework:")
		targetTab = sideTabBoard
	case strings.HasPrefix(notificationID, "merge:"):
		taskID = strings.TrimPrefix(notificationID, "merge:")
		targetTab = sideTabBoard
	case strings.HasPrefix(notificationID, "ready:"):
		taskID = strings.TrimPrefix(notificationID, "ready:")
		targetTab = sideTabBoard
	}
	if taskID == "" {
		if len(w.uiAttentionQueue) > 0 {
			w.jumpToAttention(w.uiAttentionQueue[0])
		}
		return
	}
	for _, item := range w.uiAttentionQueue {
		if item.TaskID == taskID {
			w.jumpToAttention(item)
			return
		}
	}
	w.page = pageWorkbench
	w.sideTab = targetTab
	w.boardScroll.Y = 0
	w.focusedWorkerID = ""
	w.inspectorOverride[taskID] = true
	w.selectTask(taskID)
	w.requestRedraw()
}

func (w *Workbench) pickProjectDir(current string) (string, error) {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Title: "选择项目目录", DefaultPath: current, ButtonLabel: "选择项目", Directory: true,
	})
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return paths[0], nil
}

var (
	welcomeIconOnce   sync.Once
	welcomeIconBitmap *ui.Bitmap
)

func loadWelcomeIconBitmap() *ui.Bitmap {
	welcomeIconOnce.Do(func() {
		if len(embeddedAppIconPNG) == 0 {
			return
		}
		if bm, err := ui.DecodeBitmap(embeddedAppIconPNG); err == nil {
			welcomeIconBitmap = bm
		}
	})
	return welcomeIconBitmap
}

func (w *Workbench) renderWelcome(c *ui.Context) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	bar := c.TitleBar()
	ui.Column(c).Fill().Children(func() {
		ui.Box(c).Height(max(bar.Height, 36)).FillWidth().DragWindow()
		ui.Column(c).Grow(1).FillWidth().Padding(32).AlignItems(ui.Center).Justify(ui.Center).Gap(16).Children(func() {
			if bm := loadWelcomeIconBitmap(); bm != nil {
				ui.Image(c, bm).Size(76, 76)
			} else {
				ui.Box(c).Size(64, 64).Radius(16).Background(p.AccentTint).Border(1, p.Hairline).
					AlignItems(ui.Center).Justify(ui.Center).Children(func() {
					ui.Icon(c, iconSpark).FontSize(28).TextColor(t.Accent)
				})
			}
			ui.Column(c).AlignItems(ui.Center).Gap(6).Children(func() {
				ui.Text(c, "Swarx").FontSize(24).FontWeight(700).TextColor(t.Text)
				ui.Text(c, "本地多智能体协同工作台").FontSize(13).TextColor(t.TextMuted)
			})
			if ui.PrimaryButton(c.Key("start"), "新对话").Padding(8, 24).FontSize(13).Clicked() {
				w.openConversationComposer("")
			}
			ui.Text(c, "⌘N 新对话 · ⌘K 命令面板 · ⌘, 设置").FontSize(11).TextColor(t.TextMuted)
		})
	})
}

func (w *Workbench) leadLaunchAction() (terminalAction, string) {
	if w.uiSnap == nil || w.uiSnap.Task.Status.Terminal() {
		return findTerminal, ""
	}
	snap := *w.uiSnap
	owner := snap.Task.LeadOwner
	if ownerID, hosted := strings.CutPrefix(owner, "pty:"); hosted {
		for _, session := range w.uiSessions {
			if session.ID == ownerID && session.Status == protocol.PTYRunning {
				return findTerminal, ""
			}
		}
		if canResumeTask(snap) {
			return resumeTerminal, "恢复并接管"
		}
	}
	if canStartAutomaticLead(snap.Task) {
		if owner == "" {
			return startLeadTerminal, "启动自动接续"
		}
		return startLeadTerminal, "接管并自动接续"
	}
	return findTerminal, ""
}

func (w *Workbench) requestLeadLaunch(taskID, owner string, action terminalAction, label string) {
	launch := func() {
		w.runAction(func(ctx context.Context) {
			if err := w.connectTaskTerminal(ctx, taskID, action, &owner); err != nil {
				w.setNotice(fmt.Sprintf("%s失败：%v", label, err))
			}
			_ = w.RefreshTask(ctx, taskID)
		})
	}
	if owner == "" {
		launch()
		return
	}
	w.openConfirmDialog("接管任务负责人？", "此任务已记录负责人。接管后，原负责人将无法继续派工、发帖或结单。", "取消", label, launch)
}

func (w *Workbench) resumeBoundSession(taskID string) {
	if w.uiTerm != nil {
		w.focusTerminal = true
		w.requestRedraw()
		return
	}
	w.runAction(func(ctx context.Context) {
		if err := w.ResumeAndAttachPTY(ctx, taskID); err != nil && agyHistoryConflict(err) == nil {
			w.setNotice(fmt.Sprintf("恢复会话失败：%v", err))
		}
	})
}

func (w *Workbench) openTerminal(taskID string, action terminalAction) {
	if w.uiTerm != nil {
		w.focusTerminal = true
		w.requestRedraw()
		return
	}
	w.runAction(func(ctx context.Context) {
		if err := w.connectTaskTerminal(ctx, taskID, action, nil); err != nil {
			w.setNotice(fmt.Sprintf("打开终端失败：%v", err))
		}
	})
}

func (w *Workbench) clearSessionBinding(taskID string) {
	if strings.TrimSpace(taskID) == "" {
		return
	}
	w.runAction(func(ctx context.Context) {
		if err := w.client.ClearTaskSessionBinding(ctx, taskID); err != nil {
			w.setNotice(fmt.Sprintf("清除会话绑定失败：%v", err))
			return
		}
		_ = w.RefreshTask(ctx, taskID)
		w.setNotice("已清除会话绑定")
	})
}

func (s *workbenchStore) rememberTask(task protocol.Task) {
	defer s.bump()
	for i, known := range s.tasks {
		if known.ID == task.ID {
			s.tasks[i] = task
			return
		}
	}
	s.tasks = append([]protocol.Task{task}, s.tasks...)
}

// The task already exists when this runs. A terminal failure stays on that
// task so the user can retry opening the terminal without creating another task.
func (w *Workbench) openCreatedTask(ctx context.Context, task protocol.Task) error {
	w.mu.Lock()
	w.store.activeTaskID = task.ID
	w.store.rememberTask(task)
	w.mu.Unlock()
	if err := w.RefreshTask(ctx, task.ID); err != nil {
		return fmt.Errorf("读取对话失败：%w", err)
	}
	return w.StartAndAttachPTY(ctx, task.ID)
}
