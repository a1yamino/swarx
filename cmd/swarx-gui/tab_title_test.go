package main

import (
	"cmp"
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func TestTerminalTabRenameAndRestoreThroughMenus(t *testing.T) {
	ctx := t.Context()
	cli := startLeadTestDaemon(t)
	workspace := t.TempDir()
	const shellTitle, agyTitle = "Shell 终端", "AGY 终端"
	const customShellTitle, customAGYTitle = "服务日志", "界面调试"
	shell, err := cli.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{WorkspacePath: workspace, Title: shellTitle, Provider: "shell"})
	testutil.NoError(t, err)
	agy, err := cli.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{WorkspacePath: workspace, Title: agyTitle, Provider: protocol.AgentAntigravity})
	testutil.NoError(t, err)
	assertSaved := func(tabID, automaticTitle, customTitle string) {
		t.Helper()
		tab, err := cli.GetAgentTab(ctx, tabID)
		testutil.NoError(t, err)
		if tab.Title != cmp.Or(customTitle, automaticTitle) || tab.CustomTitle != customTitle || tab.ActiveTaskID != "" {
			t.Fatalf("tab %s has wrong titles or collaboration binding: %+v", tabID, tab)
		}
	}
	rename := func(tt *ui.Tester, wb *Workbench, title string) {
		t.Helper()
		waitUI(t, tt, "tab rename dialog", func() bool {
			return tt.HasText("标签名称") && tt.HasText("保存名称")
		})
		tt.Key(ui.Cmd, ui.KeyA)
		tt.Type(title)
		clickUI(t, tt, "保存名称")
		waitUI(t, tt, "renamed terminal label", func() bool {
			return !wb.renameDialog.open && slices.Contains(tt.Texts(), title)
		})
	}
	runCommand := func(tt *ui.Tester, wb *Workbench, command string) {
		t.Helper()
		tt.Key(ui.Cmd, ui.KeyK)
		waitUI(t, tt, "command palette", func() bool { return wb.cmdPalette.open })
		tt.Type(command)
		waitUI(t, tt, "terminal command", func() bool { return tt.HasText("执行 " + command) })
		tt.Key(0, ui.KeyEnter)
	}

	wb := loadTestWorkbench(t, ctx, cli, "", "")
	tt := ui.NewTester(wb.View, 1380, 800)
	waitUI(t, tt, "both terminal tabs", func() bool { return tt.HasText(shellTitle) && tt.HasText(agyTitle) })
	clickUI(t, tt, shellTitle)
	waitUI(t, tt, "Shell selected without a task", func() bool { return wb.uiActiveTabID == shell.ID && wb.uiTaskID == "" })
	rightClickUI(t, tt, agyTitle)
	if slices.Contains(tt.Menu(), "恢复自动命名") {
		t.Fatal("an automatic label unexpectedly offered a reset")
	}
	chooseMenuItemUI(t, tt, "重命名终端标签")
	rename(tt, wb, customAGYTitle)
	if wb.uiActiveTabID != shell.ID {
		t.Fatalf("right-click renamed or selected the wrong target: active tab %q", wb.uiActiveTabID)
	}
	assertSaved(agy.ID, agyTitle, customAGYTitle)
	assertSaved(shell.ID, shellTitle, "")

	runCommand(tt, wb, "重命名终端标签")
	rename(tt, wb, customShellTitle)
	assertSaved(shell.ID, shellTitle, customShellTitle)

	wb.DetachPTY()
	reopened := loadTestWorkbench(t, ctx, cli, "", "")
	tt = ui.NewTester(reopened.View, 1380, 800)
	waitUI(t, tt, "reopened workbench restored both custom labels", func() bool {
		labels := tt.Texts()
		return slices.Contains(labels, customShellTitle) && slices.Contains(labels, customAGYTitle)
	})
	clickUI(t, tt, customAGYTitle)
	waitUI(t, tt, "AGY selected without a task", func() bool { return reopened.uiActiveTabID == agy.ID && reopened.uiTaskID == "" })
	runCommand(tt, reopened, "恢复自动命名")
	waitUI(t, tt, "AGY automatic label restored", func() bool {
		labels := tt.Texts()
		return slices.Contains(labels, agyTitle) && !slices.Contains(labels, customAGYTitle)
	})
	assertSaved(agy.ID, agyTitle, "")
	assertSaved(shell.ID, shellTitle, customShellTitle)

	rightClickUI(t, tt, customShellTitle)
	chooseMenuItemUI(t, tt, "恢复自动命名")
	waitUI(t, tt, "Shell automatic label restored", func() bool {
		labels := tt.Texts()
		return slices.Contains(labels, shellTitle) && !slices.Contains(labels, customShellTitle)
	})
	assertSaved(shell.ID, shellTitle, "")
	tasks, err := cli.ListTasks(ctx, client.ListTasksFilter{})
	testutil.NoError(t, err)
	if len(tasks.Tasks) != 0 {
		t.Fatalf("renaming terminals created collaboration tasks: %+v", tasks.Tasks)
	}
}
