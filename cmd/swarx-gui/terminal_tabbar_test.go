package main

import (
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestTerminalTabsKeepProjectScopeAndScrollIndependently(t *testing.T) {
	w := NewWorkbench(nil, "", "")
	created := time.Unix(100, 0)
	first := protocol.AgentTab{ID: "first", WorkspaceID: "main", Title: "Shell", Provider: "shell", PTYSessionID: "first-pty", CreatedAt: created}
	linked := protocol.AgentTab{ID: "linked", WorkspaceID: "linked", Title: "关联工作树中的长终端名称", Provider: "shell", CreatedAt: created.Add(time.Second)}
	last := protocol.AgentTab{ID: "last", WorkspaceID: "main", Title: "最右侧终端标签长名称", Provider: "shell", CreatedAt: created.Add(2 * time.Second)}

	w.store.workspaces = []protocol.Workspace{
		{ID: "main", RootPath: "/project", ProjectPath: "/project"},
		{ID: "linked", RootPath: "/linked", ProjectPath: "/project"},
		{ID: "other", RootPath: "/other", ProjectPath: "/other"},
		{ID: "empty", RootPath: "/empty", ProjectPath: "/empty"},
	}
	w.store.agentTabs = []protocol.AgentTab{
		last, linked, first,
		{ID: "outside", WorkspaceID: "other", Title: "其他项目终端"},
		{ID: "archived", WorkspaceID: "main", Title: "已归档终端", Archived: true},
	}
	w.store.activeTabID = first.ID
	w.store.ptySessions = []protocol.PTYSession{{ID: first.PTYSessionID, TabID: first.ID, Status: protocol.PTYRunning}}

	tt := ui.NewTester(func(c *ui.Context) {
		w.syncUIState()
		p := applySwarxTheme(c)
		ui.Column(c).Fill().Children(func() {
			w.renderWorkspaceBar(c, p)
			if w.uiActiveTabID != "" {
				w.renderTerminalPane(c)
			}
		})
	}, 235, 145)
	var got []string
	for _, row := range w.projectTerminalTabs() {
		got = append(got, row.Tab.ID)
	}
	if !slices.Equal(got, []string{first.ID, linked.ID, last.ID}) {
		t.Fatalf("project tab scope and creation order = %v", got)
	}
	firstAccess, ok := tt.AccessByRole(ui.RoleTab, first.Title)
	if !ok || firstAccess.Offscreen || !firstAccess.Selected {
		t.Fatalf("initial tab should be visible and selected: %+v", firstAccess)
	}
	right, ok := tt.AccessByRole(ui.RoleButton, "改动")
	if !ok || right.Offscreen || right.Bounds.X+right.Bounds.W > 235 {
		t.Fatalf("right action must remain visible with overflowing tabs: %+v", right)
	}
	tt.Scroll(firstAccess.Bounds.X+10, firstAccess.Bounds.Y+10, 600, 0)
	tt.Frame()
	lastAccess, ok := tt.AccessByRole(ui.RoleTab, last.Title)
	if !ok || lastAccess.Offscreen || lastAccess.Bounds.W <= 0 || lastAccess.Bounds.X+lastAccess.Bounds.W > right.Bounds.X {
		t.Fatalf("sideways scroll must reveal the last tab within the left area: %+v", lastAccess)
	}
	if err := tt.Click("改动"); err != nil || w.sideTab != sideTabDiff || !w.shouldShowInspector() {
		t.Fatalf("right action should open changes after scrolling: %v", err)
	}

	// A selection made from the sidebar must also reveal the selected top tab.
	w.mu.Lock()
	w.store.activeTabID = linked.ID
	w.store.bump()
	w.mu.Unlock()
	tt.Frame()
	linkedAccess, ok := tt.AccessByRole(ui.RoleTab, linked.Title)
	if !ok || linkedAccess.Offscreen || !linkedAccess.Selected {
		t.Fatalf("linked-worktree selection after overflow: %+v", linkedAccess)
	}
	w.mu.Lock()
	w.store.activeTabID = first.ID
	w.store.ptyActivities[first.PTYSessionID] = protocol.PTYActivity{ForegroundProvider: protocol.AgentCodex}
	w.store.bump()
	w.mu.Unlock()
	tt.Frame()
	firstAccess, ok = tt.AccessByRole(ui.RoleTab, first.Title)
	if !ok || firstAccess.Offscreen || !firstAccess.Selected {
		t.Fatalf("Shell label should stay visible and selected with Codex in the foreground: %+v", firstAccess)
	}
	if _, ok := tt.AccessByRole(ui.RoleTab, "Codex"); ok {
		t.Fatal("foreground provider replaced the persisted title")
	}
	if !tt.HasText("Codex") {
		t.Fatal("the terminal pane should identify the current foreground provider")
	}

	w.selectedWorkspace = "/empty"
	w.mu.Lock()
	w.store.activeTabID = ""
	w.store.bump()
	w.mu.Unlock()
	tt.Frame()
	if _, ok := tt.AccessByRole(ui.RoleTabList, "项目终端"); ok {
		t.Fatal("empty projects should leave the tab area blank")
	}
}
