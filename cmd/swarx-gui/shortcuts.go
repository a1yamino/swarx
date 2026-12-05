package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

type guiPrefs struct {
	RailWidth      float32 `json:"rail_width,omitempty"`
	InspectorWidth float32 `json:"inspector_width,omitempty"`
}

func defaultGUIPrefsPath() string {
	if p := strings.TrimSpace(os.Getenv("SWARX_GUI_PREFS")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "swarx-gui-prefs.json")
	}
	return filepath.Join(home, ".local", "state", "swarx", "gui-prefs.json")
}

// EnablePrefs enables loading/saving UI layout preferences on disk.
// Called by main() for interactive runs and by tests with a temp path.
func (w *Workbench) EnablePrefs(path string) {
	if strings.TrimSpace(path) == "" {
		path = defaultGUIPrefsPath()
	}
	w.prefsPath = path
	w.loadPrefs()
}

func (w *Workbench) loadPrefs() {
	if w.prefsPath == "" {
		return
	}
	data, err := os.ReadFile(w.prefsPath)
	if err != nil {
		return
	}
	var p guiPrefs
	if json.Unmarshal(data, &p) != nil {
		return
	}
	if p.RailWidth >= 180 && p.RailWidth <= 520 {
		w.railW = p.RailWidth
	}
	// Legacy split_width described the center pane, so it cannot give the
	// inspector width without the window geometry from that session.
	w.inspectorWidth = defaultInspectorWidth
	w.lastSavedInspectorWidth = 0
	if p.InspectorWidth >= minInspectorWidth && p.InspectorWidth <= maxInspectorWidth {
		w.inspectorWidth = p.InspectorWidth
		w.lastSavedInspectorWidth = p.InspectorWidth
	}
	w.lastSavedRailW = w.railW
}

func (w *Workbench) maybeSavePrefs() {
	if w.prefsPath == "" || w.inspectorResizing {
		return
	}
	inspectorChanged := w.inspectorWidth != w.lastSavedInspectorWidth
	if w.railW == w.lastSavedRailW && !inspectorChanged {
		return
	}
	now := time.Now()
	if !inspectorChanged && now.Sub(w.prefsSaveAt) < 400*time.Millisecond {
		return
	}

	p := guiPrefs{
		RailWidth:      w.railW,
		InspectorWidth: w.inspectorWidth,
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(w.prefsPath), 0o700); err != nil {
		return
	}
	if err := os.WriteFile(w.prefsPath, data, 0o600); err != nil {
		return
	}
	w.prefsSaveAt = now
	w.lastSavedRailW = w.railW
	w.lastSavedInspectorWidth = w.inspectorWidth
}

type cmdPaletteState struct {
	open        bool
	query       string
	selected    int
	needFocus   bool
	scrollToSel bool
}

type paletteEntry struct {
	id       string
	group    string
	badge    string
	shortcut string
	age      string
	icon     *ui.SVG
	led      *swarxLEDState
	title    string
	subtitle string
	danger   bool
	run      func()
}

func (w *Workbench) toggleCommandPalette() {
	if w.cmdPalette.open {
		w.cmdPalette.open = false
		if w.uiTerm != nil && w.focusedWorkerID == "" && w.page == pageWorkbench {
			w.focusTerminal = true
		}
	} else {
		w.cmdPalette = cmdPaletteState{
			open:      true,
			query:     "",
			selected:  0,
			needFocus: true,
		}
		w.ensureNativeHistoryLoaded()
	}
	w.requestRedraw()
}

func (w *Workbench) jumpToNextAttention() {
	if len(w.uiAttentionQueue) == 0 {
		w.setNotice("当前没有待处理的阻塞项")
		return
	}
	w.jumpToAttention(w.uiAttentionQueue[0])
}

func (w *Workbench) toggleInspector() {
	key := w.inspectorKey()
	if w.shouldShowInspector() {
		if w.page != pageWorkbench {
			w.closePage()
		}
		w.inspectorOverride[key] = false
	} else {
		w.inspectorOverride[key] = true
	}
	w.requestRedraw()
}

func (w *Workbench) toggleGraphTab() {
	key := w.inspectorKey()
	w.inspectorOverride[key] = true
	if w.sideTab == sideTabGraph {
		w.sideTab = sideTabBoard
	} else {
		w.sideTab = sideTabGraph
	}
	w.requestRedraw()
}

func (w *Workbench) quickConfirmOnActiveTab() bool {
	if w.page != pageWorkbench || w.cmdPalette.open || w.confirmDialog.open || w.renameDialog.open || w.uiSnap == nil || w.uiTaskID == "" {
		return false
	}
	if w.sideTab == sideTabDiff && len(w.uiInbox.WaitingMerge) > 0 {
		w.mergeBranch(w.uiTaskID, w.uiInbox.WaitingMerge[0], false)
		return true
	}
	if perms := w.pendingPermissions(); len(perms) > 0 {
		w.approvePermissionOnce(w.uiTaskID, perms[0])
		return true
	}
	return false
}

func (w *Workbench) toggleTerminalFind() {
	if w.uiTerm == nil || w.focusedWorkerID != "" || w.page != pageWorkbench {
		return
	}
	w.termFindOpen = !w.termFindOpen
	if !w.termFindOpen {
		w.uiTerm.EndSearch()
		w.termLastQuery = ""
		w.termSearchStatus = terminal.SearchStatus{}
		w.focusTerminal = true
	}
	w.requestRedraw()
}

func (w *Workbench) selectRailTaskByIndex(idx int) {
	if idx < 0 {
		return
	}
	for _, group := range groupRailTasks(w.uiRailTasks, w.uiWorkspaces) {
		if w.collapsedProjects[group.Key] {
			continue
		}
		sections := [2][]railTaskVM{group.Tasks, nil}
		if w.openArchivedProjects[group.Key] {
			sections[1] = group.Archived
		}
		for _, rows := range sections {
			if idx >= len(rows) {
				idx -= len(rows)
				continue
			}
			w.selectRailEntry(rows[idx])
			w.focusTerminal = true
			w.requestRedraw()
			return
		}
	}
}

// Register Escape only when the workbench has an action for it. A registered
// window shortcut consumes the key before Ghostty can deliver it to the PTY.
func (w *Workbench) registerWindowEscape(c *ui.Context) {
	var dismiss func()
	switch {
	case w.policyPopoverOpen:
		dismiss = func() { w.policyPopoverOpen = false }
	case w.graphFullscreen:
		dismiss = func() { w.graphFullscreen = false }
	case w.termFindOpen:
		dismiss = func() {
			w.termFindOpen = false
			if w.uiTerm != nil {
				w.uiTerm.EndSearch()
			}
			w.termLastQuery = ""
			w.focusTerminal = true
		}
	case w.page != pageWorkbench:
		dismiss = func() {
			if !w.taskComposer.busy && !w.profileEditor.busy {
				w.closePage()
			}
		}
	case w.focusedWorkerID != "":
		dismiss = func() {
			w.focusedWorkerID = ""
			w.boardRecipient = ""
			w.focusTerminal = true
		}
	default:
		return
	}
	c.OnWindowShortcut(0, ui.KeyEscape, func() { dismiss(); w.requestRedraw() })
}

// handleAppShortcut dispatches Cmd+* shortcuts identically whether triggered by
// c.OnWindowShortcut, Ghostty terminal.Options.OnKey, or native menu items.
func (w *Workbench) handleAppShortcut(mods ui.Modifiers, key ui.Key) bool {
	if mods&ui.Cmd == 0 {
		return false
	}
	hasShift := mods&ui.Shift != 0
	hasAlt := mods&ui.Alt != 0
	if hasAlt {
		return false
	}

	switch {
	case key == ui.KeyK && !hasShift:
		w.toggleCommandPalette()
		return true
	case key == ui.KeyJ && !hasShift:
		w.jumpToNextAttention()
		return true
	case (key == ui.KeyBackslash || key == ui.KeyPeriod) && !hasShift:
		w.toggleInspector()
		return true
	case key == ui.KeyN && !hasShift:
		w.openPlainTerminal("")
		return true
	case key == ui.KeyD && hasShift:
		w.toggleToolbarPanel(sideTabDiff)
		return true
	case key == ui.KeyG && hasShift:
		w.toggleGraphTab()
		return true
	case key == ui.KeyEnter && !hasShift:
		return w.quickConfirmOnActiveTab()
	case key == ui.KeyF && !hasShift:
		w.toggleTerminalFind()
		return true
	case key == ui.KeyComma && !hasShift:
		w.openWorkspaceProfiles()
		return true
	case key == ui.KeyR && !hasShift:
		w.runAction(func(ctx context.Context) {
			_ = w.RefreshAll(ctx)
		})
		return true
	case !hasShift && key >= ui.Key1 && key <= ui.Key9:
		w.selectRailTaskByIndex(int(key - ui.Key1))
		return true
	}
	return false
}

func (w *Workbench) registerWindowShortcuts(c *ui.Context) {
	c.OnWindowShortcut(ui.Cmd, ui.KeyK, func() { w.handleAppShortcut(ui.Cmd, ui.KeyK) })
	c.OnWindowShortcut(ui.Cmd, ui.KeyJ, func() { w.handleAppShortcut(ui.Cmd, ui.KeyJ) })
	c.OnWindowShortcut(ui.Cmd, ui.KeyBackslash, func() { w.handleAppShortcut(ui.Cmd, ui.KeyBackslash) })
	c.OnWindowShortcut(ui.Cmd, ui.KeyPeriod, func() { w.handleAppShortcut(ui.Cmd, ui.KeyPeriod) })
	c.OnWindowShortcut(ui.Cmd, ui.KeyN, func() { w.handleAppShortcut(ui.Cmd, ui.KeyN) })
	c.OnWindowShortcut(ui.Cmd|ui.Shift, ui.KeyD, func() { w.handleAppShortcut(ui.Cmd|ui.Shift, ui.KeyD) })
	c.OnWindowShortcut(ui.Cmd|ui.Shift, ui.KeyG, func() { w.handleAppShortcut(ui.Cmd|ui.Shift, ui.KeyG) })
	c.OnWindowShortcut(ui.Cmd, ui.KeyEnter, func() { w.handleAppShortcut(ui.Cmd, ui.KeyEnter) })
	c.OnWindowShortcut(ui.Cmd, ui.KeyF, func() { w.handleAppShortcut(ui.Cmd, ui.KeyF) })
	c.OnWindowShortcut(ui.Cmd, ui.KeyComma, func() { w.handleAppShortcut(ui.Cmd, ui.KeyComma) })
	c.OnWindowShortcut(ui.Cmd, ui.KeyR, func() { w.handleAppShortcut(ui.Cmd, ui.KeyR) })
	for i := 0; i < 9; i++ {
		k := ui.Key1 + ui.Key(i)
		c.OnWindowShortcut(ui.Cmd, k, func() { w.handleAppShortcut(ui.Cmd, k) })
	}
	w.registerWindowEscape(c)
}

func (w *Workbench) buildCommandPaletteEntries(query string) []paletteEntry {
	q := strings.ToLower(strings.TrimSpace(query))
	matches := func(parts ...string) bool {
		if q == "" {
			return true
		}
		for _, p := range parts {
			if strings.Contains(strings.ToLower(p), q) {
				return true
			}
		}
		return false
	}

	var entries []paletteEntry
	// 1. Attention blockers first.
	for _, item := range w.uiAttentionQueue {
		it := item
		if matches(it.TaskTitle, it.Badge, it.Summary, it.WorkerName, it.ActionLabel) {
			led := ledAttention
			if it.Severity == SeverityDanger {
				led = ledRedline
			}
			entries = append(entries, paletteEntry{
				id:       "attn-" + it.TaskID + "-" + string(it.Kind),
				group:    "待处理",
				badge:    it.Badge,
				led:      &led,
				title:    fmt.Sprintf("%s · %s", it.TaskTitle, it.ActionLabel),
				subtitle: it.Summary,
				danger:   it.Severity == SeverityDanger,
				run:      func() { w.jumpToAttention(it) },
			})
		}
	}

	// 2. Active Agent tabs & Swarm conversations (switch active session).
	for _, vm := range w.uiRailTasks {
		v := vm
		title := v.displayTitle()
		group := "对话"
		badge := ""
		agent := v.Task.LeadAgent
		if v.Tab != nil {
			group = "标签"
			agent = v.Tab.Provider
			badge = formatAgentName(agent)
		} else {
			badge = taskStatusLabel(v.Task.Status)
		}
		if v.isArchived() {
			group = "已归档对话"
		}
		wsBase := filepath.Base(v.WorkspacePath)
		if matches(title, agent, v.Branch, wsBase, v.ProjectPath, badge) {
			sub := fmt.Sprintf("%s · %s", formatAgentName(agent), wsBase)
			if v.Branch != "" {
				sub += " · " + v.Branch
			}
			agentIcon := w.railEntryIcon(v)
			vis := w.railEntryVisual(v)
			led := ledHollow
			switch vis.Status {
			case protocol.AgentTabError:
				led = ledRedline
			case protocol.AgentTabWaiting:
				led = ledAttention
			case protocol.AgentTabWorking:
				led = ledRunning
			}
			entries = append(entries, paletteEntry{
				id:       v.railID(),
				group:    group,
				badge:    badge,
				icon:     agentIcon,
				led:      &led,
				title:    title,
				subtitle: sub,
				run: func() {
					w.selectRailEntry(v)
					w.focusTerminal = true
				},
			})
		}
	}

	// 3. Cross-agent native history (Codex / Antigravity / Claude Code).
	now := time.Now()
	for _, nh := range w.nativeHistory {
		h := nh
		sourceLabel := formatAgentName(h.Source)
		wsShort := shortenHomePath(h.WorkspacePath)
		if matches(h.Title, sourceLabel, h.Source, h.SessionID, wsShort) {
			sub := sourceLabel
			if wsShort != "" {
				sub += " · " + wsShort
			}
			entries = append(entries, paletteEntry{
				id:       "hist-" + h.Source + "-" + h.SessionID,
				group:    "原生历史",
				badge:    sourceLabel,
				age:      formatRelativeAge(h.UpdatedAt, now),
				icon:     agentIconFor(h.Source),
				title:    h.Title,
				subtitle: sub,
				run:      func() { w.launchNativeHistoryEntry(h) },
			})
		}
	}

	// 4. Built-in workbench commands.
	cmds := []paletteEntry{
		{
			id:       "cmd-new-terminal",
			group:    "命令",
			badge:    "命令",
			shortcut: "⌘N",
			title:    "新建终端",
			icon:     iconTerminal,
			run:      func() { w.openPlainTerminal("") },
		},
		{
			id:       "cmd-new-conversation",
			group:    "命令",
			badge:    "命令",
			title:    "新建对话…",
			subtitle: "选择目录和启动命令",
			run:      func() { w.openConversationComposer("") },
		},
		{
			id:       "cmd-profiles",
			group:    "命令",
			badge:    "命令",
			shortcut: "⌘,",
			title:    "设置",
			subtitle: "管理 Agent 预设及授权",
			run:      func() { w.openWorkspaceProfiles() },
		},
		{
			id:       "cmd-jump-attn",
			group:    "命令",
			badge:    "命令",
			shortcut: "⌘J",
			title:    "跳至下一个阻塞项",
			subtitle: "定位最高优先级的待批权限 / 待澄清 / 待合入",
			run:      func() { w.jumpToNextAttention() },
		},
		{
			id:       "cmd-toggle-inspector",
			group:    "命令",
			badge:    "命令",
			shortcut: `⌘\`,
			title:    "展开 / 收起侧栏",
			subtitle: "在专注终端与协作审阅视图间切换（也支持 ⌘.）",
			run:      func() { w.toggleInspector() },
		},
		{
			id:       "cmd-toggle-graph",
			group:    "命令",
			badge:    "命令",
			shortcut: "⌘⇧G",
			title:    "查看协作拓扑图",
			run:      func() { w.toggleGraphTab() },
		},
		{
			id:    "cmd-project-files",
			group: "命令",
			badge: "命令",
			title: "浏览项目文件",
			icon:  iconFolder,
			run: func() {
				w.inspectorOverride[w.inspectorKey()] = true
				w.sideTab = sideTabFiles
				w.requestRedraw()
			},
		},
		{
			id:       "cmd-toggle-diff",
			group:    "命令",
			badge:    "命令",
			shortcut: "⌘⇧D",
			title:    "查看代码差异",
			run:      func() { w.toggleToolbarPanel(sideTabDiff) },
		},
	}
	if w.uiSnap != nil && !w.uiSnap.Task.Status.Terminal() {
		snap := w.uiSnap
		cmds = append(cmds,
			paletteEntry{
				id:    "cmd-spawn-member",
				group: "命令",
				badge: "协作",
				title: "派出成员",
				run:   func() { w.openMemberComposer() },
			},
			paletteEntry{
				id:       "cmd-rename-task",
				group:    "命令",
				badge:    "重命名",
				title:    "重命名当前对话",
				subtitle: snap.Task.Title,
				run:      func() { w.openRenameDialog(snap.Task.ID, snap.Task.Title) },
			},
		)
	}
	if w.uiTerm != nil && w.focusedWorkerID == "" {
		cmds = append(cmds, paletteEntry{
			id:       "cmd-term-find",
			group:    "命令",
			badge:    "命令",
			shortcut: "⌘F",
			title:    "在当前终端内搜索",
			subtitle: "查找终端滚动输出",
			run:      func() { w.toggleTerminalFind() },
		})
	}
	for _, cmd := range cmds {
		if matches(cmd.title, cmd.subtitle, cmd.badge, cmd.shortcut) {
			entries = append(entries, cmd)
		}
	}
	return entries
}

func (w *Workbench) renderCommandPalette(c *ui.Context) {
	if !w.cmdPalette.open {
		return
	}
	t := c.Theme()
	p := swarxPaletteOf(c)
	swarxGlassModal(c, "cmd-palette-modal", p, &w.cmdPalette.open, 540, func() {
		entries := w.buildCommandPaletteEntries(w.cmdPalette.query)
		if len(entries) == 0 {
			w.cmdPalette.selected = 0
		} else if w.cmdPalette.selected >= len(entries) {
			w.cmdPalette.selected = len(entries) - 1
		} else if w.cmdPalette.selected < 0 {
			w.cmdPalette.selected = 0
		}

		execEntry := func(e paletteEntry) {
			w.cmdPalette.open = false
			e.run()
			w.requestRedraw()
		}

		// Shortcuts active inside the command palette modal.
		c.OnWindowShortcut(ui.Cmd, ui.KeyK, func() { w.toggleCommandPalette() })
		c.OnWindowShortcut(0, ui.KeyDown, func() {
			if len(entries) > 0 {
				w.cmdPalette.selected = (w.cmdPalette.selected + 1) % len(entries)
				w.cmdPalette.scrollToSel = true
			}
		})
		c.OnWindowShortcut(0, ui.KeyUp, func() {
			if len(entries) > 0 {
				w.cmdPalette.selected = (w.cmdPalette.selected - 1 + len(entries)) % len(entries)
				w.cmdPalette.scrollToSel = true
			}
		})
		c.OnWindowShortcut(0, ui.KeyEnter, func() {
			if len(entries) > 0 && w.cmdPalette.selected >= 0 && w.cmdPalette.selected < len(entries) {
				execEntry(entries[w.cmdPalette.selected])
			}
		})

		ui.Column(c.Key("cmd-palette-box")).Width(540).Gap(0).Children(func() {
			ui.Row(c).Padding(10, 14, 4, 14).AlignItems(ui.Center).FillWidth().Children(func() {
				swarxSectionLabel(c, "快速跳转与命令").Grow(1)
				if w.nativeHistLoading {
					ui.Text(c, "扫描原生历史…").FontSize(10.5).TextColor(t.TextMuted)
				}
			})
			ui.Column(c).Padding(4, 14, 10, 14).FillWidth().
				BorderWidth(0, 0, 1, 0).BorderColor(p.Hairline).Children(func() {
				searchBox := ui.Row(c.Key("cmd-palette-search-box")).Gap(8).AlignItems(ui.Center).FillWidth().
					Padding(7, 12).Radius(8).Background(p.SurfaceSubtle)
				var inputFocused bool
				searchBox.Children(func() {
					ico := ui.Icon(c.Key("cmd-palette-search-ico"), iconSearch).FontSize(14).Shrink(0)
					in := ui.TextInputBase(c.Key("cmd-palette-input"), &w.cmdPalette.query).
						Label("搜索对话或命令").
						Placeholder("搜索对话、原生历史、项目或命令…").
						FontSize(13).
						Grow(1)
					inputFocused = in.Focused()
					icoCol := t.TextMuted
					if inputFocused {
						icoCol = t.Accent
					}
					ico.TextColor(swarxAnimateColor(c, searchBox, "search-ico", icoCol))
					if w.cmdPalette.needFocus {
						in.Focus()
						w.cmdPalette.needFocus = false
					}
					if in.Changed() {
						w.cmdPalette.selected = 0
						w.cmdPalette.scrollToSel = true
					}
					if in.Submitted() && len(entries) > 0 && w.cmdPalette.selected >= 0 && w.cmdPalette.selected < len(entries) {
						execEntry(entries[w.cmdPalette.selected])
						return
					}
				})
				searchBorder := p.Hairline
				if inputFocused {
					searchBorder = t.Accent.Alpha(0.55)
				}
				searchBox.Border(1, swarxAnimateColor(c, searchBox, "search-bd", searchBorder))
			})

			ui.Scroll(c.Key("cmd-palette-list")).MaxHeight(400).FillWidth().Padding(6, 10).Children(func() {
				ui.Column(c).Gap(2).FillWidth().Children(func() {
					if len(entries) == 0 {
						ui.Text(c, "没有匹配的对话、历史或命令。").FontSize(12).TextColor(t.TextMuted).Padding(14)
						return
					}
					lastGroup := ""
					for i, entry := range entries {
						e := entry
						if e.group != "" && e.group != lastGroup {
							lastGroup = e.group
							ui.Row(c.Key("grp-"+e.group)).Padding(6, 8, 2, 8).Children(func() {
								swarxSectionLabel(c, e.group)
							})
						}
						isSel := i == w.cmdPalette.selected
						row := ui.ButtonBase(c.Key("pal-"+e.id)).
							Label("执行 "+e.title).
							Padding(6, 10).Radius(8).FillWidth()
						if isSel && w.cmdPalette.scrollToSel {
							row.ScrollIntoView(ui.ScrollIntoViewOptions{Block: ui.ScrollNearest})
							w.cmdPalette.scrollToSel = false
						}
						hoverBg := ui.Transparent
						if !isSel && row.Pressed() {
							hoverBg = t.SurfacePressed
						} else if !isSel && row.Hovered() {
							hoverBg = p.SurfaceSubtle
						}
						if isSel {
							row.ZIndex(-1)
						}
						row.Background(swarxAnimateColor(c, row, "pal-bg", hoverBg))
						swarxApplyRowPress(c, row)
						row.Children(func() {
							if isSel {
								ui.Box(c.Key("pal-sel-"+e.id)).
									Absolute().Left(0).Top(0).Right(0).Bottom(0).
									ZIndex(-1).
									Radius(8).
									Background(p.SelectionBg).
									Border(1, p.Hairline).
									PassThrough().
									Transition(ui.ElementTransition{
										Animation: &swarxSpringSnap,
										Match:     cmdPaletteSelectionMatch{},
									})
							}
							ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
								if e.icon != nil {
									iconCol := t.TextMuted
									if isSel {
										iconCol = t.Text
									}
									ui.Icon(c, e.icon).FontSize(13).TextColor(swarxAnimateColor(c, row, "pal-ico", iconCol)).Shrink(0)
									if e.led != nil {
										swarxLED(c, p, *e.led)
									}
								} else {
									switch {
									case e.danger:
										swarxPill(c, e.badge, t.Danger, p.DangerTint)
									case e.group == "待处理":
										swarxPill(c, e.badge, t.Warning, p.WarningTint)
									case isSel:
										swarxPill(c, e.badge, t.Accent, p.AccentTint)
									default:
										swarxPill(c, e.badge, t.TextMuted, p.SurfaceSubtle)
									}
								}
								ui.Column(c).Gap(1).Grow(1).Children(func() {
									titleColor := t.Text
									if isSel {
										titleColor = t.Accent
									}
									ui.Text(c, e.title).FontSize(12).FontWeight(600).TextColor(swarxAnimateColor(c, row, "pal-title", titleColor)).SingleLine().TruncateMiddle()
									if e.subtitle != "" {
										ui.Text(c, e.subtitle).FontSize(10.5).TextColor(t.TextMuted).SingleLine().TruncateMiddle()
									}
								})
								if e.age != "" {
									ui.Text(c, e.age).Font("monospace").FontSize(10.5).TextColor(t.TextMuted).SingleLine().Shrink(0)
								}
								if e.shortcut != "" {
									swarxKeycap(c, p, e.shortcut)
								}
							})
						})
						if row.Clicked() {
							execEntry(e)
						}
					}
				})
			})

			ui.Row(c).Padding(8, 14).AlignItems(ui.Center).FillWidth().
				BorderWidth(1, 0, 0, 0).BorderColor(p.Hairline).Children(func() {
				ui.Text(c, "↑↓ 选择 · ↵ 执行 · Esc 关闭").FontSize(11).TextColor(t.TextMuted).Grow(1)
				ui.Text(c.Key("cmd-palette-count"), fmt.Sprintf("%d 项", len(entries))).
					Font("monospace").FontSize(10.5).TextColor(t.TextMuted).SingleLine().Shrink(0).
					ContentTransition(swarxNumericTransition())
			})
		})
	})
}

func buildAppMenu(wb *Workbench, onOpenWindow func(), onQuit func()) *mygo.Menu {
	dispatch := func(mods ui.Modifiers, key ui.Key) {
		onOpenWindow()
		wb.handleAppShortcut(mods, key)
	}
	return mygo.NewMenu([]*mygo.MenuItem{
		{
			Label: "Swarx",
			Submenu: []*mygo.MenuItem{
				{Role: mygo.RoleAbout},
				{
					ID:     "check-for-updates",
					Label:  "检查更新…",
					Hidden: wb.updates.lookup == nil,
					Click: func(*mygo.MenuItem, *mygo.Window) {
						onOpenWindow()
						wb.beginUpdateCheck(manualUpdateCheck)
					},
				},
				mygo.Separator(),
				{
					Label:       "设置…",
					Accelerator: "CmdOrCtrl+,",
					Click:       func(*mygo.MenuItem, *mygo.Window) { dispatch(ui.Cmd, ui.KeyComma) },
				},
				mygo.Separator(),
				{Role: mygo.RoleServices},
				mygo.Separator(),
				{Role: mygo.RoleHide},
				{Role: mygo.RoleHideOthers},
				{Role: mygo.RoleUnhide},
				mygo.Separator(),
				{
					Label:       "退出 Swarx",
					Accelerator: "CmdOrCtrl+Q",
					Click:       func(*mygo.MenuItem, *mygo.Window) { onQuit() },
				},
			},
		},
		{
			Label: "终端",
			Submenu: []*mygo.MenuItem{
				{
					Label:       "新建终端",
					Accelerator: "CmdOrCtrl+N",
					Click:       func(*mygo.MenuItem, *mygo.Window) { dispatch(ui.Cmd, ui.KeyN) },
				},
				mygo.Separator(),
				{
					Label:       "命令面板",
					Accelerator: "CmdOrCtrl+K",
					Click:       func(*mygo.MenuItem, *mygo.Window) { dispatch(ui.Cmd, ui.KeyK) },
				},
				{
					Label:       "跳至下一个阻塞项",
					Accelerator: "CmdOrCtrl+J",
					Click:       func(*mygo.MenuItem, *mygo.Window) { dispatch(ui.Cmd, ui.KeyJ) },
				},
				mygo.Separator(),
				{
					Label:       "刷新全部状态",
					Accelerator: "CmdOrCtrl+R",
					Click:       func(*mygo.MenuItem, *mygo.Window) { dispatch(ui.Cmd, ui.KeyR) },
				},
			},
		},
		{Role: mygo.RoleEditMenu},
		{
			Label: "视图",
			Submenu: []*mygo.MenuItem{
				{
					Label:       "展开 / 收起侧栏",
					Accelerator: "CmdOrCtrl+\\",
					Click:       func(*mygo.MenuItem, *mygo.Window) { dispatch(ui.Cmd, ui.KeyBackslash) },
				},
				{
					Label:       "查看协作拓扑图",
					Accelerator: "CmdOrCtrl+Shift+G",
					Click:       func(*mygo.MenuItem, *mygo.Window) { dispatch(ui.Cmd|ui.Shift, ui.KeyG) },
				},
				{
					Label:       "查看代码差异",
					Accelerator: "CmdOrCtrl+Shift+D",
					Click:       func(*mygo.MenuItem, *mygo.Window) { dispatch(ui.Cmd|ui.Shift, ui.KeyD) },
				},
				{
					Label:       "终端内搜索",
					Accelerator: "CmdOrCtrl+F",
					Click:       func(*mygo.MenuItem, *mygo.Window) { dispatch(ui.Cmd, ui.KeyF) },
				},
				mygo.Separator(),
				{Role: mygo.RoleToggleFullScreen},
			},
		},
		{Role: mygo.RoleWindowMenu},
	})
}
