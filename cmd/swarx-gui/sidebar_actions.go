package main

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func (w *Workbench) requestDeleteTask(vm railTaskVM) {
	message := fmt.Sprintf("将永久删除「%s」在 Swarx 中的对话记录。此操作无法撤销。", vm.Task.Title)
	w.openConfirmDialog("删除对话？", message, "取消", "删除对话", func() {
		w.runSidebarAction("删除对话", func(ctx context.Context) error {
			return w.client.DeleteTask(ctx, vm.Task.ID)
		})
	})
}

func (w *Workbench) requestDeleteWorkspace(workspaceID, path, label string) {
	if workspaceID == "" {
		w.setNotice("项目标识尚未载入，请刷新后重试")
		return
	}
	if path == "" {
		path = label
	}
	message := fmt.Sprintf("将永久删除「%s」在 Swarx 中的所有对话，包括已归档对话。磁盘上的项目文件和 Git 工作树会保留。此操作无法撤销。", path)
	w.openConfirmDialog("删除项目？", message, "取消", "删除项目", func() {
		w.runSidebarAction("删除项目", func(ctx context.Context) error {
			return w.client.DeleteWorkspace(ctx, workspaceID)
		})
	})
}

func (w *Workbench) changeTaskArchive(vm railTaskVM, archived bool) {
	action := "归档对话"
	if !archived {
		action = "恢复对话"
	}
	w.runSidebarAction(action, func(ctx context.Context) error {
		return w.client.SetTaskArchived(ctx, vm.Task.ID, archived)
	})
}

func (w *Workbench) requestDeleteAgentTab(tab protocol.AgentTab) {
	message := fmt.Sprintf("将关闭「%s」Agent 标签并移除其侧栏记录，原有 Swarm 协作历史保留。此操作无法撤销。", tab.Title)
	w.openConfirmDialog("关闭标签？", message, "取消", "关闭标签", func() {
		w.runAction(func(ctx context.Context) {
			if err := w.client.DeleteAgentTab(ctx, tab.ID); err != nil {
				w.setNotice(fmt.Sprintf("关闭标签失败：%v", err))
				return
			}
			w.mu.Lock()
			w.store.removeAgentTab(tab.ID)
			if w.store.activeTabID == tab.ID {
				w.store.activeTabID = ""
				if len(w.store.agentTabs) > 0 {
					w.store.activeTabID = w.store.agentTabs[0].ID
					w.store.activeTaskID = w.store.agentTabs[0].ActiveTaskID
				}
			}
			w.store.bump()
			w.mu.Unlock()
			_ = w.RefreshAll(ctx)
			w.setNotice("已关闭标签 " + tab.Title)
		})
	})
}

func (w *Workbench) createQuickAgentTab(wsPath, provider string) {
	wsPath = strings.TrimSpace(wsPath)
	if wsPath == "" {
		wsPath = w.activeWorkspacePath()
	}
	if wsPath == "" {
		w.openConversationComposer("")
		return
	}
	if provider == "" {
		provider = "shell"
	}
	title := formatAgentName(provider)
	count := 1
	w.mu.Lock()
	for _, tab := range w.store.agentTabs {
		if strings.EqualFold(tab.Provider, provider) && tab.Cwd == wsPath {
			count++
		}
	}
	w.mu.Unlock()
	if count > 1 {
		title = fmt.Sprintf("%s %d", title, count)
	}
	w.runAction(func(ctx context.Context) {
		tab, err := w.client.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{
			WorkspacePath: wsPath,
			Title:         title,
			Provider:      provider,
			Cwd:           wsPath,
		})
		if err != nil || tab == nil {
			w.setNotice(fmt.Sprintf("创建标签失败：%v", err))
			return
		}
		if err := w.startTabPTY(ctx, *tab, nil); err != nil {
			w.setNotice(fmt.Sprintf("已创建标签 %s，终端打开失败：%v", tab.Title, err))
			return
		}
		w.setNotice("已打开标签：" + tab.Title)
	})
}

func (w *Workbench) runSidebarAction(action string, write func(context.Context) error) {
	w.runAction(func(ctx context.Context) {
		w.mu.Lock()
		supported := w.store.daemonInfo.SidebarLifecycleSupported
		w.mu.Unlock()
		if !supported {
			health, err := w.client.Health(ctx)
			if err != nil {
				w.setNotice(fmt.Sprintf("%s失败：%v", action, err))
				return
			}
			if !health.SidebarLifecycleSupported {
				w.setNotice("当前守护进程版本较旧。请先结束运行中的终端和成员，再重启 swarxd。")
				return
			}
		}
		if err := write(ctx); err != nil {
			w.setNotice(fmt.Sprintf("%s失败：%v", action, err))
			return
		}
		if err := w.refreshSidebar(ctx); err != nil {
			w.setNotice(fmt.Sprintf("%s已完成，刷新对话列表失败：%v", action, err))
			return
		}
		w.setNotice(action + "已完成")
	})
}

// Read and apply the list in order so a slower refresh cannot republish deleted rows.
func (w *Workbench) refreshTaskList(ctx context.Context) (tasks []protocol.Task, selected string, changed bool, err error) {
	w.listMu.Lock()
	defer w.listMu.Unlock()
	resp, err := w.client.ListTasks(ctx, client.ListTasksFilter{IncludeWorkspaces: true})
	if err != nil {
		return nil, "", false, err
	}
	tasks = resp.Tasks
	w.mu.Lock()
	defer w.mu.Unlock()
	s := &w.store
	next := make(map[string]protocol.Task, len(tasks))
	for _, task := range tasks {
		next[task.ID] = task
	}
	active := s.activeTaskID
	target, keep := next[active]
	var workspaceID string
	for _, previous := range s.tasks {
		if previous.ID == active {
			workspaceID = previous.WorkspaceID
			if !previous.Archived && target.Archived {
				keep = false
			}
		}
		if task, exists := next[previous.ID]; exists {
			if snap, ok := s.snapshots[task.ID]; ok && snap.Task.Archived != task.Archived {
				snap.Task.Archived = task.Archived
				s.snapshots[task.ID] = snap
			}
		} else {
			s.forgetTask(previous.ID)
		}
	}
	selected = active
	if !keep {
		selected = ""
		for _, task := range tasks {
			if task.Archived {
				continue
			}
			if selected == "" {
				selected = task.ID
			}
			if task.WorkspaceID == workspaceID {
				selected = task.ID
				break
			}
		}
	}
	s.tasks = slices.Clone(tasks)
	s.workspaces = resp.Workspaces
	s.activeTaskID = selected
	s.listRevision++
	s.bump()
	return tasks, selected, selected != active, nil
}

func (s *workbenchStore) forgetTask(id string) {
	delete(s.snapshots, id)
	delete(s.boards, id)
	delete(s.inboxes, id)
	delete(s.diffs, id)
	delete(s.profiles, id)
	delete(s.activities, id)
	delete(s.escalations, id)
	delete(s.prevMode, id)
	delete(s.resumeAttempts, id)
}

func (w *Workbench) refreshSidebar(ctx context.Context) error {
	_, active, changed, err := w.refreshTaskList(ctx)
	if err != nil {
		return err
	}
	w.requestRedraw()
	if changed && active != "" {
		if err := w.RefreshTask(ctx, active); err == nil {
			_ = w.EnsurePTYAttached(ctx, active)
		}
	}
	return nil
}
