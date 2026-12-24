package gui

import (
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
