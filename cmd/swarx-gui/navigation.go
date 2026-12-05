package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/egoist/mygo"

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
			Parent: parent, Title: "选择项目目录", DefaultPath: current, ButtonLabel: "选择项目", Directory: true, CreateDirectories: true,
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

func (w *Workbench) chooseProject() {
	w.pickProjectDir(w.activeWorkspacePath(), func(path string, err error) {
		if err != nil {
			w.setNotice(fmt.Sprintf("选择项目目录失败：%v", err))
			return
		}
		w.addProject(path)
	})
}

func (w *Workbench) addProject(path string) {
	w.runAction(func(ctx context.Context) {
		ws, err := w.client.EnsureWorkspace(ctx, path)
		if err != nil {
			w.setNotice(fmt.Sprintf("新建项目失败：%v", err))
			return
		}
		if _, _, _, err := w.refreshTaskList(ctx); err != nil {
			w.setNotice(fmt.Sprintf("项目已添加，刷新侧栏失败：%v", err))
			return
		}
		w.postUI(func() {
			w.selectedWorkspace = ws.RootPath
			delete(w.collapsedProjects, railProjectKey(ws.ID, ws.RootPath, ws.ProjectPath))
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
