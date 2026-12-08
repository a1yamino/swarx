package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func (w *Workbench) requestDeleteAgentTab(tab protocol.AgentTab) {
	title := w.visibleTabTitle(tab)
	message := fmt.Sprintf("将从侧栏永久移除终端「%s」，保留 Swarm 协作历史。若终端仍有活跃作业，请先选择「结束终端」。", title)
	w.openConfirmDialog("移除终端？", message, "取消", "移除终端", func() {
		w.runAction(func(ctx context.Context) {
			if err := w.client.DeleteAgentTab(ctx, tab.ID); err != nil {
				w.setNotice(fmt.Sprintf("移除终端失败：%v", err))
				return
			}
			w.mutateStore(func() {
				w.store.removeAgentTab(tab.ID)
				if w.store.activeTabID == tab.ID {
					w.store.activeTabID = ""
					w.store.activeTaskID = ""
					for _, remaining := range w.store.agentTabs {
						if !remaining.Archived {
							w.store.activeTabID = remaining.ID
							w.store.activeTaskID = w.store.taskIDForTabLocked(remaining)
							break
						}
					}
				}
			})
			_ = w.RefreshAll(ctx)
			w.setNotice("已移除终端 " + title)
		})
	})
}

func (w *Workbench) retryTerminalRecovery(tabID string) {
	w.runAction(func(ctx context.Context) {
		if _, err := w.client.RetryAgentTabTerminal(ctx, tabID); err != nil {
			w.setNotice(fmt.Sprintf("重试终端恢复失败：%v", err))
		}
	})
}

func (w *Workbench) requestEndTerminal(tab protocol.AgentTab) {
	message := fmt.Sprintf("将结束「%s」中的进程，标签仍可在侧栏找到。", w.visibleTabTitle(tab))
	w.openConfirmDialog("结束终端？", message, "取消", "结束终端", func() {
		w.runAction(func(ctx context.Context) {
			updated, err := w.client.EndAgentTab(ctx, tab.ID)
			if err != nil {
				w.setNotice(fmt.Sprintf("结束终端失败：%v", err))
				return
			}
			w.mutateStore(func() { w.store.upsertAgentTab(*updated) })
			w.requestRedraw()
		})
	})
}

func (w *Workbench) openPlainTerminal(projectPath string) {
	wsPath, err := w.plainTerminalDirectory(projectPath)
	if err != nil {
		w.setNotice(fmt.Sprintf("打开终端失败：%v", err))
		return
	}
	w.cmdPalette.open = false
	w.policyPopoverOpen = false
	w.page = pageWorkbench
	w.requestRedraw()

	w.mu.Lock()
	start := len(w.pendingPlainTerminalDirs) == 0
	w.pendingPlainTerminalDirs = append(w.pendingPlainTerminalDirs, wsPath)
	w.mu.Unlock()
	if start {
		w.startNextPlainTerminal()
	}
}

func (w *Workbench) plainTerminalDirectory(projectPath string) (string, error) {
	if strings.TrimSpace(projectPath) != "" {
		return projectDirectory(projectPath)
	}
	var candidates []string
	if tab := w.activeAgentTab(); tab != nil {
		candidates = append(candidates, tab.Cwd)
		if ws, ok := w.workspaceByID(tab.WorkspaceID); ok {
			candidates = append(candidates, ws.RootPath)
		}
	}
	if w.uiSnap != nil {
		candidates = append(candidates, w.uiSnap.Workspace.RootPath)
	}
	for _, candidate := range append(candidates, w.selectedWorkspace, w.workspaceDir) {
		if dir, err := projectDirectory(candidate); err == nil {
			return dir, nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("无法获取用户主目录：%w", err)
	}
	return projectDirectory(home)
}

// Process one queued open at a time so successive opens reserve distinct titles
// and select their terminals in the order the user requested them.
func (w *Workbench) startNextPlainTerminal() {
	w.mu.Lock()
	wsPath := w.pendingPlainTerminalDirs[0]
	titles := make(map[string]bool)
	for _, tab := range w.store.agentTabs {
		if tab.Cwd == wsPath {
			titles[tab.Title] = true
			if tab.BaseTitle != "" {
				titles[tab.BaseTitle] = true
			}
		}
	}
	w.mu.Unlock()
	baseTitle := formatAgentName("shell")
	title := baseTitle
	for number := 2; titles[title]; number++ {
		title = fmt.Sprintf("%s %d", baseTitle, number)
	}

	w.runAction(func(ctx context.Context) {
		tab, err := w.createAndOpenAgentTab(ctx, protocol.CreateAgentTabRequest{
			WorkspacePath: wsPath,
			Title:         title,
			Provider:      "shell",
			Cwd:           wsPath,
		}, nil)
		if err != nil {
			if tab == nil {
				w.setNotice(fmt.Sprintf("打开终端失败：%v", err))
			} else {
				w.setNotice(fmt.Sprintf("已创建终端 %s，%v", tab.Title, err))
			}
		}
		if tab != nil {
			w.postUI(func() {
				w.mu.Lock()
				active := w.store.activeTabID == tab.ID
				w.mu.Unlock()
				if active {
					w.selectedWorkspace = wsPath
					w.resetTaskView()
					w.focusTerminal = w.page == pageWorkbench && !w.cmdPalette.open
				}
			})
		}

		w.mu.Lock()
		w.pendingPlainTerminalDirs[0] = ""
		w.pendingPlainTerminalDirs = w.pendingPlainTerminalDirs[1:]
		next := len(w.pendingPlainTerminalDirs) > 0
		w.mu.Unlock()
		if next {
			w.startNextPlainTerminal()
		}
	})
}

func (w *Workbench) createAndOpenAgentTab(ctx context.Context, req protocol.CreateAgentTabRequest, argv []string) (*protocol.AgentTab, error) {
	return w.createAndOpenAgentTabWithImport(ctx, req, argv, "")
}

func (w *Workbench) createAndOpenAgentTabWithImport(ctx context.Context, req protocol.CreateAgentTabRequest, argv []string, agyImportSourceID string) (*protocol.AgentTab, error) {
	tab, err := w.client.CreateAgentTab(ctx, req)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	workspaceKnown := slices.ContainsFunc(w.store.workspaces, func(ws protocol.Workspace) bool { return ws.ID == tab.WorkspaceID })
	w.mu.Unlock()
	var refreshErr error
	if !workspaceKnown {
		_, _, _, refreshErr = w.refreshTaskList(ctx)
	}
	if started, err := w.startTabPTYWithImport(ctx, *tab, argv, agyImportSourceID); err != nil {
		if started || protocol.IsCode(err, protocol.ErrTimeout) || protocol.IsCode(err, protocol.ErrDaemonUnavailable) {
			return tab, fmt.Errorf("终端打开失败：%w", err)
		}
		if cleanupErr := w.client.DeleteAgentTab(context.WithoutCancel(ctx), tab.ID); cleanupErr != nil {
			return tab, fmt.Errorf("终端启动失败（%w），清理空标签失败：%v", err, cleanupErr)
		}
		w.mutateStore(func() { w.store.removeAgentTab(tab.ID) })
		w.requestRedraw()
		return nil, fmt.Errorf("终端启动失败：%w", err)
	}
	if refreshErr != nil {
		return tab, fmt.Errorf("已打开终端，刷新项目列表失败：%w", refreshErr)
	}
	return tab, nil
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
	for _, previous := range s.tasks {
		if task, exists := next[previous.ID]; exists {
			if snap, ok := s.snapshots[task.ID]; ok && snap.Task.Archived != task.Archived {
				snap.Task.Archived = task.Archived
				s.snapshots[task.ID] = snap
			}
		} else {
			s.forgetTask(previous.ID)
		}
	}
	removedActiveTab := s.forgetTabsInDeletedWorkspaces(resp.Workspaces)
	s.tasks = slices.Clone(tasks)
	s.workspaces = resp.Workspaces
	s.setSessionBindings(resp.SessionBindings)
	if removedActiveTab {
		s.activeTabID = ""
		for _, tab := range s.agentTabs {
			if !tab.Archived {
				s.activeTabID = tab.ID
				break
			}
		}
	}
	selected = ""
	if s.activeTabID != "" {
		for _, tab := range s.agentTabs {
			if tab.ID == s.activeTabID {
				selected = s.taskIDForTabLocked(tab)
				break
			}
		}
	} else if s.reviewTaskID != "" {
		if _, exists := next[s.reviewTaskID]; exists {
			selected = s.reviewTaskID
		} else {
			s.reviewTaskID = ""
		}
	}
	s.activeTaskID = selected
	s.listRevision++
	s.bump()
	return tasks, selected, selected != active || removedActiveTab, nil
}

func (s *workbenchStore) forgetTabsInDeletedWorkspaces(workspaces []protocol.Workspace) bool {
	if len(s.agentTabs) == 0 || len(s.workspaces) == 0 {
		return false
	}
	removed := make(map[string]bool, len(s.workspaces))
	for _, ws := range s.workspaces {
		removed[ws.ID] = true
	}
	for _, ws := range workspaces {
		delete(removed, ws.ID)
	}
	if len(removed) == 0 {
		return false
	}
	// Unknown workspaces may belong to tabs received before the next list update.
	removedActive := false
	s.agentTabs = slices.DeleteFunc(s.agentTabs, func(tab protocol.AgentTab) bool {
		if !removed[tab.WorkspaceID] {
			return false
		}
		if s.activeTabID == tab.ID {
			s.activeTabID = ""
			removedActive = true
		}
		return true
	})
	return removedActive
}

func (s *workbenchStore) forgetTask(id string) {
	delete(s.snapshots, id)
	delete(s.sessionBindings, id)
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
	} else if changed {
		w.mu.Lock()
		tabID := w.store.activeTabID
		w.mu.Unlock()
		if tabID != "" {
			_ = w.EnsureTabPTYAttached(ctx, tabID)
		}
	}
	return nil
}
