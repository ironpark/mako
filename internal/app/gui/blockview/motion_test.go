package blockview

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ggstaxx/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// motionRig draws a plugin's block from the tree in cur, as updates come,
// and hands back its form.
func motionRig(t *testing.T, first *protocol.UiNode) (*ggui.Probe, *ggui.StateValue[*protocol.UiNode], *blockForm) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	cur := ggui.State(first)
	form := newBlockForm()
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			tree := signal.Get(cur)
			form.redraw()
			form.turn()
			v := newTreeView(nil, "plugin:p/b", "", form, tree)
			v.plugin = "p"
			v.animate = true
			return v.node(tree, false)
		})
	}, ggui.Sz(400, 600))
	t.Cleanup(p.Close)
	p.Frame()
	return p, cur, form
}

func update(p *ggui.Probe, cur *ggui.StateValue[*protocol.UiNode], next *protocol.UiNode) {
	p.Post(func() { signal.Set(cur, next) })
	p.Frame()
}

func tabsTree(value string) *protocol.UiNode {
	return &protocol.UiNode{Id: "/", Kind: "column", Fill: true, Children: []*protocol.UiNode{
		{Id: "/nav", Kind: "tabs", Variant: "underline", Options: []string{"Changes", "History", "Actions"}, Value: value},
		{Id: "/body", Kind: "text", Text: "body of " + value},
	}}
}

// The underline slides to the tab picked, and the plugin's update that
// follows the pick, which draws the strip anew, does not start it over.
func TestTabUnderlineSlidesAcrossAnUpdate(t *testing.T) {
	p, cur, form := motionRig(t, tabsTree("Changes"))
	x := form.motions["/nav#tab-x"]
	if x == nil || x.Target() != 0 {
		t.Fatalf("underline at first: %+v", x)
	}
	if _, moving := x.At(ggui.FrameTime()); moving {
		t.Fatal("the underline moves on the strip's first draw")
	}
	p.Tap("Actions")
	p.Frame()
	to := x.Target()
	if to <= 0 {
		t.Fatalf("the underline is not headed for Actions: %v", to)
	}
	p.Advance(50 * time.Millisecond)
	update(p, cur, tabsTree("Actions"))
	if form.motions["/nav#tab-x"] != x || x.Target() != to {
		t.Fatal("the update gave the underline another motion")
	}
	if at, moving := x.At(ggui.FrameTime()); !moving || at <= 0 || at >= to {
		t.Fatalf("the underline is at %v of %v, moving %v: not on its way", at, to, moving)
	}
	p.Advance(time.Second)
	p.Frame()
	if at, moving := x.At(ggui.FrameTime()); moving || at != to {
		t.Fatalf("the underline rests at %v, moving %v; want %v", at, moving, to)
	}
}

// colTree is a column of kids, after context menus enough to pass for a
// list loaded, as a panel's root has.
func colTree(kids ...*protocol.UiNode) *protocol.UiNode {
	var menus []*protocol.UiNode
	for i := range appearMost + 1 {
		menus = append(menus, &protocol.UiNode{Id: "/menu" + string(rune('a'+i)), Kind: "menu", Variant: "context"})
	}
	return &protocol.UiNode{Id: "/", Kind: "column", Children: append(menus, kids...)}
}

func lineNode(id string) *protocol.UiNode { return &protocol.UiNode{Id: id, Kind: "text", Text: id} }

// What is new to the tree comes in, what was there at first does not, and
// a list loaded all at once shows as it is.
func TestNewNodesComeIn(t *testing.T) {
	p, cur, form := motionRig(t, colTree(lineNode("/a")))
	if len(form.appearing) != 0 {
		t.Fatalf("the first draw eases in %v", form.appearing)
	}
	update(p, cur, colTree(lineNode("/note"), lineNode("/a")))
	m := form.appearing["/note"]
	if m == nil || len(form.appearing) != 1 {
		t.Fatalf("coming in: %v", form.appearing)
	}
	p.Advance(60 * time.Millisecond)
	update(p, cur, colTree(lineNode("/note"), lineNode("/a")))
	if at, moving := m.At(ggui.FrameTime()); form.appearing["/note"] != m || !moving || at <= 0 || at >= 1 {
		t.Fatalf("the note is %v in, moving %v, after an update while it came in", at, moving)
	}
	p.Advance(time.Second)
	p.Frame()
	update(p, cur, colTree(lineNode("/note"), lineNode("/a"), lineNode("/b")))
	if form.appearing["/note"] != nil {
		t.Fatal("the note, in, is still kept coming in")
	}
	var many []*protocol.UiNode
	for i := range appearMost + 1 {
		many = append(many, lineNode("/row"+string(rune('a'+i))))
	}
	update(p, cur, colTree(many...))
	for k := range form.appearing {
		if k != "/b" {
			t.Fatalf("a list loaded eases in %s", k)
		}
	}
}

func foldTree(open bool) *protocol.UiNode {
	return colTree(&protocol.UiNode{Id: "/sec", Kind: "collapsible", Text: "Stashes", Checked: open,
		Children: []*protocol.UiNode{lineNode("/sec/one"), lineNode("/sec/two")}}, &protocol.UiNode{Id: "/after", Kind: "button", Text: "/after", Tap: true})
}

// A section opened folds open, and keeps folding when the plugin's update
// that follows the click draws it anew: what is below it moves down a
// little a frame, and not all the way at once.
func TestSectionFoldsOpenAcrossAnUpdate(t *testing.T) {
	p, cur, _ := motionRig(t, foldTree(false))
	below := func() float64 {
		f, ok := p.FindRole(ggui.RoleButton, "/after")
		if !ok {
			t.Fatal("no line below the section")
		}
		return f.Rect.Origin.Y
	}
	closed := below()
	p.Tap("Stashes")
	p.Frame()
	p.Advance(60 * time.Millisecond)
	p.Frame()
	was := below()
	update(p, cur, foldTree(true))
	now := below()
	p.Advance(time.Second)
	p.Frame()
	open := below()
	if !(closed < was && was < open) {
		t.Fatalf("below the section: %v closed, %v a moment after the click, %v open", closed, was, open)
	}
	if now < was || now >= open {
		t.Fatalf("below the section: %v after the update, from %v, %v open: it started over or jumped", now, was, open)
	}
}

// A dock opened on Releases must still show that tab when the user
// narrows the dock, including after it has been expanded once.
func TestUnderlineTabsKeepSelectionOnResize(t *testing.T) {
	tree := tabsTree("Releases")
	nav := tree.Children[0]
	nav.Options = []string{"Changes", "History", "Issues", "PRs", "Actions", "Releases"}
	nav.Labels = []string{"123"}
	p, _, _ := motionRig(t, tree)
	p.SetReducedMotion(true)
	var natural float64
	for _, width := range []float64{530, 260, 320, 530, 260} {
		p.Resize(ggui.Sz(width, 600))
		for range 3 {
			p.Frame()
		}
		active, ok := p.Find("Releases")
		if natural == 0 {
			natural = active.Rect.Size.W
		}
		if !ok || active.Rect.Size.W < natural-0.5 || active.Rect.Origin.X < 0 || active.Rect.Origin.X+active.Rect.Size.W > width {
			t.Fatalf("at width %v, selected tab missing or clipped: %+v, natural width %v", width, active, natural)
		}
	}
}

// Growing full-pane containers (c.Grow > 0 || c.Fill) skip appearing's
// offscreen fade layer so spinners inside new plugin views offload immediately
// without allocating a viewport-sized layer.
func TestGrowingAppearingNodeSkipsLayerAndOffloadsSpinner(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()
	t.Setenv("MAKO_HOME", t.TempDir())

	first := &protocol.UiNode{Id: "/", Kind: "column", Fill: true, Children: []*protocol.UiNode{
		{Id: "/head", Kind: "text", Text: "Header"},
	}}
	withSpinner := &protocol.UiNode{Id: "/", Kind: "column", Fill: true, Children: []*protocol.UiNode{
		{Id: "/head", Kind: "text", Text: "Header"},
		{Id: "/loading", Kind: "column", Grow: 1, Children: []*protocol.UiNode{
			{Id: "/loading/spin", Kind: "progress", Variant: "spinner", Text: "Loading…"},
		}},
	}}

	cur := ggui.State(first)
	form := newBlockForm()
	build := func() ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			tree := signal.Get(cur)
			form.redraw()
			form.turn()
			v := newTreeView(nil, "plugin:p/b", "", form, tree)
			v.plugin = "p"
			v.animate = true
			return v.node(tree, false)
		})
	}

	wp := ggui.NewWindowProbe(build, ggui.Sz(400, 500))
	defer wp.Close()
	wp.SetMotionCaps(ggui.MotionCaps{Tracks: true, Frames: true, ClipFade: true, ResidentSprites: true})
	var layers []ggui.MotionLayer
	wp.SetMotionHook(func(l []ggui.MotionLayer) bool { layers = slices.Clone(l); return true })

	wp.Step(0)
	signal.Set(cur, withSpinner)
	now = now.Add(16 * time.Millisecond)
	fr := wp.Step(16 * time.Millisecond)
	if len(form.appearing) != 0 {
		t.Fatalf("growing container was wrapped in appearing: %v", form.appearing)
	}
	if len(layers) == 0 {
		t.Fatal("SpinnerWidget inside growing container did not offload to compositor")
	}
	if fr.Next || !fr.Wake.IsZero() {
		t.Fatalf("offloaded spinner requested Next=%v Wake=%v, want idle", fr.Next, fr.Wake)
	}
}

// Once a non-growing node's appearFor motion has completed, appearing.Paint
// skips its offscreen layer even if Paint runs without a fresh Layout, letting
// nested spinners offload cleanly.
func TestAppearingSkipsLayerOnceFinished(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer ggui.SetClock(func() time.Time { return now })()

	p, cur, _ := motionRig(t, colTree(lineNode("/a")))
	img := ggfx.NewImage(400, 600)
	defer img.Deallocate()

	update(p, cur, colTree(
		&protocol.UiNode{Id: "/busy", Kind: "progress", Variant: "spinner", Text: "Working…"},
		lineNode("/a"),
	))
	// Mid-animation: 1 fade layer.
	now = now.Add(60 * time.Millisecond)
	p.Draw(img)
	if got := p.Layers(); got != 1 {
		t.Fatalf("mid-appear used %d layers, want 1", got)
	}
	// Past appearFor: 0 layers.
	now = now.Add(appearFor + 50*time.Millisecond)
	p.Draw(img)
	if got := p.Layers(); got != 0 {
		t.Fatalf("completed appear used %d layers, want 0", got)
	}
}

// Tabs that do not fit on one row have a rule under each row but the last,
// across the strip and within it, and the underline sits on its row's.
func TestWrappedTabsSitOnRules(t *testing.T) {
	const pad = 8.0
	tab := func(h float64) ggui.Widget {
		return ggui.FromFuncs(func(c ggui.Constraints, _ ggui.Env) ggui.Size { return c.Constrain(ggui.Sz(80, h)) },
			func(*ggui.Canvas, ggui.Rect) {})
	}
	for _, tc := range []struct {
		width  float64
		active int
		rules  int
		lineY  float64
	}{
		{width: 420, active: 1, rules: 0, lineY: 30},
		{width: 200, active: 1, rules: 1, lineY: 30},
		{width: 200, active: 3, rules: 1, lineY: 61},
		{width: 110, active: 2, rules: 3, lineY: 92}, // a tab to a row
	} {
		t.Run(fmt.Sprintf("%v wide, tab %d", tc.width, tc.active), func(t *testing.T) {
			// One is shorter than the rest, and sits on its rule all the same.
			s := &tabStrip{tabs: []ggui.Widget{tab(30), tab(24), tab(30), tab(30)}, active: tc.active, gap: 2, pad: pad,
				line: skin.AccentBright, rule: skin.Border, x: &ggui.Motion{}, w: &ggui.Motion{}, y: &ggui.Motion{}}
			var in ggui.Rect
			painted := make([]ggui.Rect, len(s.tabs))
			for i, tab := range s.tabs {
				s.tabs[i] = ggui.FromFuncs(func(c ggui.Constraints, env ggui.Env) ggui.Size { return ggui.MeasureWidget(tab, c, env) },
					func(_ *ggui.Canvas, r ggui.Rect) { painted[i] = r })
			}
			p := ggui.ProbeBuilder(func() ggui.Widget {
				return widget.Align(ggui.FromFuncs(s.Layout, func(dst *ggui.Canvas, r ggui.Rect) {
					in = r
					s.Paint(dst, r)
				})).Top().Left()
			}, ggui.Sz(tc.width, 200))
			defer p.Close()
			img := ggfx.NewImage(int(tc.width), 200)
			defer img.Deallocate()
			p.Draw(img)

			if len(s.rules) != tc.rules || s.lineY != tc.lineY {
				t.Fatalf("rules at %v, underline at %v; want %d and %v", s.rules, s.lineY, tc.rules, tc.lineY)
			}
			if tc.rules > 0 && in.Size.W != tc.width {
				t.Fatalf("the strip is %v wide of %v", in.Size.W, tc.width)
			}
			for i := range s.rules {
				if r := s.ruleIn(in, i); r.Intersect(in) != r || r.Size.W != in.Size.W || r.Size.H <= 0 {
					t.Errorf("rule %d is %v, in a strip at %v", i, r, in)
				}
			}
			at, line := painted[tc.active], s.lineIn(in)
			if line.Origin.X != at.Origin.X || line.Size.W != at.Size.W || line.Origin.Y+line.Size.H != at.Origin.Y+at.Size.H {
				t.Errorf("the underline is %v, its tab %v", line, at)
			}
			for i, at := range painted {
				if at.Intersect(in) != at || at.Origin.X < in.Origin.X+pad {
					t.Errorf("tab %d is %v, in a strip at %v", i, at, in)
				}
			}
		})
	}
}

// The underline slides to a tab in its row, and goes at once to one in
// another, where it would come from under a tab it was never at.
func TestTabUnderlineGoesToAnotherRowAtOnce(t *testing.T) {
	tab := ggui.FromFuncs(func(c ggui.Constraints, _ ggui.Env) ggui.Size { return c.Constrain(ggui.Sz(80, 30)) },
		func(*ggui.Canvas, ggui.Rect) {})
	s := &tabStrip{tabs: []ggui.Widget{tab, tab, tab, tab}, gap: 2, line: skin.AccentBright, rule: skin.Border,
		x: &ggui.Motion{}, w: &ggui.Motion{}, y: &ggui.Motion{}}
	active := ggui.State(0)
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			s.active = signal.Get(active)
			return ggui.FromFuncs(s.Layout, s.Paint)
		})
	}, ggui.Sz(200, 100))
	t.Cleanup(p.Close)
	p.Frame()
	for _, step := range []struct {
		to     int
		slides bool
	}{{1, true}, {2, false}, {3, true}, {0, false}, {-1, false}, {1, false}} {
		p.Advance(tabSlideFor)
		p.Frame()
		p.Post(func() { signal.Set(active, step.to) })
		p.Frame()
		if step.to < 0 {
			if s.lineW != 0 {
				t.Errorf("with no active tab lineW = %v, want 0", s.lineW)
			}
			continue
		}
		if _, moving := s.x.At(ggui.FrameTime()); moving != step.slides {
			t.Errorf("to tab %d the underline slides: %v, want %v", step.to, moving, step.slides)
		}
		if !step.slides && s.lineX != s.rects[step.to].Origin.X {
			t.Errorf("at tab %d the underline starts at %v, want %v", step.to, s.lineX, s.rects[step.to].Origin.X)
		}
	}
}
