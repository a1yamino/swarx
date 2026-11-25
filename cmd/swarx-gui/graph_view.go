package main

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

type graphNodeVM struct {
	ID       string
	Label    string
	WorkerID string
	Driver   string
	LED      swarxLEDState
	Role     string
	RelX     float32
	RelY     float32
}

type graphEdgeVM struct {
	From          string
	To            string
	Count         int
	StrokeWidth   float32
	Bidirectional bool
	Active        bool
	LastSeq       int64
}

type swarmGraphModel struct {
	Nodes      []graphNodeVM
	Edges      []graphEdgeVM
	Steps      []protocol.BoardPost
	StepIndex  int // 1-based; 0 when Steps is empty
	TotalSteps int
	ActivePost *protocol.BoardPost
}

func graphEdgeStrokeWidth(count int) float32 {
	switch {
	case count >= 4:
		return 3.0
	case count == 3:
		return 2.0
	case count == 2:
		return 1.5
	default:
		return 1.0
	}
}

func buildSwarmGraph(snap *protocol.TaskSnapshot, board []protocol.BoardPost, step int) swarmGraphModel {
	var model swarmGraphModel
	if snap == nil {
		return model
	}

	// 1. Collect ordered communication steps with explicit author -> recipient edges.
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

	// 2. Build node roster: @lead + workers + optional @monitor / extra referenced actors.
	nodeMap := make(map[string]*graphNodeVM)
	order := make([]string, 0, len(snap.Workers)+2)
	ensureNode := func(id, workerID, driver, role string, led swarxLEDState) *graphNodeVM {
		norm := strings.TrimSpace(strings.TrimPrefix(id, "@"))
		if norm == "" {
			return nil
		}
		if existing, ok := nodeMap[norm]; ok {
			return existing
		}
		n := &graphNodeVM{
			ID:       norm,
			Label:    "@" + norm,
			WorkerID: workerID,
			Driver:   driver,
			LED:      led,
			Role:     role,
		}
		nodeMap[norm] = n
		order = append(order, norm)
		return n
	}

	leadLED := ledHollow
	if !snap.Task.Status.Terminal() {
		leadLED = ledRunning
		if snap.Task.Status == protocol.TaskWaitingConfirmation || snap.Task.Status == protocol.TaskWaitingMerge {
			leadLED = ledAttention
		}
	}
	ensureNode(protocol.MemberLead, "", snap.Task.LeadAgent, "lead", leadLED)

	workerNames := make([]string, 0, len(snap.Workers))
	for _, wk := range snap.Workers {
		drv := wk.Driver
		if drv == "" {
			drv = wk.ProfileID
		}
		role := string(wk.Role)
		if role == "" {
			role = string(protocol.RoleGeneral)
		}
		ensureNode(wk.Name, wk.ID, drv, role, workerLEDState(wk.Status))
		if wk.Name != "" {
			workerNames = append(workerNames, wk.Name)
		}
	}

	// Include @monitor when present in posts or when task has workers.
	hasMonitor := false
	for _, post := range steps {
		if post.AuthorID == protocol.MemberMonitor || slices.Contains(post.Recipients, protocol.MemberMonitor) {
			hasMonitor = true
			break
		}
	}
	if hasMonitor || len(snap.Workers) > 0 {
		monLED := ledHollow
		if hasMonitor && !snap.Task.Status.Terminal() {
			monLED = ledAttention
		}
		ensureNode(protocol.MemberMonitor, "", "default", "monitor", monLED)
	}

	// 3. Tally edges up to stepIndex.
	type edgeKey struct{ from, to string }
	counts := make(map[edgeKey]int)
	lastSeqs := make(map[edgeKey]int64)
	var activePairs []edgeKey

	expandRecipients := func(author string, recips []string) []string {
		var out []string
		for _, r := range recips {
			target := strings.TrimSpace(strings.TrimPrefix(r, "@"))
			if target == "" {
				continue
			}
			if target == protocol.MemberAll {
				for _, wn := range workerNames {
					if wn != author && !slices.Contains(out, wn) {
						out = append(out, wn)
					}
				}
				continue
			}
			if !slices.Contains(out, target) {
				out = append(out, target)
			}
		}
		return out
	}

	for idx := 0; idx < model.StepIndex; idx++ {
		post := steps[idx]
		author := strings.TrimSpace(strings.TrimPrefix(post.AuthorID, "@"))
		if author == "" {
			continue
		}
		ensureNode(author, "", author, "extra", ledHollow)
		targets := expandRecipients(author, post.Recipients)
		if len(targets) == 0 && (post.Kind == protocol.PostVerifyPass || post.Kind == protocol.PostVerifyFail) {
			if targetName := boardMetaString(post.Metadata, "target_worker_name"); targetName != "" {
				targets = []string{targetName}
			}
		}
		for _, target := range targets {
			if target == author {
				continue
			}
			ensureNode(target, "", target, "extra", ledHollow)
			k := edgeKey{from: author, to: target}
			counts[k]++
			lastSeqs[k] = post.Seq
			if idx == model.StepIndex-1 {
				activePairs = append(activePairs, k)
			}
		}
	}

	// 4. Compute adaptive layered coordinates matching AGY Swarm topology.
	var fixers, verifiers, extras []*graphNodeVM
	var leadNode, monitorNode *graphNodeVM
	for _, id := range order {
		n := nodeMap[id]
		switch {
		case id == protocol.MemberLead:
			leadNode = n
		case id == protocol.MemberMonitor:
			monitorNode = n
		case n.Role == string(protocol.RoleVerifier):
			verifiers = append(verifiers, n)
		case n.Role == string(protocol.RoleFixer) || n.Role == string(protocol.RoleGeneral):
			fixers = append(fixers, n)
		default:
			extras = append(extras, n)
		}
	}

	if leadNode != nil {
		leadNode.RelX = 0.50
		leadNode.RelY = 0.14
	}
	// Place fixers/general on left-middle arc and verifiers on right-middle arc.
	for i, n := range fixers {
		n.RelX = 0.24
		if len(fixers) == 1 {
			n.RelY = 0.48
		} else {
			n.RelY = 0.38 + float32(i)*(0.38/float32(len(fixers)-1))
		}
	}
	for i, n := range verifiers {
		n.RelX = 0.76
		if len(verifiers) == 1 {
			n.RelY = 0.44
		} else {
			n.RelY = 0.34 + float32(i)*(0.32/float32(len(verifiers)-1))
		}
	}
	for i, n := range extras {
		n.RelX = 0.50
		if len(extras) > 1 {
			n.RelX = 0.34 + float32(i)*(0.32/float32(len(extras)-1))
		}
		n.RelY = 0.78
	}
	if monitorNode != nil {
		monitorNode.RelX = 0.76
		monitorNode.RelY = 0.80
		if len(verifiers) == 0 && len(fixers) > 0 {
			monitorNode.RelY = 0.72
		}
	}

	model.Nodes = make([]graphNodeVM, 0, len(order))
	for _, id := range order {
		model.Nodes = append(model.Nodes, *nodeMap[id])
	}

	// 5. Materialize deterministic directed edges.
	keys := make([]edgeKey, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b edgeKey) int {
		if a.from != b.from {
			return strings.Compare(a.from, b.from)
		}
		return strings.Compare(a.to, b.to)
	})
	for _, k := range keys {
		cnt := counts[k]
		_, rev := counts[edgeKey{from: k.to, to: k.from}]
		model.Edges = append(model.Edges, graphEdgeVM{
			From:          k.from,
			To:            k.to,
			Count:         cnt,
			StrokeWidth:   graphEdgeStrokeWidth(cnt),
			Bidirectional: rev,
			Active:        slices.Contains(activePairs, k),
			LastSeq:       lastSeqs[k],
		})
	}
	return model
}

func (w *Workbench) renderGraphTab(c *ui.Context) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	if w.uiSnap == nil {
		ui.Text(c, "正在读取对话…").FontSize(11.5).Padding(12).TextColor(t.TextMuted)
		return
	}
	model := buildSwarmGraph(w.uiSnap, w.uiBoard, w.graphStep)
	ui.Column(c.Key("graph-tab")).Fill().Children(func() {
		w.renderGraphCanvas(c.Key("graph-canvas"), p, model, false)
		w.renderGraphReplayBar(c.Key("graph-replay"), p, model)
	})
}

func (w *Workbench) renderGraphFullscreenModal(c *ui.Context) {
	if !w.graphFullscreen || w.uiSnap == nil {
		return
	}
	p := swarxPaletteOf(c)
	model := buildSwarmGraph(w.uiSnap, w.uiBoard, w.graphStep)
	swarxGlassModal(c.Key("graph-modal"), p, &w.graphFullscreen, 820, func() {
		ui.Column(c.Key("graph-modal-col")).FillWidth().Height(540).Children(func() {
			swarxHeaderBar(c.Key("graph-modal-hdr"), p, func() {
				ui.Icon(c, iconTabGraph).FontSize(13).TextColor(p.GraphActive)
				ui.Text(c, "协作拓扑 · "+w.uiSnap.Task.Title).FontSize(12).FontWeight(600).Grow(1).SingleLine()
				if swarxIconButton(c.Key("graph-modal-close"), p, iconClose, 22, "关闭拓扑全屏", false).Clicked() {
					w.graphFullscreen = false
					w.requestRedraw()
				}
			})
			w.renderGraphCanvas(c.Key("graph-modal-canvas"), p, model, true)
			w.renderGraphReplayBar(c.Key("graph-modal-replay"), p, model)
		})
	})
}

func (w *Workbench) ensureDotGridCanvas(painter *ui.Painter, wPx, hPx int, dark bool) *ui.Canvas {
	if wPx < 1 {
		wPx = 1
	}
	if hPx < 1 {
		hPx = 1
	}
	if w.graphGridCanvas != nil && w.graphGridDark == dark && w.graphGridW == wPx && w.graphGridH == hPx {
		return w.graphGridCanvas
	}
	cv := ui.NewCanvas(wPx, hPx)
	cv.Draw(painter, func(cp *ui.Painter) {
		dotCol := ui.RGBA(255, 255, 255, 0.08)
		if !dark {
			dotCol = ui.RGBA(15, 23, 42, 0.08)
		}
		step := float32(18)
		for y := float32(10); y < float32(hPx); y += step {
			for x := float32(10); x < float32(wPx); x += step {
				cp.Fill(ui.Rect{X: x, Y: y, W: 1.5, H: 1.5}, dotCol, 1)
			}
		}
	})
	w.graphGridCanvas = cv
	w.graphGridDark = dark
	w.graphGridW = wPx
	w.graphGridH = hPx
	return cv
}

func (w *Workbench) renderGraphCanvas(c *ui.Context, p swarxPalette, model swarmGraphModel, large bool) {
	t := c.Theme()
	nodePos := make(map[string]ui.Point, len(model.Nodes))

	canvasBox := ui.Box(c).Grow(1).FillWidth().Clip()
	if !large {
		canvasBox.MinHeight(240)
	}
	canvasBox.Draw(func(painter *ui.Painter, r ui.Rect) {
		// 1. Subtle dot-grid backdrop cached in GPU ui.Canvas.
		grid := w.ensureDotGridCanvas(painter, int(math.Ceil(float64(r.W))), int(math.Ceil(float64(r.H))), p.Dark)
		painter.Image(grid.Bitmap(), r, ui.NaturalSize)

		// Compute absolute DIP centers for each node.
		padX := float32(64)
		padY := float32(36)
		usableW := max(1, r.W-2*padX)
		usableH := max(1, r.H-2*padY)
		for _, n := range model.Nodes {
			nodePos[n.ID] = ui.Point{
				X: r.X + padX + n.RelX*usableW,
				Y: r.Y + padY + n.RelY*usableH,
			}
		}

		// 2. Draw directed edges with thickness proportional to @mention frequency.
		for _, edge := range model.Edges {
			fromPt, ok1 := nodePos[edge.From]
			toPt, ok2 := nodePos[edge.To]
			if !ok1 || !ok2 {
				continue
			}
			dx := toPt.X - fromPt.X
			dy := toPt.Y - fromPt.Y
			dist := float32(math.Hypot(float64(dx), float64(dy)))
			if dist < 24 {
				continue
			}
			ux, uy := dx/dist, dy/dist
			// Start/end trimmed slightly outside capsule bounds.
			start := ui.Point{X: fromPt.X + ux*28, Y: fromPt.Y + uy*18}
			end := ui.Point{X: toPt.X - ux*30, Y: toPt.Y - uy*18}

			col := t.TextMuted.Alpha(0.55)
			if p.Dark {
				col = ui.RGBA(236, 238, 242, 0.42)
			}
			if w.graphHoverNode != "" && edge.From != w.graphHoverNode && edge.To != w.graphHoverNode {
				col = col.Alpha(0.28)
			}
			if edge.Active {
				col = p.GraphActive
			}

			var midPt ui.Point
			var tipDir ui.Point
			if edge.Bidirectional {
				nx, ny := -uy, ux
				curveOffset := float32(24)
				ctrl := ui.Point{
					X: (start.X+end.X)/2 + nx*curveOffset,
					Y: (start.Y+end.Y)/2 + ny*curveOffset,
				}
				var path ui.Path
				path.MoveTo(start.X, start.Y).
					CubeTo(
						start.X+(ctrl.X-start.X)*0.66, start.Y+(ctrl.Y-start.Y)*0.66,
						end.X+(ctrl.X-end.X)*0.66, end.Y+(ctrl.Y-end.Y)*0.66,
						end.X, end.Y,
					)
				if edge.Active {
					painter.StrokePath(&path, edge.StrokeWidth+3, p.GraphActive.Alpha(0.22))
				}
				painter.StrokePath(&path, edge.StrokeWidth, col)
				// Approximate midpoint on quadratic curve at t=0.5.
				midPt = ui.Point{
					X: 0.25*start.X + 0.5*ctrl.X + 0.25*end.X,
					Y: 0.25*start.Y + 0.5*ctrl.Y + 0.25*end.Y,
				}
				tdx, tdy := end.X-ctrl.X, end.Y-ctrl.Y
				td := float32(math.Hypot(float64(tdx), float64(tdy)))
				if td > 0 {
					tipDir = ui.Point{X: tdx / td, Y: tdy / td}
				} else {
					tipDir = ui.Point{X: ux, Y: uy}
				}
			} else {
				pts := [][2]float32{{start.X, start.Y}, {end.X, end.Y}}
				if edge.Active {
					painter.StrokePolyline(pts, edge.StrokeWidth+3, p.GraphActive.Alpha(0.22))
				}
				painter.StrokePolyline(pts, edge.StrokeWidth, col)
				midPt = ui.Point{X: (start.X + end.X) / 2, Y: (start.Y + end.Y) / 2}
				tipDir = ui.Point{X: ux, Y: uy}
			}

			// Arrowhead at end.
			arrowLen := float32(6 + edge.StrokeWidth*0.8)
			arrowW := float32(3.5 + edge.StrokeWidth*0.5)
			ax, ay := -tipDir.Y, tipDir.X
			var arrow ui.Path
			arrow.MoveTo(end.X, end.Y).
				LineTo(end.X-tipDir.X*arrowLen+ax*arrowW, end.Y-tipDir.Y*arrowLen+ay*arrowW).
				LineTo(end.X-tipDir.X*arrowLen-ax*arrowW, end.Y-tipDir.Y*arrowLen-ay*arrowW).
				Close()
			painter.FillPath(&arrow, col)

			// Count badge at midpoint.
			cntStr := fmt.Sprintf("%d", edge.Count)
			badgeBg := p.CardBg
			badgeFg := t.TextMuted
			if edge.Active {
				badgeBg = p.GraphActive
				badgeFg = p.PrimaryBtnFg
				if !p.Dark {
					badgeFg = ui.Hex("#FFFFFF")
				}
			}
			badgeRect := ui.Rect{X: midPt.X - 8, Y: midPt.Y - 8, W: 16, H: 16}
			painter.Fill(badgeRect, badgeBg, 8)
			painter.Stroke(badgeRect, p.Hairline, 8, 1)
			span := ui.Span{Text: cntStr, Size: 10, Weight: 600, Color: badgeFg}
			tw, th := painter.MeasureText(0, span)
			painter.RichText(badgeRect.X+(badgeRect.W-tw)/2, badgeRect.Y+(badgeRect.H-th)/2, 0, span)
		}
	})

	// 3. Overlay interactive Liquid Glass node capsules at the exact node percentages.
	canvasBox.Children(func() {
		if len(model.Nodes) == 0 {
			swarxEmptyState(c, p, iconTabGraph, "暂无协作关系", "派出成员并发生消息板互动后将在此生成协作拓扑。", nil)
			return
		}
		rw, rh := c.Size()
		_ = rw
		_ = rh
		for _, node := range model.Nodes {
			n := node
			isEndpoint := model.ActivePost != nil && (model.ActivePost.AuthorID == n.ID || slices.Contains(model.ActivePost.Recipients, n.ID))
			// Approximate capsule center offset inside percentage-positioned Absolute wrapper.
			capsule := ui.ButtonBase(c.Key("graph-node-" + n.ID)).
				Absolute().
				LeftPercent(n.RelX * 100).
				TopPercent(n.RelY * 100).
				TranslatePercent(-50, -50).
				Padding(5, 10).
				Radius(999).
				Label("拓扑节点 " + n.Label)
			border := p.BorderStrong
			if isEndpoint {
				border = p.GraphActive
			}
			hovered := capsule.Hovered()
			if hovered {
				w.graphHoverNode = n.ID
			} else if w.graphHoverNode == n.ID {
				w.graphHoverNode = ""
			}
			if c != nil && !c.Preferences().ReduceTransparency {
				tint := p.CardBg
				if hovered {
					tint = t.SurfaceHover
				}
				capsule.Material(glass.Glass{Style: glass.Regular, Clarity: 0.45, Tint: tint}).
					Border(1.25, border).Shadow(0, 4, 12, 0, ui.RGBA(0, 0, 0, 0.22))
			} else {
				bg := p.CardBg
				if hovered {
					bg = t.SurfaceHover
				}
				capsule.Background(bg).Border(1.25, border).Shadow(0, 4, 12, 0, ui.RGBA(0, 0, 0, 0.22))
			}
			swarxApplyPressScale(c, capsule)
			capsule.Children(func() {
				ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
					ui.Icon(c, agentIconFor(n.Driver)).FontSize(12).TextColor(t.Text).Shrink(0)
					ui.Text(c, n.Label).FontSize(11).FontWeight(600).TextColor(t.Text).SingleLine()
					swarxLED(c, p, n.LED)
				})
			})
			if capsule.Clicked() {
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
		}
	})
}

func (w *Workbench) renderGraphReplayBar(c *ui.Context, p swarxPalette, model swarmGraphModel) {
	t := c.Theme()
	ui.Row(c).Padding(7, 10).Gap(6).AlignItems(ui.Center).FillWidth().
		BorderWidth(1, 0, 0, 0).BorderColor(p.Hairline).Children(func() {
		canPrev := model.StepIndex > 1
		canNext := model.StepIndex > 0 && model.StepIndex < model.TotalSteps

		prevBtn := swarxIconButton(c.Key("prev"), p, iconChevronLeft, 22, "拓扑上一步", false).Disabled(!canPrev)
		if prevBtn.Clicked() && canPrev {
			w.graphStep = model.StepIndex - 1
			w.requestRedraw()
		}
		nextBtn := swarxIconButton(c.Key("next"), p, iconChevronRight, 22, "拓扑下一步", false).Disabled(!canNext)
		if nextBtn.Clicked() && canNext {
			w.graphStep = model.StepIndex + 1
			w.requestRedraw()
		}

		ui.Text(c, fmt.Sprintf("%d / %d", model.StepIndex, model.TotalSteps)).
			Font("monospace").FontSize(10.5).FontWeight(600).TextColor(t.TextMuted).SingleLine().Shrink(0)

		ui.Box(c).Width(1).Height(12).Background(p.Hairline).Shrink(0)

		if model.ActivePost != nil {
			ap := *model.ActivePost
			summary := fmt.Sprintf("#%d @%s", ap.Seq, ap.AuthorID)
			if len(ap.Recipients) > 0 {
				summary += " → @" + strings.Join(ap.Recipients, ", @")
			}
			summary += " · " + boardPostKindLabel(ap.Kind)
			jump := ui.ButtonBase(c.Key("jump-post")).
				Label("跳转拓扑对应消息 #" + fmt.Sprintf("%d", ap.Seq)).
				Padding(2, 6).Radius(5).Grow(1)
			if jump.Hovered() {
				jump.Background(t.SurfaceHover)
			}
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
