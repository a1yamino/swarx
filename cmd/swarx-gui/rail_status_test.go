package main

import (
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestRailDisplaysCompletedTaskWithLiveTerminal(t *testing.T) {
	wb := NewWorkbench(nil, "", "")
	task := protocol.Task{ID: "task-done", Title: "Finished task", Status: protocol.TaskActive}
	wb.uiSessions = []protocol.PTYSession{{ID: "pty-live", TaskID: task.ID, Status: "running"}}
	tester := ui.NewTester(func(c *ui.Context) { wb.renderConversationRow(c, swarxPaletteOf(c), railTaskVM{Task: task}) }, 400, 80)
	if tester.HasText("已完工") {
		t.Fatal("active task rendered as completed")
	}
	task.Status = protocol.TaskCompleted
	tester.Frame()
	if !tester.HasText("已完工") {
		t.Fatal("completed task lacks its terminal label while PTY stays running")
	}
}
