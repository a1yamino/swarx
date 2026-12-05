package main

import (
	"context"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestSwarmGraphLatestPairAndStepReplay(t *testing.T) {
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

	// Replies replace the arrow, and replay restores the direction at that step.
	for _, tc := range []struct {
		step     int
		seq      int64
		from, to string
	}{
		{0, 6, "fixer", "verifier"},
		{3, 3, "verifier", "fixer"},
		{2, 2, "fixer", "verifier"},
	} {
		model := buildSwarmGraph(&snap, daemon.boards["task_csv"], tc.step)
		want := []graphEdgeVM{
			{From: protocol.MemberLead, To: "fixer", LastSeq: 1},
			{From: tc.from, To: tc.to, LastSeq: tc.seq, Active: true},
		}
		if !slices.Equal(model.Edges, want) {
			t.Fatalf("step %d: got edges %+v, want %+v", tc.step, model.Edges, want)
		}
	}

	// Only an explicit recipient can replace the previous direct edge.
	broadcastBoard := append(slices.Clone(daemon.boards["task_csv"]), protocol.BoardPost{
		Seq: 7, AuthorID: "verifier", Recipients: []string{protocol.MemberAll, "@fixer"},
	})
	broadcast := buildSwarmGraph(&snap, broadcastBoard, 0)
	want := []graphEdgeVM{
		{From: protocol.MemberLead, To: "fixer", LastSeq: 1},
		{From: "verifier", To: "fixer", LastSeq: 7, Active: true},
	}
	if !slices.Equal(broadcast.Edges, want) {
		t.Fatalf("broadcast with explicit recipient: got %+v, want %+v", broadcast.Edges, want)
	}
	broadcastBoard[len(broadcastBoard)-1].Recipients = []string{protocol.MemberAll}
	broadcast = buildSwarmGraph(&snap, broadcastBoard, 0)
	want[1] = graphEdgeVM{From: "fixer", To: "verifier", LastSeq: 6}
	if !slices.Equal(broadcast.Edges, want) {
		t.Fatalf("broadcast after reply: got %+v, want %+v", broadcast.Edges, want)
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

func rectsOverlap(a, b ui.Rect) bool {
	return a.X < b.X+b.W && a.X+a.W > b.X && a.Y < b.Y+b.H && a.Y+a.H > b.Y
}

// segmentIntersectsRect tests whether segment (p0, p1) intersects rect r.
func assertNodeRectsDisjoint(t *testing.T, label string, rects map[string]ui.Rect) {
	t.Helper()
	names := make([]string, 0, len(rects))
	for name, r := range rects {
		if r.W <= 0 || r.H <= 0 {
			t.Fatalf("%s: node %q has non-positive rect %+v", label, name, r)
		}
		names = append(names, name)
	}
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			a := rects[names[i]]
			b := rects[names[j]]
			if rectsOverlap(a, b) {
				t.Fatalf("%s: nodes %q (%+v) and %q (%+v) overlap", label, names[i], a, names[j], b)
			}
		}
	}
}

func collectRenderedNodeRects(t *testing.T, tt *ui.Tester, nodeIDs []string) map[string]ui.Rect {
	t.Helper()
	out := make(map[string]ui.Rect, len(nodeIDs))
	for _, id := range nodeIDs {
		r, ok := tt.Find("拓扑节点 @" + id)
		if !ok {
			t.Fatalf("expected rendered node %q via tt.Find", id)
		}
		out[id] = r
	}
	return out
}

func assertGraphRoutesClearObstacles(t *testing.T, label string, model swarmGraphModel) {
	t.Helper()
	const zoom float32 = 1.0
	nodeRects := make(map[string]ui.Rect, len(model.Nodes))
	obstacles := make(map[string]ui.Rect, len(model.Nodes))
	for _, n := range model.Nodes {
		nr := scaledNodeRect(n, 0, 0, zoom)
		nodeRects[n.ID] = nr
		obstacles[n.ID] = rectInflated(nr, 7*zoom)
	}
	ports := distributeEdgePorts(model.Edges, nodeRects, zoom)
	channels := computeVerticalChannels(nodeRects, 14*zoom, model.WorldW-14*zoom, zoom)
	hGaps := computeHorizontalGaps(nodeRects, zoom)
	for i, edge := range model.Edges {
		pa := ports[i]
		curves := routeGraphEdge(i, edge, pa.start, pa.end, nodeRects[edge.From], nodeRects[edge.To], obstacles, channels, hGaps, zoom)
		if len(curves) == 0 {
			t.Fatalf("%s: missing curve for %s -> %s", label, edge.From, edge.To)
		}
		start, end := curves[0].start, curves[len(curves)-1].end
		dx, dy := end.X-start.X, end.Y-start.Y
		length := math.Hypot(float64(dx), float64(dy))
		var maxDeviation float64
		for _, b := range curves {
			prev := b.start
			for i := 1; i <= 64; i++ {
				p := b.point(float32(i) / 64)
				for id, r := range obstacles {
					if id != edge.From && id != edge.To && segmentIntersectsRect(prev, p, r) {
						t.Fatalf("%s: %s -> %s curves through %s", label, edge.From, edge.To, id)
					}
				}
				maxDeviation = max(maxDeviation, math.Abs(float64(dx*(p.Y-start.Y)-dy*(p.X-start.X)))/length)
				prev = p
			}
		}
		if maxDeviation < 2 {
			t.Fatalf("%s: %s -> %s appears straight (deviation %.1f)", label, edge.From, edge.To, maxDeviation)
		}
	}
}

// Both histories have the same actors, roles and number of messages per actor.
// A layout based only on roles or degree cannot follow the change in partners.
func TestSwarmGraphLayoutFollowsCommunicationPartners(t *testing.T) {
	snap := &protocol.TaskSnapshot{}
	for _, name := range []string{"aa", "bb", "cc", "dd"} {
		snap.Workers = append(snap.Workers, protocol.Worker{ID: name, Name: name, Role: protocol.RoleFixer})
	}
	opts := graphLayoutOptions{AvailW: 460, layout: &graphLayoutCache{}}
	for _, partners := range [][2]string{{"bb", "dd"}, {"dd", "bb"}} {
		var board []protocol.BoardPost
		for i := 0; i < 4; i++ {
			board = append(board,
				protocol.BoardPost{Seq: int64(2*i + 1), AuthorID: "aa", Recipients: []string{partners[0]}},
				protocol.BoardPost{Seq: int64(2*i + 2), AuthorID: "cc", Recipients: []string{partners[1]}},
			)
		}
		model := buildSwarmGraphWithOptions(snap, board, 0, opts)
		positions := make(map[string]graphNodeVM)
		for _, n := range model.Nodes {
			positions[n.ID] = n
		}
		distance := func(a, b string) float64 {
			return math.Hypot(float64(positions[a].X-positions[b].X), float64(positions[a].Y-positions[b].Y))
		}
		if distance("aa", partners[0]) >= distance("aa", partners[1]) {
			t.Fatalf("aa is closer to unrelated %s than to its frequent partner %s: %+v", partners[1], partners[0], positions)
		}
	}
}

func TestSwarmGraphLargeWorkerCountNoOverlapAndControls(t *testing.T) {
	daemon := startTestDaemonServer(t)
	now := time.Now().UTC()

	workers := []protocol.Worker{
		{ID: "w_long1", TaskID: "task_csv", Name: "frontend-checkout-validation-fixer-1", Role: protocol.RoleFixer, ProfileID: "self", Driver: protocol.AgentAntigravity, Status: protocol.WorkerRunning},
		{ID: "w_long2", TaskID: "task_csv", Name: "api-rate-limit-guard-fixer-2", Role: protocol.RoleFixer, ProfileID: "codex", Driver: protocol.AgentCodex, Status: protocol.WorkerWaitingPermission},
		{ID: "w_3", TaskID: "task_csv", Name: "worker-3", Role: protocol.RoleFixer, ProfileID: "self", Driver: protocol.AgentAntigravity, Status: protocol.WorkerRunning},
		{ID: "w_4", TaskID: "task_csv", Name: "worker-4", Role: protocol.RoleGeneral, ProfileID: "claude", Driver: protocol.AgentClaude, Status: protocol.WorkerWaitingClarification},
		{ID: "w_5", TaskID: "task_csv", Name: "worker-5", Role: protocol.RoleFixer, ProfileID: "self", Driver: protocol.AgentAntigravity, Status: protocol.WorkerIdle},
		{ID: "w_6", TaskID: "task_csv", Name: "worker-6", Role: protocol.RoleFixer, ProfileID: "self", Driver: protocol.AgentAntigravity, Status: protocol.WorkerRunning},
		{ID: "w_7", TaskID: "task_csv", Name: "worker-7", Role: protocol.RoleGeneral, ProfileID: "codex", Driver: protocol.AgentCodex, Status: protocol.WorkerIdle},
		{ID: "w_8", TaskID: "task_csv", Name: "worker-8", Role: protocol.RoleFixer, ProfileID: "self", Driver: protocol.AgentAntigravity, Status: protocol.WorkerFailed},
		{ID: "w_9", TaskID: "task_csv", Name: "worker-9", Role: protocol.RoleFixer, ProfileID: "self", Driver: protocol.AgentAntigravity, Status: protocol.WorkerIdle},
		{ID: "w_10", TaskID: "task_csv", Name: "worker-10", Role: protocol.RoleGeneral, ProfileID: "self", Driver: protocol.AgentAntigravity, Status: protocol.WorkerRunning},
		{ID: "w_11", TaskID: "task_csv", Name: "worker-11", Role: protocol.RoleFixer, ProfileID: "self", Driver: protocol.AgentAntigravity, Status: protocol.WorkerStopped},
		{ID: "w_12", TaskID: "task_csv", Name: "worker-12", Role: protocol.RoleFixer, ProfileID: "self", Driver: protocol.AgentAntigravity, Status: protocol.WorkerStopped},
		{ID: "w_13", TaskID: "task_csv", Name: "worker-13", Role: protocol.RoleFixer, ProfileID: "self", Driver: protocol.AgentAntigravity, Status: protocol.WorkerStopped},
		{ID: "w_14", TaskID: "task_csv", Name: "worker-14", Role: protocol.RoleGeneral, ProfileID: "self", Driver: protocol.AgentAntigravity, Status: protocol.WorkerStopped},
		{ID: "w_15", TaskID: "task_csv", Name: "worker-15", Role: protocol.RoleFixer, ProfileID: "self", Driver: protocol.AgentAntigravity, Status: protocol.WorkerStopped},
		{ID: "w_16", TaskID: "task_csv", Name: "worker-16", Role: protocol.RoleFixer, ProfileID: "self", Driver: protocol.AgentAntigravity, Status: protocol.WorkerStopped},
		{ID: "w_v1", TaskID: "task_csv", Name: "verifier-1", Role: protocol.RoleVerifier, ProfileID: "codex", Driver: protocol.AgentCodex, Status: protocol.WorkerRunning},
		{ID: "w_v2", TaskID: "task_csv", Name: "verifier-2", Role: protocol.RoleVerifier, ProfileID: "codex", Driver: protocol.AgentCodex, Status: protocol.WorkerIdle},
		{ID: "w_v3", TaskID: "task_csv", Name: "verifier-3", Role: protocol.RoleVerifier, ProfileID: "claude", Driver: protocol.AgentClaude, Status: protocol.WorkerRunning},
		{ID: "w_v4", TaskID: "task_csv", Name: "verifier-4", Role: protocol.RoleVerifier, ProfileID: "self", Driver: protocol.AgentAntigravity, Status: protocol.WorkerIdle},
	}

	board := []protocol.BoardPost{
		{ID: "b1", TaskID: "task_csv", Seq: 1, AuthorID: protocol.MemberLead, Kind: protocol.PostBrief, Recipients: []string{protocol.MemberAll}, Body: "全员启动协同", CreatedAt: now},
		{ID: "b2", TaskID: "task_csv", Seq: 2, AuthorID: protocol.MemberLead, Kind: protocol.PostBrief, Recipients: []string{"frontend-checkout-validation-fixer-1"}, Body: "处理前端校验", CreatedAt: now},
		{ID: "b3", TaskID: "task_csv", Seq: 3, AuthorID: protocol.MemberLead, Kind: protocol.PostBrief, Recipients: []string{"api-rate-limit-guard-fixer-2"}, Body: "处理限流守卫", CreatedAt: now},
		{ID: "b4", TaskID: "task_csv", Seq: 4, AuthorID: "frontend-checkout-validation-fixer-1", Kind: protocol.PostSubmitVerify, Recipients: []string{"verifier-1"}, Body: "送验 1", CreatedAt: now},
		{ID: "b5", TaskID: "task_csv", Seq: 5, AuthorID: "verifier-1", Kind: protocol.PostVerifyFail, Recipients: []string{"frontend-checkout-validation-fixer-1"}, Body: "需补测", CreatedAt: now},
		{ID: "b6", TaskID: "task_csv", Seq: 6, AuthorID: "api-rate-limit-guard-fixer-2", Kind: protocol.PostSubmitVerify, Recipients: []string{"verifier-2"}, Body: "送验 2", CreatedAt: now},
		{ID: "b7", TaskID: "task_csv", Seq: 7, AuthorID: "worker-3", Kind: protocol.PostSubmitVerify, Recipients: []string{"verifier-1"}, Body: "送验 3", CreatedAt: now},
		{ID: "b8", TaskID: "task_csv", Seq: 8, AuthorID: "worker-4", Kind: protocol.PostProgress, Recipients: []string{"lead"}, Body: "澄清边界", CreatedAt: now},
		{ID: "b9", TaskID: "task_csv", Seq: 9, AuthorID: "worker-6", Kind: protocol.PostSubmitVerify, Recipients: []string{"verifier-3"}, Body: "送验 6", CreatedAt: now},
		{ID: "b10", TaskID: "task_csv", Seq: 10, AuthorID: "worker-10", Kind: protocol.PostSubmitVerify, Recipients: []string{"verifier-4"}, Body: "送验 10", CreatedAt: now},
		{ID: "b11", TaskID: "task_csv", Seq: 11, AuthorID: "worker-11", Kind: protocol.PostProgress, Recipients: []string{"lead"}, Body: "历史收工", CreatedAt: now},
		{ID: "b12", TaskID: "task_csv", Seq: 12, AuthorID: "frontend-checkout-validation-fixer-1", Kind: protocol.PostSubmitVerify, Recipients: []string{"verifier-1"}, Body: "再次送验", CreatedAt: now},
	}

	daemon.mu.Lock()
	snap := daemon.snapshots["task_csv"]
	snap.Workers = workers
	snap.MemberCursors = []protocol.MemberCursor{
		{TaskID: "task_csv", MemberID: "frontend-checkout-validation-fixer-1", LastReadSeq: 4, LastProcessedSeq: 4},
	}
	daemon.snapshots["task_csv"] = snap
	daemon.boards["task_csv"] = board
	daemon.mu.Unlock()

	allNodeIDs := make([]string, 0, len(workers)+1)
	allNodeIDs = append(allNodeIDs, protocol.MemberLead)
	for _, wk := range workers {
		allNodeIDs = append(allNodeIDs, wk.Name)
	}

	// 1. Model-level invariants: no orphan @monitor, broadcast adds no arrows, zero overlap.
	modelFinal := buildSwarmGraphWithOptions(&snap, board, 0, graphLayoutOptions{AvailW: 460})
	for _, n := range modelFinal.Nodes {
		if n.ID == protocol.MemberMonitor {
			t.Fatalf("did not expect orphan @monitor node without monitor posts")
		}
	}
	modelRects := make(map[string]ui.Rect, len(modelFinal.Nodes))
	modelCoords := make(map[string]ui.Point, len(modelFinal.Nodes))
	for _, n := range modelFinal.Nodes {
		modelRects[n.ID] = ui.Rect{X: n.X - n.W/2, Y: n.Y - n.H/2, W: n.W, H: n.H}
		modelCoords[n.ID] = ui.Point{X: n.X, Y: n.Y}
	}
	assertNodeRectsDisjoint(t, "model final 20-worker", modelRects)
	assertGraphRoutesClearObstacles(t, "sidebar 20-worker routes", modelFinal)
	modelFullscreen := buildSwarmGraphWithOptions(&snap, board, 0, graphLayoutOptions{AvailW: 1164})
	assertGraphRoutesClearObstacles(t, "fullscreen 20-worker routes", modelFullscreen)

	modelBroadcast := buildSwarmGraphWithOptions(&snap, board, 1, graphLayoutOptions{AvailW: 460})
	if len(modelBroadcast.Edges) != 0 || modelBroadcast.ActivePost.AuthorID != protocol.MemberLead {
		t.Fatalf("opening broadcast: expected only the author and no arrows, got post %+v, edges %+v", modelBroadcast.ActivePost, modelBroadcast.Edges)
	}
	// Node coordinates must not jump across replay steps.
	for _, n := range modelBroadcast.Nodes {
		want, ok := modelCoords[n.ID]
		if !ok || n.X != want.X || n.Y != want.Y {
			t.Fatalf("node %q jumped on replay: step1=(%v,%v) final=(%v,%v)", n.ID, n.X, n.Y, want.X, want.Y)
		}
	}

	// 2. UI-level E2E checks in Workbench.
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
	waitUI(t, tt, "20-worker graph tab rendered", func() bool {
		return wb.sideTab == sideTabGraph && tt.HasText("12 / 12") && tt.HasText("@verifier-4")
	})
	tt.Frame()

	if tt.HasText("@monitor") {
		t.Fatalf("unexpected @monitor rendered without monitor posts")
	}

	// At 100% a narrow inspector needs scrolling. Compare each node's
	// visible bounds in the same coordinate space across both scroll positions.
	topRects := collectRenderedNodeRects(t, tt, allNodeIDs)
	lead := topRects[protocol.MemberLead]
	tt.Scroll(lead.X+lead.W/2, lead.Y+lead.H/2, 0, wb.graphScroll.MaxY)
	if wb.graphScroll.Y <= 0 {
		t.Fatal("expected a wheel event over the graph to scroll the narrow inspector")
	}
	for id, r := range collectRenderedNodeRects(t, tt, allNodeIDs) {
		if r.H > topRects[id].H {
			r.Y += wb.graphScroll.Y
			topRects[id] = r
		}
	}
	assertNodeRectsDisjoint(t, "sidebar 100% across scroll positions", topRects)

	// Fit brings every node into one viewport for comparison across replay steps.
	if err := tt.Click("适应画布"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	sidebarRects := collectRenderedNodeRects(t, tt, allNodeIDs)
	assertNodeRectsDisjoint(t, "sidebar 20-worker", sidebarRects)

	// Step replay zero-jump check through UI controls.
	if err := tt.Click("拓扑上一步"); err != nil {
		t.Fatalf("click prev step: %v", err)
	}
	waitUI(t, tt, "stepped back to 11 / 12", func() bool {
		return tt.HasText("11 / 12") && wb.graphStep == 11
	})
	step11Rects := collectRenderedNodeRects(t, tt, allNodeIDs)
	for _, id := range allNodeIDs {
		if step11Rects[id] != sidebarRects[id] {
			t.Fatalf("UI node %q moved on replay: %+v -> %+v", id, sidebarRects[id], step11Rects[id])
		}
	}
	if err := tt.Click("拓扑下一步"); err != nil {
		t.Fatalf("click next step: %v", err)
	}
	waitUI(t, tt, "stepped forward to 12 / 12", func() bool {
		return tt.HasText("12 / 12") && wb.graphStep == 12
	})

	// Filter round-trip: 仅看活跃 hides stopped non-endpoint worker-16, 全部成员 restores all 20.
	if err := tt.Click("仅看活跃"); err != nil {
		t.Fatalf("click 仅看活跃: %v", err)
	}
	waitUI(t, tt, "active filter hides stopped worker-16", func() bool {
		_, has16 := tt.Find("拓扑节点 @worker-16")
		_, hasBlocked := tt.Find("拓扑节点 @api-rate-limit-guard-fixer-2")
		return wb.graphFilterActive && !has16 && hasBlocked
	})
	if err := tt.Click("全部成员"); err != nil {
		t.Fatalf("click 全部成员: %v", err)
	}
	waitUI(t, tt, "all filter restores worker-16", func() bool {
		_, has16 := tt.Find("拓扑节点 @worker-16")
		return !wb.graphFilterActive && has16
	})

	// Zoom & fit round-trip.
	fitRects := collectRenderedNodeRects(t, tt, allNodeIDs)
	assertNodeRectsDisjoint(t, "sidebar fit 20-worker", fitRects)

	if err := tt.Click("缩小拓扑"); err != nil {
		t.Fatalf("click 缩小拓扑: %v", err)
	}
	waitUI(t, tt, "zoom out exits fit mode", func() bool { return !wb.graphFitMode && wb.graphZoom > 0 && wb.graphZoom < 1.0 })
	zoomedOut := wb.graphZoom
	if err := tt.Click("放大拓扑"); err != nil {
		t.Fatalf("click 放大拓扑: %v", err)
	}
	waitUI(t, tt, "zoom in increases zoom", func() bool { return wb.graphZoom > zoomedOut })
	if err := tt.Click("重置缩放"); err != nil {
		t.Fatalf("click 重置缩放: %v", err)
	}
	waitUI(t, tt, "reset zoom restores default", func() bool { return !wb.graphFitMode && wb.graphZoom == 0 })

	// Right-click focus & clear round-trip.
	if err := tt.RightClick("拓扑节点 @api-rate-limit-guard-fixer-2"); err != nil {
		t.Fatalf("right click node: %v", err)
	}
	if err := tt.ChooseMenuItem("聚焦关联边"); err != nil {
		t.Fatalf("choose 聚焦关联边: %v", err)
	}
	waitUI(t, tt, "node focus active with clear chip", func() bool {
		_, hasClear := tt.Find("取消节点聚焦")
		return wb.graphFocusNode == "api-rate-limit-guard-fixer-2" && hasClear
	})
	if err := tt.Click("取消节点聚焦"); err != nil {
		t.Fatalf("click 取消节点聚焦: %v", err)
	}
	waitUI(t, tt, "node focus cleared", func() bool { return wb.graphFocusNode == "" })

	// Fullscreen modal zero-overlap & Escape close.
	if err := tt.Click("全屏查看拓扑图"); err != nil {
		t.Fatalf("open fullscreen modal: %v", err)
	}
	waitUI(t, tt, "fullscreen modal opened", func() bool {
		return wb.graphFullscreen && tt.HasText(fmt.Sprintf("协作拓扑 · %s", snap.Task.Title))
	})
	modalRects := collectRenderedNodeRects(t, tt, allNodeIDs)
	assertNodeRectsDisjoint(t, "fullscreen modal 20-worker", modalRects)

	tt.Key(0, ui.KeyEscape)
	waitUI(t, tt, "Escape closes fullscreen modal", func() bool { return !wb.graphFullscreen })

	// Verify MemberCursor remained untouched.
	daemon.mu.Lock()
	cur := daemon.snapshots["task_csv"].MemberCursors[0]
	daemon.mu.Unlock()
	if cur.LastReadSeq != 4 || cur.LastProcessedSeq != 4 {
		t.Fatalf("graph interactions mutated member cursor: %+v", cur)
	}
}
