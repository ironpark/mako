package gui

import (
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/dev/zed"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Browse lists what every store found, narrowed to a kind, and a daemon
// too old to keep registries is offered nothing of them.
func TestBrowseAddonsAcrossTheStores(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }
	daemon := func(revision int64) {
		signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n1", Revision: revision}})
	}
	daemon(protocol.RevisionPluginStore)
	// As after a search, so that no store is asked.
	signal.Set(m.addons.Query, "p")
	signal.Set(m.store.Results, storeSearch{Query: "p", Listings: []*protocol.PluginListing{{Id: "okf", Name: "Pages", Version: "0.3.0", Registry: "https://example.com/r"}}})
	signal.Set(m.ext.Results, extSearch{Query: "p", Listings: []zed.Listing{
		{ID: "pg", Name: "Postgres", Version: "1.4.0", Provides: []string{"context-servers"}},
		{ID: "php", Name: "PHP", Version: "0.3.1", Provides: []string{"languages"}},
	}})
	signal.Set(m.settings.Page, "settings")
	signal.Set(m.settings.Section, addonStoresSection)
	p := ggui.ProbeBuilder(func() ggui.Widget { return window(m) }, ggui.Sz(1440, 900))
	t.Cleanup(p.Close)
	check := func(when string, want map[string]bool) {
		t.Helper()
		for range 3 {
			p.Frame()
		}
		for text, there := range want {
			if _, ok := p.Semantics().Find(ggui.RoleText, text); ok != there {
				t.Errorf("%s: %q shows %v, want %v", when, text, ok, there)
			}
		}
	}
	check("every kind", map[string]bool{"Pages": true, "Postgres": true, "PHP": true})
	p.Tap(T("MCP servers"))
	check("MCP servers", map[string]bool{"Pages": false, "Postgres": true, "PHP": false})
	p.Tap(T("Languages"))
	check("languages", map[string]bool{"Pages": false, "Postgres": false, "PHP": true})
	signal.Set(m.addons.Kind, pluginKind)
	check("plugins", map[string]bool{"Pages": true, "Postgres": false, "PHP": false})

	signal.Set(m.addons.Kind, "")
	daemon(protocol.RevisionPluginStore - 1)
	check("an older daemon", map[string]bool{"Pages": false, "Postgres": true, "PHP": true})
	if settingsShown(m)[addonSourcesSection] {
		t.Error("an older daemon's registries are listed")
	}
}
