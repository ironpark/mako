package blockview

import (
	"context"
	"math"
	"sort"
	"strconv"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// Card graphs are laid out in "card pixels": at a camera base scale of 1 one
// world unit is one screen pixel, so the layout can reserve each card's real
// extent (and each group hull's padding) and guarantee nothing overlaps. The
// abstract force/hierarchy/radial algorithms only decide relative order; the
// passes below turn that order into non-overlapping card and hull rectangles.
const (
	graphCardW         = 196.0
	graphCardGapX      = 48.0
	graphCardGapY      = 56.0
	graphCardUnit      = 92.0 // abstract layout unit → card pixels
	graphHullPadX      = 24.0
	graphHullPadTop    = 34.0
	graphHullPadBottom = 18.0
	graphGroupGapX     = 40.0
	graphGroupGapY     = 56.0
	graphCircleW       = 64.0
	graphCircleH       = 86.0 // circle plus its label underneath
	graphCardMaxH      = 80.0 // the tallest card, one with badges
	graphCardMargin    = 20.0 // canvas kept clear around a fitted layout

	// graphCardMaxChrome is where cards stop growing as the camera zooms in.
	graphCardMaxChrome = 1.35
	// graphLayerAspect is the width to height a wrapped hierarchy aims at,
	// and graphLayerMinWrap the width under which a layer is never wrapped.
	graphLayerAspect  = 1.7
	graphLayerMinWrap = 1300.0
)

// graphCardFitScale is the scale at which a card layout, its cards and hulls
// included, fills the canvas r.
func graphCardFitScale(r ggui.Rect, lay graphLayout) float64 {
	w := lay.spanW + graphCardW + 2*graphHullPadX
	h := lay.spanH + graphCardMaxH + graphHullPadTop + graphHullPadBottom
	s := min(max(r.Size.W-2*graphCardMargin, 40)/w, max(r.Size.H-2*graphCardMargin, 40)/h)
	if math.IsNaN(s) || math.IsInf(s, 0) || s <= 0 {
		return 1
	}
	return s
}

// graphCardChromeScale is the scale cards are drawn at where positions are
// scaled by pos: the same while that shrinks them, so no two ever meet, and
// a gentler one past full size, where zooming in is for room, not for larger
// cards.
func graphCardChromeScale(pos float64) float64 {
	if pos <= 1 {
		return max(pos, 0)
	}
	return min(math.Sqrt(pos), graphCardMaxChrome)
}

// graphCardBaseSize is a node's footprint at scale 1, matching cardSize.
func graphCardBaseSize(nd *protocol.UiGraphNode) (float64, float64) {
	if nd.GetShape() == "circle" {
		return graphCircleW, graphCircleH
	}
	h := 64.0
	if nd.GetSubtitle() == "" && len(nd.GetBadges()) == 0 {
		h = 48.0
	} else if len(nd.GetBadges()) > 0 {
		h = 80.0
	}
	return graphCardW, h
}

func runGraphLayoutMode(ctx context.Context, mode string, nodes []*protocol.UiGraphNode, edges []*protocol.UiGraphEdge, idxByID map[string]int, isCards bool) ([]float64, []float64) {
	switch normalizeGraphLayoutMode(mode) {
	case graphLayoutHierarchy:
		return layoutHierarchy(nodes, edges, idxByID, isCards)
	case graphLayoutRadial:
		return layoutRadial(nodes, edges, idxByID, isCards)
	default:
		return layoutForce(ctx, nodes, edges, idxByID, isCards)
	}
}

// layoutCards places card-variant nodes group by group: each group is laid out
// on its own, then the groups (plus ungrouped nodes) are arranged as boxes so
// group hulls never overlap each other or foreign cards.
func layoutCards(ctx context.Context, nodes []*protocol.UiGraphNode, edges []*protocol.UiGraphEdge, mode string) ([]float64, []float64) {
	n := len(nodes)
	ws := make([]float64, n)
	hs := make([]float64, n)
	grouped := false
	for i, nd := range nodes {
		ws[i], hs[i] = graphCardBaseSize(nd)
		if nd.GetGroup() != "" {
			grouped = true
		}
	}
	if !grouped {
		all := make([]int, n)
		for i := range all {
			all[i] = i
		}
		xs, ys := layoutCardSet(ctx, nodes, edges, all, ws, hs, mode)
		return xs, ys
	}

	// Boxes: one per group (in first-seen order), one per ungrouped node.
	type box struct {
		members []int
		hull    bool
		w, h    float64
		// offset from box center to the member-layout origin
		ox, oy float64
	}
	var boxes []*box
	boxOf := make([]int, n)
	byGroup := map[string]int{}
	for i, nd := range nodes {
		grp := nd.GetGroup()
		if grp == "" {
			boxOf[i] = len(boxes)
			boxes = append(boxes, &box{members: []int{i}})
			continue
		}
		bi, ok := byGroup[grp]
		if !ok {
			bi = len(boxes)
			byGroup[grp] = bi
			boxes = append(boxes, &box{hull: true})
		}
		boxOf[i] = bi
		boxes[bi].members = append(boxes[bi].members, i)
	}

	xs := make([]float64, n)
	ys := make([]float64, n)
	for _, b := range boxes {
		lx, ly := layoutCardSet(ctx, nodes, edges, b.members, ws, hs, mode)
		minX, minY := math.Inf(1), math.Inf(1)
		maxX, maxY := math.Inf(-1), math.Inf(-1)
		for k, idx := range b.members {
			xs[idx], ys[idx] = lx[k], ly[k]
			minX = min(minX, lx[k]-ws[idx]/2)
			maxX = max(maxX, lx[k]+ws[idx]/2)
			minY = min(minY, ly[k]-hs[idx]/2)
			maxY = max(maxY, ly[k]+hs[idx]/2)
		}
		if b.hull {
			minX -= graphHullPadX
			maxX += graphHullPadX
			minY -= graphHullPadTop
			maxY += graphHullPadBottom
		}
		b.w, b.h = maxX-minX, maxY-minY
		b.ox, b.oy = -(minX+maxX)/2, -(minY+maxY)/2
	}

	// Super graph over boxes.
	superNodes := make([]*protocol.UiGraphNode, len(boxes))
	superIdx := make(map[string]int, len(boxes))
	for bi, b := range boxes {
		id := "box:" + strconv.Itoa(bi)
		w := 0.0
		for _, idx := range b.members {
			w += max(nodes[idx].GetWeight(), 1)
		}
		grp := ""
		if b.hull {
			grp = nodes[b.members[0]].GetGroup()
		}
		superNodes[bi] = &protocol.UiGraphNode{Id: id, Group: grp, Weight: w}
		superIdx[id] = bi
	}
	nodeIdx := make(map[string]int, n)
	for i, nd := range nodes {
		nodeIdx[nd.GetId()] = i
	}
	seen := map[[2]int]bool{}
	var superEdges []*protocol.UiGraphEdge
	for _, e := range edges {
		a, okA := nodeIdx[e.GetFrom()]
		b, okB := nodeIdx[e.GetTo()]
		if !okA || !okB {
			continue
		}
		ba, bb := boxOf[a], boxOf[b]
		if ba == bb || seen[[2]int{ba, bb}] {
			continue
		}
		seen[[2]int{ba, bb}] = true
		superEdges = append(superEdges, &protocol.UiGraphEdge{
			From: superNodes[ba].GetId(),
			To:   superNodes[bb].GetId(),
		})
	}
	bws := make([]float64, len(boxes))
	bhs := make([]float64, len(boxes))
	for bi, b := range boxes {
		bws[bi], bhs[bi] = b.w, b.h
	}
	bx, by := arrangeCardRects(ctx, superNodes, superEdges, superIdx, bws, bhs, mode, graphGroupGapX, graphGroupGapY)
	for bi, b := range boxes {
		for _, idx := range b.members {
			xs[idx] += bx[bi] + b.ox
			ys[idx] += by[bi] + b.oy
		}
	}
	return xs, ys
}

// layoutCardSet lays out the member nodes (indices into nodes) using only the
// edges among them, returning positions aligned with members.
func layoutCardSet(ctx context.Context, nodes []*protocol.UiGraphNode, edges []*protocol.UiGraphEdge, members []int, ws, hs []float64, mode string) ([]float64, []float64) {
	m := len(members)
	if m == 1 {
		return []float64{0}, []float64{0}
	}
	sub := make([]*protocol.UiGraphNode, m)
	subIdx := make(map[string]int, m)
	sw := make([]float64, m)
	sh := make([]float64, m)
	for k, idx := range members {
		sub[k] = nodes[idx]
		subIdx[nodes[idx].GetId()] = k
		sw[k], sh[k] = ws[idx], hs[idx]
	}
	var subEdges []*protocol.UiGraphEdge
	for _, e := range edges {
		_, okA := subIdx[e.GetFrom()]
		_, okB := subIdx[e.GetTo()]
		if okA && okB {
			subEdges = append(subEdges, e)
		}
	}
	return arrangeCardRects(ctx, sub, subEdges, subIdx, sw, sh, mode, graphCardGapX, graphCardGapY)
}

// arrangeCardRects positions rectangles of the given sizes: hierarchy packs
// each layer left to right; force/radial scale the abstract layout to card
// pixels and then push apart whatever still overlaps.
func arrangeCardRects(ctx context.Context, nodes []*protocol.UiGraphNode, edges []*protocol.UiGraphEdge, idxByID map[string]int, ws, hs []float64, mode string, gapX, gapY float64) ([]float64, []float64) {
	n := len(nodes)
	if n == 1 {
		return []float64{0}, []float64{0}
	}
	ax, ay := runGraphLayoutMode(ctx, mode, nodes, edges, idxByID, true)
	if normalizeGraphLayoutMode(mode) == graphLayoutHierarchy {
		return packGraphLayers(ax, ay, ws, hs, gapX, gapY)
	}
	// Scale the abstract layout just enough that most rects clear their
	// tightest neighbour, then push apart whatever still overlaps. Scaling to
	// clear every pair would let one near-coincident pair blow the layout up.
	unit := compactGraphScale(ax, ay, ws, hs, gapX, gapY)
	xs := make([]float64, n)
	ys := make([]float64, n)
	for i := range n {
		xs[i] = ax[i] * unit
		ys[i] = ay[i] * unit
	}
	resolveGraphRectOverlaps(xs, ys, ws, hs, gapX, gapY)
	return xs, ys
}

// compactGraphScale returns the median, over nodes, of the scale each node's
// most demanding neighbour needs to stop overlapping it.
func compactGraphScale(ax, ay, ws, hs []float64, gapX, gapY float64) float64 {
	n := len(ax)
	need := make([]float64, n)
	for i := range n {
		for j := range n {
			if i == j {
				continue
			}
			dx, dy := math.Abs(ax[i]-ax[j]), math.Abs(ay[i]-ay[j])
			reqX, reqY := (ws[i]+ws[j])/2+gapX, (hs[i]+hs[j])/2+gapY
			sx, sy := math.Inf(1), math.Inf(1)
			if dx > 1e-6 {
				sx = reqX / dx
			}
			if dy > 1e-6 {
				sy = reqY / dy
			}
			need[i] = max(need[i], min(sx, sy))
		}
	}
	sort.Float64s(need)
	s := need[n/2]
	if math.IsInf(s, 0) || math.IsNaN(s) || s <= 0 {
		s = graphCardUnit
	}
	return clampFloat(s, graphCardUnit*0.5, graphCardUnit*4)
}

// packGraphLayers turns a hierarchy layout (rows share a y; x gives order)
// into rows of rectangles packed with fixed gaps, each row centered. A layer
// too wide for the whole to keep a shape a canvas shows is wrapped into
// several rows, in its order: forty cards under one parent are a block, not
// a line forty cards long.
func packGraphLayers(ax, ay, ws, hs []float64, gapX, gapY float64) ([]float64, []float64) {
	n := len(ax)
	order := make([]int, n)
	area := 0.0
	for i := range order {
		order[i] = i
		area += (ws[i] + gapX) * (hs[i] + gapY)
	}
	sort.SliceStable(order, func(a, b int) bool {
		i, j := order[a], order[b]
		if ay[i] != ay[j] {
			return ay[i] < ay[j]
		}
		return ax[i] < ax[j]
	})
	wrapW := max(math.Sqrt(area*graphLayerAspect), graphLayerMinWrap)
	xs := make([]float64, n)
	ys := make([]float64, n)
	y := 0.0
	placeRow := func(row []int) {
		total, rowH := -gapX, 0.0
		for _, idx := range row {
			total += ws[idx] + gapX
			rowH = max(rowH, hs[idx])
		}
		x := -total / 2
		for _, idx := range row {
			xs[idx] = x + ws[idx]/2
			ys[idx] = y + rowH/2
			x += ws[idx] + gapX
		}
		y += rowH + gapY
	}
	for start := 0; start < n; {
		end := start
		for end < n && ay[order[end]] == ay[order[start]] {
			end++
		}
		// Rows of the layer, each as many rectangles as wrapW takes.
		for rowStart := start; rowStart < end; {
			rowEnd, w := rowStart, -gapX
			for rowEnd < end && (rowEnd == rowStart || w+gapX+ws[order[rowEnd]] <= wrapW) {
				w += gapX + ws[order[rowEnd]]
				rowEnd++
			}
			placeRow(order[rowStart:rowEnd])
			rowStart = rowEnd
		}
		start = end
	}
	return xs, ys
}

// resolveGraphRectOverlaps nudges centered rectangles apart along the axis of
// least penetration until no pair overlaps (including the gaps). Deterministic.
func resolveGraphRectOverlaps(xs, ys, ws, hs []float64, gapX, gapY float64) {
	n := len(xs)
	for range 400 {
		moved := false
		for i := range n {
			for j := i + 1; j < n; j++ {
				dx := xs[j] - xs[i]
				dy := ys[j] - ys[i]
				ox := (ws[i]+ws[j])/2 + gapX - math.Abs(dx)
				oy := (hs[i]+hs[j])/2 + gapY - math.Abs(dy)
				if ox <= 0.01 || oy <= 0.01 {
					continue
				}
				moved = true
				if ox/(ws[i]+ws[j]) <= oy/(hs[i]+hs[j]) {
					s := 1.0
					if dx < 0 || (dx == 0 && dy < 0) {
						s = -1
					}
					xs[i] -= s * ox / 2
					xs[j] += s * ox / 2
				} else {
					s := 1.0
					if dy < 0 || (dy == 0 && dx < 0) {
						s = -1
					}
					ys[i] -= s * oy / 2
					ys[j] += s * oy / 2
				}
			}
		}
		if !moved {
			return
		}
	}
}
