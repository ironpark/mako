package blockview

import (
	"fmt"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// agentMapLikeGraph mirrors the agent-map topology: ungrouped machine cards,
// one "machine · project" group per project holding the project card and its
// sessions, plus cross-group parent edges.
func agentMapLikeGraph() ([]*protocol.UiGraphNode, []*protocol.UiGraphEdge) {
	var nodes []*protocol.UiGraphNode
	var edges []*protocol.UiGraphEdge
	badges := []*protocol.UiBadge{{Text: "main"}}
	machines := map[string][]int{"Ultra": {2, 1, 1, 1}, "RND-MAC": {1, 2, 1}}
	for _, m := range []string{"Ultra", "RND-MAC"} {
		mid := "mach:" + m
		nodes = append(nodes, &protocol.UiGraphNode{Id: mid, Label: m, Subtitle: "darwin", Badges: badges, Weight: 2.6})
		for pi, sessions := range machines[m] {
			grp := fmt.Sprintf("%s · p%d", m, pi)
			pid := fmt.Sprintf("proj:%s:%d", m, pi)
			nodes = append(nodes, &protocol.UiGraphNode{Id: pid, Label: pid, Group: grp, Subtitle: "1/1", Badges: badges, Weight: 2})
			edges = append(edges, &protocol.UiGraphEdge{From: mid, To: pid})
			for si := range sessions {
				sid := fmt.Sprintf("sess:%s:%d:%d", m, pi, si)
				nodes = append(nodes, &protocol.UiGraphNode{Id: sid, Label: sid, Group: grp, Subtitle: "claude", Badges: badges})
				edges = append(edges, &protocol.UiGraphEdge{From: pid, To: sid})
			}
		}
	}
	edges = append(edges, &protocol.UiGraphEdge{From: "sess:Ultra:0:0", To: "sess:RND-MAC:1:1"})
	return nodes, edges
}

func TestCardLayoutNoCardOrHullOverlap(t *testing.T) {
	nodes, edges := agentMapLikeGraph()
	type rect struct{ x0, y0, x1, y1 float64 }
	overlap := func(a, b rect) bool { return a.x0 < b.x1 && b.x0 < a.x1 && a.y0 < b.y1 && b.y0 < a.y1 }
	for _, mode := range []string{graphLayoutForce, graphLayoutHierarchy, graphLayoutRadial} {
		t.Run(mode, func(t *testing.T) {
			lay := computeGraphLayoutWithMode(nodes, edges, mode, nil, true)
			again := computeGraphLayoutWithMode(nodes, edges, mode, nil, true)
			cards := make([]rect, len(nodes))
			hulls := map[string]rect{}
			var hullOrder []string
			for i, nd := range nodes {
				p := lay.pos[nd.GetId()]
				if q := again.pos[nd.GetId()]; q != p {
					t.Fatalf("non-deterministic position for %s: %v vs %v", nd.GetId(), p, q)
				}
				w, h := graphCardBaseSize(nd)
				cards[i] = rect{p.X - w/2, p.Y - h/2, p.X + w/2, p.Y + h/2}
				if g := nd.GetGroup(); g != "" {
					hr := rect{cards[i].x0 - graphHullPadX, cards[i].y0 - graphHullPadTop, cards[i].x1 + graphHullPadX, cards[i].y1 + graphHullPadBottom}
					if cur, ok := hulls[g]; ok {
						hr = rect{min(cur.x0, hr.x0), min(cur.y0, hr.y0), max(cur.x1, hr.x1), max(cur.y1, hr.y1)}
					} else {
						hullOrder = append(hullOrder, g)
					}
					hulls[g] = hr
				}
			}
			for i := range cards {
				for j := i + 1; j < len(cards); j++ {
					if overlap(cards[i], cards[j]) {
						t.Errorf("cards %s and %s overlap", nodes[i].GetId(), nodes[j].GetId())
					}
				}
			}
			for a := range hullOrder {
				for b := a + 1; b < len(hullOrder); b++ {
					if overlap(hulls[hullOrder[a]], hulls[hullOrder[b]]) {
						t.Errorf("hulls %q and %q overlap", hullOrder[a], hullOrder[b])
					}
				}
			}
			for i, nd := range nodes {
				if nd.GetGroup() != "" {
					continue
				}
				for g, hr := range hulls {
					if overlap(cards[i], hr) {
						t.Errorf("ungrouped card %s overlaps hull %q", nd.GetId(), g)
					}
				}
			}
		})
	}
}

// fleetGraph is a map of many agents: a hull a project, each with its card
// and its sessions under it, as the agent-map example draws one machine's.
func fleetGraph(sessions ...int) ([]*protocol.UiGraphNode, []*protocol.UiGraphEdge) {
	var nodes []*protocol.UiGraphNode
	var edges []*protocol.UiGraphEdge
	badges := []*protocol.UiBadge{{Text: "main"}}
	for pi, n := range sessions {
		grp := fmt.Sprintf("p%02d", pi)
		pid := "proj:" + grp
		nodes = append(nodes, &protocol.UiGraphNode{Id: pid, Label: grp, Group: grp, Subtitle: "agents", Weight: 2})
		for si := range n {
			sid := fmt.Sprintf("sess:%s:%02d", grp, si)
			nodes = append(nodes, &protocol.UiGraphNode{Id: sid, Label: sid, Group: grp, Subtitle: "claude", Badges: badges, Weight: 1.2})
			edges = append(edges, &protocol.UiGraphEdge{From: pid, To: sid})
		}
	}
	return nodes, edges
}

// A card layout reserves each card's extent, in card pixels. The camera has
// to scale the cards as it scales their positions, or a map larger than its
// canvas draws full-size cards on squeezed positions: a pile. Forty agents
// in a sidebar page's canvas were that pile.
func TestCardGraphOfAFleetStaysApartOnScreen(t *testing.T) {
	nodes, edges := fleetGraph(2, 1, 1, 1, 1, 3, 8, 1, 1, 8, 1, 1, 1, 2)
	canvases := map[string]ggui.Rect{
		"wide and short": ggui.Rct(ggui.Pt(0, 0), ggui.Sz(993, 344)),
		"narrow":         ggui.Rct(ggui.Pt(0, 0), ggui.Sz(420, 660)),
		"roomy":          ggui.Rct(ggui.Pt(0, 0), ggui.Sz(2400, 1500)),
	}
	for _, mode := range []string{graphLayoutForce, graphLayoutHierarchy, graphLayoutRadial} {
		lay := computeGraphLayoutWithMode(nodes, edges, mode, nil, true)
		for name, r := range canvases {
			for _, zoom := range []float64{0.35, 1, 3} {
				st := &graphViewState{zoom: zoom, layout: lay, lastRect: r}
				g := &pluginGraphCanvas{state: st, variant: "cards", nodes: nodes}
				if s, pos := g.cardScale(), graphBaseScale(r, lay)*zoom; s > pos+1e-9 {
					t.Fatalf("%s, %s, zoom %v: cards are drawn at %.3f on positions scaled %.3f", mode, name, zoom, s, pos)
				}
				rects := make([]ggui.Rect, len(nodes))
				for i, nd := range nodes {
					c := g.worldToScreen(r, lay.pos[nd.GetId()])
					w, h := g.cardSize(nd)
					rects[i] = ggui.Rct(ggui.Pt(c.X-w/2, c.Y-h/2), ggui.Sz(w, h))
				}
				for i := range rects {
					for j := i + 1; j < len(rects); j++ {
						a, b := rects[i], rects[j]
						if a.Origin.X < b.Origin.X+b.Size.W && b.Origin.X < a.Origin.X+a.Size.W && a.Origin.Y < b.Origin.Y+b.Size.H && b.Origin.Y < a.Origin.Y+a.Size.H {
							t.Fatalf("%s, %s, zoom %v: %s and %s overlap on screen: %v, %v", mode, name, zoom, nodes[i].GetId(), nodes[j].GetId(), a, b)
						}
					}
				}
			}
		}
	}
}

// A card layout opens whole: at full size when it fits its canvas, and
// shrunk, cards and hulls with it, when it does not.
func TestCardGraphOpensWhole(t *testing.T) {
	r := ggui.Rct(ggui.Pt(0, 0), ggui.Sz(900, 600))
	small, smallEdges := fleetGraph(2)
	if s := graphBaseScale(r, computeGraphLayoutWithMode(small, smallEdges, graphLayoutHierarchy, nil, true)); s != 1 {
		t.Fatalf("a map that fits is scaled %v, want 1", s)
	}
	large, largeEdges := fleetGraph(8, 8, 8, 8, 8, 8, 8, 8)
	for _, mode := range []string{graphLayoutForce, graphLayoutHierarchy, graphLayoutRadial} {
		lay := computeGraphLayoutWithMode(large, largeEdges, mode, nil, true)
		g := &pluginGraphCanvas{state: &graphViewState{zoom: 1, layout: lay, lastRect: r}, variant: "cards", nodes: large}
		for _, nd := range large {
			c := g.worldToScreen(r, lay.pos[nd.GetId()])
			w, h := g.cardSize(nd)
			if c.X-w/2 < 0 || c.X+w/2 > r.Size.W || c.Y-h/2 < 0 || c.Y+h/2 > r.Size.H {
				t.Fatalf("%s: %s opens off the canvas: center %v, size %vx%v in %v", mode, nd.GetId(), c, w, h, r.Size)
			}
		}
	}
}

// A hierarchy keeps a layer a row while a row shows; a layer of dozens is
// wrapped, a line of forty cards being ten thousand pixels nobody pans.
func TestHierarchyWrapsALayerTooWideToShow(t *testing.T) {
	few, fewEdges := fleetGraph(4)
	lay := computeGraphLayoutWithMode(few, fewEdges, graphLayoutHierarchy, nil, true)
	for _, nd := range few[2:] {
		if lay.pos[nd.GetId()].Y != lay.pos[few[1].GetId()].Y {
			t.Fatalf("four children of one parent are not one row: %v", lay.pos)
		}
	}
	many, manyEdges := fleetGraph(40)
	lay = computeGraphLayoutWithMode(many, manyEdges, graphLayoutHierarchy, nil, true)
	line := 40*graphCardW + 39*graphCardGapX
	if lay.spanW > line/3 {
		t.Fatalf("forty children span %v wide, a line of them being %v", lay.spanW, line)
	}
	if ratio := lay.spanW / lay.spanH; ratio < 0.8 || ratio > 3 {
		t.Fatalf("the wrapped layer is %vx%v, far from a canvas's shape", lay.spanW, lay.spanH)
	}
	// Wrapped, a layer keeps its order (a hierarchy's is by ID): a row's cards
	// left to right, rows top down.
	prev := lay.pos[many[1].GetId()]
	for _, nd := range many[2:] {
		p := lay.pos[nd.GetId()]
		if p.Y < prev.Y || (p.Y == prev.Y && p.X <= prev.X) {
			t.Fatalf("%s at %v comes before its elder sibling at %v", nd.GetId(), p, prev)
		}
		prev = p
	}
}
