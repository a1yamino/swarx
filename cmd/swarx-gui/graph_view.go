package main

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

const (
	graphMinZoom       float32 = 0.48
	graphMaxZoom       float32 = 1.50
	graphZoomStep      float32 = 0.15
	graphCapsuleMinW   float32 = 88
	graphCapsuleMaxW   float32 = 156
	graphCapsuleH      float32 = 32
	graphGridTileSize  int     = 180
	graphGridStep      float32 = 18
	graphDefaultAvailW float32 = 460
	graphDefaultModalW float32 = 920
	graphDefaultModalH float32 = 560
)

type graphLayoutOptions struct {
	AvailW     float32
	ActiveOnly bool
	FocusNode  string
	layout     *graphLayoutCache
}

type graphNodeVM struct {
	ID       string
	Label    string
	WorkerID string
	Driver   string
	LED      swarxLEDState
	Role     string
	Status   protocol.WorkerStatus
	OutCount int
	InCount  int
	X        float32
	Y        float32
	W        float32
	H        float32
}

type graphEdgeVM struct {
	From    string
	To      string
	Active  bool
	LastSeq int64
}

type swarmGraphModel struct {
	Nodes              []graphNodeVM
	Edges              []graphEdgeVM
	Steps              []protocol.BoardPost
	StepIndex          int // 1-based; 0 when Steps is empty
	TotalSteps         int
	ActivePost         *protocol.BoardPost
	WorldW             float32
	WorldH             float32
	TotalWorkerCount   int
	ActiveWorkerCount  int
	HiddenStoppedCount int
}

func clampFloat32(v, lo, hi float32) float32 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func normActorID(id string) string {
	return strings.TrimSpace(strings.TrimPrefix(id, "@"))
}

func graphDirectRecipients(author string, post protocol.BoardPost) []string {
	var targets []string
	hasAll := false
	for _, r := range post.Recipients {
		target := normActorID(r)
		if target == "" {
			continue
		}
		if target == protocol.MemberAll {
			hasAll = true
			continue
		}
		if target != author && !slices.Contains(targets, target) {
			targets = append(targets, target)
		}
	}
	if len(targets) == 0 && !hasAll && (post.Kind == protocol.PostVerifyPass || post.Kind == protocol.PostVerifyFail) {
		if targetName := normActorID(boardMetaString(post.Metadata, "target_worker_name")); targetName != "" && targetName != author {
			targets = []string{targetName}
		}
	}
	return targets
}

func measureGraphCapsuleSize(label string) (float32, float32) {
	var textW float32
	for _, r := range label {
		if r <= 0x7f {
			textW += 6.5
		} else {
			textW += 11.0
		}
	}
	// Reserve space for the status dot, gap, side padding and border.
	w := textW + 28
	if w > graphCapsuleMaxW {
		return graphCapsuleMaxW, 38
	}
	return max(graphCapsuleMinW, w), graphCapsuleH
}

func graphRoleLabel(role string) string {
	switch role {
	case "lead":
		return "主控"
	case "monitor":
		return "巡检"
	case "extra":
		return "协作者"
	default:
		return workerRoleLabel(protocol.WorkerRole(role))
	}
}

func buildSwarmGraph(snap *protocol.TaskSnapshot, board []protocol.BoardPost, step int) swarmGraphModel {
	return buildSwarmGraphWithOptions(snap, board, step, graphLayoutOptions{AvailW: graphDefaultAvailW})
}

func buildSwarmGraphWithOptions(snap *protocol.TaskSnapshot, board []protocol.BoardPost, step int, opts graphLayoutOptions) swarmGraphModel {
	var model swarmGraphModel
	if snap == nil {
		return model
	}
	if opts.AvailW <= 0 {
		opts.AvailW = graphDefaultAvailW
	}

	// 1. Collect ordered communication steps with explicit author/recipient metadata.
	steps := make([]protocol.BoardPost, 0, len(board))
	for _, post := range board {
		if post.Kind == protocol.PostIntegrationSnapshot && len(post.Recipients) == 0 {
			continue
		}
		if len(post.Recipients) == 0 && post.AuthorID == "" {
			continue
		}
		steps = append(steps, post)
	}
	slices.SortStableFunc(steps, func(a, b protocol.BoardPost) int {
		if a.Seq != b.Seq {
			if a.Seq < b.Seq {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	model.Steps = steps
	model.TotalSteps = len(steps)

	if len(steps) > 0 {
		if step <= 0 || step > len(steps) {
			step = len(steps)
		}
		model.StepIndex = step
		active := steps[step-1]
		model.ActivePost = &active
	}

	// 2. Build node roster: @lead + workers + @monitor (only when referenced) + extra actors.
	nodeMap := make(map[string]*graphNodeVM)
	order := make([]string, 0, len(snap.Workers)+2)
	ensureNode := func(norm, workerID, driver, role string, status protocol.WorkerStatus, led swarxLEDState) *graphNodeVM {
		if norm == "" {
			return nil
		}
		if existing, ok := nodeMap[norm]; ok {
			return existing
		}
		label := "@" + norm
		w, h := measureGraphCapsuleSize(label)
		n := &graphNodeVM{
			ID:       norm,
			Label:    label,
			WorkerID: workerID,
			Driver:   driver,
			LED:      led,
			Role:     role,
			Status:   status,
			W:        w,
			H:        h,
		}
		nodeMap[norm] = n
		order = append(order, norm)
		return n
	}

	leadLED := ledHollow
	leadStatus := protocol.WorkerIdle
	if !snap.Task.Status.Closed() {
		leadLED = ledRunning
		leadStatus = protocol.WorkerRunning
		if snap.Task.Status == protocol.TaskWaitingConfirmation || snap.Task.Status == protocol.TaskWaitingMerge {
			leadLED = ledAttention
			leadStatus = protocol.WorkerWaitingClarification
		}
	}
	ensureNode(protocol.MemberLead, "", snap.Task.LeadAgent, "lead", leadStatus, leadLED)

	model.TotalWorkerCount = len(snap.Workers)
	for _, wk := range snap.Workers {
		if wk.Status != protocol.WorkerStopped {
			model.ActiveWorkerCount++
		}
		drv := wk.Driver
		if drv == "" {
			drv = wk.ProfileID
		}
		role := string(wk.Role)
		if role == "" {
			role = string(protocol.RoleGeneral)
		}
		if norm := normActorID(wk.Name); norm != "" {
			ensureNode(norm, wk.ID, drv, role, wk.Status, workerLEDState(wk.Status))
		}
	}

	if slices.ContainsFunc(steps, func(post protocol.BoardPost) bool {
		author := normActorID(post.AuthorID)
		return author == protocol.MemberMonitor || slices.Contains(graphDirectRecipients(author, post), protocol.MemberMonitor)
	}) {
		monLED := ledHollow
		monStatus := protocol.WorkerIdle
		if !snap.Task.Status.Closed() {
			monLED = ledAttention
			monStatus = protocol.WorkerRunning
		}
		ensureNode(protocol.MemberMonitor, "", "default", "monitor", monStatus, monLED)
	}

	// Posts are in board order. Replacing the slot preserves the pair's routing
	// order on replay, even when a reply reverses the arrow.
	var edges []graphEdgeVM
	pairSlot := make(map[[2]string]int)

	var links []graphLayoutLink
	seenExtra := make(map[string]bool)
	for idx, post := range steps {
		author := normActorID(post.AuthorID)
		if author == "" {
			continue
		}
		sender := ensureNode(author, "", author, "extra", protocol.WorkerIdle, ledHollow)
		visible := idx < model.StepIndex
		if visible {
			seenExtra[author] = true
		}
		active := idx == model.StepIndex-1
		targets := graphDirectRecipients(author, post)
		for _, target := range targets {
			recipient := ensureNode(target, "", target, "extra", protocol.WorkerIdle, ledHollow)
			pair := [2]string{min(author, target), max(author, target)}
			slot, exists := pairSlot[pair]
			if !exists {
				slot = len(links)
				pairSlot[pair] = slot
				links = append(links, graphLayoutLink{a: pair[0], b: pair[1]})
				if visible {
					edges = append(edges, graphEdgeVM{})
				}
			}
			links[slot].count++
			if visible {
				seenExtra[target] = true
				sender.OutCount++
				recipient.InCount++
				edges[slot] = graphEdgeVM{From: author, To: target, LastSeq: post.Seq, Active: active}
			}
		}
	}

	// Reserve positions even for actors introduced in a later replay step.
	layoutSwarmGraph(&model, order, nodeMap, links, opts)
	order = slices.DeleteFunc(order, func(id string) bool {
		return nodeMap[id].Role == "extra" && !seenExtra[id]
	})

	// 4. Filter stopped workers when ActiveOnly is enabled (preserving lead, monitor, focus, active post endpoints).
	if opts.ActiveOnly {
		keep := make(map[string]bool, len(order))
		keep[protocol.MemberLead] = true
		keep[protocol.MemberMonitor] = true
		if f := normActorID(opts.FocusNode); f != "" {
			keep[f] = true
		}
		if model.ActivePost != nil {
			a := normActorID(model.ActivePost.AuthorID)
			if a != "" {
				keep[a] = true
			}
			targets := graphDirectRecipients(a, *model.ActivePost)
			for _, target := range targets {
				keep[target] = true
			}
		}
		filteredOrder := make([]string, 0, len(order))
		for _, id := range order {
			n := nodeMap[id]
			if keep[id] || n.WorkerID == "" || n.Status != protocol.WorkerStopped {
				filteredOrder = append(filteredOrder, id)
				continue
			}
			delete(nodeMap, id)
			model.HiddenStoppedCount++
		}
		order = filteredOrder
	}

	model.Nodes = make([]graphNodeVM, 0, len(order))
	for _, id := range order {
		model.Nodes = append(model.Nodes, *nodeMap[id])
	}

	for _, edge := range edges {
		if nodeMap[edge.From] != nil && nodeMap[edge.To] != nil {
			model.Edges = append(model.Edges, edge)
		}
	}
	return model
}

func (w *Workbench) graphEffectiveZoom(model swarmGraphModel, vpW, vpH float32) float32 {
	if w.graphFitMode {
		fitW := (vpW - 8) / max(1, model.WorldW)
		fitH := (vpH - 8) / max(1, model.WorldH)
		return clampFloat32(min(fitW, fitH), graphMinZoom, 1.0)
	}
	if w.graphZoom > 0 {
		return clampFloat32(w.graphZoom, graphMinZoom, graphMaxZoom)
	}
	return 1.0
}

func (w *Workbench) graphLayoutOptionsFor(availW float32) graphLayoutOptions {
	return graphLayoutOptions{
		AvailW:     availW,
		layout:     &w.graphLayout,
		ActiveOnly: w.graphFilterActive,
		FocusNode:  w.graphFocusNode,
	}
}

func (w *Workbench) renderGraphTab(c *ui.Context) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	if w.uiSnap == nil {
		ui.Text(c, "正在读取对话…").FontSize(11.5).Padding(12).TextColor(t.TextMuted)
		return
	}
	col := ui.Column(c.Key("graph-tab")).Fill()
	if w.graphFullscreen {
		return
	}
	availW := max(float32(340), w.inspectorWidth-12)
	availH := float32(420)
	if lb := col.LayoutBounds(); lb.W > 120 {
		availW = lb.W - 8
		if lb.H > 120 {
			availH = max(240, lb.H-68)
		}
	}
	snap, board := w.graphRoundScope()
	model := buildSwarmGraphWithOptions(snap, board, w.graphStep, w.graphLayoutOptionsFor(availW))
	col.Children(func() {
		w.renderGraphToolbar(c.Key("graph-toolbar"), p, model, availW, availH)
		w.renderGraphCanvas(c.Key("graph-canvas"), p, model, false, &w.graphScroll)
		w.renderGraphReplayBar(c.Key("graph-replay"), p, model)
	})
}

func (w *Workbench) graphRoundScope() (*protocol.TaskSnapshot, []protocol.BoardPost) {
	if w.uiSnap == nil || w.showHistoryRounds || w.uiSnap.Task.Round <= 1 {
		return w.uiSnap, w.uiBoard
	}
	scopedSnap := *w.uiSnap
	filteredWorkers := make([]protocol.Worker, 0, len(w.uiSnap.Workers))
	for _, wk := range w.uiSnap.Workers {
		if wk.Round <= 0 || wk.Round == w.uiSnap.Task.Round {
			filteredWorkers = append(filteredWorkers, wk)
		}
	}
	scopedSnap.Workers = filteredWorkers
	lastReopenIdx := -1
	for i := len(w.uiBoard) - 1; i >= 0; i-- {
		if w.uiBoard[i].Kind == protocol.PostTaskReopened {
			lastReopenIdx = i
			break
		}
	}
	scopedBoard := w.uiBoard
	if lastReopenIdx >= 0 {
		scopedBoard = w.uiBoard[lastReopenIdx+1:]
	}
	return &scopedSnap, scopedBoard
}

func (w *Workbench) renderGraphFullscreenModal(c *ui.Context) {
	if !w.graphFullscreen || w.uiSnap == nil {
		return
	}
	p := swarxPaletteOf(c)
	cw, ch := c.Size()
	modalW := clampFloat32(cw-64, 680, 1180)
	modalH := clampFloat32(ch-72, 460, 760)
	availW := modalW - 16
	snap, board := w.graphRoundScope()
	model := buildSwarmGraphWithOptions(snap, board, w.graphStep, w.graphLayoutOptionsFor(availW))
	modalBg := ui.RGBA(244, 246, 249, 0.94)
	if p.Dark {
		modalBg = ui.RGBA(18, 20, 24, 0.92)
	}
	swarxGlassModal(c, "graph-modal", p, &w.graphFullscreen, modalW, func() {
		ui.Column(c.Key("graph-modal-col")).FillWidth().Height(modalH).Background(modalBg).Children(func() {
			swarxHeaderBar(c.Key("graph-modal-hdr"), p, func() {
				ui.Icon(c, iconTabGraph).FontSize(13).TextColor(p.GraphActive)
				ui.Text(c, "协作拓扑 · "+w.uiSnap.Task.Title).FontSize(12).FontWeight(600).Grow(1).SingleLine()
				if swarxIconButton(c.Key("graph-modal-close"), p, iconClose, 22, "关闭拓扑全屏", false).Clicked() {
					w.graphFullscreen = false
					w.requestRedraw()
				}
			})
			w.renderGraphToolbar(c.Key("graph-modal-toolbar"), p, model, availW, modalH-90)
			w.renderGraphCanvas(c.Key("graph-modal-canvas"), p, model, true, &w.graphModalScroll)
			w.renderGraphReplayBar(c.Key("graph-modal-replay"), p, model)
		})
	})
}

func (w *Workbench) renderGraphToolbar(c *ui.Context, p swarxPalette, model swarmGraphModel, vpW, vpH float32) {
	t := c.Theme()
	curZoom := w.graphEffectiveZoom(model, vpW, vpH)

	ui.Row(c).Padding(5, 8).Gap(5).AlignItems(ui.Center).FillWidth().
		BorderWidth(0, 0, 1, 0).BorderColor(p.Hairline).Children(func() {
		allLabel := fmt.Sprintf("全部 %d", model.TotalWorkerCount)
		allBtn := swarxGhostButton(c.Key("filter-all"), p, allLabel, !w.graphFilterActive).
			Label("全部成员").
			Padding(2, 7).
			Tooltip("显示所有成员（含已停止）")
		if allBtn.Clicked() && w.graphFilterActive {
			w.graphFilterActive = false
			w.requestRedraw()
		}

		activeLabel := fmt.Sprintf("活跃 %d", model.ActiveWorkerCount)
		activeBtn := swarxGhostButton(c.Key("filter-active"), p, activeLabel, w.graphFilterActive).
			Label("仅看活跃").
			Padding(2, 7).
			Tooltip("隐藏非当前步骤的已停止成员")
		if activeBtn.Clicked() && !w.graphFilterActive {
			w.graphFilterActive = true
			w.requestRedraw()
		}

		if w.uiSnap != nil && w.uiSnap.Task.Round > 1 {
			histBtn := swarxGhostButton(c.Key("toggle-graph-rounds"), p, "显示历史轮次", w.showHistoryRounds).
				Padding(2, 7).
				Tooltip("切换仅当前轮次或全部轮次成员与连线")
			if histBtn.Clicked() {
				w.showHistoryRounds = !w.showHistoryRounds
				w.requestRedraw()
			}
		}

		if w.graphFocusNode != "" {
			ui.Box(c.Key("clear-focus-wrap")).Shrink(0).Transition(swarxBannerTransition()).Children(func() {
				chip := swarxGhostButton(c.Key("clear-focus"), p, "聚焦 @"+w.graphFocusNode+" ×", true).
					Label("取消节点聚焦").
					Padding(2, 7).
					Tooltip("点击取消聚焦 @" + w.graphFocusNode)
				if chip.Clicked() {
					w.graphFocusNode = ""
					w.requestRedraw()
				}
			})
		}

		ui.Spacer(c)

		zoomOutBtn := swarxGhostButton(c.Key("zoom-out"), p, "−", false, !w.graphFitMode && curZoom <= graphMinZoom+0.01).
			Label("缩小拓扑").
			Padding(2, 6)
		if zoomOutBtn.Clicked() {
			w.graphFitMode = false
			w.graphZoom = clampFloat32(curZoom-graphZoomStep, graphMinZoom, graphMaxZoom)
			w.requestRedraw()
		}

		zoomPctText := fmt.Sprintf("%.0f%%", curZoom*100)
		if w.graphFitMode {
			zoomPctText = fmt.Sprintf("适配 %.0f%%", curZoom*100)
		}
		resetBtn := swarxGhostButton(c.Key("zoom-reset"), p, "", false).
			Label("重置缩放").
			Padding(2, 6).
			Tooltip("恢复 100% 默认缩放")
		resetFg := t.TextMuted
		if resetBtn.Pressed() || resetBtn.Hovered() {
			resetFg = t.Text
		}
		resetFg = swarxAnimateColor(c, resetBtn, "zoom-reset-fg", resetFg)
		resetBtn.Children(func() {
			ui.Text(c.Key("zoom-pct"), zoomPctText).Font("monospace").FontSize(10.5).FontWeight(500).SingleLine().TextColor(resetFg).
				ContentTransition(swarxNumericTransition())
		})
		if resetBtn.Clicked() {
			w.graphFitMode = false
			w.graphZoom = 0
			w.requestRedraw()
		}

		zoomInBtn := swarxGhostButton(c.Key("zoom-in"), p, "+", false, !w.graphFitMode && curZoom >= graphMaxZoom-0.01).
			Label("放大拓扑").
			Padding(2, 6)
		if zoomInBtn.Clicked() {
			w.graphFitMode = false
			w.graphZoom = clampFloat32(curZoom+graphZoomStep, graphMinZoom, graphMaxZoom)
			w.requestRedraw()
		}

		fitBtn := swarxGhostButton(c.Key("zoom-fit"), p, "适配", w.graphFitMode).
			Label("适应画布").
			Padding(2, 7).
			Tooltip("自动缩放以铺满当前视口")
		if fitBtn.Clicked() {
			w.graphFitMode = !w.graphFitMode
			if !w.graphFitMode {
				w.graphZoom = 0
			}
			w.requestRedraw()
		}
		_ = t
	})
}

func (w *Workbench) ensureDotGridTile(painter *ui.Painter, dark bool) *ui.Canvas {
	if w.graphGridCanvas != nil && w.graphGridDark == dark {
		return w.graphGridCanvas
	}
	cv := ui.NewCanvas(graphGridTileSize, graphGridTileSize)
	cv.Draw(painter, func(cp *ui.Painter) {
		dotCol := ui.RGBA(255, 255, 255, 0.08)
		if !dark {
			dotCol = ui.RGBA(15, 23, 42, 0.08)
		}
		for y := float32(9); y < float32(graphGridTileSize); y += graphGridStep {
			for x := float32(9); x < float32(graphGridTileSize); x += graphGridStep {
				cp.Fill(ui.Rect{X: x, Y: y, W: 1.5, H: 1.5}, dotCol, 1)
			}
		}
	})
	w.graphGridCanvas = cv
	w.graphGridDark = dark
	return cv
}

func scaledNodeRect(n graphNodeVM, offX, offY, zoom float32) ui.Rect {
	rw := n.W * zoom
	rh := n.H * zoom
	cx := offX + n.X*zoom
	cy := offY + n.Y*zoom
	return ui.Rect{X: cx - rw/2, Y: cy - rh/2, W: rw, H: rh}
}

func rectInflated(r ui.Rect, pad float32) ui.Rect {
	return ui.Rect{X: r.X - pad, Y: r.Y - pad, W: r.W + 2*pad, H: r.H + 2*pad}
}

func segmentIntersectsRect(p0, p1 ui.Point, r ui.Rect) bool {
	minX := min(p0.X, p1.X)
	maxX := max(p0.X, p1.X)
	minY := min(p0.Y, p1.Y)
	maxY := max(p0.Y, p1.Y)
	if maxX < r.X || minX > r.X+r.W || maxY < r.Y || minY > r.Y+r.H {
		return false
	}
	// Liang-Barsky parametric clipping on t in [0, 1].
	dx := p1.X - p0.X
	dy := p1.Y - p0.Y
	t0, t1 := float32(0), float32(1)
	checks := [4][2]float32{
		{-dx, p0.X - r.X},
		{dx, r.X + r.W - p0.X},
		{-dy, p0.Y - r.Y},
		{dy, r.Y + r.H - p0.Y},
	}
	for _, ch := range checks {
		p, q := ch[0], ch[1]
		if p == 0 {
			if q < 0 {
				return false
			}
			continue
		}
		u := q / p
		if p < 0 {
			if u > t1 {
				return false
			}
			if u > t0 {
				t0 = u
			}
		} else {
			if u < t0 {
				return false
			}
			if u < t1 {
				t1 = u
			}
		}
	}
	return t0 <= t1
}

type nodeSide uint8

const (
	sideTop nodeSide = iota
	sideBottom
	sideLeft
	sideRight
)

type portAssign struct {
	edgeIdx  int
	fromSide nodeSide
	toSide   nodeSide
	start    ui.Point
	end      ui.Point
}

func pickPortSides(fromRect, toRect ui.Rect) (nodeSide, nodeSide) {
	fc := ui.Point{X: fromRect.X + fromRect.W/2, Y: fromRect.Y + fromRect.H/2}
	tc := ui.Point{X: toRect.X + toRect.W/2, Y: toRect.Y + toRect.H/2}
	dx := tc.X - fc.X
	dy := tc.Y - fc.Y
	if float32(math.Abs(float64(dy))) >= float32(math.Abs(float64(dx)))*0.75 {
		if dy >= 0 {
			return sideBottom, sideTop
		}
		return sideTop, sideBottom
	}
	if dx >= 0 {
		return sideRight, sideLeft
	}
	return sideLeft, sideRight
}

func distributeEdgePorts(edges []graphEdgeVM, nodeRects map[string]ui.Rect, zoom float32) []portAssign {
	assigns := make([]portAssign, len(edges))
	type portSlot struct {
		edgeIdx    int
		isFrom     bool
		otherCoord float32
		otherID    string
	}
	type sideKey struct {
		nodeID string
		side   nodeSide
	}
	groups := make(map[sideKey][]portSlot)

	for i, e := range edges {
		fr, ok1 := nodeRects[e.From]
		tr, ok2 := nodeRects[e.To]
		if !ok1 || !ok2 {
			continue
		}
		fs, ts := pickPortSides(fr, tr)
		assigns[i] = portAssign{edgeIdx: i, fromSide: fs, toSide: ts}

		fc := ui.Point{X: fr.X + fr.W/2, Y: fr.Y + fr.H/2}
		tc := ui.Point{X: tr.X + tr.W/2, Y: tr.Y + tr.H/2}
		fromCoord, toCoord := tc.X, fc.X
		if fs == sideLeft || fs == sideRight {
			fromCoord = tc.Y
		}
		if ts == sideLeft || ts == sideRight {
			toCoord = fc.Y
		}
		groups[sideKey{e.From, fs}] = append(groups[sideKey{e.From, fs}], portSlot{
			edgeIdx: i, isFrom: true, otherCoord: fromCoord, otherID: e.To,
		})
		groups[sideKey{e.To, ts}] = append(groups[sideKey{e.To, ts}], portSlot{
			edgeIdx: i, isFrom: false, otherCoord: toCoord, otherID: e.From,
		})
	}

	pad := 4.5 * zoom
	for key, slots := range groups {
		rect := nodeRects[key.nodeID]
		slices.SortStableFunc(slots, func(a, b portSlot) int {
			if a.otherCoord != b.otherCoord {
				if a.otherCoord < b.otherCoord {
					return -1
				}
				return 1
			}
			if a.otherID != b.otherID {
				return strings.Compare(a.otherID, b.otherID)
			}
			if a.isFrom != b.isFrom {
				if a.isFrom {
					return -1
				}
				return 1
			}
			return a.edgeIdx - b.edgeIdx
		})
		n := len(slots)
		for idx, slot := range slots {
			frac := float32(0)
			if n > 1 {
				frac = -0.36 + 0.72*float32(idx)/float32(n-1)
			}
			var pt ui.Point
			switch key.side {
			case sideTop:
				pt = ui.Point{X: rect.X + rect.W/2 + frac*rect.W, Y: rect.Y - pad}
			case sideBottom:
				pt = ui.Point{X: rect.X + rect.W/2 + frac*rect.W, Y: rect.Y + rect.H + pad}
			case sideLeft:
				pt = ui.Point{X: rect.X - pad, Y: rect.Y + rect.H/2 + frac*rect.H}
			case sideRight:
				pt = ui.Point{X: rect.X + rect.W + pad, Y: rect.Y + rect.H/2 + frac*rect.H}
			}
			if slot.isFrom {
				assigns[slot.edgeIdx].start = pt
			} else {
				assigns[slot.edgeIdx].end = pt
			}
		}
	}
	return assigns
}

type routedEdge struct {
	edge    graphEdgeVM
	curves  []graphBezier
	layer   int
	dimmed  bool
	focused bool
}

// The painter, arrowhead and obstacle checks all use these same curves.
type graphBezier struct {
	start, c1, c2, end ui.Point
}

func mixGraphPoints(a, b ui.Point, t float32) ui.Point {
	return ui.Point{X: a.X + (b.X-a.X)*t, Y: a.Y + (b.Y-a.Y)*t}
}

func (b graphBezier) point(t float32) ui.Point {
	u := 1 - t
	return ui.Point{
		X: u*u*u*b.start.X + 3*u*u*t*b.c1.X + 3*u*t*t*b.c2.X + t*t*t*b.end.X,
		Y: u*u*u*b.start.Y + 3*u*u*t*b.c1.Y + 3*u*t*t*b.c2.Y + t*t*t*b.end.Y,
	}
}

func (b graphBezier) tipDirection() ui.Point {
	dx, dy := b.end.X-b.c2.X, b.end.Y-b.c2.Y
	length := float32(math.Hypot(float64(dx), float64(dy)))
	if length == 0 {
		return ui.Point{}
	}
	return ui.Point{X: dx / length, Y: dy / length}
}

func graphCurveHits(curves []graphBezier, edge graphEdgeVM, obstacles map[string]ui.Rect, zoom float32) int {
	hits := 0
	for _, b := range curves {
		x0, x1 := min(b.start.X, b.c1.X, b.c2.X, b.end.X), max(b.start.X, b.c1.X, b.c2.X, b.end.X)
		y0, y1 := min(b.start.Y, b.c1.Y, b.c2.Y, b.end.Y), max(b.start.Y, b.c1.Y, b.c2.Y, b.end.Y)
		for id, r := range obstacles {
			if id == edge.From || id == edge.To {
				r = rectInflated(r, -7*zoom) // The ports sit inside the clearance, outside the node.
			}
			if x1 < r.X || x0 > r.X+r.W || y1 < r.Y || y0 > r.Y+r.H {
				continue
			}
			prev := b.start
			for i := 1; i <= 32; i++ {
				next := b.point(float32(i) / 32)
				if segmentIntersectsRect(prev, next, r) {
					hits++
					break
				}
				prev = next
			}
		}
	}
	return hits
}

func computeVerticalChannels(nodeRects map[string]ui.Rect, leftGutterX, rightGutterX, zoom float32) []float32 {
	xs := make([]float32, 0, len(nodeRects))
	for _, r := range nodeRects {
		cx := r.X + r.W/2
		xs = append(xs, cx)
	}
	slices.Sort(xs)
	channels := make([]float32, 0, len(xs)+2)
	channels = append(channels, leftGutterX, rightGutterX)
	for i := 0; i+1 < len(xs); i++ {
		if xs[i+1]-xs[i] >= 80*zoom {
			channels = append(channels, (xs[i]+xs[i+1])/2)
		}
	}
	return channels
}

func computeHorizontalGaps(nodeRects map[string]ui.Rect, zoom float32) []float32 {
	ys := make([]float32, 0, len(nodeRects))
	for _, r := range nodeRects {
		cy := r.Y + r.H/2
		ys = append(ys, cy)
	}
	slices.Sort(ys)
	gaps := make([]float32, 0, len(ys)+2)
	if len(ys) > 0 {
		gaps = append(gaps, ys[0]-28*zoom)
		for i := 0; i+1 < len(ys); i++ {
			if ys[i+1]-ys[i] >= 36*zoom {
				gaps = append(gaps, (ys[i]+ys[i+1])/2)
			}
		}
		gaps = append(gaps, ys[len(ys)-1]+28*zoom)
	}
	return gaps
}

func sidePortPoint(r ui.Rect, side nodeSide, pad, stagger float32) ui.Point {
	switch side {
	case sideTop:
		return ui.Point{X: r.X + r.W/2 + stagger, Y: r.Y - pad}
	case sideBottom:
		return ui.Point{X: r.X + r.W/2 + stagger, Y: r.Y + r.H + pad}
	case sideLeft:
		return ui.Point{X: r.X - pad, Y: r.Y + r.H/2 + stagger}
	default:
		return ui.Point{X: r.X + r.W + pad, Y: r.Y + r.H/2 + stagger}
	}
}

// Each bend ends halfway to the next guide, where both adjoining cubics
// share a tangent. The guides steer the spline; they are never drawn as lines.
func graphSpline(guides []ui.Point, pull float32) []graphBezier {
	clean := guides[:0]
	for _, p := range guides {
		n := len(clean)
		if n > 0 && p == clean[n-1] {
			continue
		}
		if n >= 2 {
			a, b := clean[n-2], clean[n-1]
			if (a.X == b.X && b.X == p.X) || (a.Y == b.Y && b.Y == p.Y) {
				clean[n-1] = p
				continue
			}
		}
		clean = append(clean, p)
	}
	if len(clean) < 3 {
		return nil
	}
	curves := make([]graphBezier, 0, len(clean)-2)
	start := clean[0]
	for i := 1; i < len(clean)-1; i++ {
		bend, end := clean[i], clean[i+1]
		if i+2 < len(clean) {
			end = mixGraphPoints(bend, end, 0.5)
		}
		curves = append(curves, graphBezier{start, mixGraphPoints(start, bend, pull), mixGraphPoints(end, bend, pull), end})
		start = end
	}
	return curves
}

func routeGraphEdge(
	edgeIdx int, edge graphEdgeVM, start, end ui.Point, fromRect, toRect ui.Rect,
	obstacles map[string]ui.Rect, channels, hGaps []float32, zoom float32,
) []graphBezier {
	dx, dy := end.X-start.X, end.Y-start.Y
	dist := float32(math.Hypot(float64(dx), float64(dy)))
	if dist == 0 {
		return nil
	}
	var best []graphBezier
	bestHits := math.MaxInt
	bestLength := float32(math.MaxFloat32)
	consider := func(curves []graphBezier) bool {
		if len(curves) == 0 {
			return false
		}
		var length float32
		for _, b := range curves {
			// Control-polygon length favors shorter, gentler detours.
			length += float32(math.Hypot(float64(b.c1.X-b.start.X), float64(b.c1.Y-b.start.Y)) +
				math.Hypot(float64(b.c2.X-b.c1.X), float64(b.c2.Y-b.c1.Y)) +
				math.Hypot(float64(b.end.X-b.c2.X), float64(b.end.Y-b.c2.Y)))
		}
		if bestHits == 0 && length >= bestLength {
			return false
		}
		hits := graphCurveHits(curves, edge, obstacles, zoom)
		if hits < bestHits || (hits == bestHits && length < bestLength) {
			best, bestHits, bestLength = curves, hits, length
		}
		return hits == 0
	}

	// Even adjacent and axis-aligned nodes get a visible arc. Reverse the
	// tangent when replay reverses the arrow, keeping the preferred bow side.
	bend := clampFloat32(dist*0.40, 12*zoom, 54*zoom)
	if edge.From > edge.To {
		bend = -bend
	}
	mid := mixGraphPoints(start, end, 0.5)
	for _, factor := range [...]float32{1, -1, 2, -2} {
		offset := bend * factor
		control := ui.Point{X: mid.X - dy/dist*offset, Y: mid.Y + dx/dist*offset}
		curve := graphBezier{start, mixGraphPoints(start, control, 2.0/3), mixGraphPoints(end, control, 2.0/3), end}
		if consider([]graphBezier{curve}) {
			return best
		}
	}

	considerGuides := func(guides []ui.Point) {
		// A gentle bend is preferred. A tighter turn lets the same route pass
		// through a narrow gap without cutting through the neighboring card.
		if !consider(graphSpline(slices.Clone(guides), 0.62)) {
			consider(graphSpline(guides, 0.85))
		}
	}

	// Guide longer curves through the free space between rows or columns.
	midX := (start.X + end.X) / 2
	sortedCh := slices.Clone(channels)
	slices.SortStableFunc(sortedCh, func(a, b float32) int {
		da := math.Abs(float64(a - midX))
		db := math.Abs(float64(b - midX))
		if da < db {
			return -1
		}
		if da > db {
			return 1
		}
		return 0
	})

	pad := 4.5 * zoom
	stagger := float32((edgeIdx%5)-2) * 2.5 * zoom
	fc := ui.Point{X: fromRect.X + fromRect.W/2, Y: fromRect.Y + fromRect.H/2}
	tc := ui.Point{X: toRect.X + toRect.W/2, Y: toRect.Y + toRect.H/2}

	nearStartGaps := make([]float32, 0, 2)
	nearEndGaps := make([]float32, 0, 2)
	for _, gy := range hGaps {
		if math.Abs(float64(gy-fc.Y)) <= float64(46*zoom) {
			nearStartGaps = append(nearStartGaps, gy)
		}
		if math.Abs(float64(gy-tc.Y)) <= float64(46*zoom) {
			nearEndGaps = append(nearEndGaps, gy)
		}
	}

	for _, channel := range sortedCh {
		// Spread routes sharing an outer gutter while keeping interior aisles
		// centered in the narrower gaps between nodes.
		cx := channel
		if channel == channels[0] || channel == channels[1] {
			cx += 1.5 * stagger
		}
		fromSide := sideRight
		if cx < fc.X {
			fromSide = sideLeft
		}
		toSide := sideRight
		if cx < tc.X {
			toSide = sideLeft
		}
		p0S := sidePortPoint(fromRect, fromSide, pad, stagger)
		p1S := sidePortPoint(toRect, toSide, pad, stagger)

		// A. U/C-bracket along vertical aisle cx.
		considerGuides([]ui.Point{p0S, {X: cx, Y: p0S.Y}, {X: cx, Y: p1S.Y}, p1S})

		// B. Side-out -> vertical aisle cx -> horizontal gap -> top/bottom-in.
		endVS := sideTop
		if fc.Y > tc.Y {
			endVS = sideBottom
		}
		p1V := sidePortPoint(toRect, endVS, pad, stagger)
		for _, gy := range nearEndGaps {
			if (endVS == sideTop && gy < toRect.Y) || (endVS == sideBottom && gy > toRect.Y+toRect.H) {
				considerGuides([]ui.Point{p0S, {X: cx, Y: p0S.Y}, {X: cx, Y: gy}, {X: p1V.X, Y: gy}, p1V})
			}
		}

		// C. Top/bottom-out -> horizontal gap -> vertical aisle cx -> side-in.
		startVS := sideBottom
		if fc.Y > tc.Y {
			startVS = sideTop
		}
		p0V := sidePortPoint(fromRect, startVS, pad, stagger)
		for _, gy := range nearStartGaps {
			if (startVS == sideBottom && gy > fromRect.Y+fromRect.H) || (startVS == sideTop && gy < fromRect.Y) {
				considerGuides([]ui.Point{p0V, {X: p0V.X, Y: gy}, {X: cx, Y: gy}, {X: cx, Y: p1S.Y}, p1S})
			}
		}

		// D. Top/bottom-out -> near-start gap -> vertical aisle cx -> near-end gap -> top/bottom-in.
		for _, g0 := range nearStartGaps {
			if !((startVS == sideBottom && g0 > fromRect.Y+fromRect.H) || (startVS == sideTop && g0 < fromRect.Y)) {
				continue
			}
			for _, g1 := range nearEndGaps {
				if !((endVS == sideTop && g1 < toRect.Y) || (endVS == sideBottom && g1 > toRect.Y+toRect.H)) {
					continue
				}
				considerGuides([]ui.Point{p0V, {X: p0V.X, Y: g0}, {X: cx, Y: g0}, {X: cx, Y: g1}, {X: p1V.X, Y: g1}, p1V})
			}
		}
	}

	return best
}

func (w *Workbench) renderGraphCanvas(c *ui.Context, p swarxPalette, model swarmGraphModel, large bool, scrollState *ui.ScrollState) {
	t := c.Theme()

	scroller := ui.ScrollBoth(c.Key("scroll")).Grow(1).FillWidth().TrackScroll(scrollState)
	if !large {
		scroller.MinHeight(240)
	}

	vpW, vpH := graphDefaultAvailW, float32(420)
	if large {
		vpW, vpH = graphDefaultModalW, graphDefaultModalH-90
	}
	if lb := scroller.LayoutBounds(); lb.W > 1 && lb.H > 1 {
		vpW, vpH = lb.W, lb.H
	} else {
		w.requestRedraw()
	}

	scroller.Children(func() {
		if len(model.Nodes) == 0 {
			emptyBox := ui.Box(c.Key("empty")).Size(vpW, vpH).Clip()
			emptyBox.Draw(func(painter *ui.Painter, r ui.Rect) {
				tile := w.ensureDotGridTile(painter, p.Dark)
				w.drawTiledGrid(painter, tile, r)
			})
			emptyBox.Children(func() {
				swarxEmptyState(c, p, iconTabGraph, "暂无协作关系", "派出成员并发生消息板互动后将在此生成协作拓扑。", nil)
			})
			return
		}

		targetZoom := w.graphEffectiveZoom(model, vpW, vpH)
		zoom := targetZoom
		if !c.Preferences().ReduceMotion {
			zoom = scroller.AnimateTo("graph-zoom", targetZoom, swarxSpringSmooth)
			if zoom <= 0.1 {
				zoom = targetZoom
			}
		}
		worldW := max(float32(1), model.WorldW*zoom)
		worldH := max(float32(1), model.WorldH*zoom)
		canvasW := max(vpW, worldW)
		canvasH := max(vpH, worldH)
		offX := (canvasW - worldW) / 2
		offY := (canvasH - worldH) / 2

		focusID := w.graphFocusNode
		if focusID == "" {
			focusID = w.graphHoverNode
		}

		canvasBox := ui.Box(c.Key("world")).Size(canvasW, canvasH).Clip()
		if w.graphFocusNode != "" && canvasBox.Clicked() {
			w.graphFocusNode = ""
			w.requestRedraw()
		}

		canvasBox.Draw(func(painter *ui.Painter, r ui.Rect) {
			// 1. Tiled O(1) dot-grid backdrop clipped to canvas bounds.
			tile := w.ensureDotGridTile(painter, p.Dark)
			w.drawTiledGrid(painter, tile, r)

			// 3. Compute exact node rects in painter coordinates.
			nodeRects := make(map[string]ui.Rect, len(model.Nodes))
			obstacles := make(map[string]ui.Rect, len(model.Nodes))
			for _, n := range model.Nodes {
				nr := scaledNodeRect(n, r.X+offX, r.Y+offY, zoom)
				nodeRects[n.ID] = nr
				obstacles[n.ID] = rectInflated(nr, 7*zoom)
			}

			// 4. Distribute edge ports around hubs and route edges around obstacles.
			ports := distributeEdgePorts(model.Edges, nodeRects, zoom)
			leftGutterX := r.X + offX + 14*zoom
			rightGutterX := r.X + offX + worldW - 14*zoom
			channels := computeVerticalChannels(nodeRects, leftGutterX, rightGutterX, zoom)
			hGaps := computeHorizontalGaps(nodeRects, zoom)
			denseQuiet := len(model.Edges) > 10 && focusID == ""

			routed := make([]routedEdge, 0, len(model.Edges))
			for i, edge := range model.Edges {
				pa := ports[i]
				curves := routeGraphEdge(i, edge, pa.start, pa.end, nodeRects[edge.From], nodeRects[edge.To], obstacles, channels, hGaps, zoom)
				if len(curves) == 0 {
					continue
				}
				isFocusEdge := focusID != "" && (edge.From == focusID || edge.To == focusID)
				isDimmed := focusID != "" && !isFocusEdge
				layer := 1
				switch {
				case isDimmed:
					layer = 0
				case edge.Active:
					layer = 3
				case isFocusEdge:
					layer = 2
				}
				routed = append(routed, routedEdge{
					edge:    edge,
					curves:  curves,
					layer:   layer,
					dimmed:  isDimmed,
					focused: isFocusEdge,
				})
			}

			slices.SortStableFunc(routed, func(a, b routedEdge) int {
				return a.layer - b.layer
			})

			// 5. Render edges in Z-order: dimmed -> normal -> focused -> active.
			for _, re := range routed {
				col := t.TextMuted.Alpha(0.55)
				strokeW := float32(1.25)
				switch {
				case re.dimmed:
					col = t.TextMuted.Alpha(0.14)
				case re.edge.Active:
					col = p.GraphActive
					strokeW = 2
				case re.focused:
					col = p.GraphActive.Alpha(0.80)
				case denseQuiet:
					col = t.TextMuted.Alpha(0.60)
				}

				var path ui.Path
				first := re.curves[0].start
				path.MoveTo(first.X, first.Y)
				for _, b := range re.curves {
					path.CubeTo(b.c1.X, b.c1.Y, b.c2.X, b.c2.Y, b.end.X, b.end.Y)
				}
				painter.StrokePath(&path, strokeW, col)

				if re.dimmed {
					continue
				}
				arrowScale := float32(1.0)
				if denseQuiet && !re.edge.Active {
					arrowScale = 0.72
				}
				arrowLen := (6 + strokeW*0.8) * arrowScale
				arrowW := (3.5 + strokeW*0.5) * arrowScale
				last := re.curves[len(re.curves)-1]
				end, tipDir := last.end, last.tipDirection()
				ax, ay := -tipDir.Y, tipDir.X
				var arrow ui.Path
				arrow.MoveTo(end.X, end.Y).
					LineTo(end.X-tipDir.X*arrowLen+ax*arrowW, end.Y-tipDir.Y*arrowLen+ay*arrowW).
					LineTo(end.X-tipDir.X*arrowLen-ax*arrowW, end.Y-tipDir.Y*arrowLen-ay*arrowW).
					Close()
				painter.FillPath(&arrow, col)
			}
		})

		// Overlay interactive nodes using the same geometry as the arrow endpoints.
		activeEndpoints := make(map[string]bool)
		if model.ActivePost != nil {
			activeEndpoints[normActorID(model.ActivePost.AuthorID)] = true
		}
		for _, edge := range model.Edges {
			if edge.Active {
				activeEndpoints[edge.To] = true
			}
		}
		neighbors := make(map[string]bool)
		if focusID != "" {
			neighbors[focusID] = true
			for _, edge := range model.Edges {
				if edge.From == focusID {
					neighbors[edge.To] = true
				}
				if edge.To == focusID {
					neighbors[edge.From] = true
				}
			}
		}

		canvasBox.Children(func() {
			var nextHover string
			fontSz := 11 * zoom
			padX := max(float32(4), 8*zoom)
			gap := max(float32(2.5), 5*zoom)

			for _, node := range model.Nodes {
				n := node
				nr := scaledNodeRect(n, offX, offY, zoom)
				isFocusedNode := w.graphFocusNode == n.ID
				isDimNode := focusID != "" && !neighbors[n.ID]

				statusText := workerStatusLabel(n.Status)
				switch n.ID {
				case protocol.MemberLead:
					statusText = "主控"
				case protocol.MemberMonitor:
					statusText = "巡检"
				}
				tip := fmt.Sprintf("%s · %s · %s · %s · 发%d/收%d", n.Label, graphRoleLabel(n.Role), statusText, n.Driver, n.OutCount, n.InCount)

				capsule := ui.ButtonBase(c.Key("graph-node-"+n.ID)).
					Absolute().
					Left(nr.X).
					Top(nr.Y).
					Size(nr.W, nr.H).
					Padding(0, padX).
					Radius(8 * zoom).
					Label("拓扑节点 " + n.Label).
					Tooltip(tip)

				hovered := capsule.Hovered()
				if hovered {
					nextHover = n.ID
				}

				border := p.BorderStrong
				borderW := float32(1)
				bg := p.CardBg
				textCol := t.Text
				opacity := float32(1)
				if isDimNode {
					border = p.Hairline
					textCol = t.TextMuted
					opacity = 0.48
				} else if activeEndpoints[n.ID] || isFocusedNode {
					border = p.GraphActive
					borderW = 1.5
				}
				if hovered {
					bg = t.SurfaceHover
					opacity = 1
				}
				bg = swarxAnimateColor(c, capsule, "node-bg", bg)
				border = swarxAnimateColor(c, capsule, "node-border", border)
				textCol = swarxAnimateColor(c, capsule, "node-fg", textCol)
				capsule.Background(bg).Border(borderW, border)
				shadowCol := ui.Transparent
				if hovered || isFocusedNode {
					capsule.ZIndex(1)
					shadowAlpha := float32(0.14)
					if p.Dark {
						shadowAlpha = 0.36
					}
					shadowCol = ui.RGBA(0, 0, 0, shadowAlpha)
				}
				if sh := swarxAnimateColor(c, capsule, "node-shadow", shadowCol); sh.A > 0 {
					capsule.Shadow(0, 4, 14, 0, sh)
				}
				fade := 1 - opacity
				pose := ui.Pose{Scale: 1, Fade: fade}
				if !c.Preferences().ReduceMotion {
					switch {
					case capsule.Pressed():
						pose = ui.Pose{Y: 0.5, Scale: 0.97, Fade: fade}
					case hovered:
						pose = ui.Pose{Y: -1.5, Scale: 1.02, Fade: fade}
					}
				}
				capsule.AnimatePose(pose, swarxSpringPress)
				capsule.Children(func() {
					ui.Row(c).Gap(gap).AlignItems(ui.Center).Fill().Children(func() {
						ui.Text(c, n.Label).FontSize(fontSz).FontWeight(600).TextColor(textCol).
							FixedLineHeight(13 * zoom).MaxLines(2).Balance().Grow(1).MinWidth(0)
						swarxLED(c, p, n.LED)
					})
				})

				openNodeConsole := func() {
					if n.WorkerID != "" {
						w.focusedWorkerID = n.WorkerID
						w.graphFullscreen = false
						w.requestRedraw()
					} else if n.ID == protocol.MemberLead {
						w.focusedWorkerID = ""
						w.graphFullscreen = false
						w.focusTerminal = true
						w.requestRedraw()
					}
				}

				if capsule.Clicked() {
					openNodeConsole()
				}
				capsule.ContextMenu(func(m *ui.Menu) {
					if w.graphFocusNode == n.ID {
						if m.Item("取消聚焦").Chosen() {
							w.graphFocusNode = ""
							w.requestRedraw()
						}
					} else {
						if m.Item("聚焦关联边").Chosen() {
							w.graphFocusNode = n.ID
							w.requestRedraw()
						}
					}
					if n.WorkerID != "" || n.ID == protocol.MemberLead {
						m.Separator()
						if m.Item("查看终端").Chosen() {
							openNodeConsole()
						}
					}
				})
			}

			if nextHover != w.graphHoverNode {
				w.graphHoverNode = nextHover
				w.requestRedraw()
			}
		})
	})
}

func (w *Workbench) drawTiledGrid(painter *ui.Painter, tile *ui.Canvas, r ui.Rect) {
	if tile == nil || r.W <= 0 || r.H <= 0 {
		return
	}
	vis := painter.Visible()
	clip := r
	if vis.W > 0 && vis.H > 0 {
		x0 := max(r.X, vis.X)
		y0 := max(r.Y, vis.Y)
		x1 := min(r.X+r.W, vis.X+vis.W)
		y1 := min(r.Y+r.H, vis.Y+vis.H)
		if x1 <= x0 || y1 <= y0 {
			return
		}
		clip = ui.Rect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
	}
	tileF := float32(graphGridTileSize)
	startCol := int(math.Floor(float64((clip.X - r.X) / tileF)))
	endCol := int(math.Floor(float64((clip.X + clip.W - 0.01 - r.X) / tileF)))
	startRow := int(math.Floor(float64((clip.Y - r.Y) / tileF)))
	endRow := int(math.Floor(float64((clip.Y + clip.H - 0.01 - r.Y) / tileF)))
	bmp := tile.Bitmap()
	painter.Clip(r, 0, func() {
		for row := startRow; row <= endRow; row++ {
			for col := startCol; col <= endCol; col++ {
				dst := ui.Rect{
					X: r.X + float32(col)*tileF,
					Y: r.Y + float32(row)*tileF,
					W: tileF,
					H: tileF,
				}
				painter.Image(bmp, dst, ui.NaturalSize)
			}
		}
	})
}

func (w *Workbench) renderGraphReplayBar(c *ui.Context, p swarxPalette, model swarmGraphModel) {
	t := c.Theme()
	ui.Row(c).Padding(7, 10).Gap(6).AlignItems(ui.Center).FillWidth().
		BorderWidth(1, 0, 0, 0).BorderColor(p.Hairline).Children(func() {
		canPrev := model.StepIndex > 1
		canNext := model.StepIndex > 0 && model.StepIndex < model.TotalSteps

		prevBtn := swarxIconButton(c.Key("prev"), p, iconChevronLeft, 22, "拓扑上一步", false, !canPrev)
		if prevBtn.Clicked() && canPrev {
			w.graphStep = model.StepIndex - 1
			w.requestRedraw()
		}
		nextBtn := swarxIconButton(c.Key("next"), p, iconChevronRight, 22, "拓扑下一步", false, !canNext)
		if nextBtn.Clicked() && canNext {
			w.graphStep = model.StepIndex + 1
			w.requestRedraw()
		}

		ui.Text(c, fmt.Sprintf("%d / %d", model.StepIndex, model.TotalSteps)).
			Font("monospace").FontSize(10.5).FontWeight(600).TextColor(t.TextMuted).SingleLine().Shrink(0).
			ContentTransition(swarxNumericTransition())

		ui.Box(c).Width(1).Height(12).Background(p.Hairline).Shrink(0)

		if model.ActivePost != nil {
			ap := *model.ActivePost
			summary := fmt.Sprintf("#%d @%s", ap.Seq, normActorID(ap.AuthorID))
			if len(ap.Recipients) > 0 {
				if len(ap.Recipients) > 3 {
					summary += fmt.Sprintf(" → @%s, @%s 等 %d 人", normActorID(ap.Recipients[0]), normActorID(ap.Recipients[1]), len(ap.Recipients))
				} else {
					normed := make([]string, 0, len(ap.Recipients))
					for _, r := range ap.Recipients {
						normed = append(normed, "@"+normActorID(r))
					}
					summary += " → " + strings.Join(normed, ", ")
				}
			}
			summary += " · " + boardPostKindLabel(ap.Kind)
			jump := ui.ButtonBase(c.Key("jump-post")).
				Label("跳转拓扑对应消息 #"+fmt.Sprintf("%d", ap.Seq)).
				Padding(2, 6).Radius(5).Grow(1)
			jBg := ui.Transparent
			if jump.Pressed() {
				jBg = t.SurfacePressed
			} else if jump.Hovered() {
				jBg = t.SurfaceHover
			}
			jump.Background(swarxAnimateColor(c, jump, "jump-bg", jBg))
			swarxApplyRowPress(c, jump)
			jump.Children(func() {
				ui.Text(c, summary).FontSize(10.5).TextColor(t.Text).SingleLine().TruncateMiddle().Grow(1)
			})
			if jump.Clicked() {
				w.graphFullscreen = false
				w.jumpToBoardPost(ap.Seq)
			}
		} else {
			ui.Text(c, "尚无协作消息流").FontSize(10.5).TextColor(t.TextMuted).SingleLine().Grow(1)
		}
	})
}
