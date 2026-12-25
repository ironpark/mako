package gui

import (
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/blockview"
	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/uiblock"
)

// A block's web view is one native view: open both as the sidebar page and in
// a panel, only the page draws it, and showing the panel closes the page.
func TestBlockBrowserShowsInOnePlace(t *testing.T) {
	i18n.Set("en")
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }
	const block, library = "plugin:music/player", "plugin:music/library"
	list := func(slots ...string) []*protocol.PluginInfo {
		return []*protocol.PluginInfo{{Id: "music", State: protocol.PluginRunning, Blocks: []*protocol.PluginBlock{
			{Name: block, Slots: slots},
			{Name: library, Slots: []string{"sidebar"}, Aside: block},
		}}}
	}
	signal.Set(m.plugins.List, list("sidebar", "right-stack"))
	tree, err := uiblock.Read([]byte(`{"kind": "column", "children": [
		{"kind": "browser", "key": "view", "url": "http://localhost:4173", "height": 380}]}`))
	if err != nil {
		t.Fatal(err)
	}
	probe := func(panel bool) func() string {
		v := blockview.NewTreeView(guiBlockHost{m: m, panel: panel}, block, "", blockview.NewForm(), tree.Root)
		p := ggui.NewProbe(v.Node(tree.Root, false), ggui.Sz(700, 560))
		t.Cleanup(p.Close)
		return func() string { p.Frame(); return p.Semantics().String() }
	}
	t.Cleanup(m.shutdown)
	panel, page := probe(true), probe(false)
	const web, note = `textfield "Address"`, "Show here"

	if s := panel(); !strings.Contains(s, web) || strings.Contains(s, note) {
		t.Fatalf("a panel alone does not draw the web view:\n%s", s)
	}
	m.openSidebarPage(block)
	if s := panel(); strings.Contains(s, web) || !strings.Contains(s, note) {
		t.Fatalf("the panel still draws the web view the page has:\n%s", s)
	}
	if s := page(); !strings.Contains(s, web) {
		t.Fatalf("the page does not draw the web view:\n%s", s)
	}
	m.revealBlock("plugin:other/block")
	if got := signal.Peek(m.chrome.SidebarPage); got != block {
		t.Fatalf("showing another block left SidebarPage = %q", got)
	}
	m.revealBlock(block)
	if got := signal.Peek(m.chrome.SidebarPage); got != "" {
		t.Fatalf("showing the panel left SidebarPage = %q", got)
	}
	if s := panel(); !strings.Contains(s, web) {
		t.Fatalf("the panel did not get the web view back:\n%s", s)
	}

	// The aside of the page open has the view just as the page would.
	m.openSidebarPage(library)
	if s := panel(); strings.Contains(s, web) || !strings.Contains(s, note) {
		t.Fatalf("the panel still draws the web view the aside has:\n%s", s)
	}
	m.revealBlock(block)
	if s := panel(); !strings.Contains(s, web) {
		t.Fatalf("the panel did not get the web view back from the aside:\n%s", s)
	}

	// A page its plugin no longer has is not shown, so it has no view.
	m.openSidebarPage(block)
	signal.Set(m.plugins.List, list("right-stack"))
	if s := panel(); !strings.Contains(s, web) {
		t.Fatalf("a page not shown keeps the web view from the panel:\n%s", s)
	}
}

// Leaving a page takes it down with the same frame that gives its web view to
// the panel: one still fading out would draw the view in both.
func TestSidebarPageLeavesAtOnce(t *testing.T) {
	i18n.Set("en")
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(m.shutdown)
	signal.Set(m.plugins.List, []*protocol.PluginInfo{sidebarAndTabPlugin(protocol.PluginRunning)})
	const block = "plugin:acme-tools/explorer"
	m.openSidebarPage(block)
	p := ggui.ProbeBuilder(func() ggui.Widget { return workspaceCenterView(m) }, ggui.Sz(700, 560))
	t.Cleanup(p.Close)
	p.Frame()
	if s := p.Semantics().String(); !strings.Contains(s, "Starting…") {
		t.Fatalf("the page is not shown:\n%s", s)
	}
	m.revealBlock(block)
	p.Frame()
	// One fading out is out of the semantics already, but still mounted.
	left := p.LiveComputations()
	p.Advance(time.Second)
	p.Frame()
	if settled := p.LiveComputations(); left != settled {
		t.Fatalf("%d computations a frame after leaving the page, %d once settled: it is still mounted", left, settled)
	}
}
