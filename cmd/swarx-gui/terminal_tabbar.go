package main

import (
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
)

func (w *Workbench) projectTerminalTabs() []railTaskVM {
	workspace := w.inspectorWorkspace()
	if workspace.ID == "" {
		if tab := w.activeAgentTab(); tab != nil {
			workspace.ID = tab.WorkspaceID
		}
	}
	if workspace.ID == "" {
		return nil
	}

	var tabs []railTaskVM
	for _, row := range w.uiRailTasks {
		tab := row.Tab
		if tab == nil || tab.ID == "" || tab.Archived {
			continue
		}
		if tab.WorkspaceID == workspace.ID || (workspace.ProjectPath != "" && row.ProjectPath == workspace.ProjectPath) {
			tabs = append(tabs, row)
		}
	}
	// Keep tab order and titles stable while the foreground icon changes.
	slices.SortFunc(tabs, func(a, b railTaskVM) int {
		if order := a.Tab.CreatedAt.Compare(b.Tab.CreatedAt); order != 0 {
			return order
		}
		return strings.Compare(a.Tab.ID, b.Tab.ID)
	})
	return tabs
}

func (w *Workbench) renderTerminalTabs(c *ui.Context, p swarxPalette) {
	tabs := w.projectTerminalTabs()
	selectionChanged := w.terminalTabsSelection != w.uiActiveTabID
	w.terminalTabsSelection = w.uiActiveTabID
	if len(tabs) == 0 {
		ui.Spacer(c)
		return
	}

	t := c.Theme()
	ui.ScrollHorizontal(c.Key("terminal-tabs")).
		Role(ui.RoleTabList).Label("项目终端").
		Grow(1).Basis(0).MinWidth(0).Height(26).
		Gap(3).AlignItems(ui.Center).Children(func() {
		for _, row := range tabs {
			tab := row.Tab
			title := strings.TrimSpace(tab.Title)
			if title == "" {
				title = formatAgentName(tab.Provider)
			}
			selected := tab.ID == w.uiActiveTabID
			button := ui.ButtonBase(c.Key("terminal-tab-"+tab.ID)).
				Role(ui.RoleTab).Label(title).AccessSelected(selected).Tooltip(title).
				Height(24).Shrink(0).AlignItems(ui.Center).Gap(5).Padding(0, 8).Radius(5)
			fg := t.TextMuted
			switch {
			case selected:
				button.Background(p.SelectionBg)
				fg = t.Text
			case button.Pressed():
				button.Background(t.SurfacePressed)
				fg = t.Text
			case button.Hovered():
				button.Background(t.SurfaceHover)
				fg = t.Text
			}
			button.Children(func() {
				ui.Icon(c, w.railEntryIcon(row)).FontSize(11.5).TextColor(fg).Shrink(0)
				ui.Text(c, title).FontSize(11).TextColor(fg).SingleLine().Ellipsis("…").MaxWidth(128)
			})
			if selected && selectionChanged {
				button.ScrollIntoView()
			}
			if button.Clicked() {
				w.focusedWorkerID = ""
				w.selectTab(tab.ID)
				w.focusTerminal = true
			}
		}
	})
}
