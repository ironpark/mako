package gui

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func sidebarPlugin(id, title string) *protocol.PluginInfo {
	return &protocol.PluginInfo{Id: id, State: protocol.PluginRunning, Blocks: []*protocol.PluginBlock{
		{Name: "plugin:" + id + "/main", Title: title, Slots: []string{"sidebar"}},
	}}
}

// A page dragged in the sidebar moves among all of them, Needs you
// included, without opening, and the order outlives a plugin turned off.
func TestSidebarPagesDragIntoOrder(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	a, b := sidebarPlugin("a", "Alpha"), sidebarPlugin("b", "Beta")
	m.setPlugins([]*protocol.PluginInfo{a, b})
	p := ggui.ProbeBuilder(func() ggui.Widget { return sidebarPluginMenu(m, m.chrome.SidebarPage) }, ggui.Sz(272, 200))
	defer p.Close()
	for range 3 {
		p.Frame()
	}
	at := func(name string) ggui.Point {
		t.Helper()
		f, ok := p.Semantics().Find(ggui.RoleButton, name)
		if !ok {
			t.Fatalf("no %s row:\n%s", name, p.Semantics().String())
		}
		return f.Rect.Center()
	}
	from, to := at("Beta"), at(T("Needs you")).Add(ggui.Pt(0, -12))
	p.Press(from)
	for i := 1; i <= 8; i++ {
		p.Move(ggui.Pt(from.X, from.Y+(to.Y-from.Y)*float64(i)/8))
		p.Frame()
	}
	p.Release(to)
	p.Frame()
	p.Frame()

	const inbox, alpha, beta = sidebarPageInbox, "plugin:a/main", "plugin:b/main"
	shown := func() []string { return signal.Peek(sidebarOrder(m)) }
	if got := shown(); !slices.Equal(got, []string{beta, inbox, alpha}) {
		t.Fatalf("after dragging Beta to the top: %v", got)
	}
	if got := signal.Peek(m.chrome.SidebarPage); got != "" {
		t.Fatalf("the drag opened %q", got)
	}

	m.setPlugins([]*protocol.PluginInfo{a})
	signal.Set(sidebarOrder(m), []string{alpha, inbox})
	m.setPlugins([]*protocol.PluginInfo{a, b})
	if got := shown(); !slices.Equal(got, []string{beta, alpha, inbox}) {
		t.Fatalf("Beta turned back on: %v", got)
	}
}

// sidebarMenuProbe draws the menu of plugins' pages named titles, after
// Needs you.
func sidebarMenuProbe(t *testing.T, titles ...string) (*model, *ggui.Probe, func(n int)) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	show := func(n int) {
		var list []*protocol.PluginInfo
		for _, title := range titles[:n] {
			list = append(list, sidebarPlugin(title, title))
		}
		m.setPlugins(list)
	}
	show(len(titles))
	p := ggui.ProbeBuilder(func() ggui.Widget { return sidebarPluginMenu(m, m.chrome.SidebarPage) }, ggui.Sz(272, 400))
	t.Cleanup(p.Close)
	for range 3 {
		p.Frame()
	}
	return m, p, show
}

// The menu scrolls from its sixth row on, whichever way the count crosses,
// including fresh mounts starting at <=5 rows and growing past 5.
func TestSidebarPagesCrossIntoScrolling(t *testing.T) {
	titles := []string{"P1", "P2", "P3", "P4", "P5", "P6", "P7"}
	for _, start := range []int{0, 4, 7} {
		t.Run(fmt.Sprintf("start-%d", start), func(t *testing.T) {
			t.Setenv("MAKO_HOME", t.TempDir())
			m := newModel(config.Default(), "")
			show := func(n int) {
				var list []*protocol.PluginInfo
				for _, title := range titles[:n] {
					list = append(list, sidebarPlugin(title, title))
				}
				m.setPlugins(list)
			}
			show(start)
			p := ggui.ProbeBuilder(func() ggui.Widget { return sidebarPluginMenu(m, m.chrome.SidebarPage) }, ggui.Sz(272, 400))
			t.Cleanup(p.Close)
			for range 3 {
				p.Frame()
			}
			for _, n := range []int{5, 4, 5, 7, 1, 6, 0, 5} {
				show(n)
				for range 3 {
					p.Frame()
				}
				if got := len(p.FindAll(ggui.RoleButton)); got < min(n+1, 5) {
					t.Fatalf("start %d -> %d pages show %d rows:\n%s", start, n, got, p.Semantics().String())
				}
			}
		})
	}
}

// Rows as tall as each other still go last, dragged past the end.
func TestSidebarPageDragsToTheEnd(t *testing.T) {
	for _, titles := range [][]string{{"Alpha"}, {"Alpha", "Beta"}} {
		m, p, _ := sidebarMenuProbe(t, titles...)
		row := func(name string) ggui.Point {
			f, ok := p.Semantics().Find(ggui.RoleButton, name)
			if !ok {
				t.Fatalf("no %s row", name)
			}
			return f.Rect.Center()
		}
		first := signal.Peek(sidebarOrder(m))
		dragRow(t, p, row(T("Needs you")), row(titles[len(titles)-1]).Add(ggui.Pt(0, 30)))
		if got, want := signal.Peek(sidebarOrder(m)), append(slices.Clone(first[1:]), first[0]); !slices.Equal(got, want) {
			t.Fatalf("dragged to the end of %v: %v", first, got)
		}
	}
}

// The divider under a menu that scrolls drags to give the pages more room,
// no more than they fill, and leaves the projects and agents theirs.
func TestSidebarMenuDragsTaller(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(m.shutdown)
	var list []*protocol.PluginInfo
	for i := range 9 {
		id := fmt.Sprintf("p%d", i)
		list = append(list, sidebarPlugin(id, id))
	}
	m.setPlugins(list)
	probe := func(h float64) (*ggui.Probe, func() float64) {
		p := ggui.ProbeBuilder(func() ggui.Widget { return sidebar(m) }, ggui.Sz(272, h))
		t.Cleanup(p.Close)
		menu := func() float64 {
			for range 3 {
				p.Frame()
			}
			f, ok := p.Semantics().Find(ggui.RoleButton, T("Needs you"))
			if !ok {
				t.Fatalf("no menu:\n%s", p.Semantics().String())
			}
			// The divider is the first place under the menu to set the resize cursor.
			for y := f.Rect.Origin.Y; y < h; y++ {
				if p.Move(ggui.Pt(136, y)); p.Cursor() == ggui.CursorShapeNSResize {
					return y
				}
			}
			t.Fatal("no divider under the menu")
			return 0
		}
		return p, menu
	}
	p, divider := probe(1000)
	drag := func(by float64) {
		from := ggui.Pt(136, divider()+3)
		p.Press(from)
		p.Move(from.Add(ggui.Pt(0, by)))
		p.Frame()
		p.Release(from.Add(ggui.Pt(0, by)))
	}
	start := divider()
	drag(60)
	if got := divider() - start; got != 60 {
		t.Fatalf("dragged 60 down, the divider moved %v", got)
	}
	if got := signal.Peek(m.Prefs).SidebarMenu; got != sidebarMenu+60 {
		t.Fatalf("kept %v, want %v", got, sidebarMenu+60)
	}
	drag(600)
	full := divider()
	drag(-40)
	if got := full - divider(); got != 40 {
		t.Fatalf("dragged 40 up from the pages' full height, the divider moved %v", got)
	}
	drag(600)
	_, short := probe(560)
	if at := short(); at >= full || 560-at < minSidebarSplit+minSidebarAgents {
		t.Fatalf("in a short window the divider is at %v, of %v in a tall one", at, full)
	}
	drag(-600)
	if got := signal.Peek(m.Prefs).SidebarMenu; got != minSidebarMenu {
		t.Fatalf("dragged shut, kept %v, want %v", got, minSidebarMenu)
	}
}

// The pages stay as tall as dragged while the sidebar's colour eases to
// another space's.
func TestSidebarMenuKeepsItsHeightAcrossSpaces(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(m.shutdown)
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1280, 900))
	t.Cleanup(p.Close)
	p.Setup(func() { m.post = p.Post; setup(m) })
	run := func() {
		for range 12 {
			p.Advance(40 * time.Millisecond)
			p.Frame()
		}
	}
	run()
	m.newSpace("a")
	m.newSpace("b")
	m.updateSpaces(func(s []space) []space { s[0].Color, s[1].Color = "green", "purple"; return s })
	m.setSpace(1)
	var list []*protocol.PluginInfo
	for i := range 9 {
		id := fmt.Sprintf("p%d", i)
		list = append(list, sidebarPlugin(id, id))
	}
	m.setPlugins(list)
	run()
	// The row the menu's end cuts off shows more of itself in a taller one.
	cut := func() float64 {
		t.Helper()
		f, ok := p.Semantics().Find(ggui.RoleButton, "p4")
		if !ok {
			t.Fatal("no p4 row")
		}
		return f.Rect.Size.H
	}
	before := cut()
	signal.Set(m.chrome.SidebarMenu, sidebarMenu+30)
	run()
	want := cut()
	if want <= before {
		t.Fatalf("the taller menu shows %v of p4, the shorter %v", want, before)
	}
	for _, i := range []int{2, 1} {
		m.setSpace(i)
		run()
		if got := cut(); got != want {
			t.Fatalf("in space %d the menu shows %v of p4, want %v", i, got, want)
		}
	}
}

// sizedWash is a wash that keeps the size it is painted at.
type sizedWash struct{ painted ggui.Size }

func (w *sizedWash) Layout(c ggui.Constraints, _ ggui.Env) ggui.Size { return ggui.Sz(c.MinW, c.MinH) }
func (w *sizedWash) Paint(_ *ggui.Canvas, r ggui.Rect)               { w.painted = r.Size }

// The wash fills the sidebar, though it holds nothing itself.
func TestSidebarWashFillsTheSidebar(t *testing.T) {
	wash := &sizedWash{}
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return washedSidebar(surface.Widget(wash), widget.EmptyBox())
	}, ggui.Sz(272, 900))
	defer p.Close()
	p.Frame()
	if want := ggui.Sz(272, 900); wash.painted != want {
		t.Fatalf("the wash is %v, want %v", wash.painted, want)
	}
}
