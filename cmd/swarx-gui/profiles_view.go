package main

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

const (
	profileScopeGlobal = iota
	profileScopeProject
)

// profileEditor is owned by the UI thread. A request number keeps a response
// from a closed editor from replacing the state of a newly opened editor.
type profileEditor struct {
	workspace string
	lead      string
	scope     int
	request   uint64
	busy      bool
	loaded    bool
	editing   string
	draft     protocol.SetProfileRequest
	checked   protocol.ValidateProfilesResponse
	notice    string
	problem   string
}

func (e *profileEditor) scopeName() string {
	if e.scope == profileScopeProject {
		return "repo"
	}
	return "global"
}

func (e *profileEditor) validationRequest() protocol.ValidateProfilesRequest {
	req := protocol.ValidateProfilesRequest{LeadAgent: e.lead, IncludeUnlisted: true}
	if e.scope == profileScopeProject {
		req.WorkspacePath = e.workspace
	}
	return req
}

var memberAgents = []string{protocol.AgentAntigravity, protocol.AgentCodex, protocol.AgentPi}

func supportedMemberAgent(agent string) bool {
	return slices.Contains(memberAgents, agent)
}

func profileEditorCanAuthorize(checked protocol.ValidateProfilesResponse, p protocol.ProfileView) bool {
	return p.Available && supportedMemberAgent(p.Agent) && !slices.ContainsFunc(checked.Issues, func(issue protocol.ProfileIssue) bool {
		return issue.ProfileID == p.ID && issue.Severity == "error"
	})
}

func authorizeProjectProfile(ctx context.Context, cli *client.Client, validation protocol.ValidateProfilesRequest, id string) (protocol.ValidateProfilesResponse, error) {
	checkedPtr, err := cli.ValidateProfiles(ctx, validation)
	if err != nil {
		return protocol.ValidateProfilesResponse{}, err
	}
	checked := *checkedPtr
	if checked.RepoAllowlist == nil {
		return checked, fmt.Errorf("守护进程未返回项目白名单")
	}
	allowlist := *checked.RepoAllowlist
	if len(allowlist) == 0 || slices.Contains(allowlist, id) {
		return checked, nil
	}
	index := slices.IndexFunc(checked.Profiles, func(p protocol.ProfileView) bool { return p.Source == "repo" && p.ID == id })
	if index < 0 || !profileEditorCanAuthorize(checked, checked.Profiles[index]) {
		return checked, fmt.Errorf("该项目预设当前不可用或校验未通过")
	}
	allowlist = append(slices.Clone(allowlist), id)
	_, err = cli.AllowProfiles(ctx, protocol.AllowProfilesRequest{
		WorkspacePath: validation.WorkspacePath,
		AllowProfiles: allowlist,
	})
	if err == nil {
		checked.RepoAllowlist = &allowlist
	}
	return checked, err
}

func (w *Workbench) openProfileEditor(workspace, lead string) {
	scope := profileScopeGlobal
	if workspace != "" {
		scope = profileScopeProject
	}
	w.profileEditor = profileEditor{
		workspace: workspace,
		lead:      lead,
		scope:     scope,
		request:   w.profileEditor.request + 1,
	}
	w.loadProfileEditor()
}

func (w *Workbench) loadProfileEditor() {
	e := &w.profileEditor
	e.checked = protocol.ValidateProfilesResponse{}
	e.loaded = false
	e.problem = ""
	req := e.validationRequest()
	if e.scope == profileScopeProject && req.WorkspacePath == "" {
		return
	}
	e.request++
	request := e.request
	e.busy = true
	w.runAction(func(ctx context.Context) {
		checked, err := w.client.ValidateProfiles(ctx, req)
		if profResp, pErr := w.client.ListProfiles(ctx, protocol.ListProfilesRequest{
			WorkspacePath: req.WorkspacePath,
			LeadAgent:     req.LeadAgent,
			IncludeDetect: true,
		}); pErr == nil && profResp != nil && len(profResp.Candidates) > 0 {
			w.mu.Lock()
			w.store.candidates = profResp.Candidates
			w.store.bump()
			w.mu.Unlock()
		}
		w.postUI(func() {
			e := &w.profileEditor
			if e.request != request {
				return
			}
			e.busy = false
			if err != nil || checked == nil {
				e.problem = fmt.Sprintf("读取成员预设失败：%v", err)
				return
			}
			e.checked = *checked
			e.loaded = true
		})
	})
}

func (w *Workbench) saveProfileEditor() {
	e := &w.profileEditor
	req := e.draft
	req.ID = strings.TrimSpace(req.ID)
	req.Model = strings.TrimSpace(req.Model)
	req.Thinking = strings.TrimSpace(req.Thinking)
	req.BestFor = strings.TrimSpace(req.BestFor)
	if req.ID == "" || req.Agent == "" {
		e.problem = "填写预设 ID 并选择驱动。"
		return
	}
	if e.editing == "" && slices.ContainsFunc(e.checked.Profiles, func(p protocol.ProfileView) bool {
		return p.Source == e.scopeName() && p.ID == req.ID
	}) {
		e.problem = "此作用域已有同名预设，请从列表打开编辑。"
		return
	}

	validation := e.validationRequest()
	req.Scope = e.scopeName()
	req.WorkspacePath = validation.WorkspacePath
	e.problem, e.notice = "", ""
	e.request++
	request := e.request
	e.busy = true
	w.runAction(func(ctx context.Context) {
		_, saveErr := w.client.SetProfile(ctx, req)
		var checked *protocol.ValidateProfilesResponse
		var checkErr error
		if saveErr == nil {
			checked, checkErr = w.client.ValidateProfiles(ctx, validation)
		}
		w.postUI(func() {
			e := &w.profileEditor
			if e.request != request {
				return
			}
			e.busy = false
			if saveErr != nil {
				e.problem = fmt.Sprintf("保存预设失败：%v", saveErr)
				return
			}
			e.editing = req.ID
			e.draft = req
			e.notice = fmt.Sprintf("已保存预设 %s", req.ID)
			if checkErr != nil || checked == nil {
				e.loaded = false
				e.problem = fmt.Sprintf("保存后的校验未完成：%v", checkErr)
				return
			}
			e.checked = *checked
		})
		if saveErr != nil {
			return
		}

		w.refreshActiveTaskProfiles(ctx)
	})
}

func (w *Workbench) refreshActiveTaskProfiles(ctx context.Context) {
	w.mu.Lock()
	taskID := w.store.activeTaskID
	w.mu.Unlock()
	if taskID != "" {
		_ = w.RefreshTask(ctx, taskID)
	}
}

func (w *Workbench) allowSelectedProjectProfile() {
	e := &w.profileEditor
	validation, id := e.validationRequest(), e.editing
	e.problem, e.notice = "", ""
	e.request++
	request := e.request
	e.busy = true
	w.runAction(func(ctx context.Context) {
		checked, err := authorizeProjectProfile(ctx, w.client, validation, id)
		w.postUI(func() {
			e := &w.profileEditor
			if e.request != request {
				return
			}
			e.busy = false
			if err != nil {
				e.problem = fmt.Sprintf("授权项目预设失败：%v", err)
				return
			}
			e.checked = checked
			e.notice = fmt.Sprintf("项目已允许派工 %s", id)
		})
		if err == nil {
			w.refreshActiveTaskProfiles(ctx)
		}
	})
}

type recommendedDriverPreset struct {
	ID      string
	Agent   string
	BestFor string
	Title   string
	Detail  string
}

func (w *Workbench) recommendedDriverPresets() []recommendedDriverPreset {
	e := &w.profileEditor
	if !e.loaded || len(w.uiCandidates) == 0 {
		return nil
	}
	hasAgentInScope := func(agent string) bool {
		for _, p := range e.checked.Profiles {
			if p.Source == e.scopeName() && strings.EqualFold(p.Agent, agent) {
				return true
			}
		}
		return false
	}
	hasIDInScope := func(id string) bool {
		for _, p := range e.checked.Profiles {
			if p.Source == e.scopeName() && p.ID == id {
				return true
			}
		}
		return false
	}
	var out []recommendedDriverPreset
	for _, cand := range w.uiCandidates {
		if !supportedMemberAgent(cand.Agent) || (!cand.Installed && !cand.ACPAvailable) {
			continue
		}
		if hasAgentInScope(cand.Agent) {
			continue
		}
		switch cand.Agent {
		case protocol.AgentCodex:
			if hasIDInScope("codex-verify") {
				continue
			}
			out = append(out, recommendedDriverPreset{
				ID:      "codex-verify",
				Agent:   protocol.AgentCodex,
				BestFor: "独立审查与回归测试（沿用本机 Codex 默认配置）",
				Title:   "授权添加 codex-verify",
				Detail:  "检测到本机已可用 Codex ACP 驱动，点击即显式授权添加验证员预设。",
			})
		case protocol.AgentAntigravity:
			if hasIDInScope("agy-worker") {
				continue
			}
			out = append(out, recommendedDriverPreset{
				ID:      "agy-worker",
				Agent:   protocol.AgentAntigravity,
				BestFor: "代码定位与模块修复（沿用本机 Antigravity 默认配置）",
				Title:   "授权添加 agy-worker",
				Detail:  "检测到本机已可用 Antigravity ACP 驱动，点击即显式授权添加执行预设。",
			})
		case protocol.AgentPi:
			if !cand.Installed || hasIDInScope("pi-worker") {
				continue
			}
			out = append(out, recommendedDriverPreset{
				ID:     "pi-worker",
				Agent:  protocol.AgentPi,
				Title:  "授权添加 pi-worker",
				Detail: "点击授权使用本机 Pi 驱动，沿用 Pi 默认模型。",
			})
		}
	}
	return out
}

func (w *Workbench) quickAuthorizeDriverPreset(rec recommendedDriverPreset) {
	e := &w.profileEditor
	if e.busy {
		return
	}
	validation := e.validationRequest()
	req := protocol.SetProfileRequest{
		Scope:         e.scopeName(),
		WorkspacePath: validation.WorkspacePath,
		ID:            rec.ID,
		Agent:         rec.Agent,
		BestFor:       rec.BestFor,
	}
	isProject := e.scope == profileScopeProject
	e.problem, e.notice = "", ""
	e.request++
	request := e.request
	e.busy = true
	w.runAction(func(ctx context.Context) {
		if _, err := w.client.SetProfile(ctx, req); err != nil {
			w.postUI(func() {
				if e := &w.profileEditor; e.request == request {
					e.busy = false
					e.problem = fmt.Sprintf("授权添加预设失败：%v", err)
				}
			})
			return
		}
		checkedPtr, checkErr := w.client.ValidateProfiles(ctx, validation)
		var checked protocol.ValidateProfilesResponse
		if checkErr == nil && checkedPtr != nil {
			checked = *checkedPtr
			if isProject && checked.RepoAllowlist != nil && len(*checked.RepoAllowlist) > 0 {
				if authChecked, authErr := authorizeProjectProfile(ctx, w.client, validation, rec.ID); authErr == nil {
					checked = authChecked
				}
			}
		}
		w.postUI(func() {
			e := &w.profileEditor
			if e.request != request {
				return
			}
			e.busy = false
			e.editing = req.ID
			e.draft = req
			e.notice = fmt.Sprintf("已授权添加预设 %s", req.ID)
			if checkErr != nil {
				e.loaded = false
				e.problem = fmt.Sprintf("保存后的校验未完成：%v", checkErr)
				return
			}
			e.checked = checked
			e.loaded = true
		})
		w.refreshActiveTaskProfiles(ctx)
	})
}

func (w *Workbench) renderProfileEditor(c *ui.Context) {
	e := &w.profileEditor
	t := c.Theme()
	p := swarxPaletteOf(c)
	inModal := w.hasWorkspaceView()
	root := ui.Column(c.Key("profile-root"))
	if inModal {
		root.Width(660).Height(680)
	} else {
		root.Fill()
	}
	root.Children(func() {
		swarxHeaderBar(c, p, func() {
			if swarxGhostButton(c.Key("back"), p, "返回", false).Clicked() {
				w.closePage()
			}
			ui.Text(c, "成员预设").FontSize(13).FontWeight(600).Grow(1)
			scope := e.scope
			if swarxSegmentedDisabled(c.Key("profile-scope"), p, &scope, profileScopeMatch{}, e.busy, "全局", "项目").Label("预设作用域").Changed() {
				e.scope, e.editing, e.notice = scope, "", ""
				if e.scope == profileScopeProject && e.workspace == "" {
					e.workspace = w.activeWorkspacePath()
				}
				e.draft = protocol.SetProfileRequest{}
				w.loadProfileEditor()
			}
		})
		ui.Scroll(c.Key("profile-scroll")).Grow(1).FillWidth().Padding(12, 16).Children(func() {
			ui.Column(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Column(c).Gap(10).FillWidth().MaxWidth(640).Children(func() {
					if e.scope == profileScopeProject {
						ui.Row(c.Key("profile-project")).Gap(8).AlignItems(ui.Center).FillWidth().
							Padding(6, 10).Radius(8).Background(p.SurfaceSubtle).Border(1, p.Hairline).Children(func() {
							ui.Icon(c, iconFolder).FontSize(13).TextColor(t.TextMuted).Shrink(0)
							dirText := shortenHomePath(e.workspace)
							if dirText == "" {
								dirText = "未选择项目目录"
							}
							ui.Text(c, dirText).Font("monospace").FontSize(11).TextColor(t.TextMuted).
								SingleLine().TruncateMiddle().Grow(1).Tooltip(e.workspace)
							if swarxGhostButton(c.Key("profile-pick"), p, "选择项目目录", false, e.busy || w.projectPickerOpen).Padding(3, 8).Clicked() {
								w.pickProjectDir(e.workspace, func(dir string, err error) {
									if err != nil {
										e.problem = fmt.Sprintf("选择项目目录失败：%v", err)
									} else if dir != e.workspace {
										e.workspace, e.editing, e.notice = dir, "", ""
										e.draft = protocol.SetProfileRequest{}
										w.loadProfileEditor()
									}
								})
							}
						})
					}
					if e.busy {
						ui.Text(c, "正在处理预设…").FontSize(11).TextColor(t.TextMuted)
					}
					if e.notice != "" {
						ui.Row(c.Key("profile-notice")).Padding(6, 10).Radius(8).Background(p.SuccessTint).FillWidth().
							Transition(swarxBannerTransition()).Children(func() {
							ui.Text(c, e.notice).FontSize(12).TextColor(t.Success).Wrap()
						})
					}
					if e.problem != "" {
						ui.Row(c.Key("profile-problem")).Padding(6, 10).Radius(8).Background(p.DangerTint).FillWidth().
							Transition(swarxBannerTransition()).Children(func() {
							ui.Text(c, e.problem).FontSize(12).TextColor(t.Danger).Wrap()
						})
					}
					if !e.loaded {
						if e.problem != "" && swarxSecondaryButton(c.Key("profile-reload"), p, "重新读取", e.busy).Clicked() {
							w.loadProfileEditor()
						}
						return
					}
					if e.scope == profileScopeGlobal {
						ui.Text(c, "全局预设会用于各项目，项目可按同一 ID 覆盖。项目和对话的授权仍然生效。").FontSize(11).TextColor(t.TextMuted).Wrap()
					} else {
						ui.Text(c, "项目预设保存在该目录内，遵循项目和对话的授权范围。").FontSize(11).TextColor(t.TextMuted).Wrap()
					}
					w.renderDriverTileStrip(c)
					if recs := w.recommendedDriverPresets(); len(recs) > 0 {
						swarxCard(c.Key("profile-recs"), p).Padding(10, 12).Gap(6).Children(func() {
							swarxSectionLabel(c, "本机已探测可用驱动（需显式授权添加）")
							for _, rec := range recs {
								r := rec
								ui.Row(c.Key("rec-" + r.ID)).Gap(8).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
									ui.Text(c, r.Detail).FontSize(11).TextColor(t.TextMuted).Wrap().Grow(1)
									authBtn := ui.ButtonBase(c.Key("auth-"+r.ID)).
										Label(r.Title).
										Padding(4, 10).Radius(6).
										Disabled(e.busy)
									authBg := p.AccentTint
									authBorder := t.Accent.Alpha(0.25)
									if !e.busy {
										if authBtn.Pressed() {
											authBg = t.Accent.Alpha(0.28)
											authBorder = t.Accent.Alpha(0.45)
										} else if authBtn.Hovered() {
											authBg = t.Accent.Alpha(0.22)
											authBorder = t.Accent.Alpha(0.38)
										}
									}
									authBtn.Background(swarxAnimateColor(c, authBtn, "auth-bg", authBg)).
										Border(1, swarxAnimateColor(c, authBtn, "auth-bd", authBorder))
									swarxApplyPressScale(c, authBtn)
									authBtn.Children(func() {
										ui.Text(c, r.Title).FontSize(11).FontWeight(500).SingleLine().TextColor(t.Accent)
									})
									if authBtn.Clicked() {
										w.quickAuthorizeDriverPreset(r)
									}
								})
							}
						})
					}
					w.renderProfileDefinitions(c.Key("profile-definitions"))
					w.renderProfileForm(c.Key("profile-form-" + e.editing))
				})
			})
		})
	})
}

func (w *Workbench) renderDriverTileStrip(c *ui.Context) {
	e := &w.profileEditor
	t := c.Theme()
	p := swarxPaletteOf(c)

	candidateStatus := func(agent string) (led swarxLEDState, sub string, available bool) {
		for _, cand := range w.uiCandidates {
			if strings.EqualFold(cand.Agent, agent) {
				if cand.Installed || cand.ACPAvailable {
					return ledRunning, "已探测", true
				}
				return ledHollow, "未找到", false
			}
		}
		if agent == "shell" {
			return ledRunning, "可用", true
		}
		if agent == "default" {
			return ledHollow, "默认回退", false
		}
		return ledHollow, "未配置", false
	}

	type driverTileSpec struct {
		id          string
		label       string
		agent       string
		selectAgent string
	}
	tiles := []driverTileSpec{
		{id: "agy", label: "AGY", agent: protocol.AgentAntigravity, selectAgent: protocol.AgentAntigravity},
		{id: "codex", label: "Codex", agent: protocol.AgentCodex, selectAgent: protocol.AgentCodex},
		{id: "pi", label: "Pi", agent: protocol.AgentPi, selectAgent: protocol.AgentPi},
		{id: "claude", label: "Claude", agent: "claude", selectAgent: ""},
		{id: "shell", label: "Shell", agent: "shell", selectAgent: ""},
		{id: "default", label: "Default", agent: "default", selectAgent: ""},
	}

	ui.Row(c.Key("driver-tiles")).Gap(8).FillWidth().Children(func() {
		for _, tile := range tiles {
			dt := tile
			led, sub, _ := candidateStatus(dt.agent)
			active := dt.selectAgent != "" && strings.EqualFold(e.draft.Agent, dt.selectAgent)
			btn := ui.ButtonBase(c.Key("tile-"+dt.id)).
				Label("驱动 "+dt.label).
				Grow(1).Padding(8, 10).Radius(9).
				Disabled(e.busy)
			bg := p.CardBg
			border := p.Hairline
			if active {
				bg = p.SelectionBg
				border = t.Accent
			} else if btn.Pressed() && !e.busy {
				bg = t.SurfacePressed
				border = p.BorderStrong
			} else if btn.Hovered() && !e.busy {
				bg = t.SurfaceHover
				border = p.BorderStrong
			}
			bg = swarxAnimateColor(c, btn, "tile-bg", bg)
			border = swarxAnimateColor(c, btn, "tile-bd", border)
			btn.Background(bg).Border(1, border)
			swarxApplyTilePose(c, btn, !e.busy && dt.selectAgent != "")
			btn.Children(func() {
				ui.Column(c).Gap(4).FillWidth().Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
						ui.Icon(c, agentIconFor(dt.agent)).FontSize(14).TextColor(t.Text).Shrink(0)
						ui.Text(c, dt.label).FontSize(11.5).FontWeight(600).TextColor(t.Text).SingleLine().Grow(1)
						swarxLED(c, p, led)
					})
					ui.Text(c, sub).FontSize(10.5).TextColor(t.TextMuted).SingleLine()
				})
			})
			if btn.Clicked() && dt.selectAgent != "" {
				e.draft.Agent = dt.selectAgent
				e.problem = ""
			}
		}
	})
}

func (w *Workbench) renderProfileDefinitions(c *ui.Context) {
	e := &w.profileEditor
	t := c.Theme()
	p := swarxPaletteOf(c)
	ui.Row(c).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
		for _, prof := range e.checked.Profiles {
			if prof.Source != e.scopeName() {
				continue
			}
			active := prof.ID == e.editing
			btn := ui.ButtonBase(c.Key(prof.ID)).
				Label("编辑预设 "+prof.ID).
				Padding(4, 10).Radius(6).
				Disabled(e.busy)
			bg := p.SurfaceSubtle
			fg := t.Text
			border := p.Hairline
			switch {
			case active:
				bg = p.SelectionBg
				fg = t.Accent
				border = t.Accent
			case btn.Pressed() && !e.busy:
				bg = t.SurfacePressed
			case btn.Hovered() && !e.busy:
				bg = t.SurfaceHover
			}
			bg = swarxAnimateColor(c, btn, "prof-bg", bg)
			fg = swarxAnimateColor(c, btn, "prof-fg", fg)
			border = swarxAnimateColor(c, btn, "prof-bd", border)
			btn.Background(bg).Border(1, border).TextColor(fg)
			swarxApplyPressScale(c, btn)
			btn.Children(func() {
				ui.Text(c, prof.ID).FontSize(12).FontWeight(500).SingleLine().TextColor(fg)
			})
			if btn.Clicked() {
				e.editing, e.notice, e.problem = prof.ID, "", ""
				e.draft = protocol.SetProfileRequest{
					ID: prof.ID, Agent: prof.Agent, Model: prof.Model, Thinking: prof.Thinking,
					BestFor: prof.BestFor, Fallback: prof.Fallback,
				}
			}
		}
		if e.editing != "" && swarxGhostButton(c.Key("profile-new"), p, "新增预设", false, e.busy).Clicked() {
			e.editing, e.notice, e.problem = "", "", ""
			e.draft = protocol.SetProfileRequest{}
		}
	})
	for _, prof := range e.checked.Profiles {
		if prof.Source != e.scopeName() || prof.ID != e.editing {
			continue
		}
		status, color, tintBg := "驱动可用 · 已找到驱动", t.Success, p.SuccessTint
		if !supportedMemberAgent(prof.Agent) {
			status, color, tintBg = "驱动不可用 · 此版本未注册该驱动", t.Danger, p.DangerTint
		} else if !prof.Available {
			status, color, tintBg = "驱动不可用 · 未找到驱动", t.Danger, p.DangerTint
		}
		for _, issue := range e.checked.Issues {
			if issue.ProfileID == prof.ID && issue.Code == "driver_npx_fallback" {
				status, color, tintBg = "需通过 npx 加载 · 尚未启动驱动", t.Warning, p.WarningTint
				break
			}
		}
		ui.Row(c).Gap(8).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
			swarxPill(c, prof.ID+" · "+status, color, tintBg)
			if e.scope == profileScopeProject {
				w.renderProjectProfileGrant(c.Key("profile-grant"), prof)
			}
		})
		for _, issue := range e.checked.Issues {
			if issue.ProfileID != prof.ID || issue.Code == "driver_npx_fallback" {
				continue
			}
			issueColor := t.Warning
			if issue.Severity == "error" {
				issueColor = t.Danger
			}
			ui.Text(c, issue.Message).FontSize(11).TextColor(issueColor)
		}
		break
	}
}

func (w *Workbench) renderProjectProfileGrant(c *ui.Context, p protocol.ProfileView) {
	e := &w.profileEditor
	t := c.Theme()
	pal := swarxPaletteOf(c)
	allowlist := e.checked.RepoAllowlist
	switch {
	case allowlist == nil:
		swarxPill(c, "项目派工权限未知 · 守护进程未返回白名单", t.Warning, pal.WarningTint)
	case len(*allowlist) == 0 || slices.Contains(*allowlist, p.ID):
		swarxPill(c, "本项目允许派工 · 仍需此对话授权", t.TextMuted, pal.SurfaceSubtle)
	default:
		ui.Row(c).Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
			swarxPill(c, "本项目不允许派工 · 未列入项目白名单", t.Warning, pal.WarningTint)
			if profileEditorCanAuthorize(e.checked, p) {
				draftChanged := e.draft.Agent != p.Agent || strings.TrimSpace(e.draft.Model) != p.Model ||
					strings.TrimSpace(e.draft.Thinking) != p.Thinking || strings.TrimSpace(e.draft.BestFor) != p.BestFor
				if swarxGhostButton(c.Key("grant"), pal, "加入项目派工白名单", true, e.busy || draftChanged).Padding(3, 8).Clicked() {
					w.allowSelectedProjectProfile()
				}
			}
		})
	}
}

func (w *Workbench) renderProfileForm(c *ui.Context) {
	e := &w.profileEditor
	t := c.Theme()
	p := swarxPaletteOf(c)
	swarxCard(c, p).Padding(12, 14).Gap(8).Children(func() {
		title := "新增预设"
		if e.editing != "" {
			title = "编辑预设 " + e.editing
		}
		ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
			ui.Text(c, title).FontSize(13).FontWeight(600).Grow(1)
			if e.draft.Fallback != "" {
				swarxPill(c, "回退预设："+e.draft.Fallback, t.TextMuted, p.SurfaceSubtle)
			}
		})
		ui.Row(c).Gap(10).FillWidth().Children(func() {
			ui.Column(c).Gap(4).Grow(1).Children(func() {
				swarxSectionLabel(c, "预设 ID")
				ui.TextInput(c.Key("id"), &e.draft.ID).Label("填写预设 ID").Placeholder("例如 codex-review").FillWidth().Disabled(e.busy || e.editing != "")
			})
			ui.Column(c).Gap(4).Grow(1).Children(func() {
				swarxSectionLabel(c, "驱动")
				const chooseAgent = "选择驱动"
				agents := append([]string{chooseAgent}, memberAgents...)
				if e.draft.Agent != "" && !slices.Contains(agents, e.draft.Agent) {
					agents = append(agents, e.draft.Agent)
				}
				agent := e.draft.Agent
				if agent == "" {
					agent = chooseAgent
				}
				if ui.Select(c.Key("agent"), &agent, agents).Label("选择成员驱动").FillWidth().Disabled(e.busy).Changed() {
					if agent == chooseAgent {
						agent = ""
					}
					e.draft.Agent = agent
				}
			})
		})
		ui.Row(c).Gap(10).FillWidth().Children(func() {
			ui.Column(c).Gap(4).Grow(1).Children(func() {
				swarxSectionLabel(c, "模型")
				ui.TextInput(c.Key("model"), &e.draft.Model).Label("填写模型").Placeholder("留空沿用驱动默认模型").FillWidth().Disabled(e.busy)
			})
			ui.Column(c).Gap(4).Grow(1).Children(func() {
				swarxSectionLabel(c, "思考档位")
				ui.TextInput(c.Key("thinking"), &e.draft.Thinking).Label("填写思考档位").Placeholder("留空沿用默认档位").FillWidth().Disabled(e.busy)
			})
		})
		ui.Row(c).Gap(10).FillWidth().Children(func() {
			ui.Column(c).Gap(4).Grow(1).Children(func() {
				swarxSectionLabel(c, "用途")
				ui.TextInput(c.Key("purpose"), &e.draft.BestFor).Label("填写预设用途").Placeholder("例如独立审查与回归测试").FillWidth().Disabled(e.busy)
			})
			ui.Column(c).Gap(4).Width(180).Children(func() {
				swarxSectionLabel(c, "回退预设")
				ui.TextInput(c.Key("fallback"), &e.draft.Fallback).Label("填写回退预设").Placeholder("可选").FillWidth().Disabled(e.busy)
			})
		})
		ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Padding(4, 0, 0, 0).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).Grow(1).Children(func() {
				ui.Icon(c, iconShieldCheck).FontSize(12).TextColor(t.TextMuted).Shrink(0)
				scopeText := "作用域：全局"
				if e.scope == profileScopeProject {
					scopeText = "作用域：当前项目"
				}
				ui.Text(c, scopeText).FontSize(11).TextColor(t.TextMuted).SingleLine()
			})
			if swarxPrimaryButton(c.Key("profile-save"), p, "保存并校验", e.busy).Clicked() {
				w.saveProfileEditor()
			}
		})
	})
}
