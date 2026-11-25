package main

import (
	"math"
	"slices"

	"github.com/egoist/mygo/ui"
)

// Counts include both directions of direct communication over the whole board.
type graphLayoutLink struct {
	a, b  string
	count int
}

type graphLayoutCache struct {
	width, height float32
	ids           []string
	links         []graphLayoutLink
	positions     []ui.Point
}

func layoutSwarmGraph(model *swarmGraphModel, ids []string, nodes map[string]*graphNodeVM, links []graphLayoutLink, opts graphLayoutOptions) {
	width := max(float32(320), opts.AvailW)
	model.WorldW = width
	cache := opts.layout
	if cache != nil && cache.width == width && slices.Equal(cache.ids, ids) && slices.Equal(cache.links, links) {
		model.WorldH = cache.height
		for i, id := range ids {
			nodes[id].X, nodes[id].Y = cache.positions[i].X, cache.positions[i].Y
		}
		return
	}

	neighbors := make(map[string]map[string]int, len(ids))
	strength := make(map[string]int, len(ids))
	for _, id := range ids {
		neighbors[id] = make(map[string]int)
	}
	for _, link := range links {
		neighbors[link.a][link.b] = link.count
		neighbors[link.b][link.a] = link.count
		strength[link.a] += link.count
		strength[link.b] += link.count
	}

	// Start with the most connected actor, then add the actor with the
	// strongest ties to the group already placed. Ties have a stable ID order.
	remaining := slices.Clone(ids)
	slices.Sort(remaining)
	placed := make([]*graphNodeVM, 0, len(ids))
	attached := make(map[string]int, len(ids))
	var minX, maxX, top, bottom float32
	for len(remaining) > 0 {
		next := 0
		for i, id := range remaining {
			best := remaining[next]
			if attached[id] > attached[best] || (attached[id] == attached[best] && strength[id] > strength[best]) {
				next = i
			}
		}
		id := remaining[next]
		remaining = slices.Delete(remaining, next, next+1)
		n := nodes[id]
		if len(placed) > 0 {
			// The weighted centroid minimizes the sum of squared distances to
			// neighbors. Keep unrelated components outside the connected core.
			center := ui.Point{X: width / 2}
			if attached[id] > 0 {
				center = ui.Point{}
				for _, other := range placed {
					w := float32(neighbors[id][other.ID]) / float32(attached[id])
					center.X += other.X * w
					center.Y += other.Y * w
				}
			} else if strength[id] > 0 {
				// Start a disconnected group beyond one card width, so its
				// first member has room for collaborators on either side.
				center.Y = bottom + graphCapsuleMaxW + n.H/2
			}
			point := placeGraphNode(n, center, placed, neighbors[id], width, top, bottom)
			n.X, n.Y = point.X, point.Y
		} else {
			n.X = width / 2
			minX, maxX = n.X, n.X
		}
		placed = append(placed, n)
		minX, maxX = min(minX, n.X-n.W/2), max(maxX, n.X+n.W/2)
		top, bottom = min(top, n.Y-n.H/2), max(bottom, n.Y+n.H/2)
		for neighbor, count := range neighbors[id] {
			attached[neighbor] += count
		}
	}

	model.WorldH = max(float32(220), bottom-top+80)
	offsetX, offsetY := (width-minX-maxX)/2, (model.WorldH-top-bottom)/2
	for _, n := range placed {
		n.X += offsetX
		n.Y += offsetY
	}
	if cache != nil {
		cache.width, cache.height = width, model.WorldH
		cache.ids, cache.links = slices.Clone(ids), slices.Clone(links)
		cache.positions = make([]ui.Point, len(ids))
		for i, id := range ids {
			cache.positions[i] = ui.Point{X: nodes[id].X, Y: nodes[id].Y}
		}
	}
}

// Search around the centroid in card-sized elliptical rings. Favor nearby
// positions with a clear line of sight to the members this actor talks to.
func placeGraphNode(n *graphNodeVM, center ui.Point, placed []*graphNodeVM, neighbors map[string]int, width, top, bottom float32) ui.Point {
	const gutter float32 = 28
	left, right := gutter+n.W/2, width-gutter-n.W/2
	scaleX := clampFloat32(width*0.59, 180, 235)
	const scaleY float32 = 75
	best := ui.Point{X: clampFloat32(center.X, left, right), Y: bottom + n.H/2 + 38}
	if center.Y-top < bottom-center.Y {
		best.Y = top - n.H/2 - 38
	}
	bestScore := float32(math.Inf(1))
	consider := func(p ui.Point) {
		dx, dy := (p.X-center.X)/scaleX, (p.Y-center.Y)/scaleY
		score := dx*dx + dy*dy
		if p.X < left || p.X > right || score >= bestScore {
			return
		}
		for _, other := range placed {
			xGap := float32(math.Abs(float64(p.X - other.X)))
			yGap := float32(math.Abs(float64(p.Y - other.Y)))
			if xGap < (n.W+other.W)/2+20 && yGap < (n.H+other.H)/2+23 {
				return
			}
			// Leave space around a busy hub for its other neighbors.
			x, y := xGap/125, yGap/82
			score += 0.65 / (0.3 + x*x + y*y)
		}
		for _, peer := range placed {
			if neighbors[peer.ID] == 0 {
				continue
			}
			for _, obstacle := range placed {
				if obstacle != peer && segmentIntersectsRect(p, ui.Point{X: peer.X, Y: peer.Y}, rectInflated(scaledNodeRect(*obstacle, 0, 0, 1), 6)) {
					score += 0.8
				}
			}
		}
		if score < bestScore {
			best, bestScore = p, score
		}
	}
	consider(best) // Always fits, even when every nearby position is occupied.
	consider(center)
	const directions = 20
	phase := float64(len(placed)) * math.Pi * (3 - math.Sqrt(5))
	for radius := float32(0.85); radius*radius < bestScore; radius += 0.23 {
		for i := 0; i < directions; i++ {
			sin, cos := math.Sincos(phase + float64(i)*2*math.Pi/directions)
			consider(ui.Point{X: center.X + radius*scaleX*float32(cos), Y: center.Y + radius*scaleY*float32(sin)})
		}
		phase += math.Pi / directions
	}
	return best
}
