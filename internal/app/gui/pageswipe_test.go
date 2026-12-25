package gui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/blockview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// offer gives s a scroll as ggui does one in the page: both ways as two, and
// to the page itself only what the page did not keep and used says nothing
// in it took.
func offer(s *pageSwipeArea, d ggui.Point, phase ggui.ScrollPhase, used func(ggui.Point) bool) {
	parts := []ggui.Point{d}
	if d.X != 0 && d.Y != 0 {
		parts = []ggui.Point{{X: d.X}, {Y: d.Y}}
	}
	for _, d := range parts {
		ev := ggui.PointerEvent{Kind: ggui.PointerScroll, Scroll: d, ScrollPixels: true, ScrollPhase: phase}
		if !s.HandlePointerWithin(ev) && (used == nil || !used(d)) {
			s.HandlePointer(ev)
		}
	}
}

func swipePage(s *pageSwipeArea, used func(ggui.Point) bool, steps ...ggui.Point) {
	for i, d := range steps {
		offer(s, d, pick(i == 0, ggui.ScrollPhaseBegan, ggui.ScrollPhaseChanged), used)
	}
}

func lift(s *pageSwipeArea) { offer(s, ggui.Point{}, ggui.ScrollPhaseEnded, nil) }

// mailTree is a plugin's block that shows one of three lists, option shown.
func mailTree(shown string) *protocol.UiNode {
	bar := &protocol.UiNode{Id: "/bar", Kind: "row", Variant: "toolbar"}
	for _, o := range []string{"all", "unread", "you"} {
		bar.Children = append(bar.Children, &protocol.UiNode{Id: "/bar/filter-" + o, Kind: "button", Text: "Show " + o, Tap: true, Variant: pick(o == shown, "primary", "ghost")})
	}
	bar.Children = append(bar.Children, &protocol.UiNode{Id: "/bar/s", Kind: "spacer"}, &protocol.UiNode{Id: "/bar/again", Kind: "button", Icon: "refresh-cw", Tap: true, Variant: "ghost"})
	return &protocol.UiNode{Id: "/root", Kind: "column", Children: []*protocol.UiNode{bar, {Id: "/body", Kind: "text", Text: "Mail of " + shown}}}
}

func optionsProbe(t *testing.T) (shown *string, taps *[]string, held *bool, s *optionSwipe, p *ggui.Probe) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.post = func(fn func()) { p.Post(fn) }
	shown, taps, held = new("all"), new([]string), new(bool)
	s = newOptionSwipe(m, func() ([]blockview.Option, int) {
		v := blockview.NewTreeView(blockview.Base{}, "plugin:mail/inbox", "", blockview.NewForm(), mailTree(*shown))
		v.SetOnEvent(func(_, node, _, _ string, _ map[string]string) { *taps = append(*taps, node) })
		return v.Options(mailTree(*shown))
	}, func(on bool) { *held = on })
	p = ggui.ProbeBuilder(func() ggui.Widget { return s.body(widget.Text("The mail")) }, ggui.Sz(600, 400))
	t.Cleanup(p.Close)
	p.Frame()
	return shown, taps, held, s, p
}

// A swipe across a plugin's block clicks the option beside the one shown.
// What the plugin drew goes out as that option's name comes in, and it is
// drawn again once the swipe is at rest and the plugin has drawn the new.
func TestSwipeAcrossAPluginPicksTheOptionBeside(t *testing.T) {
	shown, taps, held, s, p := optionsProbe(t)
	area := &pageSwipeArea{pageSwipe: s.pageSwipe}
	shows := func(text string) bool { p.Frame(); return strings.Contains(p.Semantics().String(), text) }
	settle := func() {
		p.Frame()
		time.Sleep(swipeSettle + 20*time.Millisecond)
		p.Frame()
		p.Frame()
	}
	swipePage(area, nil, ggui.Pt(-6, 1), ggui.Pt(-60, 2), ggui.Pt(-60, 0))
	if s.drag != -123 || !shows("Show unread") || len(*taps) != 0 || *held {
		t.Fatalf("drag %v, taps %v, held %v", s.drag, *taps, *held)
	}
	lift(area)
	if !slices.Equal(*taps, []string{"/bar/filter-unread"}) || !*held || !shows("The mail") || !shows("Show unread") {
		t.Fatalf("taps %v, held %v as it lands", *taps, *held)
	}
	*shown = "unread"
	s.show()
	if !*held {
		t.Fatal("the plugin's new option took its name's place before the swipe was at rest")
	}
	settle()
	if *held || !shows("The mail") || shows("Show unread") {
		t.Fatalf("at rest held %v: %v", *held, p.Semantics())
	}

	// At rest before the plugin has drawn it, the name stays until it has.
	swipePage(area, nil, ggui.Pt(-10, 0), ggui.Pt(-60, 0))
	lift(area)
	settle()
	if !*held || !shows("Show you") {
		t.Fatalf("held %v before the plugin answered", *held)
	}
	*shown = "you"
	s.show()
	if *held || !shows("The mail") {
		t.Fatal("the plugin's answer does not show")
	}

	// Past the last there is none, which is left to the panel around.
	swipePage(area, nil, ggui.Pt(-10, 0), ggui.Pt(-200, 0))
	if s.active {
		t.Fatal("swiped past the last option")
	}
	lift(area)
	swipePage(area, nil, ggui.Pt(10, 0), ggui.Pt(200, 0))
	lift(area)
	if (*taps)[len(*taps)-1] != "/bar/filter-unread" {
		t.Fatalf("swiped back to %v", *taps)
	}
	// One that never answers is not waited for.
	settle()
	s.asked = time.Now().Add(-optionsAnswer)
	s.show()
	if *held {
		t.Fatal("still held")
	}
}

// Swiped on before the plugin answered, it goes on from the option swiped
// to.
func TestSwipeOnBeforeThePluginAnswers(t *testing.T) {
	_, taps, _, s, _ := optionsProbe(t)
	area := &pageSwipeArea{pageSwipe: s.pageSwipe}
	for range 2 {
		swipePage(area, nil, ggui.Pt(-10, 0), ggui.Pt(-200, 0))
		lift(area)
	}
	if !slices.Equal(*taps, []string{"/bar/filter-unread", "/bar/filter-you"}) {
		t.Fatalf("taps %v", *taps)
	}
}

// A short flick moves a wide page as it does a narrow one.
func TestShortFlickMovesAWidePage(t *testing.T) {
	_, taps, _, s, _ := optionsProbe(t)
	area := &pageSwipeArea{pageSwipe: s.pageSwipe}
	swipePage(area, nil, ggui.Pt(-10, 0), ggui.Pt(-20, 0))
	lift(area)
	if len(*taps) != 0 {
		t.Fatalf("a nudge moved it: %v", *taps)
	}
	swipePage(area, nil, ggui.Pt(-10, 0), ggui.Pt(-45, 0))
	lift(area)
	if len(*taps) != 1 {
		t.Fatal("a flick of 55 across 600 sprang back")
	}
}

// Two fingers down the sidebar scroll it, though they drift: the spaces do
// not move, and what is under them keeps its scroll.
func TestDriftDownTheSidebarIsNoSwipe(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.newSpace("a")
	m.newSpace("b")
	m.moveSpace(-1)
	s := newSpaceSwipe(m)
	if !s.can(1) && !s.can(-1) {
		t.Fatal("no space to swipe to")
	}
	toward := pick(s.can(1), -1.0, 1.0)
	area := &pageSwipeArea{pageSwipe: s}
	down := 0.0
	list := func(d ggui.Point) bool { down += d.Y; return d.X == 0 }
	swipePage(area, list, ggui.Pt(toward*0.5, -3), ggui.Pt(toward, -6), ggui.Pt(toward, -6), ggui.Pt(toward*8, -9))
	if s.active || down != -24 {
		t.Fatalf("swiped %v, scrolled %v", s.active, down)
	}
	lift(area)
	swipePage(area, list, ggui.Pt(toward*3, 0), ggui.Pt(toward*4, 1), ggui.Pt(toward*30, 1))
	if !s.active {
		t.Fatal("a swipe across is none")
	}
}

// A frame's scrolls reach a page as one, in the phase of the last: with the
// window slow, a swipe or the rest of it comes with the lift. It is told
// from a scroll along as any other is.
func TestSwipeInOneSlowFrameMovesThePage(t *testing.T) {
	for name, c := range map[string]struct {
		frames [][]ggui.Point // of each frame, the last with the lift
		inner  bool           // what is in the page scrolls across
		moved  int
	}{
		"whole":               {[][]ggui.Point{{{X: -40}, {X: -160}}}, false, 1},
		"whole, drifting":     {[][]ggui.Point{{{X: -40, Y: 5}, {X: -160, Y: 10}}}, false, 1},
		"begun before":        {[][]ggui.Point{{{X: -2}}, {{X: -160}}}, false, 1},
		"under way":           {[][]ggui.Point{{{X: -10}}, {{X: -10}}, {{X: -160}}}, false, 1},
		"down a list":         {[][]ggui.Point{{{X: -60, Y: 90}, {X: -60, Y: 200}}}, false, 0},
		"no page that way":    {[][]ggui.Point{{{X: 40}, {X: 160}}}, false, 0},
		"across what scrolls": {[][]ggui.Point{{{X: -40}, {X: -160}}}, true, 0},
		"too short":           {[][]ggui.Point{{{X: -10}, {X: -10}}}, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("MAKO_HOME", t.TempDir())
			m := newModel(config.Default(), "")
			shown := ggui.State(0)
			s := newPageSwipe(m, func(by int) bool { at := signal.Peek(shown) + by; return at >= 0 && at < 2 },
				func(by int) { signal.Update(shown, func(at int) int { return at + by }) })
			child := ggui.Widget(widget.Text("Files"))
			if c.inner {
				child = widget.Scroll(widget.Box(child).Width(2000)).Horizontal()
			}
			w := ggui.NewWindowProbe(func() ggui.Widget {
				return s.area(swipePages(s, shown, []ggui.Widget{child, widget.Text("Git")}))
			}, ggui.Sz(400, 600))
			t.Cleanup(w.Close)
			s.post = w.Window().Post
			w.Run(16*time.Millisecond, 3)
			// The gesture before this one scrolled along.
			w.TrackpadGesture(ggui.Pt(200, 300), ggui.Pt(0, -50), ggui.ScrollPhaseBegan)
			w.Step(16 * time.Millisecond)
			w.TrackpadGesture(ggui.Pt(200, 300), ggui.Point{}, ggui.ScrollPhaseEnded)
			w.Step(16 * time.Millisecond)
			phase := ggui.ScrollPhaseBegan
			for i, frame := range c.frames {
				for _, d := range frame {
					w.TrackpadGesture(ggui.Pt(200, 300), d, phase)
					phase = ggui.ScrollPhaseChanged
				}
				if i == len(c.frames)-1 {
					w.TrackpadGesture(ggui.Pt(200, 300), ggui.Point{}, ggui.ScrollPhaseEnded)
				}
				w.Step(16 * time.Millisecond)
			}
			w.Run(16*time.Millisecond, 5)
			if got := signal.Peek(shown); got != c.moved || s.active {
				t.Fatalf("shows page %d, still swiped %v; want page %d", got, s.active, c.moved)
			}
		})
	}
}

func TestOptionsAreOnlyAChoice(t *testing.T) {
	button := func(id, variant string) *protocol.UiNode {
		return &protocol.UiNode{Id: "/bar/" + id, Kind: "button", Text: id, Tap: true, Variant: variant}
	}
	of := func(kids ...*protocol.UiNode) ([]blockview.Option, int) {
		root := &protocol.UiNode{Kind: "column", Children: []*protocol.UiNode{{Kind: "row", Variant: "toolbar", Children: kids}}}
		return blockview.NewTreeView(blockview.Base{}, "b", "", blockview.NewForm(), root).Options(root)
	}
	if _, at := of(button("save", "primary"), button("cancel", "ghost")); at >= 0 {
		t.Error("Save beside Cancel is a choice")
	}
	if _, at := of(button("back", "ghost"), button("unread", "ghost"), button("archive", "ghost")); at >= 0 {
		t.Error("buttons none of which is filled are a choice")
	}
	inner := &protocol.UiNode{Kind: "row", Children: []*protocol.UiNode{button("view-board", "ghost"), button("view-map", "primary"), button("view-table", "ghost")}}
	if opts, at := of(inner, button("reset-map", "ghost")); at != 1 || len(opts) != 3 {
		t.Errorf("a row of views is %v at %d", opts, at)
	}
	if opts, at := of(&protocol.UiNode{Id: "/t", Kind: "tabs", Options: []string{"A", "B"}, Value: "B"}); at != 1 || len(opts) != 2 {
		t.Errorf("tabs are %v at %d", opts, at)
	}
}

func TestScrollsInAPageAreNoSwipe(t *testing.T) {
	_, _, _, s, _ := optionsProbe(t)
	area := &pageSwipeArea{pageSwipe: s.pageSwipe}
	for name, c := range map[string]struct {
		used  func(ggui.Point) bool
		steps []ggui.Point
	}{
		"down a list, drifting":      {nil, []ggui.Point{{X: -2, Y: 9}, {X: -40, Y: 30}, {X: -200, Y: 10}}},
		"at a slant":                 {nil, []ggui.Point{{X: -5, Y: 4}, {X: -100, Y: 90}, {X: -100, Y: 90}}},
		"across what scrolls across": {func(d ggui.Point) bool { return d.X != 0 }, []ggui.Point{{X: -50}, {X: -200}, {X: -200}}},
	} {
		swipePage(area, c.used, c.steps...)
		if s.active {
			t.Errorf("%s: swiped", name)
		}
		lift(area)
	}
	// A wheel turned sideways is no swipe of the fingers.
	offer(area, ggui.Pt(-300, 0), ggui.ScrollPhaseNone, nil)
	offer(area, ggui.Pt(-300, 0), ggui.ScrollPhaseMomentum, nil)
	if s.active {
		t.Error("a wheel swiped")
	}
}

// A panel's tab swiped in is there beside the one shown while it moves,
// and is not built again as it lands; the others, the one on the other side
// included, are not there at all.
func TestSwipeAcrossAPanelMovesToTheTabBeside(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }
	shown := ggui.State(1)
	built := make([]int, 3)
	pages := make([]ggui.Widget, 3)
	for i, name := range []string{"Files", "Agents", "Git"} {
		pages[i] = ggui.Component(func(ggui.Build) ggui.Widget { built[i]++; return widget.Text(name) })
	}
	at := func(by int) int { return signal.Peek(shown) + by }
	s := newPageSwipe(m, func(by int) bool { return at(by) >= 0 && at(by) < 3 }, func(by int) { signal.Set(shown, at(by)) })
	p := ggui.ProbeBuilder(func() ggui.Widget { return s.areaOverWeb(m, swipePages(s, shown, pages)) }, ggui.Sz(400, 600))
	defer p.Close()
	p.Frame()
	if !slices.Equal(built, []int{0, 1, 0}) {
		t.Fatalf("at rest built %v", built)
	}
	area := &pageSwipeArea{pageSwipe: s}
	swipePage(area, nil, ggui.Pt(-10, 0), ggui.Pt(-100, 0))
	p.Frame()
	if !slices.Equal(built, []int{0, 1, 1}) || !strings.Contains(p.Semantics().String(), "Git") {
		t.Fatalf("while swiped built %v", built)
	}
	lift(area)
	p.Frame()
	if signal.Peek(shown) != 2 || !slices.Equal(built, []int{0, 1, 1}) {
		t.Fatalf("shown %d, built %v", signal.Peek(shown), built)
	}
	// Over a web view, as the system tells of it.
	time.Sleep(swipeSettle + 20*time.Millisecond)
	p.Frame()
	s.overWeb(10, ggui.ScrollPhaseBegan)
	s.overWeb(120, ggui.ScrollPhaseChanged)
	s.overWeb(0, ggui.ScrollPhaseEnded)
	p.Frame()
	if signal.Peek(shown) != 1 {
		t.Fatalf("shown %d, built %v", signal.Peek(shown), built)
	}
}
