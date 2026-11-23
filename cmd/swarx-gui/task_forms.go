package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

// taskComposer is owned by the UI thread. While a request is in flight its
// inputs are disabled and the request uses a copy of the submitted values.
type taskComposer struct {
	workspace      string
	launchTarget   string
	launchProfiles *conversationProfiles

	taskID        string
	name          string
	role          protocol.WorkerRole
	profileChoice string
	brief         string

	busy  bool
	issue string
}

type conversationProfiles struct {
	project string
	items   []protocol.ProfileView
	loading bool
	err     error
}

func (w *Workbench) openConversationComposer(projectPath string) {
	if w.taskComposer.busy || w.page == pageNewTask {
		return
	}
	w.cmdPalette.open = false
	w.policyPopoverOpen = false
	if projectPath == "" {
		projectPath = w.activeWorkspacePath()
	}
	w.taskComposer = taskComposer{
		workspace:    projectPath,
		launchTarget: w.quickLaunchTarget,
	}
	w.page = pageNewTask
	w.refreshConversationProfiles()
	w.requestRedraw()
}

func (w *Workbench) refreshConversationProfiles() {
	draft := &w.taskComposer
	project, _ := projectDirectory(draft.workspace)
	if project == "" {
		draft.launchProfiles = nil
		return
	}
	if current := draft.launchProfiles; current != nil && current.project == project {
		return
	}
	loading := &conversationProfiles{project: project, loading: true}
	draft.launchProfiles = loading
	w.runAction(func(ctx context.Context) {
		profiles, err := w.client.ListProfiles(ctx, protocol.ListProfilesRequest{WorkspacePath: project})
		w.postUI(func() {
			if profiles != nil {
				loading.items = profiles.Profiles
			}
			loading.loading = false
			loading.err = err
		})
	})
}

func (w *Workbench) renderConversationComposer(c *ui.Context) {
	draft := &w.taskComposer
	c = c.Key("new-conversation")
	renderComposer(c, "新对话", func() {
		ui.Text(c, "项目目录").Bold()
		ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
			pathInput := ui.TextInput(c.Key("workspace"), &draft.workspace).Label("项目目录路径").
				Placeholder("输入绝对路径或选择目录").Disabled(draft.busy).Grow(1)
			if pathInput.Changed() {
				draft.issue = ""
				w.refreshConversationProfiles()
			}
			if ui.Button(c.Key("choose"), "选择目录").Disabled(draft.busy).Clicked() {
				path, err := w.pickProjectDir(draft.workspace)
				if err != nil {
					draft.issue = fmt.Sprintf("选择项目目录失败：%v", err)
				} else if path != "" {
					draft.workspace = path
					draft.issue = ""
					w.refreshConversationProfiles()
				}
				w.requestRedraw()
			}
		})
		if len(w.uiRecentWorkspaces) > 0 {
			ui.Row(c).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
				ui.Text(c, "最近目录").FontSize(11).TextColor(c.Theme().TextMuted)
				for i, dir := range w.uiRecentWorkspaces {
					if ui.Button(c.Key(fmt.Sprintf("recent-%d", i)), filepath.Base(dir)).
						Label("使用目录 "+dir).Padding(2, 6).FontSize(11).Disabled(draft.busy).Clicked() {
						draft.workspace = dir
						draft.issue = ""
						w.refreshConversationProfiles()
					}
				}
			})
		}

		ui.Text(c, "Agent").Bold().Margin(4, 0, 0, 0)
		options := w.conversationLaunchOptions()
		if draft.launchTarget == "" {
			draft.launchTarget = options[0]
		}
		if ui.Select(c.Key("target"), &draft.launchTarget, options).Label("选择 Agent").Disabled(draft.busy).FillWidth().Changed() {
			draft.issue = ""
		}
		waitingForPreset := false
		if profiles := draft.launchProfiles; profiles != nil {
			waitingForPreset = profiles.loading && strings.HasPrefix(draft.launchTarget, "预设: ")
			switch {
			case waitingForPreset:
				ui.Text(c, "正在加载项目预设…").TextColor(c.Theme().TextMuted)
			case profiles.err != nil:
				ui.Text(c, "加载 Agent 预设失败："+profiles.err.Error()).TextColor(c.Theme().Danger).Wrap()
			}
		}
		if draft.launchTarget == launchTargetCustom {
			input := ui.TextInput(c.Key("custom"), &w.quickLaunchCustomCmd).Label("自定义启动命令").
				Placeholder("输入命令或路径，例如 codex -m o3").Disabled(draft.busy).FillWidth()
			if input.Submitted() {
				w.submitConversationComposer()
			}
		}
		w.renderComposerActions(c, "开始对话", "正在打开对话…", waitingForPreset, w.submitConversationComposer)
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

const (
	launchTargetShell  = "终端: Shell"
	launchTargetCustom = "自定义命令…"
)

func (w *Workbench) conversationLaunchOptions() []string {
	options := []string{protocol.AgentCodex, protocol.AgentAntigravity}
	for _, candidate := range w.uiCandidates {
		if candidate.Installed && candidate.Agent != "" && !slices.Contains(options, candidate.Agent) {
			options = append(options, candidate.Agent)
		}
	}
	if profiles := w.taskComposer.launchProfiles; profiles != nil {
		for _, p := range profiles.items {
			if p.Available && p.ID != "" && p.ID != "self" {
				options = append(options, launchProfileLabel(p))
			}
		}
	}
	return append(options, launchTargetShell, launchTargetCustom)
}

func launchProfileLabel(p protocol.ProfileView) string {
	return fmt.Sprintf("预设: %s (%s)", p.ID, p.Agent)
}

func (w *Workbench) resolveConversationAgent() (agent, profile string, err error) {
	draft := &w.taskComposer
	switch draft.launchTarget {
	case launchTargetCustom:
		cmd := strings.TrimSpace(w.quickLaunchCustomCmd)
		if cmd == "" {
			return "", "", errors.New("请输入自定义启动命令")
		}
		return cmd, "", nil
	case launchTargetShell:
		return "shell", "", nil
	}
	if strings.HasPrefix(draft.launchTarget, "预设: ") {
		if profiles := draft.launchProfiles; profiles != nil {
			if profiles.loading {
				return "", "", errors.New("正在加载项目预设，请稍后重试")
			}
			for _, p := range profiles.items {
				if p.Available && launchProfileLabel(p) == draft.launchTarget {
					return p.Agent, p.ID, nil
				}
			}
		}
		return "", "", errors.New("请选择当前项目可用的 Agent")
	}
	if !slices.Contains(w.conversationLaunchOptions(), draft.launchTarget) {
		return "", "", errors.New("请选择可用的 Agent")
	}
	return draft.launchTarget, "", nil
}

func (w *Workbench) conversationTitle(project, agent, profile string) string {
	title := profile
	if title == "" {
		title = formatAgentName(agent)
	}
	titles := make(map[string]bool)
	for _, item := range w.uiRailTasks {
		if item.WorkspacePath == project {
			titles[item.Task.Title] = true
		}
	}
	candidate := title
	for number := 2; titles[candidate]; number++ {
		candidate = fmt.Sprintf("%s %d", title, number)
	}
	return candidate
}

func (w *Workbench) submitConversationComposer() {
	draft := &w.taskComposer
	if draft.busy {
		return
	}
	project, err := projectDirectory(draft.workspace)
	if err != nil {
		draft.issue = err.Error()
		return
	}
	agent, profile, err := w.resolveConversationAgent()
	if err != nil {
		draft.issue = err.Error()
		return
	}
	req := protocol.CreateTaskRequest{
		WorkspacePath:    project,
		Title:            w.conversationTitle(project, agent, profile),
		LeadAgent:        agent,
		LeadProfile:      profile,
		LeadApprovalMode: protocol.ApprovalLeadDelegated,
	}
	draft.busy = true
	draft.issue = ""
	w.quickLaunchTarget = draft.launchTarget
	w.runAction(func(ctx context.Context) {
		created, err := w.client.CreateTask(ctx, req)
		if err != nil {
			w.postUI(func() {
				draft.busy = false
				draft.issue = fmt.Sprintf("创建对话失败：%v", err)
			})
			return
		}
		launchErr := w.openCreatedTask(ctx, created.Task)
		w.postUI(func() {
			draft.busy = false
			w.selectedWorkspace = project
			w.focusedWorkerID = ""
			w.closePage()
			if launchErr != nil {
				w.setNotice(fmt.Sprintf("对话已创建，终端未能打开：%v", launchErr))
			}
		})
	})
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
			ui.Text(c, "对话已切换或协作已结束").TextColor(c.Theme().TextMuted)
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
			ui.Text(c, "正在加载成员预设…").TextColor(c.Theme().TextMuted)
		} else if len(profiles) == 0 {
			ui.Text(c, "当前对话暂无可用的授权预设。可在管理预设中检查授权和驱动状态。").TextColor(c.Theme().TextMuted).Wrap()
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
				w.setNotice(fmt.Sprintf("已派出成员 %s，刷新对话失败：%v", spawned.Worker.Name, refreshErr))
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
		return protocol.SpawnWorkerRequest{}, errors.New("请选择当前对话可用的授权预设")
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
