package main

import (
	"context"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestSwarmGraphTopologyWeightsAndStepReplay(t *testing.T) {
	daemon := startTestDaemonServer(t)
	now := time.Now().UTC()

	daemon.mu.Lock()
	snap := daemon.snapshots["task_csv"]
	snap.Workers = []protocol.Worker{
		{ID: "w_fixer", TaskID: "task_csv", Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Driver: protocol.AgentAntigravity, Status: protocol.WorkerRunning},
		{ID: "w_verifier", TaskID: "task_csv", Name: "verifier", Role: protocol.RoleVerifier, ProfileID: "codex-verify", Driver: protocol.AgentCodex, Status: protocol.WorkerIdle},
	}
	snap.MemberCursors = []protocol.MemberCursor{
		{TaskID: "task_csv", MemberID: "fixer", LastReadSeq: 2, LastProcessedSeq: 2},
	}
	daemon.snapshots["task_csv"] = snap

	daemon.boards["task_csv"] = []protocol.BoardPost{
		{ID: "g1", TaskID: "task_csv", Seq: 1, AuthorID: protocol.MemberLead, Kind: protocol.PostBrief, Recipients: []string{"fixer"}, Body: "开始修复", CreatedAt: now},
		{ID: "g2", TaskID: "task_csv", Seq: 2, AuthorID: "fixer", Kind: protocol.PostSubmitVerify, Recipients: []string{"verifier"}, Body: "送验 1", CreatedAt: now},
		{ID: "g3", TaskID: "task_csv", Seq: 3, AuthorID: "verifier", Kind: protocol.PostVerifyFail, Recipients: []string{"fixer"}, Body: "退回 1", CreatedAt: now},
		{ID: "g4", TaskID: "task_csv", Seq: 4, AuthorID: "fixer", Kind: protocol.PostSubmitVerify, Recipients: []string{"verifier"}, Body: "送验 2", CreatedAt: now},
		{ID: "g5", TaskID: "task_csv", Seq: 5, AuthorID: "fixer", Kind: protocol.PostProgress, Recipients: []string{"verifier"}, Body: "补充说明 3", CreatedAt: now},
		{ID: "g6", TaskID: "task_csv", Seq: 6, AuthorID: "fixer", Kind: protocol.PostSubmitVerify, Recipients: []string{"verifier"}, Body: "送验 4", CreatedAt: now},
	}
	daemon.mu.Unlock()

	// 1. Unit check on edge frequency -> stroke width mapping and bidirectional separation.
	modelFull := buildSwarmGraph(&snap, daemon.boards["task_csv"], 0)
	if modelFull.TotalSteps != 6 || modelFull.StepIndex != 6 {
		t.Fatalf("unexpected step count: %+v", modelFull)
	}
	var fixerToVerifier, verifierToFixer, leadToFixer *graphEdgeVM
	for i := range modelFull.Edges {
		e := &modelFull.Edges[i]
		switch {
		case e.From == "fixer" && e.To == "verifier":
			fixerToVerifier = e
		case e.From == "verifier" && e.To == "fixer":
			verifierToFixer = e
		case e.From == "lead" && e.To == "fixer":
			leadToFixer = e
		}
	}
	if fixerToVerifier == nil || fixerToVerifier.Count != 4 || fixerToVerifier.StrokeWidth != 3.0 || !fixerToVerifier.Bidirectional || !fixerToVerifier.Active {
		t.Fatalf("unexpected fixer->verifier edge: %+v", fixerToVerifier)
	}
	if verifierToFixer == nil || verifierToFixer.Count != 1 || verifierToFixer.StrokeWidth != 1.0 || !verifierToFixer.Bidirectional || verifierToFixer.Active {
		t.Fatalf("unexpected verifier->fixer edge: %+v", verifierToFixer)
	}
	if leadToFixer == nil || leadToFixer.Count != 1 || leadToFixer.StrokeWidth != 1.0 || leadToFixer.Bidirectional {
		t.Fatalf("unexpected lead->fixer edge: %+v", leadToFixer)
	}

	// 2. Interactive UI test: switch to Graph tab, replay steps, verify cursor unchanged, jump to Board, click node to console.
	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(wb.View, 1380, 820)
	waitUI(t, tt, "workbench ready", func() bool { return wb.uiTaskID == "task_csv" })

	if err := tt.Click("Graph"); err != nil {
		t.Fatalf("click Graph tab: %v", err)
	}
	waitUI(t, tt, "graph replay bar at 6 / 6", func() bool {
		return wb.sideTab == sideTabGraph && tt.HasText("6 / 6") && tt.HasText("@fixer") && tt.HasText("@verifier")
	})

	// Step backward twice (6 -> 5 -> 4), then forward once (4 -> 5).
	if err := tt.Click("拓扑上一步"); err != nil {
		t.Fatalf("click prev step: %v", err)
	}
	if err := tt.Click("拓扑上一步"); err != nil {
		t.Fatalf("click prev step 2: %v", err)
	}
	waitUI(t, tt, "graph stepped back to 4 / 6", func() bool {
		return tt.HasText("4 / 6") && wb.graphStep == 4
	})
	if err := tt.Click("拓扑下一步"); err != nil {
		t.Fatalf("click next step: %v", err)
	}
	waitUI(t, tt, "graph stepped forward to 5 / 6", func() bool {
		return tt.HasText("5 / 6") && wb.graphStep == 5
	})

	// Verify read-only replay did not mutate MemberCursor.
	daemon.mu.Lock()
	cur := daemon.snapshots["task_csv"].MemberCursors[0]
	daemon.mu.Unlock()
	if cur.LastReadSeq != 2 || cur.LastProcessedSeq != 2 {
		t.Fatalf("graph replay mutated member cursor: %+v", cur)
	}

	// Click node @fixer -> opens worker console -> Escape returns to lead terminal.
	if err := tt.Click("拓扑节点 @fixer"); err != nil {
		t.Fatalf("click graph node @fixer: %v", err)
	}
	waitUI(t, tt, "clicking graph node opens @fixer console", func() bool {
		return wb.focusedWorkerID == "w_fixer" && tt.HasText("回到主终端")
	})
	tt.Key(0, ui.KeyEscape)
	waitUI(t, tt, "Escape returns from worker console", func() bool {
		return wb.focusedWorkerID == ""
	})

	// Click replay summary -> jumps to Board post #5.
	if err := tt.Click("跳转拓扑对应消息 #5"); err != nil {
		t.Fatalf("click replay summary jump: %v", err)
	}
	waitUI(t, tt, "replay summary jumped to Board post #5", func() bool {
		return wb.sideTab == sideTabBoard && wb.highlightedBoardSeq == 5
	})
}
