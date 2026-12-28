package gui

import (
	"fmt"
	"image/color"
	"maps"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/blockview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// iconSVG is a ring of radius r, for icons told apart by their source.
func iconSVG(r int) string {
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><circle cx="12" cy="12" r="%d"/></svg>`, r)
}

// musicPlugin is a plugin with a tab, a stack's panel, and a page with an
// aside, each with an icon of its own name.
func musicPlugin(icons map[string]string) *protocol.PluginInfo {
	return &protocol.PluginInfo{Id: "music", State: protocol.PluginReady, Icons: icons, Blocks: []*protocol.PluginBlock{
		{Name: "plugin:music/badge", Title: "Badge", Icon: "badge-logo", Slots: []string{"right"}},
		{Name: "plugin:music/player", Title: "Player", Icon: "disc-logo", Slots: []string{"tab", "right"}},
		{Name: "plugin:music/page", Title: "Page", Icon: "page-logo", Slots: []string{"sidebar"}, Aside: "plugin:music/queue"},
		{Name: "plugin:music/queue", Title: "Queue", Icon: "queue-logo", Slots: []string{"right"}},
	}}
}

// iconProbe shows build, and drawn says whether what it shows draws the icon
// of source: an icon is parsed only for a widget on screen that asks for it.
func iconProbe(t *testing.T, m *model, build func() ggui.Widget) (p *ggui.Probe, drawn func(source string) bool) {
	t.Helper()
	p = ggui.ProbeBuilder(build, ggui.Sz(600, 300))
	t.Cleanup(p.Close)
	p.Frame()
	return p, func(source string) bool {
		p.Frame()
		return m.plugins.icons[source] != nil
	}
}

func TestShippedIconsFollowTheListingWhereverTheyShow(t *testing.T) {
	stack := &layoutdoc.Node{ID: "details", Kind: layoutdoc.KindStack, Children: []*layoutdoc.Node{{ID: "player", Kind: layoutdoc.KindBlock, Block: "plugin:music/player"}}}
	tab := pluginTabID("plugin:music/player", "")
	for name, tc := range map[string]struct {
		icon  string
		build func(m *model) ggui.Widget
	}{
		"a stack's tab": {"disc-logo", func(m *model) ggui.Widget {
			return stackTabs(m, stack, ggui.State(0), func(int) {}, []string{"Player"}, nil)
		}},
		"an aside's header": {"queue-logo", func(m *model) ggui.Widget {
			signal.Set(m.chrome.SidebarPage, "plugin:music/page")
			return ggui.Remount(activeAsideDerived(m, m.chrome.SidebarPage), func(_ ggui.Build, name string) ggui.Widget {
				return asidePanelView(m, name)
			})
		}},
		"a plugin tab's badge": {"badge-logo", func(m *model) ggui.Widget { return pluginTabView(m, tab) }},
		"a plugin tab's face": {"disc-logo", func(m *model) ggui.Widget {
			return pluginTabFace(m, tab, signal.Peek(m.layout.PluginTabs)[tab], true, true)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			m := newShortcutsTestModel(t)
			show := func(r int) { m.setPlugins([]*protocol.PluginInfo{musicPlugin(map[string]string{tc.icon: iconSVG(r)})}) }
			show(9)
			m.openPluginTab(pluginTab{Block: "plugin:music/player"})
			p, drawn := iconProbe(t, m, func() ggui.Widget { return tc.build(m) })
			if !drawn(iconSVG(9)) {
				t.Fatal("the plugin's icon is not drawn")
			}
			show(5)
			if !drawn(iconSVG(5)) {
				t.Error("an icon changed while it shows is not drawn anew")
			}
			m.setPlugins([]*protocol.PluginInfo{musicPlugin(map[string]string{tc.icon: "<svg"})})
			p.Frame() // what is no icon falls back rather than taking the window down
		})
	}
}

func TestAPluginTabIsNotBuiltAgainForTheRestOfTheListing(t *testing.T) {
	m := newShortcutsTestModel(t)
	icons := map[string]string{"badge-logo": iconSVG(9)}
	show := func(used int64) {
		m.setPlugins([]*protocol.PluginInfo{musicPlugin(maps.Clone(icons)), {Id: "other", StorageUsed: used}})
	}
	show(0)
	m.openPluginTab(pluginTab{Block: "plugin:music/player"})
	tree := &protocol.UiNode{Kind: "text", Text: "as built"}
	m.saveCachedBlockInstance("plugin:music/player", "", "default", blockFeed{Update: &protocol.BlockUpdate{
		Block: "plugin:music/player", Plugin: "music", Instance: "default", State: protocol.PluginReady, Tree: tree,
	}}, blockview.NewForm())
	p, _ := iconProbe(t, m, func() ggui.Widget { return pluginTabView(m, pluginTabID("plugin:music/player", "")) })
	if _, ok := p.FindText("as built"); !ok {
		t.Fatalf("the tab does not show its block:\n%s", p.Semantics())
	}
	tree.Text = "built again" // told to no one, so shown only by a tab built anew
	for i := range 20 {
		show(int64(i + 1))
		p.Frame()
	}
	icons["badge-logo"] = iconSVG(5) // the badge alone is
	show(21)
	p.Frame()
	if _, ok := p.FindText("built again"); ok {
		t.Error("the tab is built again for another plugin's storage, or its badge's icon")
	}
}

func TestAPluginsIconIsItsOwn(t *testing.T) {
	m := newShortcutsTestModel(t)
	m.setPlugins([]*protocol.PluginInfo{
		musicPlugin(map[string]string{"globe": iconSVG(9)}),
		{Id: "other", Blocks: []*protocol.PluginBlock{{Name: "plugin:other/player", Icon: "globe"}}},
	})
	_, drawn := iconProbe(t, m, func() ggui.Widget { return blockIcon(m, "plugin:other/player", 14, nil) })
	if drawn(iconSVG(9)) {
		t.Error("a plugin has another's icon")
	}
	// The plugin's own is drawn for a name a bundled icon has too, and for one
	// a tab was opened with and no block declares.
	_, drawn = iconProbe(t, m, func() ggui.Widget { return namedBlockIcon(m, "plugin:music/player", "globe", 14, nil) })
	if !drawn(iconSVG(9)) {
		t.Error("the plugin's own icon is not drawn for a tab opened with it")
	}
}

func TestAnOpenTabFollowsItsBlocksIconName(t *testing.T) {
	m := newShortcutsTestModel(t)
	plugin := musicPlugin(map[string]string{"disc-logo": iconSVG(9), "new-logo": iconSVG(5)})
	m.setPlugins([]*protocol.PluginInfo{plugin})
	m.openPluginTab(pluginTab{Block: "plugin:music/player"})
	tab := pluginTabID("plugin:music/player", "")
	_, drawn := iconProbe(t, m, func() ggui.Widget {
		return pluginTabFace(m, tab, signal.Peek(m.layout.PluginTabs)[tab], true, true)
	})
	if !drawn(iconSVG(9)) || drawn(iconSVG(5)) {
		t.Fatal("the tab does not start with its block's icon")
	}
	renamed := musicPlugin(plugin.Icons)
	renamed.Blocks[1].Icon = "new-logo"
	m.setPlugins([]*protocol.PluginInfo{renamed})
	if !drawn(iconSVG(5)) {
		t.Error("the open tab keeps the icon its block no longer names")
	}
}

func TestParsedIconsAreThoseListed(t *testing.T) {
	m := newShortcutsTestModel(t)
	show := func(r int) {
		m.setPlugins([]*protocol.PluginInfo{musicPlugin(map[string]string{"disc-logo": iconSVG(r)})})
	}
	show(1)
	p, drawn := iconProbe(t, m, func() ggui.Widget { return blockIcon(m, "plugin:music/player", 14, nil) })
	for r := range 100 {
		show(r + 1)
		p.Frame()
	}
	if n := len(m.plugins.icons); n != 1 || !drawn(iconSVG(100)) {
		t.Errorf("%d parsed icons are kept of a plugin that ships one", n)
	}
	m.leaveWorkspace()
	if n := len(m.plugins.icons); n != 0 {
		t.Errorf("%d parsed icons outlive the daemon they came from", n)
	}
}

func TestAStackTabKeepsNoRoomForAnIconTurnedOff(t *testing.T) {
	stack := &layoutdoc.Node{ID: "details", Kind: layoutdoc.KindStack, Children: []*layoutdoc.Node{{ID: "player", Kind: layoutdoc.KindBlock, Block: "plugin:music/player"}}}
	m := newShortcutsTestModel(t)
	show := func(icon string) {
		p := musicPlugin(map[string]string{"disc-logo": iconSVG(9), noIcon: iconSVG(5)})
		p.Blocks[1].Icon = icon
		m.setPlugins([]*protocol.PluginInfo{p})
	}
	show("disc-logo")
	p, drawn := iconProbe(t, m, func() ggui.Widget {
		return stackTabs(m, stack, ggui.State(0), func(int) {}, []string{"Player"}, nil)
	})
	width := func() float64 {
		p.Frame()
		n, ok := p.Find("Player")
		if !ok {
			t.Fatal("the tab is not shown")
		}
		return n.Rect.Size.W
	}
	with := width()
	show(noIcon)
	if got := with - width(); got != 17 {
		t.Errorf("the tab is %v narrower without its icon, want the icon's 12 and its gap's 5", got)
	}
	if drawn(iconSVG(5)) {
		t.Error("an icon turned off is drawn")
	}
}

func TestAnAsidesHeaderKeepsNoRoomForAnIconTurnedOff(t *testing.T) {
	m := newShortcutsTestModel(t)
	show := func(icon string) {
		p := musicPlugin(map[string]string{"queue-logo": iconSVG(9), noIcon: iconSVG(5)})
		p.Blocks[3].Icon = icon
		m.setPlugins([]*protocol.PluginInfo{p})
	}
	show("queue-logo")
	signal.Set(m.chrome.SidebarPage, "plugin:music/page")
	p, drawn := iconProbe(t, m, func() ggui.Widget { return asidePanelView(m, "plugin:music/queue") })
	title := func() ggui.Rect {
		t.Helper()
		p.Frame()
		n, ok := p.FindText("Queue")
		if !ok {
			t.Fatal("the header is not shown")
		}
		return n.Rect
	}
	with := title()
	show(noIcon)
	without := title()
	if got := with.Origin.X - without.Origin.X; got != 20 {
		t.Errorf("the title is %v further left without the icon, want the icon's 14 and its gap's 6", got)
	}
	if without.Origin.Y != with.Origin.Y {
		t.Errorf("the title went from %v down to %v", with.Origin.Y, without.Origin.Y)
	}
	if drawn(iconSVG(5)) {
		t.Error("an icon turned off is drawn")
	}
	show("queue-logo")
	if got := title(); got != with {
		t.Errorf("with the icon back the title is at %v, want %v", got, with)
	}
}

func TestAPluginsBadgeSkipsABlockWithoutAnIcon(t *testing.T) {
	m := newShortcutsTestModel(t)
	pl := musicPlugin(map[string]string{"disc-logo": iconSVG(9), noIcon: iconSVG(5)})
	pl.Blocks[0].Icon = noIcon
	m.setPlugins([]*protocol.PluginInfo{pl})
	_, drawn := iconProbe(t, m, func() ggui.Widget { return pluginBadgeIcon(m, "music", 14, color.NRGBA{A: 255}) })
	if !drawn(iconSVG(9)) || drawn(iconSVG(5)) {
		t.Error("the badge is not the next block's icon")
	}
}
