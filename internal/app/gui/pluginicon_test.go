package gui

import (
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/wire/protocol"
)

const ringSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/></svg>`

// A plugin's icon is its own alone, wins over a bundled one of its name, and
// follows the plugin's listing while the tab is open.
func TestPluginTabsDrawTheIconThePluginShips(t *testing.T) {
	m := newShortcutsTestModel(t)
	list := func(svg string) {
		m.setPlugins([]*protocol.PluginInfo{
			{Id: "music", Icons: map[string]string{"disc-logo": svg, "globe": svg},
				Blocks: []*protocol.PluginBlock{{Name: "plugin:music/player", Title: "Player", Icon: "disc-logo"}}},
			{Id: "other", Blocks: []*protocol.PluginBlock{{Name: "plugin:other/player", Title: "Other", Icon: "disc-logo"}}},
		})
	}
	list(ringSVG)
	ring := shippedSVG(m, "music", "disc-logo")
	if ring == nil {
		t.Fatal("the plugin's icon is not found")
	}
	if shippedSVG(m, "music", "globe") != ring {
		t.Error("a bundled icon wins over the plugin's own of the same name")
	}
	if shippedSVG(m, "other", "disc-logo") != nil {
		t.Error("a plugin has another's icon")
	}

	draws := 0
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			draws++
			return blockIcon(m, "plugin:music/player", "disc-logo")
		})
	}, ggui.Sz(40, 40))
	defer p.Close()
	p.Frame()
	before := draws
	list(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><path d="M4 4h16v16H4z"/></svg>`)
	p.Frame()
	if draws == before {
		t.Error("a new icon is not drawn while its tab is open")
	}

	// What is no icon falls back rather than taking the window down.
	for _, bad := range []string{"", "<svg", "not an icon", `<svg xmlns="http://www.w3.org/2000/svg"/>`} {
		list(bad)
		if shippedSVG(m, "music", "disc-logo") != nil {
			t.Errorf("%q passes for an icon", bad)
		}
		p.Frame()
	}
}
