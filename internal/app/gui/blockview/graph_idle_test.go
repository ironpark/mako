package blockview

import (
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// What is at work in a graph moves for as long as the window has the focus.
// Without it the graph asks for no frames and what moves is drawn in its
// still look, at no time; with it back, it moves on.
func TestGraphMotionRestsWithoutFocus(t *testing.T) {
	graph := &protocol.UiNode{Id: "/g", Kind: "graph", MaxHeight: 300,
		GraphNodes: []*protocol.UiGraphNode{{Id: "a", Label: "a", Status: "working"}, {Id: "b", Label: "b", Status: "waiting"}},
		GraphEdges: []*protocol.UiGraphEdge{{From: "a", To: "b", Active: true}}}
	const frame = 16 * time.Millisecond

	var drawn time.Time
	p := ggui.NewWindowProbe(func() ggui.Widget {
		return widget.Column(
			RenderTreeNode(Base{}, "blk", "", "", "p", NewForm(), graph, graph),
			surface.Widget(graphLive(func(_ *ggui.Canvas, now time.Time) { drawn = now })),
		).Stretch()
	}, ggui.Sz(600, 400))
	defer p.Close()
	p.Window().SetIdleMotion(ggui.IdleMotion{Unfocused: true, After: 10 * time.Second})
	p.SetFocused(true)
	p.Step(0)
	// Past the time a decoration rests at: this is work under way.
	if n := len(p.Idle(frame, 12*time.Second)); n < 600 || drawn.IsZero() {
		t.Fatalf("a graph at work drew %d frames in 12 s of a focused window, the last at %v", n, drawn)
	}
	p.SetFocused(false)
	p.Step(frame)
	if n := len(p.Idle(frame, 10*time.Second)); n != 0 {
		t.Fatalf("an unfocused window's graph asked for %d frames", n)
	}
	if !drawn.IsZero() {
		t.Fatalf("an unfocused window's graph is drawn as at %v, not in its still look", drawn)
	}
	p.SetFocused(true)
	p.Step(frame)
	if n := len(p.Idle(frame, time.Second)); n < 50 || drawn.IsZero() {
		t.Fatalf("focused again, the graph drew %d frames in 1 s, the last at %v", n, drawn)
	}
}
