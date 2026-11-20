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
	targetTab := sideTabStream

	switch {
	case strings.HasPrefix(notificationID, "perm:"):
		taskID = strings.TrimPrefix(notificationID, "perm:")
		targetTab = sideTabPermissions
	case strings.HasPrefix(notificationID, "clarify:"):
		taskID = strings.TrimPrefix(notificationID, "clarify:")
		targetTab = sideTabInbox
	case strings.HasPrefix(notificationID, "rework:"):
		taskID = strings.TrimPrefix(notificationID, "rework:")
		targetTab = sideTabActivity
	case strings.HasPrefix(notificationID, "merge:"):
		taskID = strings.TrimPrefix(notificationID, "merge:")
		targetTab = sideTabInbox
	case strings.HasPrefix(notificationID, "ready:"):
		taskID = strings.TrimPrefix(notificationID, "ready:")
		targetTab = sideTabStream
	case strings.HasPrefix(notificationID, "wait-perm-"):
		taskID = strings.TrimPrefix(notificationID, "wait-perm-")
		targetTab = sideTabPermissions
	case strings.HasPrefix(notificationID, "wait-clarify-"):
		taskID = strings.TrimPrefix(notificationID, "wait-clarify-")
		targetTab = sideTabInbox
	case strings.HasPrefix(notificationID, "wait-rework-"):
		taskID = strings.TrimPrefix(notificationID, "wait-rework-")
		targetTab = sideTabActivity
	case strings.HasPrefix(notificationID, "wait-merge-"):
		taskID = strings.TrimPrefix(notificationID, "wait-merge-")
		targetTab = sideTabInbox
	case strings.HasPrefix(notificationID, "wait-ready-"):
		taskID = strings.TrimPrefix(notificationID, "wait-ready-")
		targetTab = sideTabStream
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
	t := c.Theme()
	activeDir := w.activeWorkspacePath()
	ui.Column(c).Grow(1).FillWidth().AlignItems(ui.Center).Justify(ui.Center).Gap(12).Children(func() {
		ui.Text(c, "Swarx · 多 Agent 统一入口").Bold().FontSize(22)
		ui.Text(c, "支持任意 CLI / 成员预设 / 本地 Shell；先直开交互终端，需要协作时随时派出后台成员。").TextColor(t.TextMuted).Wrap()
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			dirText := "尚未选择项目目录（点击下方按钮可直接选目录启动）"
			if activeDir != "" {
				dirText = "当前目录: " + activeDir
			}
			ui.Text(c, dirText).FontSize(12).TextColor(t.TextMuted)
			if ui.Button(c.Key("welcome-pick"), "切换目录").Padding(2, 8).FontSize(11).Clicked() {
				if dir, err := w.pickProjectDir(activeDir); err == nil && dir != "" {
					w.selectedWorkspace = dir
					w.requestRedraw()
				}
			}
		})
		ui.Column(c.Key("welcome-launch-box")).MaxWidth(480).Gap(8).AlignItems(ui.Center).Children(func() {
			w.renderQuickLaunchControls(c, "welcome", activeDir, false)
			ui.Row(c).Gap(10).Wrap().Children(func() {
				if ui.Button(c.Key("start"), "开始任务").Clicked() {
					w.openTaskComposer()
				}
				if ui.Button(c.Key("profiles"), "成员配置").Clicked() {
					w.openWorkspaceProfiles()
				}
			})
		})
	})
}

func (w *Workbench) openLead(taskID string) {
	if w.uiTerm != nil {
		w.focusTerminal = true
		w.requestRedraw()
		return
	}
	w.runAction(func(ctx context.Context) {
		if err := w.ResumeAndAttachPTY(ctx, taskID); err != nil {
			w.setNotice(fmt.Sprintf("打开负责人会话失败：%v", err))
		}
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
		return fmt.Errorf("读取任务失败：%w", err)
	}
	return w.StartAndAttachPTY(ctx, task.ID)
}
