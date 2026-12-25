package gui

import (
	"context"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
)

var cmdHeld = ggui.Mods{Meta: true}

// The wheel with ⌘ held moves between spaces over the sidebar and over the
// page beside it, a space a notch, and stops at the first and the last.
func TestCmdWheelMovesBetweenSpaces(t *testing.T) {
	m := newShortcutsTestModel(t)
	p := newShortcutsProbe(t, m)
	m.newSpace("a")
	m.newSpace("b")
	m.setSpace(allSpace)
	probeFrames(p, 3)
	turn := func(at, by ggui.Point, mods ggui.Mods, want int) {
		t.Helper()
		p.Advance(spaceWheelRest)
		p.ScrollWith(at, by, mods)
		p.Frame()
		if got := m.spacesNow().Space; got != want {
			t.Fatalf("%v at %v with %v shows space %d, not %d", by, at, mods, got, want)
		}
	}
	sidebar, page := ggui.Pt(100, 300), ggui.Pt(600, 300)
	turn(sidebar, ggui.Pt(0, -1), ggui.Mods{}, 0)
	turn(sidebar, ggui.Pt(0, -1), cmdHeld, 1)
	turn(page, ggui.Pt(0, -0.1), cmdHeld, 2) // a slow notch on macOS
	turn(page, ggui.Pt(0, -9), cmdHeld, 2)
	turn(page, ggui.Pt(0, 9), cmdHeld, 1)
	turn(page, ggui.Pt(0, 1), ggui.Mods{Meta: true, Alt: true}, 1)
	turn(sidebar, ggui.Pt(0, 1), cmdHeld, 0)
	turn(sidebar, ggui.Pt(0, 1), cmdHeld, 0)

	// Notches faster than spaceWheelRest are one.
	p.ScrollWith(page, ggui.Pt(0, -1), cmdHeld)
	p.Advance(spaceWheelRest)
	p.ScrollWith(page, ggui.Pt(0, -1), cmdHeld)
	p.ScrollWith(page, ggui.Pt(0, -1), cmdHeld)
	if got := m.spacesNow().Space; got != 1 {
		t.Fatalf("a wheel spun fast went to space %d", got)
	}
}

// A graph zooms on the wheel with ⌘ held, as it did, and the spaces move
// again once the pointer has left it or it is gone.
func TestCmdWheelOverAGraphZoomsIt(t *testing.T) {
	prev := watchBlockFunc
	t.Cleanup(func() { watchBlockFunc = prev })
	watchBlockFunc = func(ctx context.Context, block, scope, _ string, _ bool, fn func(*protocol.BlockUpdate)) error {
		fn(&protocol.BlockUpdate{Block: block, Scope: scope, State: protocol.PluginRunning, Tree: &protocol.UiNode{
			Id: "/g", Kind: "graph", Text: "Links", GraphNodes: []*protocol.UiGraphNode{{Id: "a", Label: "A"}, {Id: "b", Label: "B"}},
		}})
		<-ctx.Done()
		return ctx.Err()
	}
	m := newShortcutsTestModel(t)
	p := newShortcutsProbe(t, m)
	m.post = p.Post
	const block = "plugin:links/graph"
	m.setPlugins([]*protocol.PluginInfo{{Id: "links", State: protocol.PluginRunning, Blocks: []*protocol.PluginBlock{{Name: block, Title: "Links"}}}})
	src := `{"version":1,"root":{"id":"window","row":[
		{"id":"sidebar","block":"mako.sidebar","size":272,"collapsible":true},
		{"id":"workspace","column":[{"id":"header","block":"mako.header"},{"panes":"main","grow":1}],"grow":1},
		{"id":"details","stack":["` + block + `","mako.files"],"size":320,"collapsible":true}]}}`
	m.setWindowLayout(layoutdoc.DefaultName, []byte(src))
	m.showWindowLayout(winSource{body: src})
	signal.Set(m.chrome.DetailsOpen, true)
	m.newSpace("a")
	m.setSpace(allSpace)

	var graph ggui.Found
	if !p.WaitFor(func() bool {
		for _, f := range p.FindAll("") {
			if f.Label == "Links" && f.Rect.Size.H > 100 {
				graph = f
				return true
			}
		}
		return false
	}, 3*time.Second) {
		t.Fatalf("the graph is not drawn:\n%s", p.Semantics())
	}
	over := graph.Rect.Origin.Add(ggui.Pt(graph.Rect.Size.W/2, graph.Rect.Size.H/2))
	turn := func(at ggui.Point, by float64, want int) {
		t.Helper()
		p.Advance(spaceWheelRest)
		p.Move(at)
		p.Frame()
		p.ScrollWith(at, ggui.Pt(0, by), cmdHeld)
		p.Frame()
		if got := m.spacesNow().Space; got != want {
			t.Fatalf("at %v shows space %d, not %d", at, got, want)
		}
	}
	turn(over, -1, 0)
	turn(ggui.Pt(100, 300), -1, 1)
	turn(over, 1, 1)

	// Another window's wheel is its own, wherever the pointer left this one.
	m2 := newShortcutsTestModel(t)
	p2 := newShortcutsProbe(t, m2)
	m2.newSpace("a")
	m2.setSpace(allSpace)
	probeFrames(p2, 3)
	if p2.ScrollWith(ggui.Pt(600, 300), ggui.Pt(0, -1), cmdHeld); m2.spacesNow().Space != 1 {
		t.Fatal("a graph under the pointer in one window keeps the wheel in another")
	}

	signal.Set(m.chrome.DetailsOpen, false)
	probeFrames(p, 3)
	p.Advance(time.Second)
	probeFrames(p, 3)
	turn(over, 1, 0)
}

// A trackpad's gesture is of the spaces or of what is under it from its
// start: ⌘ pressed while a list rolls on moves no space, and ⌘ let go
// first leaves the rest of the gesture to nothing.
func TestCmdOnATrackpadCountsFromTheGesturesStart(t *testing.T) {
	const began, changed, ended, rolls = ggui.ScrollPhaseBegan, ggui.ScrollPhaseChanged, ggui.ScrollPhaseEnded, ggui.ScrollPhaseMomentum
	type step struct {
		y     float64
		phase ggui.ScrollPhase
		cmd   bool
		took  bool
	}
	for name, c := range map[string]struct {
		steps []step
		moved int
	}{
		"held throughout":      {[]step{{-10, began, true, true}, {-80, changed, true, true}, {0, ended, true, true}, {-90, rolls, true, true}}, 1},
		"too short":            {[]step{{-10, began, true, true}, {-20, changed, true, true}, {0, ended, true, true}}, 0},
		"back and forth":       {[]step{{-60, began, true, true}, {60, changed, true, true}, {-60, changed, true, true}}, 0},
		"in one slow frame":    {[]step{{90, ended, true, true}}, -1},
		"pressed as it rolls":  {[]step{{-90, began, false, false}, {0, ended, false, false}, {-90, rolls, true, false}}, 0},
		"pressed on the way":   {[]step{{-10, began, false, false}, {-90, changed, true, false}, {-90, ended, true, false}}, 0},
		"let go on the way":    {[]step{{-10, began, true, true}, {-90, changed, false, true}, {0, ended, false, true}, {-90, rolls, false, true}}, 0},
		"the next is its own":  {[]step{{-90, began, true, true}, {0, ended, true, true}, {-90, began, false, false}, {-90, rolls, false, false}}, 1},
		"a smoothed wheel":     {[]step{{-12, ggui.ScrollPhaseNone, true, true}, {-14, ggui.ScrollPhaseNone, true, true}}, 1},
		"its wheel without it": {[]step{{-40, ggui.ScrollPhaseNone, false, false}}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			moved := 0
			s := spaceWheel{move: func(by int) { moved += by }}
			for i, st := range c.steps {
				ev := ggui.PointerEvent{Kind: ggui.PointerScroll, Scroll: ggui.Pt(0, st.y), ScrollPixels: true, ScrollPhase: st.phase, Mods: ggui.Mods{Meta: st.cmd}}
				if took := s.scroll(ev); took != st.took {
					t.Errorf("step %d taken %v", i, took)
				}
			}
			if moved != c.moved {
				t.Errorf("moved %d, not %d", moved, c.moved)
			}
		})
	}
}
