package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

func chooseSidebarAction(t *testing.T, tester *ui.Tester, row, action string) {
	t.Helper()
	if err := tester.RightClick(row); err != nil {
		t.Fatalf("right-click %q: %v", row, err)
	}
	if err := tester.ChooseMenuItem(action); err != nil {
		t.Fatalf("choose %q on %q: %v", action, row, err)
	}
}

// TestSidebarLifecycleInteractions drives the real view and daemon against a
// temporary database and projects. It checks stored state, not just menu clicks.
func TestSidebarLifecycleInteractions(t *testing.T) {
	ctx := context.Background()
	cli := startLeadTestDaemon(t)
	project := t.TempDir()
	otherProject := t.TempDir()
	marker := filepath.Join(project, "keep.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	create := func(path, title string) string {
		t.Helper()
		resp, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: path, Title: title, LeadAgent: "shell"})
		if err != nil {
			t.Fatalf("create %s: %v", title, err)
		}
		return resp.Task.ID
	}
	target := create(project, "验收对话")
	neighbor := create(project, "同项目保留")
	archivedNeighbor := create(project, "归档项目保留")
	other := create(otherProject, "其他项目保留")
	ordinary := create(otherProject, "普通待删除")
	if snapshot, err := cli.GetTask(ctx, target); err != nil {
		t.Fatal(err)
	} else {
		project = snapshot.Workspace.RootPath
	}

	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tester := ui.NewTester(wb.View, 1380, 800)
	click := func(label string) {
		t.Helper()
		if err := tester.Click(label); err != nil {
			t.Fatalf("click %q: %v (visible %q)", label, err, tester.Texts())
		}
	}
	state := func(id string) (bool, bool) {
		snapshot, err := cli.GetTask(ctx, id)
		if protocol.IsCode(err, protocol.ErrNotFound) {
			return false, false
		}
		if err != nil {
			t.Fatalf("read task %s: %v", id, err)
		}
		return true, snapshot.Task.Archived
	}
	waitUI(t, tester, "initial projects and conversations", func() bool {
		return tester.HasText("验收对话") && tester.HasText("同项目保留") && tester.HasText("其他项目保留")
	})

	if tester.HasText("对话操作 验收对话") || tester.HasText("项目操作 "+project) {
		t.Fatal("sidebar still shows per-row overflow buttons")
	}

	click("验收对话")
	waitUI(t, tester, "target selected", func() bool { return wb.uiTaskID == target })
	chooseSidebarAction(t, tester, "验收对话", "归档对话")
	waitUI(t, tester, "archive persists and selects another conversation in the project", func() bool {
		exists, archived := state(target)
		return exists && archived && !tester.HasText("验收对话") && tester.HasText("已归档 (1)") &&
			(wb.uiTaskID == neighbor || wb.uiTaskID == archivedNeighbor)
	})
	click("展开归档对话 " + project)
	waitUI(t, tester, "archived conversation visible", func() bool { return tester.HasText("验收对话") })
	chooseSidebarAction(t, tester, "验收对话", "恢复对话")
	waitUI(t, tester, "restore persists", func() bool {
		exists, archived := state(target)
		return exists && !archived && tester.HasText("验收对话") && !tester.HasText("已归档 (1)")
	})

	// Test deletion from the archived section as well as cancel and confirm.
	chooseSidebarAction(t, tester, "验收对话", "归档对话")
	waitUI(t, tester, "conversation archived again", func() bool {
		exists, archived := state(target)
		return exists && archived && tester.HasText("已归档 (1)")
	})
	if !tester.HasText("验收对话") {
		click("展开归档对话 " + project)
	}
	chooseSidebarAction(t, tester, "验收对话", "删除对话")
	waitUI(t, tester, "delete conversation confirmation", func() bool { return tester.HasText("删除对话？") })
	click("取消")
	waitUI(t, tester, "conversation deletion cancelled", func() bool { return !tester.HasText("删除对话？") })
	if exists, archived := state(target); !exists || !archived {
		t.Fatal("cancelling deleted or restored the archived conversation")
	}
	chooseSidebarAction(t, tester, "验收对话", "删除对话")
	waitUI(t, tester, "delete conversation confirmation reopened", func() bool { return tester.HasText("删除对话？") })
	click("删除对话")
	waitUI(t, tester, "conversation deleted", func() bool {
		exists, _ := state(target)
		return !exists && !tester.HasText("验收对话")
	})
	if exists, _ := state(neighbor); !exists {
		t.Fatal("deleting a conversation removed its neighbor")
	}

	chooseSidebarAction(t, tester, "普通待删除", "删除对话")
	waitUI(t, tester, "ordinary conversation deletion confirmation", func() bool { return tester.HasText("删除对话？") })
	click("删除对话")
	waitUI(t, tester, "ordinary conversation deleted", func() bool {
		exists, _ := state(ordinary)
		return !exists && !tester.HasText("普通待删除")
	})
	if exists, _ := state(other); !exists {
		t.Fatal("deleting an ordinary conversation removed its neighbor")
	}

	chooseSidebarAction(t, tester, "归档项目保留", "归档对话")
	waitUI(t, tester, "project has archived conversation", func() bool {
		exists, archived := state(archivedNeighbor)
		return exists && archived
	})
	chooseSidebarAction(t, tester, "折叠项目 "+project, "删除项目")
	waitUI(t, tester, "delete project confirmation", func() bool { return tester.HasText("删除项目？") })
	click("取消")
	waitUI(t, tester, "project deletion cancelled", func() bool { return !tester.HasText("删除项目？") })
	if exists, _ := state(neighbor); !exists {
		t.Fatal("cancelling project deletion removed a conversation")
	}
	if exists, archived := state(archivedNeighbor); !exists || !archived {
		t.Fatal("cancelling project deletion changed the archived conversation")
	}
	chooseSidebarAction(t, tester, "折叠项目 "+project, "删除项目")
	waitUI(t, tester, "delete project confirmation reopened", func() bool { return tester.HasText("删除项目？") })
	click("删除项目")
	waitUI(t, tester, "project deleted", func() bool {
		exists, _ := state(neighbor)
		archivedExists, _ := state(archivedNeighbor)
		return !exists && !archivedExists && !tester.HasText("同项目保留")
	})
	if exists, _ := state(other); !exists {
		t.Fatal("project deletion removed the other project's conversation")
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatalf("project file changed after deletion: %q, %v", data, err)
	}
}

func TestSidebarArchivedOnlyAndShortcut(t *testing.T) {
	ctx := context.Background()
	cli := startLeadTestDaemon(t)
	project := t.TempDir()
	create := func(title string) string {
		t.Helper()
		resp, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: project, Title: title, LeadAgent: "shell"})
		if err != nil {
			t.Fatal(err)
		}
		return resp.Task.ID
	}
	archivedID := create("快捷键归档对话")
	ordinaryID := create("快捷键普通对话")
	if snapshot, err := cli.GetTask(ctx, archivedID); err != nil {
		t.Fatal(err)
	} else {
		project = snapshot.Workspace.RootPath
	}
	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tester := ui.NewTester(wb.View, 1380, 800)
	click := func(label string) {
		t.Helper()
		if err := tester.Click(label); err != nil {
			t.Fatalf("click %q: %v (visible %q)", label, err, tester.Texts())
		}
	}
	waitUI(t, tester, "both conversations visible", func() bool {
		return tester.HasText("快捷键归档对话") && tester.HasText("快捷键普通对话")
	})
	chooseSidebarAction(t, tester, "快捷键归档对话", "归档对话")
	waitUI(t, tester, "archived row hidden", func() bool {
		return tester.HasText("已归档 (1)") && !tester.HasText("快捷键归档对话") && wb.uiTaskID == ordinaryID
	})
	tester.Key(ui.Cmd, ui.Key2)
	tester.Frame()
	if wb.uiTaskID != ordinaryID {
		t.Fatalf("Cmd+2 selected hidden archived conversation: got %q", wb.uiTaskID)
	}
	click("展开归档对话 " + project)
	waitUI(t, tester, "archived row expanded", func() bool { return tester.HasText("快捷键归档对话") })
	tester.Key(ui.Cmd, ui.Key2)
	waitUI(t, tester, "Cmd+2 selects expanded archived row", func() bool { return wb.uiTaskID == archivedID })
	click("收起归档对话 " + project)
	tester.Key(ui.Cmd, ui.Key1)
	waitUI(t, tester, "Cmd+1 selects ordinary row", func() bool { return wb.uiTaskID == ordinaryID })
	chooseSidebarAction(t, tester, "快捷键普通对话", "删除对话")
	waitUI(t, tester, "ordinary deletion confirmation", func() bool { return tester.HasText("删除对话？") })
	click("删除对话")
	waitUI(t, tester, "archived-only project remains manageable", func() bool {
		_, err := cli.GetTask(ctx, ordinaryID)
		return protocol.IsCode(err, protocol.ErrNotFound) && wb.uiTaskID == "" &&
			!tester.HasText("快捷键普通对话") && !tester.HasText("删除对话？") &&
			tester.HasText("展开归档对话 "+project)
	})
	click("展开归档对话 " + project)
	waitUI(t, tester, "archived-only row available", func() bool { return tester.HasText("快捷键归档对话") })
	chooseSidebarAction(t, tester, "快捷键归档对话", "恢复对话")
	waitUI(t, tester, "archived-only conversation restored", func() bool {
		snapshot, err := cli.GetTask(ctx, archivedID)
		return err == nil && !snapshot.Task.Archived && tester.HasText("快捷键归档对话")
	})

	chooseSidebarAction(t, tester, "快捷键归档对话", "删除对话")
	waitUI(t, tester, "last conversation deletion confirmation", func() bool { return tester.HasText("删除对话？") })
	click("删除对话")
	waitUI(t, tester, "empty project retained", func() bool {
		_, err := cli.GetTask(ctx, archivedID)
		return protocol.IsCode(err, protocol.ErrNotFound) && wb.uiTaskID == "" &&
			!tester.HasText("快捷键归档对话") && !tester.HasText("删除对话？") &&
			tester.HasText("在项目新建对话 "+project)
	})
	click("在项目新建对话 " + project)
	waitUI(t, tester, "new conversation opened for empty project", func() bool {
		return tester.HasText("项目目录路径") && tester.HasText("开始对话") && wb.taskComposer.workspace == project
	})
	click("返回")
	waitUI(t, tester, "new conversation dismissed", func() bool {
		return !tester.HasText("项目目录路径") && tester.HasText("折叠项目 "+project)
	})
	chooseSidebarAction(t, tester, "折叠项目 "+project, "删除项目")
	waitUI(t, tester, "empty project deletion confirmation", func() bool { return tester.HasText("删除项目？") })
	click("删除项目")
	waitUI(t, tester, "welcome page after deleting empty project", func() bool {
		return !tester.HasText("折叠项目 "+project) && tester.HasText("本地多智能体协同工作台") && !wb.hasWorkspaceView()
	})
}
