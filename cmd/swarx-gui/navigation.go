package main

import (
	"context"
	"fmt"
	"path/filepath"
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

// notificationTaskID extracts the origin task ID encoded in a desktop notification ID.
func notificationTaskID(notificationID string) string {
	for _, prefix := range []string{"perm:", "clarify:", "rework:", "merge:", "ready:", "monitor:"} {
		if strings.HasPrefix(notificationID, prefix) {
			return strings.TrimPrefix(notificationID, prefix)
		}
	}
	return ""
}

// HandleNotificationClick routes desktop notification clicks directly to the
// originating task and target triage panel.
func (w *Workbench) HandleNotificationClick(notificationID string) {
	taskID := notificationTaskID(notificationID)
	targetTab := sideTabBoard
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

// Dialog.Open waits for the native panel. Return from the render callback
// before waiting so AppKit can present the sheet and finish the click.
func (w *Workbench) pickProjectDir(current string, complete func(string, error)) {
	if w.projectPickerOpen {
		return
	}
	parent := mygo.FocusedWindow()
	if parent == nil {
		complete("", fmt.Errorf("请先激活工作台窗口后重试"))
		return
	}
	page := w.page
	w.projectPickerOpen = true
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent: parent, Title: "选择项目目录", DefaultPath: current, ButtonLabel: "选择项目", Directory: true,
		})
		w.postUI(func() {
			w.projectPickerOpen = false
			if parent.IsDestroyed() || w.page != page {
				return
			}
			if err != nil {
				complete("", err)
			} else if len(paths) > 0 {
				complete(paths[0], nil)
			}
		})
	}()
}

func (w *Workbench) chooseTerminalDirectory() {
	w.pickProjectDir(w.activeWorkspacePath(), func(path string, err error) {
		if err != nil {
			w.setNotice(fmt.Sprintf("选择终端目录失败：%v", err))
			return
		}
		w.createQuickAgentTab(path, "shell")
	})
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
		ui.Box(c).Height(max(bar.Height, swarxHeaderHeight)).FillWidth().DragWindow()
		hero := ui.Column(c.Key("welcome-hero")).Grow(1).FillWidth().Padding(32).AlignItems(ui.Center).Justify(ui.Center).Gap(16)
		swarxApplyEnterPose(c, hero, ui.Pose{Y: 10, Fade: 1}, swarxSpringSmooth)
		hero.Children(func() {
			squircle := ui.Box(c.Key("welcome-mark")).Size(68, 68).Radius(18).
				AlignItems(ui.Center).Justify(ui.Center)
			swarxGlassSurface(c, squircle, p, 18)
			swarxApplyTilePose(c, squircle, true)
			squircle.Children(func() {
				ui.Icon(c, iconSwarxConstellation).FontSize(30).TextColor(t.Text)
			})
			ui.Column(c).AlignItems(ui.Center).Gap(5).Children(func() {
				ui.Text(c, "Swarx").FontSize(24).FontWeight(700).TextColor(t.Text)
				ui.Text(c, "本地多智能体协同工作台").FontSize(13).TextColor(t.TextMuted)
			})
			if len(w.uiRecentWorkspaces) > 0 {
				ui.Row(c).Gap(6).Wrap().AlignItems(ui.Center).Justify(ui.Center).Children(func() {
					limit := min(len(w.uiRecentWorkspaces), 4)
					for i := 0; i < limit; i++ {
						dir := w.uiRecentWorkspaces[i]
						chip, fg := swarxInteractiveChip(c.Key(fmt.Sprintf("welcome-ws-%d", i)), p, "打开目录 "+dir, false)
						chip.Padding(4, 10)
						chip.Children(func() {
							ui.Icon(c, iconFolder).FontSize(11).TextColor(t.TextMuted)
							ui.Text(c, filepath.Base(dir)).FontSize(11).SingleLine().TextColor(fg)
						})
						if chip.Clicked() {
							w.openConversationComposer(dir)
						}
					}
				})
			}
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				if swarxPrimaryButton(c.Key("start"), p, "新对话").Padding(8, 24).Radius(9).Clicked() {
					w.openConversationComposer("")
				}
				if swarxSecondaryButton(c.Key("start-terminal"), p, "新建终端", w.projectPickerOpen).Padding(8, 24).Radius(9).Clicked() {
					w.chooseTerminalDirectory()
				}
			})
			ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
				swarxKeycap(c, p, "⌘N")
				ui.Text(c, "新对话").FontSize(11).TextColor(t.TextMuted)
				swarxKeycap(c, p, "⌘K")
				ui.Text(c, "命令面板").FontSize(11).TextColor(t.TextMuted)
				swarxKeycap(c, p, "⌘,")
				ui.Text(c, "设置").FontSize(11).TextColor(t.TextMuted)
			})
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
	w.store.activeTabID = ""
	w.store.activeTaskID = task.ID
	w.store.rememberTask(task)
	w.mu.Unlock()
	if err := w.RefreshTask(ctx, task.ID); err != nil {
		return fmt.Errorf("读取对话失败：%w", err)
	}
	return w.StartAndAttachPTY(ctx, task.ID)
}
