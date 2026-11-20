package main

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"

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

func (c *DaemonClient) inspectProfileDefinitions(ctx context.Context, req protocol.ValidateProfilesRequest) (protocol.ValidateProfilesResponse, error) {
	var resp protocol.ValidateProfilesResponse
	err := c.doJSON(ctx, http.MethodPost, protocol.PathProfilesValidate, req, &resp)
	return resp, err
}

func (c *DaemonClient) saveProfileDefinition(ctx context.Context, req protocol.SetProfileRequest) error {
	return c.doJSON(ctx, http.MethodPost, protocol.PathProfilesSet, req, nil)
}

func supportedMemberAgent(agent string) bool {
	return agent == protocol.AgentAntigravity || agent == protocol.AgentCodex
}

func profileEditorCanAuthorize(checked protocol.ValidateProfilesResponse, p protocol.ProfileView) bool {
	return p.Available && supportedMemberAgent(p.Agent) && !slices.ContainsFunc(checked.Issues, func(issue protocol.ProfileIssue) bool {
		return issue.ProfileID == p.ID && issue.Severity == "error"
	})
}

func (c *DaemonClient) authorizeProjectProfile(ctx context.Context, validation protocol.ValidateProfilesRequest, id string) (protocol.ValidateProfilesResponse, error) {
	checked, err := c.inspectProfileDefinitions(ctx, validation)
	if err != nil {
		return checked, err
	}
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
	err = c.doJSON(ctx, http.MethodPost, protocol.PathProfilesAllow, protocol.AllowProfilesRequest{
		WorkspacePath: validation.WorkspacePath,
		AllowProfiles: allowlist,
	}, nil)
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
		checked, err := w.client.inspectProfileDefinitions(ctx, req)
		if profResp, pErr := w.client.ListProfiles(ctx, protocol.ListProfilesRequest{
			WorkspacePath: req.WorkspacePath,
			LeadAgent:     req.LeadAgent,
			IncludeDetect: true,
		}); pErr == nil && len(profResp.Candidates) > 0 {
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
			if err != nil {
				e.problem = fmt.Sprintf("读取成员预设失败：%v", err)
				return
			}
			e.checked = checked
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
		saveErr := w.client.saveProfileDefinition(ctx, req)
		var checked protocol.ValidateProfilesResponse
		var checkErr error
		if saveErr == nil {
			checked, checkErr = w.client.inspectProfileDefinitions(ctx, validation)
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
			if checkErr != nil {
				e.loaded = false
				e.problem = fmt.Sprintf("保存后的校验未完成：%v", checkErr)
				return
			}
			e.checked = checked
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
		checked, err := w.client.authorizeProjectProfile(ctx, validation, id)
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
	e.problem, e.notice = "", ""
	e.request++
	request := e.request
	e.busy = true
	w.runAction(func(ctx context.Context) {
		if err := w.client.saveProfileDefinition(ctx, req); err != nil {
			w.postUI(func() {
				if e := &w.profileEditor; e.request == request {
					e.busy = false
					e.problem = fmt.Sprintf("授权添加预设失败：%v", err)
				}
			})
			return
		}
		checked, checkErr := w.client.inspectProfileDefinitions(ctx, validation)
		if checkErr == nil && e.scope == profileScopeProject && checked.RepoAllowlist != nil && len(*checked.RepoAllowlist) > 0 {
			if authChecked, authErr := w.client.authorizeProjectProfile(ctx, validation, rec.ID); authErr == nil {
				checked = authChecked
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
	inModal := w.hasWorkspaceView()
	root := ui.Column(c.Key("profile-root"))
	if inModal {
		root.Width(600).Height(620)
	} else {
		root.Fill()
	}
	root.Children(func() {
		ui.Row(c.Key("profile-header")).Padding(8, 12).Gap(10).AlignItems(ui.Center).FillWidth().Children(func() {
			if ui.Button(c.Key("back"), "返回").Clicked() {
				w.closePage()
			}
			ui.Text(c, "成员预设").Bold().FontSize(16)
		})
		ui.Scroll(c.Key("profile-scroll")).Grow(1).FillWidth().Padding(16).Children(func() {
			ui.Column(c).Gap(12).FillWidth().Children(func() {
				scope := e.scope
				if ui.Segmented(c.Key("profile-scope"), &scope, "全局", "项目").Label("预设作用域").Disabled(e.busy).Changed() {
					e.scope = scope
					e.editing, e.notice = "", ""
					e.draft = protocol.SetProfileRequest{}
					w.loadProfileEditor()
				}
				if e.scope == profileScopeProject {
					ui.Row(c.Key("profile-project")).Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
						if e.workspace != "" {
							ui.Text(c, e.workspace).FontSize(12).TextColor(t.TextMuted)
						}
						if ui.Button(c.Key("profile-pick"), "选择项目目录").Disabled(e.busy).Clicked() {
							dir, err := w.pickProjectDir(e.workspace)
							if err != nil {
								e.problem = fmt.Sprintf("选择项目目录失败：%v", err)
							} else if dir != "" && dir != e.workspace {
								e.workspace, e.editing, e.notice = dir, "", ""
								e.draft = protocol.SetProfileRequest{}
								w.loadProfileEditor()
							}
						}
					})
				}
				if e.busy {
					ui.Text(c, "正在处理预设…").FontSize(12).TextColor(t.TextMuted)
				}
				if e.notice != "" {
					ui.Text(c, e.notice).TextColor(t.Success)
				}
				if e.problem != "" {
					ui.Text(c, e.problem).TextColor(t.Danger)
				}
				if !e.loaded {
					if e.problem != "" && ui.Button(c.Key("profile-reload"), "重新读取").Disabled(e.busy).Clicked() {
						w.loadProfileEditor()
					}
					return
				}
				if e.scope == profileScopeGlobal {
					ui.Text(c, "全局预设会用于各项目，项目可按同一 ID 覆盖。现有项目与任务白名单继续生效。").FontSize(12).TextColor(t.TextMuted)
				} else {
					ui.Text(c, "项目预设保存在该目录内，受项目与任务白名单约束。").FontSize(12).TextColor(t.TextMuted)
				}
				if recs := w.recommendedDriverPresets(); len(recs) > 0 {
					ui.Column(c.Key("profile-recs")).Padding(10).Radius(8).Background(t.Surface).Border(1, t.Border).Gap(6).FillWidth().Children(func() {
						ui.Text(c, "本机已探测可用驱动（需显式授权添加）").Bold().FontSize(12)
						for _, rec := range recs {
							r := rec
							ui.Row(c.Key("rec-"+r.ID)).Gap(8).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
								ui.Text(c, r.Detail).FontSize(11).TextColor(t.TextMuted).Wrap().Grow(1)
								if ui.Button(c.Key("auth-"+r.ID), r.Title).Padding(3, 10).FontSize(11).Disabled(e.busy).Clicked() {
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
}

func (w *Workbench) renderProfileDefinitions(c *ui.Context) {
	e := &w.profileEditor
	t := c.Theme()
	ui.Row(c).Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
		for _, p := range e.checked.Profiles {
			if p.Source != e.scopeName() {
				continue
			}
			if ui.Button(c.Key(p.ID), p.ID).Label("编辑预设 " + p.ID).Disabled(e.busy).Clicked() {
				e.editing, e.notice, e.problem = p.ID, "", ""
				e.draft = protocol.SetProfileRequest{
					ID: p.ID, Agent: p.Agent, Model: p.Model, Thinking: p.Thinking,
					BestFor: p.BestFor, Fallback: p.Fallback,
				}
			}
		}
		if e.editing != "" && ui.Button(c.Key("profile-new"), "新增预设").Disabled(e.busy).Clicked() {
			e.editing, e.notice, e.problem = "", "", ""
			e.draft = protocol.SetProfileRequest{}
		}
	})
	for _, p := range e.checked.Profiles {
		if p.Source != e.scopeName() || p.ID != e.editing {
			continue
		}
		status, color := "驱动可用 · 已找到驱动", t.Success
		if !supportedMemberAgent(p.Agent) {
			status, color = "驱动不可用 · 此版本未注册该驱动", t.Danger
		} else if !p.Available {
			status, color = "驱动不可用 · 未找到驱动", t.Danger
		}
		for _, issue := range e.checked.Issues {
			if issue.ProfileID == p.ID && issue.Code == "driver_npx_fallback" {
				status, color = "需通过 npx 加载 · 尚未启动驱动", t.Warning
				break
			}
		}
		ui.Text(c, p.ID+" · "+status).FontSize(12).TextColor(color)
		if e.scope == profileScopeProject {
			w.renderProjectProfileGrant(c.Key("profile-grant"), p)
		}
		for _, issue := range e.checked.Issues {
			if issue.ProfileID != p.ID || issue.Code == "driver_npx_fallback" {
				continue
			}
			issueColor := t.Warning
			if issue.Severity == "error" {
				issueColor = t.Danger
			}
			ui.Text(c, issue.Message).FontSize(12).TextColor(issueColor)
		}
		break
	}
}

func (w *Workbench) renderProjectProfileGrant(c *ui.Context, p protocol.ProfileView) {
	e := &w.profileEditor
	t := c.Theme()
	allowlist := e.checked.RepoAllowlist
	switch {
	case allowlist == nil:
		ui.Text(c, "项目派工权限未知 · 守护进程未返回白名单").FontSize(12).TextColor(t.Warning)
	case len(*allowlist) == 0 || slices.Contains(*allowlist, p.ID):
		ui.Text(c, "本项目允许派工 · 仍受任务白名单限制").FontSize(12).TextColor(t.TextMuted)
	default:
		ui.Row(c).Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
			ui.Text(c, "本项目不允许派工 · 未列入项目白名单").FontSize(12).TextColor(t.Warning)
			if profileEditorCanAuthorize(e.checked, p) {
				draftChanged := e.draft.Agent != p.Agent || strings.TrimSpace(e.draft.Model) != p.Model ||
					strings.TrimSpace(e.draft.Thinking) != p.Thinking || strings.TrimSpace(e.draft.BestFor) != p.BestFor
				if ui.Button(c.Key("grant"), "加入项目派工白名单").Disabled(e.busy || draftChanged).Clicked() {
					w.allowSelectedProjectProfile()
				}
			}
		})
	}
}

func (w *Workbench) renderProfileForm(c *ui.Context) {
	e := &w.profileEditor
	t := c.Theme()
	ui.Column(c).Padding(12).Radius(8).Background(t.Surface).Border(1, t.Border).Gap(6).FillWidth().Children(func() {
		title := "新增预设"
		if e.editing != "" {
			title = "编辑预设 " + e.editing
		}
		ui.Text(c, title).Bold()
		ui.Text(c, "预设 ID").FontSize(12)
		ui.TextInput(c.Key("id"), &e.draft.ID).Label("填写预设 ID").Placeholder("例如 codex-review").FillWidth().Disabled(e.busy || e.editing != "")
		ui.Text(c, "驱动").FontSize(12)
		const chooseAgent = "选择驱动"
		agents := []string{chooseAgent, protocol.AgentAntigravity, protocol.AgentCodex}
		if e.draft.Agent != "" && !slices.Contains(agents, e.draft.Agent) {
			agents = append(agents, e.draft.Agent)
		}
		agent := e.draft.Agent
		if agent == "" {
			agent = chooseAgent
		}
		if ui.Select(c.Key("agent"), &agent, agents).Label("选择成员驱动").Disabled(e.busy).Changed() {
			if agent == chooseAgent {
				agent = ""
			}
			e.draft.Agent = agent
		}
		ui.Text(c, "模型").FontSize(12)
		ui.TextInput(c.Key("model"), &e.draft.Model).Label("填写模型").Placeholder("留空沿用驱动默认模型").FillWidth().Disabled(e.busy)
		ui.Text(c, "思考档位").FontSize(12)
		ui.TextInput(c.Key("thinking"), &e.draft.Thinking).Label("填写思考档位").Placeholder("留空沿用默认档位").FillWidth().Disabled(e.busy)
		ui.Text(c, "用途").FontSize(12)
		ui.TextInput(c.Key("purpose"), &e.draft.BestFor).Label("填写预设用途").Placeholder("例如独立审查与回归测试").FillWidth().Disabled(e.busy)
		if e.draft.Fallback != "" {
			ui.Text(c, "回退预设："+e.draft.Fallback).FontSize(12).TextColor(t.TextMuted)
		}
		if ui.PrimaryButton(c.Key("profile-save"), "保存并校验").Disabled(e.busy).Clicked() {
			w.saveProfileEditor()
		}
	})
}
