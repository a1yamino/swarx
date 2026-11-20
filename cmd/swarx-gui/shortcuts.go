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
)

type guiPrefs struct {
	RailWidth         float32 `json:"rail_width,omitempty"`
	SplitWidth        float32 `json:"split_width,omitempty"`
	RailFilter        int     `json:"rail_filter,omitempty"`
	QuickLaunchTarget string  `json:"quick_launch_target,omitempty"`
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
	if p.SplitWidth >= 280 && p.SplitWidth <= 900 {
		w.splitW = p.SplitWidth
	}
	if p.RailFilter >= railFilterActive && p.RailFilter <= railFilterAll {
		w.railFilter = p.RailFilter
	}
	if strings.TrimSpace(p.QuickLaunchTarget) != "" {
		w.quickLaunchTarget = p.QuickLaunchTarget
	}
	w.lastSavedRailW = w.railW
	w.lastSavedSplitW = w.splitW
	w.lastSavedFilter = w.railFilter
	w.lastSavedTarget = w.quickLaunchTarget
	w.prefsLoaded = true
}

func (w *Workbench) maybeSavePrefs() {
	if w.prefsPath == "" {
		return
	}
	if w.railW == w.lastSavedRailW &&
		w.splitW == w.lastSavedSplitW &&
		w.railFilter == w.lastSavedFilter &&
		w.quickLaunchTarget == w.lastSavedTarget {
		return
	}
	now := time.Now()
	if !w.prefsSaveAt.IsZero() && now.Sub(w.prefsSaveAt) < 400*time.Millisecond {
		return
	}
	w.prefsSaveAt = now
	w.lastSavedRailW = w.railW
	w.lastSavedSplitW = w.splitW
	w.lastSavedFilter = w.railFilter
	w.lastSavedTarget = w.quickLaunchTarget

	p := guiPrefs{
		RailWidth:         w.railW,
		SplitWidth:        w.splitW,
		RailFilter:        w.railFilter,
		QuickLaunchTarget: w.quickLaunchTarget,
	}
	path := w.prefsPath
	go func() {
		if dir := filepath.Dir(path); dir != "" {
			_ = os.MkdirAll(dir, 0o700)
		}
		if b, err := json.MarshalIndent(p, "", "  "); err == nil {
			_ = os.WriteFile(path, b, 0o600)
		}
	}()
}

type cmdPaletteState struct {
	open      bool
	query     string
	selected  int
	needFocus bool
}

type paletteEntry struct {
	id       string
	badge    string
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
	}
	w.requestRedraw()
}

func (w *Workbench) jumpToNextAttention() {
	if len(w.uiAttentionQueue) == 0 {
		w.setStatusHint("当前没有待处理的阻塞项")
		return
	}
	w.jumpToAttention(w.uiAttentionQueue[0])
}

func (w *Workbench) toggleInspector() {
	if w.uiTaskID == "" {
		return
	}
	if w.shouldShowInspector() {
		if w.page != pageWorkbench {
			w.closePage()
		}
		w.inspectorOverride[w.uiTaskID] = false
	} else {
		w.inspectorOverride[w.uiTaskID] = true
	}
	w.requestRedraw()
}

func (w *Workbench) toggleDiffTab() {
	if w.uiTaskID == "" {
		return
	}
	w.inspectorOverride[w.uiTaskID] = true
	if w.sideTab == sideTabDiff {
		w.sideTab = sideTabStream
	} else {
		w.sideTab = sideTabDiff
	}
	w.requestRedraw()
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
	visible := w.visibleRailTasks()
	if idx < 0 || idx >= len(visible) {
		return
	}
	w.focusedWorkerID = ""
	w.selectTask(visible[idx].Task.ID)
	w.focusTerminal = true
	w.requestRedraw()
}

func (w *Workbench) handleWindowEscape() {
	switch {
	case w.policyPopoverOpen:
		w.policyPopoverOpen = false
	case w.termFindOpen:
		w.termFindOpen = false
		if w.uiTerm != nil {
			w.uiTerm.EndSearch()
		}
		w.termLastQuery = ""
		w.focusTerminal = true
	case w.page != pageWorkbench:
		if !w.taskComposer.busy && !w.profileEditor.busy {
			w.closePage()
		}
	case w.focusedWorkerID != "":
		w.focusedWorkerID = ""
		w.boardRecipient = ""
		w.focusTerminal = true
	default:
		return
	}
	w.requestRedraw()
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
	case key == ui.KeyBackslash && !hasShift:
		w.toggleInspector()
		return true
	case key == ui.KeyN && hasShift:
		w.openTaskComposer()
		return true
	case key == ui.KeyN && !hasShift:
		w.quickLaunchSelected(w.activeWorkspacePath())
		return true
	case key == ui.KeyD && hasShift:
		w.toggleDiffTab()
		return true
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
	c.OnWindowShortcut(ui.Cmd, ui.KeyN, func() { w.handleAppShortcut(ui.Cmd, ui.KeyN) })
	c.OnWindowShortcut(ui.Cmd|ui.Shift, ui.KeyN, func() { w.handleAppShortcut(ui.Cmd|ui.Shift, ui.KeyN) })
	c.OnWindowShortcut(ui.Cmd|ui.Shift, ui.KeyD, func() { w.handleAppShortcut(ui.Cmd|ui.Shift, ui.KeyD) })
	c.OnWindowShortcut(ui.Cmd, ui.KeyF, func() { w.handleAppShortcut(ui.Cmd, ui.KeyF) })
	c.OnWindowShortcut(ui.Cmd, ui.KeyComma, func() { w.handleAppShortcut(ui.Cmd, ui.KeyComma) })
	c.OnWindowShortcut(ui.Cmd, ui.KeyR, func() { w.handleAppShortcut(ui.Cmd, ui.KeyR) })
	for i := 0; i < 9; i++ {
		k := ui.Key1 + ui.Key(i)
		c.OnWindowShortcut(ui.Cmd, k, func() { w.handleAppShortcut(ui.Cmd, k) })
	}
	c.OnWindowShortcut(0, ui.KeyEscape, func() { w.handleWindowEscape() })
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
			entries = append(entries, paletteEntry{
				id:       "attn-" + it.TaskID + "-" + string(it.Kind),
				badge:    it.Badge,
				title:    fmt.Sprintf("%s · %s", it.TaskTitle, it.ActionLabel),
				subtitle: it.Summary,
				danger:   it.Severity == SeverityDanger,
				run:      func() { w.jumpToAttention(it) },
			})
		}
	}

	// 2. Tasks (switch active session).
	for _, vm := range w.uiRailTasks {
		v := vm
		wsBase := filepath.Base(v.WorkspacePath)
		if matches(v.Task.Title, v.Task.LeadAgent, v.Branch, wsBase, taskStatusLabel(v.Task.Status)) {
			sub := fmt.Sprintf("%s · %s", formatAgentName(v.Task.LeadAgent), wsBase)
			if v.Branch != "" {
				sub += " · " + v.Branch
			}
			entries = append(entries, paletteEntry{
				id:       "task-" + v.Task.ID,
				badge:    taskStatusLabel(v.Task.Status),
				title:    v.Task.Title,
				subtitle: sub,
				run: func() {
					w.focusedWorkerID = ""
					w.selectTask(v.Task.ID)
					w.focusTerminal = true
				},
			})
		}
	}

	// 3. Built-in workbench commands.
	cmds := []paletteEntry{
		{
			id:       "cmd-quick-launch",
			badge:    "⌘N",
			title:    "新建会话（当前项目）",
			subtitle: w.activeWorkspacePath(),
			run:      func() { w.quickLaunchSelected(w.activeWorkspacePath()) },
		},
		{
			id:       "cmd-new-task",
			badge:    "⌘⇧N",
			title:    "开始协作任务（填写目标与策略）",
			subtitle: "打开完整新建任务表单",
			run:      func() { w.openTaskComposer() },
		},
		{
			id:       "cmd-profiles",
			badge:    "⌘,",
			title:    "打开成员预设配置",
			subtitle: "管理全局与项目 Agent 预设及白名单",
			run:      func() { w.openWorkspaceProfiles() },
		},
		{
			id:       "cmd-jump-attn",
			badge:    "⌘J",
			title:    "跳至下一个阻塞项",
			subtitle: "定位最高优先级的待批权限 / 待澄清 / 待合入",
			run:      func() { w.jumpToNextAttention() },
		},
		{
			id:       "cmd-toggle-inspector",
			badge:    `⌘\`,
			title:    "展开 / 收起右侧检查器",
			subtitle: "在专注终端与协作审阅视图间切换",
			run:      func() { w.toggleInspector() },
		},
		{
			id:       "cmd-toggle-diff",
			badge:    "⌘⇧D",
			title:    "切换右侧 Diff 审阅视图",
			subtitle: "查看当前任务或成员的代码差异",
			run:      func() { w.toggleDiffTab() },
		},
	}
	if w.uiSnap != nil && !w.uiSnap.Task.Status.Terminal() {
		snap := w.uiSnap
		cmds = append(cmds,
			paletteEntry{
				id:       "cmd-spawn-member",
				badge:    "协作",
				title:    "派出后台成员",
				subtitle: "向当前任务派出修复 / 验证 / 通用成员",
				run:      func() { w.openMemberComposer() },
			},
			paletteEntry{
				id:       "cmd-rename-task",
				badge:    "重命名",
				title:    "重命名当前任务",
				subtitle: snap.Task.Title,
				run:      func() { w.openRenameDialog(snap.Task.ID, snap.Task.Title) },
			},
		)
	}
	if w.uiTerm != nil && w.focusedWorkerID == "" {
		cmds = append(cmds, paletteEntry{
			id:       "cmd-term-find",
			badge:    "⌘F",
			title:    "在当前终端内搜索",
			subtitle: "查找终端滚动输出",
			run:      func() { w.toggleTerminalFind() },
		})
	}
	for _, cmd := range cmds {
		if matches(cmd.title, cmd.subtitle, cmd.badge) {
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
	ui.Modal(c.Key("cmd-palette-modal"), &w.cmdPalette.open, func() {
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
			}
		})
		c.OnWindowShortcut(0, ui.KeyUp, func() {
			if len(entries) > 0 {
				w.cmdPalette.selected = (w.cmdPalette.selected - 1 + len(entries)) % len(entries)
			}
		})
		c.OnWindowShortcut(0, ui.KeyEnter, func() {
			if len(entries) > 0 && w.cmdPalette.selected >= 0 && w.cmdPalette.selected < len(entries) {
				execEntry(entries[w.cmdPalette.selected])
			}
		})

		ui.Column(c.Key("cmd-palette-box")).MaxWidth(560).MinWidth(420).Gap(8).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
				ui.Text(c, "快速跳转与命令").Bold().FontSize(13).Grow(1)
				ui.Text(c, "↑↓ 选择 · Enter 执行 · Esc 关闭").FontSize(11).TextColor(t.TextMuted)
			})
			in := ui.TextInput(c.Key("cmd-palette-input"), &w.cmdPalette.query).
				Label("搜索任务、成员或命令").
				Placeholder("输入任务名、项目名、阻塞状态或命令…").
				FillWidth()
			if w.cmdPalette.needFocus {
				in.Focus()
				w.cmdPalette.needFocus = false
			}
			if in.Changed() {
				w.cmdPalette.selected = 0
			}
			if in.Submitted() && len(entries) > 0 && w.cmdPalette.selected >= 0 && w.cmdPalette.selected < len(entries) {
				execEntry(entries[w.cmdPalette.selected])
				return
			}

			ui.Scroll(c.Key("cmd-palette-list")).MaxHeight(340).FillWidth().Children(func() {
				ui.Column(c).Gap(4).FillWidth().Children(func() {
					if len(entries) == 0 {
						ui.Text(c, "没有匹配的任务或命令。").FontSize(12).TextColor(t.TextMuted).Padding(12)
						return
					}
					for i, entry := range entries {
						e := entry
						isSel := i == w.cmdPalette.selected
						row := ui.ButtonBase(c.Key("pal-" + e.id)).
							Label("执行 " + e.title).
							Padding(7, 10).Radius(6).FillWidth()
						if isSel {
							row.Background(t.Surface).Border(1.5, t.Accent)
						} else {
							row.Border(1, ui.Transparent)
						}
						row.Children(func() {
							ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
								badge := ui.Badge(c, e.badge)
								if e.danger {
									badge.Background(t.Danger).TextColor(t.AccentText)
								} else if isSel {
									badge.Background(t.Accent).TextColor(t.AccentText)
								}
								ui.Column(c).Gap(2).Grow(1).Children(func() {
									ui.Text(c, e.title).Bold().FontSize(12).SingleLine()
									if e.subtitle != "" {
										ui.Text(c, e.subtitle).FontSize(11).TextColor(t.TextMuted).SingleLine()
									}
								})
							})
						})
						if row.Clicked() {
							execEntry(e)
						}
					}
				})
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
				mygo.Separator(),
				{
					Label:       "成员配置…",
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
					Label:       "退出工作台（保持 daemon 运行）",
					Accelerator: "CmdOrCtrl+Q",
					Click:       func(*mygo.MenuItem, *mygo.Window) { onQuit() },
				},
			},
		},
		{
			Label: "任务",
			Submenu: []*mygo.MenuItem{
				{
					Label:       "新建默认会话",
					Accelerator: "CmdOrCtrl+N",
					Click:       func(*mygo.MenuItem, *mygo.Window) { dispatch(ui.Cmd, ui.KeyN) },
				},
				{
					Label:       "开始协作任务…",
					Accelerator: "CmdOrCtrl+Shift+N",
					Click:       func(*mygo.MenuItem, *mygo.Window) { dispatch(ui.Cmd|ui.Shift, ui.KeyN) },
				},
				mygo.Separator(),
				{
					Label:       "命令与任务切换面板",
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
					Label:       "展开 / 收起右侧检查器",
					Accelerator: "CmdOrCtrl+\\",
					Click:       func(*mygo.MenuItem, *mygo.Window) { dispatch(ui.Cmd, ui.KeyBackslash) },
				},
				{
					Label:       "切换 Diff 审阅",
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
