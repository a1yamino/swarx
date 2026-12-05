package main

import (
	"context"
	"path/filepath"
	"slices"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

type projectDiffState struct {
	workspace protocol.Workspace
	response  *protocol.WorkspaceDiffResponse
	err       error
}

func (w *Workbench) inspectorWorkspace() protocol.Workspace {
	if tab := w.activeAgentTab(); tab != nil {
		if i := slices.IndexFunc(w.uiWorkspaces, func(ws protocol.Workspace) bool { return ws.ID == tab.WorkspaceID }); i >= 0 {
			return w.uiWorkspaces[i]
		}
		return protocol.Workspace{}
	}
	if w.uiTaskID != "" {
		for _, task := range w.uiTasks {
			if task.ID == w.uiTaskID {
				for _, ws := range w.uiWorkspaces {
					if ws.ID == task.WorkspaceID {
						return ws
					}
				}
				break
			}
		}
		if w.uiSnap != nil && w.uiSnap.Task.ID == w.uiTaskID {
			return w.uiSnap.Workspace
		}
		return protocol.Workspace{}
	}
	for _, dir := range []string{w.selectedWorkspace, w.workspaceDir} {
		if dir == "" {
			continue
		}
		if i := slices.IndexFunc(w.uiWorkspaces, func(ws protocol.Workspace) bool { return ws.RootPath == dir }); i >= 0 {
			return w.uiWorkspaces[i]
		}
	}
	if len(w.uiWorkspaces) == 1 {
		return w.uiWorkspaces[0]
	}
	return protocol.Workspace{}
}

func (w *Workbench) syncProjectDiff(visible bool) {
	var workspace protocol.Workspace
	if visible {
		workspace = w.inspectorWorkspace()
	}
	if current := w.projectDiff; current != nil {
		if current.workspace.ID == workspace.ID && current.workspace.RootPath == workspace.RootPath {
			return
		}
		w.projectDiff = nil
		w.diffRawPatch = ""
	}
	if workspace.ID != "" {
		w.refreshProjectDiff(workspace)
	}
}

func (w *Workbench) refreshProjectDiff(workspace protocol.Workspace) {
	request := &projectDiffState{workspace: workspace}
	w.projectDiff = request
	w.runAction(func(ctx context.Context) {
		response, err := w.client.WorkspaceDiff(ctx, workspace.ID)
		w.postUI(func() {
			if w.projectDiff == request {
				request.response = response
				request.err = err
			}
		})
	})
}

func (w *Workbench) renderProjectPanel(c *ui.Context, p swarxPalette) {
	t := c.Theme()
	state := w.projectDiff
	ui.Column(c.Key("project-panel")).Fill().Background(p.InspectorBg).Children(func() {
		if w.sideTab == sideTabFiles {
			w.renderWorkspaceSwarmSwitcher(c, p)
			w.renderFileBrowser(c, p)
			return
		}
		swarxHeaderBar(c.Key("project-header"), p, func() {
			ui.Text(c, "改动").FontSize(12).FontWeight(600)
			ui.Spacer(c)
			if state == nil {
				return
			}
			dir := state.workspace.RootPath
			ui.Text(c, filepath.Base(dir)).FontSize(11).TextColor(t.TextMuted).SingleLine().TruncateMiddle().Tooltip(dir)
			if state.response != nil {
				w.renderFullDiffButton(c, p, state.response.Diff.Patch)
			}
			if swarxIconButton(c.Key("project-diff-refresh"), p, iconRefresh, 22, "刷新 Diff", false).
				Disabled(state.response == nil && state.err == nil).Clicked() {
				w.refreshProjectDiff(state.workspace)
				w.requestRedraw()
			}
		}).BorderWidth(0, 0, 1, 0).BorderColor(p.Hairline)
		w.renderWorkspaceSwarmSwitcher(c, p)
		switch {
		case state == nil:
			swarxEmptyState(c, p, iconFolder, "未选择项目", "选择一个项目目录，或打开该项目的终端。", nil)
		case state.err != nil:
			swarxEmptyState(c, p, iconTabDiff, "读取项目 Diff 失败", state.err.Error(), nil)
		case state.response == nil:
			ui.Row(c).Padding(10, 12).Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Spinner(c)
				ui.Text(c, "正在读取项目 Diff…").FontSize(11.5).TextColor(t.TextMuted)
			})
		case !state.response.IsGit:
			swarxEmptyState(c, p, iconGitBranch, "当前项目不是 Git 工作树", state.workspace.RootPath, nil)
		default:
			diff := state.response.Diff
			if len(diff.ChangedFiles) == 0 && diff.Patch == "" && diff.Stat == "" {
				swarxEmptyState(c, p, iconGitBranch, "工作树干净", "当前项目没有未提交的文件改动。", nil)
				return
			}
			w.renderDiffFileList(c.Key(state.workspace.ID), "workspace:"+state.workspace.ID, []protocol.BranchDiff{diff})
		}
	})
	w.renderFullDiff(c)
}
