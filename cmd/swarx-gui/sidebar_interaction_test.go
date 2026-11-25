package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/ptyhost"
)

func TestPureAgentTabRailAttachmentAndDecoupledSwarmSwitcher(t *testing.T) {
	daemon := startTestDaemonServer(t)
	wsDir := t.TempDir()
	now := time.Now().UTC()

	hostedPTY, err := daemon.ptyMgr.Start(ptyhost.StartOptions{
		ID:          "tab_pure_pty",
		WorkspaceID: "ws_1",
		TabID:       "tab_pure",
		Command:     "/bin/sh",
		Env:         map[string]string{"PS1": "TAB$ ", "ENV": ""},
		Cols:        80,
		Rows:        24,
	})
	if err != nil {
		t.Fatalf("start pure tab PTY: %v", err)
	}
	_ = hostedPTY

	daemon.mu.Lock()
	daemon.tasks = []protocol.Task{
		{
			ID:          "task_hist_1",
			WorkspaceID: "ws_1",
			Title:       "历史协作 Alpha",
			Goal:        "修复调度",
			LeadAgent:   protocol.AgentCodex,
			Status:      protocol.TaskCompleted,
			Round:       1,
			CreatedAt:   now,
			UpdatedAt:   now,
		},
		{
			ID:          "task_hist_2",
			WorkspaceID: "ws_1",
			Title:       "历史协作 Beta",
			Goal:        "补齐文档",
			LeadAgent:   protocol.AgentCodex,
			Status:      protocol.TaskActive,
			Round:       1,
			CreatedAt:   now,
			UpdatedAt:   now,
		},
	}
	daemon.snapshots["task_hist_1"] = protocol.TaskSnapshot{
		Task:      daemon.tasks[0],
		Workspace: protocol.Workspace{ID: "ws_1", RootPath: wsDir},
	}
	daemon.snapshots["task_hist_2"] = protocol.TaskSnapshot{
		Task:      daemon.tasks[1],
		Workspace: protocol.Workspace{ID: "ws_1", RootPath: wsDir},
	}
	daemon.boards["task_hist_1"] = []protocol.BoardPost{{ID: "b1", TaskID: "task_hist_1", Seq: 1, AuthorID: "lead", Kind: protocol.PostReply, Body: "Alpha 协作结论", CreatedAt: now}}
	daemon.boards["task_hist_2"] = []protocol.BoardPost{{ID: "b2", TaskID: "task_hist_2", Seq: 1, AuthorID: "lead", Kind: protocol.PostReply, Body: "Beta 协作进行中", CreatedAt: now}}
	daemon.agentTabs = []protocol.AgentTab{
		{
			ID:           "tab_pure",
			WorkspaceID:  "ws_1",
			Title:        "Codex Main",
			Provider:     protocol.AgentCodex,
			Cwd:          wsDir,
			PTYSessionID: "tab_pure_pty",
			CreatedAt:    now,
			UpdatedAt:    now,
		},
	}
	daemon.mu.Unlock()

	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, wsDir, "/bin/sh")
	defer wb.DetachPTY()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	wb.selectTab("tab_pure")

	tt := ui.NewTester(wb.View, 1380, 820)
	waitUI(t, tt, "pure AgentTab attached to PTY with collapsed inspector", func() bool {
		return wb.uiActiveTabID == "tab_pure" &&
			wb.uiTaskID == "" &&
			wb.uiTerm != nil &&
			strings.Contains(wb.uiTerm.Text(), "TAB$") &&
			!wb.shouldShowInspector() &&
			tt.HasText("Codex Main")
	})
	origSession := wb.uiSessionID

	// Expanding the right Swarm inspector on an unbound tab displays the project switcher.
	if err := tt.Click("展开侧栏"); err != nil {
		t.Fatalf("click 展开侧栏: %v", err)
	}
	waitUI(t, tt, "decoupled swarm switcher rendered", func() bool {
		return wb.shouldShowInspector() && tt.HasText("项目协作切换") && tt.HasText("历史协作 Beta")
	})

	// Switch inspector to Alpha while keeping the pure AgentTab PTY uninterrupted.
	if err := tt.Click("查看协作 历史协作 Alpha"); err != nil {
		t.Fatalf("click Alpha switcher pill: %v", err)
	}
	waitUI(t, tt, "inspector displays Alpha while active tab and PTY stay unchanged", func() bool {
		return wb.uiTaskID == "task_hist_1" &&
			wb.uiActiveTabID == "tab_pure" &&
			wb.uiSessionID == origSession &&
			wb.uiTerm != nil
	})
}
