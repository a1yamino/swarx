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
	workspace      string
	startupCommand string

	taskID        string
	name          string
	role          protocol.WorkerRole
	profileChoice string
	brief         string

	busy  bool
	issue string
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
		workspace: projectPath,
	}
	w.page = pageNewTask
	w.requestRedraw()
}

func (w *Workbench) renderConversationComposer(c *ui.Context) {
	draft := &w.taskComposer
	t := c.Theme()
	p := swarxPaletteOf(c)
	c = c.Key("new-conversation")
	renderComposer(c, w.hasWorkspaceView(), "新对话", "选择项目目录并可选快速启动智能体", func() {
		ui.Column(c).Gap(6).FillWidth().Children(func() {
			swarxSectionLabel(c, "项目目录")
			ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
				ui.Icon(c, iconFolder).FontSize(13).TextColor(t.TextMuted).Shrink(0)
				pathInput := ui.TextInput(c.Key("workspace"), &draft.workspace).Label("项目目录路径").
					Placeholder("输入绝对路径或选择目录").Disabled(draft.busy).Grow(1)
				if pathInput.Changed() {
					draft.issue = ""
				}
				if pathInput.Submitted() {
					w.submitConversationComposer()
				}
				if swarxSecondaryButton(c.Key("choose"), p, "选择目录", draft.busy || w.projectPickerOpen).Clicked() {
					w.pickProjectDir(draft.workspace, func(path string, err error) {
						if err != nil {
							draft.issue = fmt.Sprintf("选择项目目录失败：%v", err)
							return
						}
						draft.workspace = path
						draft.issue = ""
					})
				}
			})
			if len(w.uiRecentWorkspaces) > 0 {
				ui.Row(c).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
					ui.Text(c, "最近目录").FontSize(11).TextColor(t.TextMuted)
					for i, dir := range w.uiRecentWorkspaces {
						chip, fg := swarxInteractiveChip(c.Key(fmt.Sprintf("recent-%d", i)), p, "使用目录 "+dir, draft.workspace == dir, draft.busy)
						chip.Children(func() {
							ui.Text(c, filepath.Base(dir)).FontSize(11).SingleLine().TextColor(fg)
						})
						if chip.Clicked() {
							draft.workspace = dir
							draft.issue = ""
						}
					}
				})
			}
		})

		ui.Column(c).Gap(6).FillWidth().Children(func() {
			swarxSectionLabel(c, "快速启动（默认 Shell）")
			trimmedCmd := strings.ToLower(strings.TrimSpace(draft.startupCommand))
			type quickTile struct {
				key   string
				label string
				sub   string
				cmd   string
				icon  *ui.SVG
				isCur bool
			}
			tiles := []quickTile{
				{key: "shell", label: "Shell", sub: "默认终端", cmd: "", icon: iconAgentShell, isCur: trimmedCmd == ""},
				{key: "agy", label: "AGY", sub: "Antigravity", cmd: "agy", icon: iconAgentAGY, isCur: trimmedCmd == "agy"},
				{key: "codex", label: "Codex", sub: "Codex CLI", cmd: "codex", icon: iconAgentCodex, isCur: trimmedCmd == "codex"},
				{key: "claude", label: "Claude", sub: "Claude Code", cmd: "claude", icon: iconAgentClaude, isCur: trimmedCmd == "claude"},
				{key: "custom", label: "自定义", sub: "手动命令", cmd: draft.startupCommand, icon: iconSliders, isCur: trimmedCmd != "" && trimmedCmd != "agy" && trimmedCmd != "codex" && trimmedCmd != "claude"},
			}
			ui.Row(c.Key("quick-launch-tiles")).Gap(6).FillWidth().Children(func() {
				for _, tile := range tiles {
					qt := tile
					btn := ui.ButtonBase(c.Key("ql-"+qt.key)).
						Label("启动 " + qt.label).
						Grow(1).Padding(8, 8).Radius(9).
						Disabled(draft.busy)
					bg := p.SurfaceSubtle
					border := p.Hairline
					if qt.isCur {
						bg = p.SelectionBg
						border = t.Accent
					} else if btn.Pressed() && !draft.busy {
						bg = t.SurfacePressed
						border = p.BorderStrong
					} else if btn.Hovered() && !draft.busy {
						bg = t.SurfaceHover
						border = p.BorderStrong
					}
					bg = swarxAnimateColor(c, btn, "ql-bg", bg)
					border = swarxAnimateColor(c, btn, "ql-bd", border)
					btn.Background(bg).Border(1, border)
					swarxApplyTilePose(c, btn, !draft.busy)
					btn.Children(func() {
						ui.Column(c).Gap(3).FillWidth().AlignItems(ui.Center).Children(func() {
							ui.Icon(c, qt.icon).FontSize(14).TextColor(t.Text)
							ui.Text(c, qt.label).FontSize(11.5).FontWeight(600).TextColor(t.Text).SingleLine()
							ui.Text(c, qt.sub).FontSize(10).TextColor(t.TextMuted).SingleLine()
						})
					})
					if btn.Clicked() {
						if qt.key != "custom" {
							draft.startupCommand = qt.cmd
						}
						draft.issue = ""
					}
				}
			})
		})

		ui.Column(c).Gap(6).FillWidth().Children(func() {
			swarxSectionLabel(c, "启动命令（可选）")
			cmdInput := ui.TextInput(c.Key("startup-command"), &draft.startupCommand).Label("自定义启动命令").
				Placeholder("留空则打开空 Shell；也可输入命令，例如 codex 或 claude").Disabled(draft.busy).FillWidth()
			if cmdInput.Changed() {
				draft.issue = ""
			}
			if cmdInput.Submitted() {
				w.submitConversationComposer()
			}
		})
		w.renderComposerActions(c, "开始对话", "正在打开终端…", false, w.submitConversationComposer)
	})
}

func formatAgentName(agent string) string {
	switch strings.ToLower(strings.TrimSpace(agent)) {
	case protocol.AgentAntigravity, "antigravity":
		return "Antigravity"
	case protocol.AgentCodex, "codex-acp":
		return "Codex"
	case "", "shell", "终端":
		return "Shell"
	case "claude", "claude-code":
		return "Claude"
	case "pi":
		return "Pi"
	default:
		fields := strings.Fields(strings.TrimSpace(agent))
		if len(fields) == 0 {
			return "Shell"
		}
		return filepath.Base(fields[0])
	}
}

func (w *Workbench) resolveConversationAgent() (agent, profile string) {
	cmd := strings.TrimSpace(w.taskComposer.startupCommand)
	if cmd == "" {
		return "shell", ""
	}
	return cmd, ""
}

func (w *Workbench) conversationTitle(project, agent, profile string) string {
	title := profile
	if title == "" {
		title = formatAgentName(agent)
	}
	titles := make(map[string]bool)
	for _, item := range w.uiRailTasks {
		if item.WorkspacePath == project || item.ProjectPath == project {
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
	agent, profile := w.resolveConversationAgent()
	req := protocol.CreateTaskRequest{
		WorkspacePath: project,
		Title:         w.conversationTitle(project, agent, profile),
		LeadAgent:     agent,
		LeadProfile:   profile,
	}
	draft.busy = true
	draft.issue = ""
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
	t := c.Theme()
	p := swarxPaletteOf(c)
	c = c.Key("new-member")
	subtitle := ""
	if w.uiSnap != nil && w.uiSnap.Task.ID == draft.taskID {
		subtitle = w.uiSnap.Task.Title
	}
	renderComposer(c, w.hasWorkspaceView(), "派出成员", subtitle, func() {
		if w.uiSnap == nil || w.uiSnap.Task.ID != draft.taskID || w.uiSnap.Task.Status.Terminal() {
			ui.Text(c, "对话已切换或协作已结束").TextColor(t.TextMuted).FontSize(12)
			w.renderComposerActions(c, "确认派出", "正在派出成员…", true, w.submitMemberComposer)
			return
		}
		snap := w.uiSnap

		ui.Column(c).Gap(6).FillWidth().Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
				swarxSectionLabel(c, "成员预设").Grow(1)
				if swarxGhostButton(c.Key("settings"), p, "管理预设", false, draft.busy).Clicked() {
					w.showProfiles(snap.Workspace.RootPath, snap.Task.LeadAgent)
				}
			})

			profiles := availableMemberProfiles(w.uiProfiles)
			if w.uiProfilesError != "" {
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Text(c, "加载成员预设失败："+w.uiProfilesError).TextColor(t.Danger).FontSize(12).Wrap().Grow(1)
					if swarxSecondaryButton(c.Key("reload-profiles"), p, "重试", draft.busy).Clicked() {
						w.refreshMemberProfiles(draft.taskID)
					}
				})
			} else if !w.uiProfilesLoaded {
				ui.Text(c, "正在加载成员预设…").FontSize(12).TextColor(t.TextMuted)
			} else if len(profiles) == 0 {
				ui.Text(c, "当前对话暂无可用的授权预设。可在管理预设中检查授权和驱动状态。").FontSize(12).TextColor(t.TextMuted).Wrap()
			} else {
				renderMemberProfile(c, draft, profiles)
			}
		})

		ui.Column(c).Gap(6).FillWidth().Children(func() {
			swarxSectionLabel(c, "成员名")
			ui.TextInput(c.Key("name"), &draft.name).Label("填写成员名").
				Placeholder("例如，导出验证").Disabled(draft.busy).FillWidth()
		})

		ui.Column(c).Gap(6).FillWidth().Children(func() {
			swarxSectionLabel(c, "角色")
			ui.RadioGroup(c.Key("role"), func() {
				ui.Radio(c.Key("general"), &draft.role, protocol.RoleGeneral, "通用").Disabled(draft.busy)
				ui.Radio(c.Key("fixer"), &draft.role, protocol.RoleFixer, "修复").Disabled(draft.busy)
				ui.Radio(c.Key("verifier"), &draft.role, protocol.RoleVerifier, "验证").Disabled(draft.busy)
			}).Label("角色").Row().Gap(16)
		})

		ui.Column(c).Gap(6).FillWidth().Children(func() {
			swarxSectionLabel(c, "具体分工")
			ui.TextArea(c.Key("brief"), &draft.brief).Label("填写具体分工").
				Placeholder("说明成员负责什么，以及需要交付的结果").Disabled(draft.busy).FillWidth().Height(96)
		})

		profiles := availableMemberProfiles(w.uiProfiles)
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

func renderComposer(c *ui.Context, inModal bool, title, subtitle string, form func()) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	renderHeader := func() {
		ui.Column(c).Gap(3).FillWidth().Padding(0, 0, 2, 0).Children(func() {
			ui.Text(c, title).FontSize(16).FontWeight(600)
			if subtitle != "" {
				ui.Text(c, subtitle).FontSize(12).TextColor(t.TextMuted).Wrap()
			}
		})
	}
	if inModal {
		ui.Scroll(c).MaxHeight(680).FillWidth().Children(func() {
			ui.Column(c).FillWidth().Padding(18, 22).Gap(10).Children(func() {
				renderHeader()
				form()
			})
		})
		return
	}
	ui.Scroll(c).Fill().Children(func() {
		ui.Column(c).FillWidth().AlignItems(ui.Center).Padding(24, 20).Children(func() {
			swarxCard(c, p).MaxWidth(560).MinWidth(440).Padding(20, 24).Gap(10).Children(func() {
				renderHeader()
				form()
			})
		})
	})
}

func (w *Workbench) renderComposerActions(c *ui.Context, label, busyLabel string, blocked bool, submit func()) {
	draft := &w.taskComposer
	p := swarxPaletteOf(c)
	if draft.issue != "" {
		ui.Row(c.Key("composer-issue")).FillWidth().Transition(swarxBannerTransition()).Children(func() {
			ui.Text(c, draft.issue).FontSize(12).TextColor(c.Theme().Danger).Wrap().Grow(1)
		})
	}
	if draft.busy {
		label = busyLabel
	}
	ui.Row(c).Gap(10).Justify(ui.End).FillWidth().Padding(6, 0, 0, 0).Children(func() {
		if swarxSecondaryButton(c.Key("cancel"), p, "返回", draft.busy).Clicked() {
			w.closePage()
		}
		if swarxPrimaryButton(c.Key("submit"), p, label, draft.busy || blocked).Clicked() {
			submit()
		}
	})
}
