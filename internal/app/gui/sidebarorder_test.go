package gui

import (
	"fmt"
	"slices"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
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
