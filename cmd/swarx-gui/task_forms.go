package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

// taskComposer is owned by the UI thread. While a request is in flight its
// inputs are disabled and the request uses a copy of the submitted values.
type taskComposer struct {
	workspace  string
	lead       string
	automation string
	goal       string

	taskID        string
	name          string
	role          protocol.WorkerRole
	profileChoice string
	brief         string

	busy  bool
	issue string
}

func (w *Workbench) openTaskComposer() {
	if w.taskComposer.busy || w.page == pageNewTask {
		return
	}
	w.cmdPalette.open = false
	w.policyPopoverOpen = false
	workspace := w.workspaceDir
	if w.uiSnap != nil {
		workspace = w.uiSnap.Workspace.RootPath
	} else if len(w.uiRecentWorkspaces) > 0 && workspace == "" {
		workspace = w.uiRecentWorkspaces[0]
	}
	workspace, _ = projectDirectory(workspace)
	w.taskComposer = taskComposer{
		workspace:  workspace,
		lead:       protocol.AgentAntigravity,
		automation: "auto",
	}
	w.page = pageNewTask
}

func (w *Workbench) renderTaskComposer(c *ui.Context) {
	draft := &w.taskComposer
	t := c.Theme()
	c = c.Key("new-task")
	if draft.automation == "" {
		draft.automation = "auto"
	}
	renderComposer(c, "开始任务", func() {
		ui.Text(c, "项目目录").Bold()
		ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
			ui.TextInput(c.Key("workspace"), &draft.workspace).Label("项目目录路径").
				Placeholder("输入绝对路径或选择目录").Disabled(draft.busy).Grow(1)
			if ui.Button(c.Key("choose"), "选择目录").Disabled(draft.busy).Clicked() {
				path, err := w.pickProjectDir(draft.workspace)
				if err != nil {
					draft.issue = fmt.Sprintf("选择项目目录失败：%v", err)
				} else if path != "" {
					draft.workspace = path
					draft.issue = ""
				}
				w.requestRedraw()
			}
		})
		if len(w.uiRecentWorkspaces) > 0 {
			ui.Row(c).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
				ui.Text(c, "最近目录:").FontSize(11).TextColor(t.TextMuted)
				for i, dir := range w.uiRecentWorkspaces {
					d := dir
					if ui.Button(c.Key(fmt.Sprintf("recent-%d", i)), filepath.Base(d)).
						Label("使用目录 " + d).Padding(2, 6).FontSize(11).Disabled(draft.busy).Clicked() {
						draft.workspace = d
						draft.issue = ""
					}
				}
			})
		}

		ui.Text(c, "负责人 / 启动命令").Bold().Margin(4, 0, 0, 0)
		ui.Row(c.Key("lead")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
			for i, item := range w.composerLeadPresets() {
				p := item
				btn := ui.Button(c.Key(fmt.Sprintf("lead-preset-%d", i)), p.label).
					Label(p.label).Padding(3, 8).FontSize(11).Disabled(draft.busy)
				if strings.EqualFold(strings.TrimSpace(draft.lead), p.agent) {
					btn.Border(1.5, t.Accent).Background(t.Surface)
				}
				if btn.Clicked() {
					draft.lead = p.agent
					draft.issue = ""
				}
			}
		})
		ui.TextInput(c.Key("lead-custom"), &draft.lead).
			Label("负责人命令或名称").
			Placeholder("输入任意 CLI / 启动命令，例如 codex、agy、claude、shell").
			Disabled(draft.busy).FillWidth()

		ui.Text(c, "协作流畅度").Bold().Margin(4, 0, 0, 0)
		ui.RadioGroup(c.Key("automation"), func() {
			ui.Radio(c.Key("auto"), &draft.automation, "auto", "自动推进（推荐）").Disabled(draft.busy)
			ui.Radio(c.Key("always"), &draft.automation, "always", "全速持续同意").Disabled(draft.busy)
			ui.Radio(c.Key("manual"), &draft.automation, "manual", "手动把关").Disabled(draft.busy)
		}).Label("协作流畅度").Row().Gap(12)
		switch draft.automation {
		case "always":
			ui.Text(c, "非红线权限自动放行 + 验证通过自动合入（红线命令仍由你确认）。").FontSize(11).TextColor(t.TextMuted).Wrap()
		case "manual":
			ui.Text(c, "越界权限与分支合入均由你手动确认，强控制感。").FontSize(11).TextColor(t.TextMuted).Wrap()
		default:
			ui.Text(c, "委托负责人审批常规操作 + 验证通过自动合入（高流畅度，负责人不重复反问）。").FontSize(11).TextColor(t.TextMuted).Wrap()
		}

		ui.Text(c, "任务目标（选填）").Bold().Margin(4, 0, 0, 0)
		ui.TextArea(c.Key("goal"), &draft.goal).Label("填写任务目标").
			Placeholder("留空直接打开干净交互终端；填写则自动附带任务目标启动").Disabled(draft.busy).FillWidth().Height(96)

		w.renderComposerActions(c, "创建并打开会话", "正在创建任务…", false, w.submitTaskComposer)
	})
}

func formatAgentName(agent string) string {
	switch strings.ToLower(strings.TrimSpace(agent)) {
	case protocol.AgentAntigravity, "antigravity":
		return "Antigravity"
	case protocol.AgentCodex, "codex-acp":
		return "Codex"
	case "shell", "终端":
		return "Shell"
	case "claude":
		return "Claude"
	case "pi":
		return "Pi"
	default:
		fields := strings.Fields(strings.TrimSpace(agent))
		if len(fields) == 0 {
			return agent
		}
		return filepath.Base(fields[0])
	}
}

type leadPresetOption struct {
	agent string
	label string
}

func (w *Workbench) composerLeadPresets() []leadPresetOption {
	presets := []leadPresetOption{
		{agent: protocol.AgentAntigravity, label: "Antigravity"},
		{agent: protocol.AgentCodex, label: "Codex"},
	}
	seen := map[string]bool{
		protocol.AgentAntigravity: true,
		protocol.AgentCodex:       true,
	}
	for _, cand := range w.uiCandidates {
		if !cand.Installed || cand.Agent == "" {
			continue
		}
		key := strings.ToLower(cand.Agent)
		if seen[key] {
			continue
		}
		seen[key] = true
		presets = append(presets, leadPresetOption{
			agent: cand.Agent,
			label: formatAgentName(cand.Agent),
		})
	}
	presets = append(presets, leadPresetOption{agent: "shell", label: "Shell"})
	return presets
}

func defaultSessionTitle(workspace, leadAgent, leadProfile string) string {
	label := formatAgentName(leadAgent)
	if strings.TrimSpace(leadProfile) != "" {
		label = strings.TrimSpace(leadProfile)
	}
	base := filepath.Base(workspace)
	if base == "" || base == "." || base == string(filepath.Separator) {
		return label
	}
	return fmt.Sprintf("%s · %s", label, base)
}

func (w *Workbench) quickLaunchSelected(workspacePath string) {
	leadAgent, leadProfile, err := w.resolveLaunchTarget()
	if err != nil {
		w.setNotice(err.Error())
		return
	}
	w.quickLaunchSessionWithProfile(workspacePath, leadAgent, leadProfile)
}

func (w *Workbench) quickLaunchSession(workspacePath, leadAgent string) {
	w.quickLaunchSessionWithProfile(workspacePath, leadAgent, "")
}

func (w *Workbench) quickLaunchSessionWithProfile(workspacePath, leadAgent, leadProfile string) {
	if w.quickLaunchBusy {
		return
	}
	dir := strings.TrimSpace(workspacePath)
	if dir == "" {
		dir = w.activeWorkspacePath()
	}
	checkedDir, err := projectDirectory(dir)
	if err != nil {
		picked, pickErr := w.pickProjectDir("")
		if pickErr != nil || picked == "" {
			w.openTaskComposer()
			w.taskComposer.lead = leadAgent
			if pickErr != nil {
				w.taskComposer.issue = fmt.Sprintf("选择项目目录失败：%v", pickErr)
			} else {
				w.taskComposer.issue = "请先选择项目目录"
			}
			return
		}
		checkedDir, err = projectDirectory(picked)
		if err != nil {
			w.setNotice(err.Error())
			return
		}
	}

	w.selectedWorkspace = checkedDir
	w.quickLaunchBusy = true
	title := defaultSessionTitle(checkedDir, leadAgent, leadProfile)
	w.setStatusHint(fmt.Sprintf("正在打开 %s 终端…", title))
	req := protocol.CreateTaskRequest{
		WorkspacePath:    checkedDir,
		Title:            title,
		Goal:             "",
		LeadAgent:        strings.TrimSpace(leadAgent),
		LeadProfile:      strings.TrimSpace(leadProfile),
		LeadApprovalMode: protocol.ApprovalLeadDelegated,
		AllowLeadMerge:   true,
	}
	w.runAction(func(ctx context.Context) {
		created, err := w.client.CreateTask(ctx, req)
		var launchErr error
		if err == nil {
			launchErr = w.openCreatedTask(ctx, created.Task)
		}
		w.postUI(func() {
			w.quickLaunchBusy = false
			if err != nil {
				w.setNotice(fmt.Sprintf("启动会话失败：%v", err))
				return
			}
			w.page = pageWorkbench
			w.focusedWorkerID = ""
			if launchErr != nil {
				w.setNotice(fmt.Sprintf("会话已创建，终端未能打开：%v", launchErr))
			} else {
				w.setStatusHint("已启动会话：" + created.Task.Title)
			}
		})
	})
}

func (w *Workbench) submitTaskComposer() {
	draft := &w.taskComposer
	if draft.busy {
		return
	}
	req, err := draft.newTaskRequest()
	if err != nil {
		draft.issue = err.Error()
		return
	}
	draft.busy = true
	draft.issue = ""
	w.runAction(func(ctx context.Context) {
		created, err := w.client.CreateTask(ctx, req)
		if err != nil {
			w.postUI(func() {
				draft.busy = false
				draft.issue = fmt.Sprintf("创建任务失败：%v", err)
			})
			return
		}
		launchErr := w.openCreatedTask(ctx, created.Task)
		w.postUI(func() {
			draft.busy = false
			w.closePage()
			if launchErr != nil {
				w.setNotice(fmt.Sprintf("任务已创建，负责人会话未能打开：%v", launchErr))
			}
		})
	})
}

func (draft *taskComposer) newTaskRequest() (protocol.CreateTaskRequest, error) {
	workspace, err := projectDirectory(draft.workspace)
	if err != nil {
		return protocol.CreateTaskRequest{}, err
	}
	lead := strings.TrimSpace(draft.lead)
	if lead == "" {
		return protocol.CreateTaskRequest{}, errors.New("请选择或输入负责人命令")
	}
	goal := strings.TrimSpace(draft.goal)
	var title string
	if goal == "" {
		title = defaultSessionTitle(workspace, lead, "")
	} else {
		firstLine, _, _ := strings.Cut(goal, "\n")
		titleRunes := []rune(strings.TrimSpace(firstLine))
		if len(titleRunes) > 48 {
			title = string(titleRunes[:47]) + "…"
		} else {
			title = string(titleRunes)
		}
	}
	approvalMode := protocol.ApprovalLeadDelegated
	allowLeadMerge := true
	switch draft.automation {
	case "always":
		approvalMode = protocol.ApprovalAlwaysAllow
		allowLeadMerge = true
	case "manual":
		approvalMode = protocol.ApprovalManual
		allowLeadMerge = false
	}
	return protocol.CreateTaskRequest{
		WorkspacePath:    workspace,
		Title:            title,
		Goal:             goal,
		LeadAgent:        lead,
		LeadApprovalMode: approvalMode,
		AllowLeadMerge:   allowLeadMerge,
	}, nil
}

func projectDirectory(input string) (string, error) {
	path := strings.TrimSpace(input)
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("无法展开用户目录：%w", err)
		}
		path = filepath.Join(home, rest)
	}
	if !filepath.IsAbs(path) {
		return "", errors.New("请选择项目目录或输入绝对路径")
	}
	path = filepath.Clean(path)
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("无法打开项目目录：%w", err)
	}
	if !info.IsDir() {
		return "", errors.New("所选路径应为目录")
	}
	return path, nil
}

func (w *Workbench) openMemberComposer() {
	if w.taskComposer.busy || w.page == pageMember || w.uiSnap == nil || w.uiSnap.Task.Status.Terminal() {
		return
	}
	w.cmdPalette.open = false
	w.policyPopoverOpen = false
	task := w.uiSnap.Task
	w.taskComposer = taskComposer{taskID: task.ID, role: protocol.RoleGeneral}
	w.page = pageMember
	w.refreshMemberProfiles(task.ID)
}

func (w *Workbench) refreshMemberProfiles(taskID string) {
	w.runAction(func(ctx context.Context) {
		_ = w.RefreshTask(ctx, taskID)
	})
}

func (w *Workbench) renderMemberComposer(c *ui.Context) {
	draft := &w.taskComposer
	c = c.Key("new-member")
	renderComposer(c, "派出成员", func() {
		if w.uiSnap == nil || w.uiSnap.Task.ID != draft.taskID || w.uiSnap.Task.Status.Terminal() {
			ui.Text(c, "当前任务已切换或结束").TextColor(c.Theme().TextMuted)
			w.renderComposerActions(c, "确认派出", "正在派出成员…", true, w.submitMemberComposer)
			return
		}
		snap := w.uiSnap
		ui.Text(c, snap.Task.Title).TextColor(c.Theme().TextMuted).Wrap()

		ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
			ui.Text(c, "成员预设").Bold().Grow(1)
			if ui.Button(c.Key("settings"), "管理预设").Disabled(draft.busy).Clicked() {
				w.showProfiles(snap.Workspace.RootPath, snap.Task.LeadAgent)
			}
		})

		profiles := availableMemberProfiles(w.uiProfiles)
		if w.uiProfilesError != "" {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "加载成员预设失败："+w.uiProfilesError).TextColor(c.Theme().Danger).Wrap().Grow(1)
				if ui.Button(c.Key("reload-profiles"), "重试").Disabled(draft.busy).Clicked() {
					w.refreshMemberProfiles(draft.taskID)
				}
			})
		} else if !w.uiProfilesLoaded {
			ui.Text(c, "正在加载本任务的成员预设…").TextColor(c.Theme().TextMuted)
		} else if len(profiles) == 0 {
			ui.Text(c, "本任务暂无可用的授权预设。可在管理预设中检查授权和驱动状态。").TextColor(c.Theme().TextMuted).Wrap()
		} else {
			renderMemberProfile(c, draft, profiles)
		}

		ui.Text(c, "成员名").Bold().Margin(6, 0, 0, 0)
		ui.TextInput(c.Key("name"), &draft.name).Label("填写成员名").
			Placeholder("例如，导出验证").Disabled(draft.busy).FillWidth()

		ui.Text(c, "角色").Bold().Margin(6, 0, 0, 0)
		ui.RadioGroup(c.Key("role"), func() {
			ui.Radio(c.Key("general"), &draft.role, protocol.RoleGeneral, "通用").Disabled(draft.busy)
			ui.Radio(c.Key("fixer"), &draft.role, protocol.RoleFixer, "修复").Disabled(draft.busy)
			ui.Radio(c.Key("verifier"), &draft.role, protocol.RoleVerifier, "验证").Disabled(draft.busy)
		}).Label("角色").Row().Gap(16)

		ui.Text(c, "具体分工").Bold().Margin(6, 0, 0, 0)
		ui.TextArea(c.Key("brief"), &draft.brief).Label("填写具体分工").
			Placeholder("说明成员负责什么，以及需要交付的结果").Disabled(draft.busy).FillWidth().Height(96)

		blocked := !w.uiProfilesLoaded || w.uiProfilesError != "" || len(profiles) == 0
		w.renderComposerActions(c, "确认派出", "正在派出成员…", blocked, w.submitMemberComposer)
	})
}

func availableMemberProfiles(profiles []protocol.ProfileView) []protocol.ProfileView {
	var available []protocol.ProfileView
	for _, p := range profiles {
		if p.Available && p.ID != "" && supportedMemberAgent(p.Agent) {
			available = append(available, p)
		}
	}
	return available
}

func renderMemberProfile(c *ui.Context, draft *taskComposer, profiles []protocol.ProfileView) {
	// UI labels include the provider, while the request carries the exact ID.
	selected := false
	options := make([]string, 0, len(profiles))
	for _, p := range profiles {
		label := memberProfileLabel(p)
		options = append(options, label)
		selected = selected || label == draft.profileChoice
	}
	if !selected {
		draft.profileChoice = "选择授权预设"
		if len(profiles) == 1 {
			draft.profileChoice = options[0]
		}
	}
	ui.Select(c.Key("profile"), &draft.profileChoice, options).Label("选择成员预设").Disabled(draft.busy).FillWidth()
	for i, label := range options {
		if label == draft.profileChoice {
			purpose := profiles[i].BestFor
			if purpose == "" {
				purpose = "未配置用途说明"
			}
			ui.Text(c, purpose).TextColor(c.Theme().TextMuted).Wrap()
			break
		}
	}
}

func memberProfileLabel(profile protocol.ProfileView) string {
	agent := profile.Agent
	switch agent {
	case protocol.AgentAntigravity:
		agent = "Antigravity"
	case protocol.AgentCodex:
		agent = "Codex"
	}
	return fmt.Sprintf("%s · %s", profile.ID, agent)
}

func (w *Workbench) submitMemberComposer() {
	draft := &w.taskComposer
	if draft.busy || w.uiSnap == nil || w.uiSnap.Task.ID != draft.taskID || w.uiSnap.Task.Status.Terminal() ||
		!w.uiProfilesLoaded || w.uiProfilesError != "" {
		return
	}
	req, err := draft.spawnWorkerRequest(w.uiProfiles)
	if err != nil {
		draft.issue = err.Error()
		return
	}
	draft.busy = true
	draft.issue = ""
	taskID := draft.taskID
	w.runAction(func(ctx context.Context) {
		spawned, err := w.client.SpawnWorker(ctx, taskID, req)
		refreshErr := w.RefreshTask(ctx, taskID)
		w.postUI(func() {
			draft.busy = false
			if err != nil {
				draft.issue = fmt.Sprintf("派出成员失败：%v", err)
				return
			}
			w.closePage()
			if refreshErr != nil {
				w.setNotice(fmt.Sprintf("已派出成员 %s，刷新任务失败：%v", spawned.Worker.Name, refreshErr))
			} else {
				w.setNotice("已派出成员 " + spawned.Worker.Name)
			}
		})
	})
}

func (draft *taskComposer) spawnWorkerRequest(profiles []protocol.ProfileView) (protocol.SpawnWorkerRequest, error) {
	var profileID string
	for _, p := range profiles {
		if p.Available && memberProfileLabel(p) == draft.profileChoice {
			profileID = p.ID
			break
		}
	}
	if profileID == "" {
		return protocol.SpawnWorkerRequest{}, errors.New("请选择本任务可用的授权预设")
	}
	name := strings.TrimSpace(draft.name)
	if name == "" {
		return protocol.SpawnWorkerRequest{}, errors.New("请输入成员名")
	}
	if !draft.role.Valid() {
		return protocol.SpawnWorkerRequest{}, errors.New("请选择成员角色")
	}
	brief := strings.TrimSpace(draft.brief)
	if brief == "" {
		return protocol.SpawnWorkerRequest{}, errors.New("请输入具体分工")
	}
	return protocol.SpawnWorkerRequest{
		Name: name, Role: draft.role, ProfileID: profileID, Brief: brief,
	}, nil
}

func renderComposer(c *ui.Context, title string, form func()) {
	ui.Scroll(c).MaxHeight(680).FillWidth().Children(func() {
		ui.Column(c).FillWidth().AlignItems(ui.Center).Padding(12, 16).Children(func() {
			ui.Column(c).FillWidth().MaxWidth(580).MinWidth(440).Gap(8).Children(func() {
				ui.Text(c, title).Bold().FontSize(18).Margin(0, 0, 4, 0)
				form()
			})
		})
	})
}

func (w *Workbench) renderComposerActions(c *ui.Context, label, busyLabel string, blocked bool, submit func()) {
	draft := &w.taskComposer
	if draft.issue != "" {
		ui.Text(c, draft.issue).TextColor(c.Theme().Danger).Wrap()
	}
	if draft.busy {
		label = busyLabel
	}
	ui.Row(c).Gap(8).Justify(ui.End).FillWidth().Margin(8, 0, 0, 0).Children(func() {
		if ui.Button(c.Key("cancel"), "返回").Disabled(draft.busy).Clicked() {
			w.closePage()
		}
		if ui.PrimaryButton(c.Key("submit"), label).Disabled(draft.busy || blocked).Clicked() {
			submit()
		}
	})
}
