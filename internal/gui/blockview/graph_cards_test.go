package blockview

import (
	"fmt"
	"testing"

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
