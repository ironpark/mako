package gui

import (
	"context"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
)

var cmdHeld = ggui.Mods{Meta: true}

// withSpaceWheel has the wheel move between spaces, or not, whatever the
// platform the test runs on.
func withSpaceWheel(t *testing.T, on bool) {
	prev := spaceWheelOn
	t.Cleanup(func() { spaceWheelOn = prev })
	spaceWheelOn = on
}

// The wheel with ⌘ held moves between spaces over the sidebar and over the
// page beside it, a space a notch, and stops at the first and the last.
func TestCmdWheelMovesBetweenSpaces(t *testing.T) {
	withSpaceWheel(t, true)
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

// macOS turns the wheel sideways while Shift is held. That is no swipe of the
// sidebar's list, however far it goes; a wheel that is sideways itself is.
func TestShiftWheelOverTheSidebarMovesNoSpace(t *testing.T) {
	for _, c := range []struct {
		mods ggui.Mods
		want int
	}{{ggui.Mods{Shift: true}, 0}, {ggui.Mods{}, 1}} {
		m := newShortcutsTestModel(t)
		s := newSpaceSwipe(m)
		s.post = func(func()) {} // the pause that ends it is the test's to make
		m.newSpace("a")
		m.setSpace(allSpace)
		s.at = ggui.Rct(ggui.Pt(0, 0), ggui.Sz(200, 400))
		for range 10 {
			s.HandlePointer(ggui.PointerEvent{Kind: ggui.PointerScroll, Scroll: ggui.Pt(-1, 0), Mods: c.mods})
		}
		if s.active != (c.want != 0) {
			t.Errorf("with %v the list is moved: %v", c.mods, s.active)
		}
		if s.active {
			s.release()
		}
		if got := m.spacesNow().Space; got != c.want {
			t.Errorf("with %v shows space %d, not %d", c.mods, got, c.want)
		}
	}
}

// Shift held before, during, or after a scroll must not accumulate swipe
// intent or move an active swipe, while still letting a lifted gesture end.
func TestShiftScrollMidGestureDoesNotSwipeSpaces(t *testing.T) {
	newSwipe := func() (*model, *pageSwipe, *[]func()) {
		m := newShortcutsTestModel(t)
		s := newSpaceSwipe(m)
		var posted []func()
		s.post = func(fn func()) { posted = append(posted, fn) }
		m.newSpace("a")
		m.setSpace(allSpace)
		s.at = ggui.Rct(ggui.Pt(0, 0), ggui.Sz(200, 400))
		return m, s, &posted
	}

	t.Run("pixel none wheel then shifted scroll", func(t *testing.T) {
		m, s, _ := newSwipe()
		s.HandlePointer(ggui.PointerEvent{Kind: ggui.PointerScroll, Scroll: ggui.Pt(-1, 0), ScrollPixels: true})
		if !s.active {
			t.Fatal("expected initial pixel wheel to activate swipe")
		}
		ev := ggui.PointerEvent{Kind: ggui.PointerScroll, Scroll: ggui.Pt(-120, 0), ScrollPixels: true, Mods: ggui.Mods{Shift: true}}
		if s.HandlePointerWithin(ev) {
			t.Fatal("shifted pixel scroll was captured")
		}
		if s.HandlePointer(ev) {
			t.Fatal("shifted pixel scroll was handled")
		}
		s.release()
		if got := m.spacesNow().Space; got != 0 {
			t.Fatalf("space = %d, want 0", got)
		}
	})

	t.Run("trackpad shift held then released at end", func(t *testing.T) {
		m, s, posted := newSwipe()
		send := func(ev ggui.PointerEvent) {
			if !s.HandlePointerWithin(ev) {
				s.HandlePointer(ev)
			}
		}
		send(ggui.PointerEvent{Kind: ggui.PointerScroll, Scroll: ggui.Pt(-40, 0), ScrollPixels: true, ScrollPhase: ggui.ScrollPhaseBegan, Mods: ggui.Mods{Shift: true}})
		send(ggui.PointerEvent{Kind: ggui.PointerScroll, Scroll: ggui.Pt(-60, 0), ScrollPixels: true, ScrollPhase: ggui.ScrollPhaseChanged, Mods: ggui.Mods{Shift: true}})
		send(ggui.PointerEvent{Kind: ggui.PointerScroll, Scroll: ggui.Pt(-1, 0), ScrollPixels: true, ScrollPhase: ggui.ScrollPhaseEnded})
		for _, fn := range *posted {
			fn()
		}
		if s.active || m.spacesNow().Space != 0 {
			t.Fatalf("active=%v space=%d, want false/0", s.active, m.spacesNow().Space)
		}
	})

	t.Run("shift pressed mid active swipe ignores delta and clears on lift", func(t *testing.T) {
		m, s, _ := newSwipe()
		send := func(ev ggui.PointerEvent) {
			if !s.HandlePointerWithin(ev) {
				s.HandlePointer(ev)
			}
		}
		send(ggui.PointerEvent{Kind: ggui.PointerScroll, Scroll: ggui.Pt(-12, 0), ScrollPixels: true, ScrollPhase: ggui.ScrollPhaseBegan})
		send(ggui.PointerEvent{Kind: ggui.PointerScroll, Scroll: ggui.Pt(-8, 0), ScrollPixels: true, ScrollPhase: ggui.ScrollPhaseChanged})
		if !s.active {
			t.Fatal("expected unshifted swipe to become active")
		}
		send(ggui.PointerEvent{Kind: ggui.PointerScroll, Scroll: ggui.Pt(-140, 0), ScrollPixels: true, ScrollPhase: ggui.ScrollPhaseChanged, Mods: ggui.Mods{Shift: true}})
		send(ggui.PointerEvent{Kind: ggui.PointerScroll, Scroll: ggui.Pt(-10, 0), ScrollPixels: true, ScrollPhase: ggui.ScrollPhaseEnded, Mods: ggui.Mods{Shift: true}})
		if s.active {
			t.Fatal("swipe remained active after shifted lift")
		}
		if got := m.spacesNow().Space; got != 0 {
			t.Fatalf("space = %d, want 0", got)
		}
	})
}

// scrolledPane notes the scrolls that reach what is under the pointer.
type scrolledPane struct{ got int }

func (s *scrolledPane) Layout(c ggui.Constraints, _ ggui.Env) ggui.Size {
	return c.Constrain(ggui.Sz(c.MaxW, c.MaxH))
}
func (s *scrolledPane) Paint(dst *ggui.Canvas, r ggui.Rect) { dst.HitPointer(r, s) }
func (s *scrolledPane) HandlePointer(ev ggui.PointerEvent) bool {
	if ev.Kind == ggui.PointerScroll {
		s.got++
	}
	return ev.Kind == ggui.PointerScroll
}

// With no space to go to, or none to be gone to now, the wheel with ⌘ held
// scrolls what is under the pointer, as it does without spaces.
func TestCmdWheelScrollsWithNoOtherSpace(t *testing.T) {
	for name, c := range map[string]struct {
		spaces        int
		noAll         bool
		searching     bool
		sidebarHidden bool
		elsewhere     bool // off macOS
		moves         bool
	}{
		"no spaces":                {},
		"one, without All":         {spaces: 1, noAll: true},
		"one beside All":           {spaces: 1, moves: true},
		"two, without All":         {spaces: 2, noAll: true, moves: true},
		"searching the chats":      {spaces: 2, searching: true},
		"search in hidden sidebar": {spaces: 2, searching: true, sidebarHidden: true, moves: true},
		"off macOS":                {spaces: 2, elsewhere: true},
	} {
		t.Run(name, func(t *testing.T) {
			withSpaceWheel(t, !c.elsewhere)
			m := newShortcutsTestModel(t)
			for range c.spaces {
				m.newSpace("a")
			}
			signal.Update(m.Spaces, func(l spaceList) spaceList { l.NoAll = c.noAll; return l })
			m.setSpace(allSpace)
			if c.sidebarHidden {
				signal.Set(m.chrome.SidebarOpen, false)
			}
			signal.Set(m.chatSearch.open, c.searching)
			pane := &scrolledPane{}
			p := ggui.ProbeBuilder(func() ggui.Widget { return newSpaceWheelArea(m, surface.Widget(pane)) }, ggui.Sz(400, 400))
			t.Cleanup(p.Close)
			p.Frame()
			was := m.spacesNow().Space
			p.ScrollWith(ggui.Pt(200, 200), ggui.Pt(0, -1), cmdHeld)
			if moved := m.spacesNow().Space != was; moved != c.moves {
				t.Errorf("moved %v", moved)
			}
			if reached := pane.got > 0; reached == c.moves {
				t.Errorf("the pane was scrolled: %v", reached)
			}
		})
	}
}

// A graph, a timeline and a canvas that zooms do so on the wheel with ⌘
// held, and the spaces move again once the pointer has left the block, it is
// gone, or it zooms no more.
func TestCmdWheelOverAZoomingBlockZoomsIt(t *testing.T) {
	canvas := func(zooms bool) *protocol.UiNode {
		return &protocol.UiNode{Id: "/b", Kind: "canvas", Text: "Links", CanvasHeight: 300, CanvasZoom: zooms}
	}
	for name, c := range map[string]struct {
		tree  *protocol.UiNode
		still *protocol.UiNode // the block when it no longer zooms, if it can
	}{
		"graph": {tree: &protocol.UiNode{Id: "/b", Kind: "graph", Text: "Links",
			GraphNodes: []*protocol.UiGraphNode{{Id: "a", Label: "A"}, {Id: "b", Label: "B"}}}},
		"timeline": {tree: &protocol.UiNode{Id: "/b", Kind: "timeline", Text: "Links", MaxHeight: 300,
			TimelineLanes: []*protocol.UiTimelineLane{{Id: "a", Label: "A"}, {Id: "b", Label: "B"}, {Id: "c", Label: "C"}, {Id: "d", Label: "D"}}}},
		"canvas": {tree: canvas(true), still: canvas(false)},
	} {
		t.Run(name, func(t *testing.T) { testZoomingBlock(t, c.tree, c.still) })
	}
}

func testZoomingBlock(t *testing.T, tree, still *protocol.UiNode) {
	withSpaceWheel(t, true)
	prev := watchBlockFunc
	t.Cleanup(func() { watchBlockFunc = prev })
	trees := make(chan *protocol.UiNode, 1)
	trees <- tree
	watchBlockFunc = func(ctx context.Context, block, scope, _ string, _ bool, fn func(*protocol.BlockUpdate)) error {
		for {
			select {
			case tree := <-trees:
				fn(&protocol.BlockUpdate{Block: block, Scope: scope, State: protocol.PluginRunning, Tree: tree})
			case <-ctx.Done():
				return ctx.Err()
			}
		}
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

	var drawn ggui.Found
	if !p.WaitFor(func() bool {
		for _, f := range p.FindAll("") {
			if f.Label == "Links" && f.Rect.Size.H > 60 {
				drawn = f
				return true
			}
		}
		return false
	}, 3*time.Second) {
		t.Fatalf("the block is not drawn:\n%s", p.Semantics())
	}
	over := drawn.Rect.Center()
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
		t.Fatal("a block under the pointer in one window keeps the wheel in another")
	}

	if still != nil {
		// The pointer rests on the block as its zoom goes off, and on again.
		show := func(tree *protocol.UiNode, zooms bool) {
			t.Helper()
			trees <- tree
			if !p.WaitFor(func() bool { _, ok := p.Find(T("Zoom in")); return ok == zooms }, 3*time.Second) {
				t.Fatalf("the block's zoom is not %v", zooms)
			}
		}
		show(still, false)
		turn(over, 1, 0)
		show(tree, true)
		turn(over, -1, 0)
		show(still, false)
		turn(ggui.Pt(100, 300), -1, 1)
		show(tree, true)
		turn(over, 1, 1)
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
			s := spaceWheel{spaces: func() (string, bool) { return "a", true }, move: func(by int) { moved += by }}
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

// What was gone toward the next space counts only for scrolls of one way, in
// one space, with ⌘ held all along.
func TestCmdWheelForgetsAPartOfTheWay(t *testing.T) {
	const began, changed, ended = ggui.ScrollPhaseBegan, ggui.ScrollPhaseChanged, ggui.ScrollPhaseEnded
	type step struct {
		by    ggui.Point
		phase ggui.ScrollPhase
		mods  ggui.Mods
		space string
		alone bool // no other space to go to
	}
	x, y := func(d float64) ggui.Point { return ggui.Pt(d, 0) }, func(d float64) ggui.Point { return ggui.Pt(0, d) }
	for name, c := range map[string]struct {
		steps []step
		moved int
	}{
		"a plain scroll between":   {[]step{{by: y(-20), mods: cmdHeld}, {by: y(-5)}, {by: y(-20), mods: cmdHeld}}, 0},
		"another space between":    {[]step{{by: y(-20), mods: cmdHeld}, {by: y(-20), mods: cmdHeld, space: "b"}}, 0},
		"no other space between":   {[]step{{by: y(-20), mods: cmdHeld}, {by: y(-5), mods: cmdHeld, alone: true}, {by: y(-20), mods: cmdHeld}}, 0},
		"⌘ let go between":         {[]step{{y(-60), began, cmdHeld, "", false}, {y(-5), changed, ggui.Mods{}, "", false}, {y(-60), changed, cmdHeld, "", false}}, 0},
		"down and to the left":     {[]step{{x(50), began, cmdHeld, "", false}, {y(-50), began, cmdHeld, "", false}, {x(20), changed, cmdHeld, "", false}, {y(-90), changed, cmdHeld, "", false}}, 1},
		"split began keeps X":      {[]step{{x(-50), began, cmdHeld, "", false}, {y(1), began, cmdHeld, "", false}, {x(-40), changed, cmdHeld, "", false}}, 1},
		"down, drifting left":      {[]step{{by: x(3), mods: cmdHeld}, {by: y(-13), mods: cmdHeld}, {by: x(3), mods: cmdHeld}, {by: y(-13), mods: cmdHeld}}, 1},
		"right, drifting up":       {[]step{{by: x(-13), mods: cmdHeld}, {by: y(3), mods: cmdHeld}, {by: x(-13), mods: cmdHeld}, {by: y(3), mods: cmdHeld}}, 1},
		"short both ways":          {[]step{{by: x(-14), mods: cmdHeld}, {by: y(-14), mods: cmdHeld}}, 0},
		"all in one, none to take": {[]step{{y(-90), ended, cmdHeld, "", true}}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			moved, now := 0, step{}
			s := spaceWheel{spaces: func() (string, bool) { return now.space, !now.alone }, move: func(by int) { moved += by }}
			for i, st := range c.steps {
				now = st
				took := s.scroll(ggui.PointerEvent{Kind: ggui.PointerScroll, Scroll: now.by, ScrollPixels: true, ScrollPhase: now.phase, Mods: now.mods})
				if name == "all in one, none to take" && took {
					t.Errorf("step %d: took scroll with no other space", i)
				}
			}
			if moved != c.moved {
				t.Errorf("moved %d, not %d", moved, c.moved)
			}
		})
	}
}

// A diagonal trackpad lift delivered as split X then Y Ended events keeps the
// gesture's original ownership across both halves and any momentum after.
func TestCmdWheelSplitDiagonalLiftKeepsOwnership(t *testing.T) {
	const began, ended, rolls = ggui.ScrollPhaseBegan, ggui.ScrollPhaseEnded, ggui.ScrollPhaseMomentum
	type step struct {
		by    ggui.Point
		phase ggui.ScrollPhase
		cmd   bool
		took  bool
	}
	for name, c := range map[string]struct {
		steps []step
		moved int
	}{
		"plain began then cmd on split lift": {
			steps: []step{
				{ggui.Pt(0, -5), began, false, false},
				{ggui.Pt(-1, 0), ended, true, false},
				{ggui.Pt(0, -90), ended, true, false},
				{ggui.Pt(0, -90), rolls, true, false},
			},
			moved: 0,
		},
		"cmd began then released before split lift": {
			steps: []step{
				{ggui.Pt(0, -10), began, true, true},
				{ggui.Pt(-1, 0), ended, false, true},
				{ggui.Pt(0, -10), ended, false, true},
				{ggui.Pt(0, -50), rolls, false, true},
			},
			moved: 0,
		},
		"lift-only split diagonal with cmd": {
			steps: []step{
				{ggui.Pt(-50, 0), ended, true, true},
				{ggui.Pt(0, -90), ended, true, true},
			},
			moved: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			moved := 0
			s := spaceWheel{spaces: func() (string, bool) { return "a", true }, move: func(by int) { moved += by }}
			for i, st := range c.steps {
				ev := ggui.PointerEvent{Kind: ggui.PointerScroll, Scroll: st.by, ScrollPixels: true, ScrollPhase: st.phase, Mods: ggui.Mods{Meta: st.cmd}}
				if took := s.scroll(ev); took != st.took {
					t.Errorf("step %d: taken=%v, want %v", i, took, st.took)
				}
			}
			if moved != c.moved {
				t.Errorf("moved=%d, want %d", moved, c.moved)
			}
		})
	}
}

// Leaving a workspace resets any partial smooth-wheel delta even when the next
// workspace starts on the same space ID (All).
func TestCmdWheelResetsPartialDeltaOnLeaveWorkspace(t *testing.T) {
	withSpaceWheel(t, true)
	m := newShortcutsTestModel(t)
	m.newSpace("a")
	m.setSpace(allSpace)
	m.ws.state = &protocol.WorkspaceState{}

	s := spaceWheel{spaces: m.spacesToWheel, move: m.moveSpace}
	ev := ggui.PointerEvent{Kind: ggui.PointerScroll, Scroll: ggui.Pt(0, -14), ScrollPixels: true, Mods: cmdHeld}
	s.scroll(ev)
	m.leaveWorkspace()
	s.scroll(ev)
	if got := m.spacesNow().Space; got != allSpace {
		t.Fatalf("partial delta survived leaveWorkspace and moved to space %d", got)
	}
}
