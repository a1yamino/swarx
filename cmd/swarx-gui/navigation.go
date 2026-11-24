package main

import (
	"context"
	"fmt"
	"strings"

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

func (w *Workbench) renderWelcome(c *ui.Context) {
	ui.Column(c).Grow(1).FillWidth().AlignItems(ui.Center).Justify(ui.Center).Gap(12).Children(func() {
		ui.Text(c, "Swarx").Bold().FontSize(22)
		if ui.PrimaryButton(c.Key("start"), "新对话").Clicked() {
			w.openConversationComposer("")
		}
	})
}

func (w *Workbench) openLead(taskID string) {
	if w.uiTerm != nil {
		w.focusTerminal = true
		w.requestRedraw()
		return
	}
	w.runAction(func(ctx context.Context) {
		if err := w.StartAndAttachPTY(ctx, taskID); err != nil {
			w.setNotice(fmt.Sprintf("打开终端失败：%v", err))
		}
	})
}

func (w *Workbench) resumeBoundSession(taskID string) {
	if w.uiTerm != nil {
		w.focusTerminal = true
		w.requestRedraw()
		return
	}
	w.runAction(func(ctx context.Context) {
		if err := w.ResumeAndAttachPTY(ctx, taskID); err != nil {
			w.setNotice(fmt.Sprintf("恢复会话失败：%v", err))
		}
	})
}

func (w *Workbench) openShell(taskID string) {
	if w.uiTerm != nil {
		w.focusTerminal = true
		w.requestRedraw()
		return
	}
	w.runAction(func(ctx context.Context) {
		if err := w.OpenShellAndAttachPTY(ctx, taskID); err != nil {
			w.setNotice(fmt.Sprintf("打开空 Shell 失败：%v", err))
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
// task so the user can retry opening its lead without creating another task.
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
