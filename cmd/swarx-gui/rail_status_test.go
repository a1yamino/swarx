package main

import (
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestRailDisplaysCompletedTaskWithLiveTerminal(t *testing.T) {
	wb := NewWorkbench(nil, "", "")
	task := protocol.Task{ID: "task-done", Title: "Finished task", Status: protocol.TaskActive}
	wb.store.ptySessions = []protocol.PTYSession{{ID: "pty-live", TaskID: task.ID, Status: protocol.PTYRunning}}
	tester := ui.NewTester(func(c *ui.Context) {
		wb.store.rememberTask(task)
		wb.store.bump()
		wb.syncUIState()
		wb.renderConversationRow(c, swarxPaletteOf(c), wb.uiRailTasks[0])
	}, 400, 80)
	if tester.HasText("已完工") {
		t.Fatal("active task rendered as completed")
	}
	task.Status = protocol.TaskCompleted
	tester.Frame()
	if !tester.HasText("已完工") {
		t.Fatal("completed task lacks its terminal label while PTY stays running")
	}
	task.Status = protocol.TaskActive
	task.Round = 2
	tester.Frame()
	if tester.HasText("已完工") {
		t.Fatal("reopened task still displays completed label")
	}
}

func TestSidePanelFiltersMembersAndShowsRoundDividerWhenReopened(t *testing.T) {
	wb := NewWorkbench(nil, "", "")
	wb.uiSnap = &protocol.TaskSnapshot{
		Task: protocol.Task{ID: "task-r2", Title: "Reopened task", Status: protocol.TaskActive, Round: 2, LeadAgent: protocol.AgentCodex},
		Workers: []protocol.Worker{
			{ID: "w1", TaskID: "task-r2", Round: 1, Name: "fixer-r1", Role: protocol.RoleFixer, Driver: protocol.AgentCodex, Status: protocol.WorkerStopped},
			{ID: "w2", TaskID: "task-r2", Round: 2, Name: "fixer-r2", Role: protocol.RoleFixer, Driver: protocol.AgentCodex, Status: protocol.WorkerRunning},
		},
	}
	wb.uiBoard = []protocol.BoardPost{
		{ID: "p1", Seq: 1, AuthorID: "lead", Kind: protocol.PostTaskReopened, Body: "开始第 2 轮协作", Metadata: map[string]any{"round": float64(2)}},
	}
	wb.sideTab = sideTabMembers
	tester := ui.NewTester(func(c *ui.Context) { wb.renderMembersTab(c) }, 420, 320)
	if !tester.HasText("显示历史轮次") || !tester.HasText("@fixer-r2") || tester.HasText("@fixer-r1") {
		t.Fatal("expected round 2 filter bar, round 2 member visible, and round 1 member hidden by default")
	}
	wb.sideTab = sideTabBoard
	boardTester := ui.NewTester(func(c *ui.Context) { wb.renderBoardPosts(c, nil) }, 420, 320)
	if !boardTester.HasText("第 2 轮协作") {
		t.Fatal("expected round 2 divider on board timeline")
	}
}
