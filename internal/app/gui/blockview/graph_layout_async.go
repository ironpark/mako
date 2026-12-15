package blockview

import (
	"context"
	"maps"
	"math"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A force layout is O(n²) per iteration over a hundred and more iterations:
// on a graph of a few hundred nodes it takes long enough to stall a frame.
// So a graph state lays force graphs out on a worker. The UI goroutine
// shows an interim layout at once and commits the worker's result when it
// comes, unless a later layout or close has superseded it in the meantime.
// Hierarchy and radial layouts are linear enough to stay synchronous, and
// so is a force layout of fewer than asyncForceLayoutMinNodes nodes: it takes
// a fraction of a millisecond, less than the round trip to a worker and the
// frame an interim layout would flash for.
//
// Ownership: every graphViewState field, layoutGen and layoutCancel
// included, is read and written on the UI goroutine only. The worker reads
// nothing but its own snapshot of the nodes and edges, and hands back plain
// coordinates through the window's Post.

// asyncForceLayoutMinNodes is the smallest graph laid out on a worker.
const asyncForceLayoutMinNodes = 32

// graphLayoutWorker is what a worker runs; a test swaps it to hold one.
// It is read on the UI goroutine when a layout is requested.
var graphLayoutWorker = rawGraphLayout

// requestLayout lays nodes out in mode and shows the result. keepCam keeps
// the camera bounds where they are; animate tweens them to the new layout.
func (s *graphViewState) requestLayout(nodes []*protocol.UiGraphNode, edges []*protocol.UiGraphEdge, mode string, isCards, keepCam, animate bool) {
	s.cancelLayout()
	host, hasHost := ggui.LookupHost()
	if normalizeGraphLayoutMode(mode) != graphLayoutForce || len(nodes) < asyncForceLayoutMinNodes || !hasHost {
		// Nothing to post a result back to (a measurement, a test without
		// a window) or nothing worth a worker: lay out in place.
		s.applyLayout(computeGraphLayoutWithMode(nodes, edges, mode, s.pinnedPos, isCards), keepCam, animate)
		return
	}

	// The worker gets its own copy: the tree's messages stay the UI's.
	nodes = cloneGraphNodes(nodes)
	edges = cloneGraphEdges(edges)
	work := graphLayoutWorker
	gen := s.layoutGen
	ctx, cancel := context.WithCancel(context.Background())
	s.layoutCancel = cancel
	s.applyLayout(interimGraphLayout(s.layout.pos, nodes, s.pinnedPos, isCards), keepCam, animate)

	go func() {
		xs, ys := work(ctx, nodes, edges, mode, isCards)
		if ctx.Err() != nil {
			return
		}
		host.Post(func() {
			if s.layoutGen != gen {
				return // superseded or closed while computing
			}
			cancel()
			s.layoutCancel = nil
			s.syncIn()
			defer s.syncOut()
			// Place against the pins as they are now, so a node dragged
			// while the layout ran stays where it was dropped, and keep the
			// camera still under a drag in progress.
			s.applyLayout(placeGraphLayout(nodes, xs, ys, s.pinnedPos, isCards), keepCam || s.draggingID != "", true)
		})
	}()
}

// cancelLayout supersedes any layout in flight: its result, if it still
// comes, is dropped. The state stays usable; the next request starts anew.
func (s *graphViewState) cancelLayout() {
	s.layoutGen++
	if s.layoutCancel != nil {
		s.layoutCancel()
		s.layoutCancel = nil
	}
}

// layoutPending reports whether a background layout is still computing.
func (s *graphViewState) layoutPending() bool { return s.layoutCancel != nil }

// applyLayout makes lay the state's layout and moves what animates it there.
func (s *graphViewState) applyLayout(lay graphLayout, keepCam, animate bool) {
	s.layout = lay
	if !keepCam {
		s.setCamBounds(lay, animate)
	}
	if s.layoutTarget != nil {
		pos := maps.Clone(lay.pos)
		signal.Set(s.layoutTarget, pos)
		if !s.tweenInit && s.layoutTween != nil {
			s.layoutTween.Jump(pos)
		}
		s.tweenInit = true
	}
}

// interimGraphLayout is what a graph shows while its force layout computes:
// nodes it already placed stay where they are, and the rest are seeded on a
// deterministic grid below them (or around the origin, the first time), so
// the first paint never waits for the worker and nothing overlaps.
func interimGraphLayout(prev map[string]ggui.Point, nodes []*protocol.UiGraphNode, pinned map[string]ggui.Point, isCards bool) graphLayout {
	pos := make(map[string]ggui.Point, len(nodes))
	var fresh []*protocol.UiGraphNode
	for _, nd := range nodes {
		if p, ok := prev[nd.GetId()]; ok {
			pos[nd.GetId()] = p
		} else {
			fresh = append(fresh, nd)
		}
	}
	if len(fresh) > 0 {
		stepX, stepY := 2.2, 2.2
		if isCards {
			stepX, stepY = graphCardW+graphCardGapX, graphCardMaxH+graphCardGapY
		}
		cols := int(math.Ceil(math.Sqrt(float64(len(fresh)))))
		rows := (len(fresh) + cols - 1) / cols
		originX := -float64(cols-1) * stepX / 2
		originY := -float64(rows-1) * stepY / 2
		if len(pos) > 0 {
			kept := refreshGraphBounds(graphLayout{pos: pos})
			originX = kept.minX
			originY = kept.maxY + stepY
		}
		for i, nd := range fresh {
			pos[nd.GetId()] = ggui.Pt(originX+float64(i%cols)*stepX, originY+float64(i/cols)*stepY)
		}
	}
	for _, nd := range nodes {
		if nd.GetHasPos() {
			pos[nd.GetId()] = ggui.Pt(nd.GetX(), nd.GetY())
		}
		if p, ok := pinned[nd.GetId()]; ok {
			pos[nd.GetId()] = p
		}
	}
	return refreshGraphBounds(graphLayout{pos: pos, cards: isCards})
}

func cloneGraphNodes(nodes []*protocol.UiGraphNode) []*protocol.UiGraphNode {
	out := make([]*protocol.UiGraphNode, len(nodes))
	for i, nd := range nodes {
		if nd != nil {
			out[i] = proto.Clone(nd).(*protocol.UiGraphNode)
		}
	}
	return out
}

func cloneGraphEdges(edges []*protocol.UiGraphEdge) []*protocol.UiGraphEdge {
	out := make([]*protocol.UiGraphEdge, len(edges))
	for i, e := range edges {
		if e != nil {
			out[i] = proto.Clone(e).(*protocol.UiGraphEdge)
		}
	}
	return out
}
