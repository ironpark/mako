package blockview

import (
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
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
