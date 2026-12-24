package gui

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/dev/zed"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Settings ▸ Add-ons is what can be added to mako, whichever store it is
// from: the plugins of the daemon's registries (pluginstore.go), and Zed's
// extensions, for the languages they give the editor and the MCP servers
// they give agents (extensions.go). One tab has those installed, one looks
// for more in every store at once, and one has the registries.

// addonSearch is what is looked for in the stores.
type addonSearch struct {
	Query *ggui.StateValue[string]
	Kind  *ggui.StateValue[string] // of addonKinds
}

func newAddonSearch() *addonSearch {
	return &addonSearch{Query: ggui.State(""), Kind: ggui.State("")}
}

// pluginKind is the kind of mako's own plugins.
const pluginKind = "plugins"

// addonKinds are the kinds the stores' lists can be narrowed to: every
// one, mako's plugins, or what Zed's store says an extension provides.
var addonKinds = []struct{ ID, Label string }{
	{"", "All"},
	{pluginKind, "Plugins"},
	{"context-servers", "MCP servers"},
	{"languages", "Languages"},
}

// addonSearchDelay is how long typing pauses before the stores are asked.
const addonSearchDelay = 300 * time.Millisecond

// installedAddons is what is installed: the daemon's plugins, and the
// extensions.
func installedAddons(m *model) ggui.Widget {
	return page(
		secretsNote(m),
		addonErrors(m),
		section(T("Plugins"), pluginList(m), syncLink(m, m.settings.PluginSync)),
		section(T("MCP servers & languages"), installedExtensions(m)),
	)
}

// installedExtensions is the extensions installed, a card each. The store
// is asked for what it has of them, to offer their updates.
func installedExtensions(m *model) ggui.Widget {
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		if len(read.Get(m.ext.Installed)) > 0 && signal.Peek(m.ext.Results).unasked() {
			m.searchExtensions("")
		}
		return nil
	})
	cards := ggui.Derived(func(read ggui.Read) []extCard {
		return installedCards(read.Get(m.ext.Results), read.Get(m.ext.Installed))
	}).WithEqual(func(a, b []extCard) bool { return deepEqual(a, b) })
	return ggui.View(cards, func(cards []extCard) ggui.Widget {
		if len(cards) == 0 {
			browse := func(turn ggui.UI) {
				turn.Set(m.addons.Kind, "")
				m.settings.show(addonStoresSection, "")
			}
			return card(widget.Box(widget.Row(
				widget.Expanded(muted(widget.Text(T("None installed. Go, Rust, Python, TypeScript and the other languages Zed builds in come with mako.")).Size(12.5))),
				ui.Button(T("Browse…"), browse).Outline().Name(T("Browse add-ons")),
			).Gap(16).Align(widget.AlignCenter)).Pad(12, 16))
		}
		out := make([]ggui.Widget, len(cards))
		for i, c := range cards {
			var setup func(extCard) ggui.Widget
			if len(c.ContextServers) > 0 {
				setup = func(c extCard) ggui.Widget { return extensionServers(m, c) }
			}
			out[i] = extensionCard(m, c, setup)
		}
		return widget.Column(out...).Gap(12).Stretch()
	})
}

// extensionServers is the settings of the MCP servers of an extension.
func extensionServers(m *model, c extCard) ggui.Widget {
	cards := []ggui.Widget{muted(widget.Text(T("Sessions on this node of agents that take MCP servers get these servers. Their settings, such as keys, stay in this node's config.json.")).Size(12.5))}
	for _, s := range c.ContextServers {
		cards = append(cards, mcpServerCard(m, s, c.Name))
	}
	return widget.Column(cards...).Gap(10).Stretch()
}

// browseAddons is the search over every store, and what each has.
func browseAddons(m *model) ggui.Widget {
	stores := ggui.Reactive(func() ggui.Widget {
		kind := signal.Get(m.addons.Kind)
		var found []ggui.Widget
		if m.hasStore() && (kind == "" || kind == pluginKind) {
			found = append(found, section(T("Plugins"), storeResults(m)))
		}
		if kind != pluginKind {
			found = append(found, section(T("MCP servers & languages"), extensionResults(m, kind)))
		}
		return widget.Column(found...).Gap(pageGap).Stretch()
	})
	return page(widget.Column(addonsHeader(m), addonErrors(m)).Gap(10).Stretch(), stores)
}

// addonsHeader is the search over the stores and the kinds under it. The
// stores are first asked as it shows, and then as typing pauses.
func addonsHeader(m *model) ggui.Widget {
	hasStore := signal.Derived(m.hasStore)
	askPlugins := func(q string) bool {
		r := signal.Peek(m.store.Results)
		return m.storeOpen() && (r.unasked() || r.Query != q)
	}
	askExtensions := func(q string) bool {
		r := signal.Peek(m.ext.Results)
		return r.unasked() || r.Query != q
	}
	ask := func(q string) {
		q = strings.TrimSpace(q)
		if askPlugins(q) {
			m.searchStore(q)
		}
		if askExtensions(q) {
			m.searchExtensions(q)
		}
	}
	first := true
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		read.Get(hasStore) // the daemon may be reached, or updated, meanwhile
		q := strings.TrimSpace(read.Get(m.addons.Query))
		if first {
			first = false
			ask(q)
		}
		if !askPlugins(q) && !askExtensions(q) {
			return nil
		}
		pending := time.AfterFunc(addonSearchDelay, func() {
			m.post(func() {
				if strings.TrimSpace(signal.Peek(m.addons.Query)) == q {
					ask(q)
				}
			})
		})
		return func() { pending.Stop() }
	})
	search := widget.Box(widget.Row(
		icon("search").Size(15).Color(skin.Muted),
		widget.Expanded(widget.TextInput(m.addons.Query).Placeholder(T("Search plugins, MCP servers and languages…")).Name(T("Search add-ons")).
			Style(ggui.TextStyle{Size: 13.5}).OnSubmit(ask)),
	).Gap(8).Align(widget.AlignCenter)).Pad(8, 12).Border(1, skin.Border).Radius(8).Fill(skin.Surface0)
	show := ggui.View(hasStore, func(hasStore bool) ggui.Widget {
		kinds := make([]string, 0, len(addonKinds))
		label := map[string]string{}
		for _, k := range addonKinds {
			if k.ID != pluginKind || hasStore {
				kinds = append(kinds, k.ID)
				label[k.ID] = k.Label
			}
		}
		return segmented(ui.ToggleGroup[string](m.addons.Kind).Options(kinds).Format(func(id string) string { return T(label[id]) }).Name(T("Kind of add-on")))
	})
	return widget.Responsive(620,
		widget.Row(widget.Expanded(search), show).Gap(10).Align(widget.AlignCenter),
		widget.Column(search, show).Gap(8).Stretch(),
	)
}

// addonErrors is why an add-on could not be installed, updated or removed.
func addonErrors(m *model) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		var lines []ggui.Widget
		for _, e := range []string{signal.Get(m.store.Err), signal.Get(m.ext.Err)} {
			if e != "" {
				lines = append(lines, warnLine("shield-alert", uitheme.Destructive, e))
			}
		}
		if len(lines) == 0 {
			return widget.EmptyBox()
		}
		return widget.Column(lines...).Gap(6).Stretch()
	})
}

// addonSources is where add-ons come from: the registries, and Zed's store.
func addonSources(m *model) ggui.Widget {
	m.loadRegistries()
	return page(
		section(T("Plugin registries"), registryList(m)),
		section(T("MCP servers & languages"), card(
			row(T("Zed's extension store"), T("MCP servers for the agents and languages for the editor."), muted(widget.Text(T("comes with mako")).Size(12.5))),
		)),
	)
}

// installedCards are the extensions installed, by name, each with what the
// store last listed of it: a version newer than its own among it.
func installedCards(r extSearch, installed []zed.Extension) []extCard {
	out := make([]extCard, 0, len(installed))
	for _, e := range installed {
		c := installedCard(e)
		if i := slices.IndexFunc(r.Listings, func(l zed.Listing) bool { return l.ID == e.ID }); i >= 0 {
			c = listedCard(r.Listings[i])
			c.Installed, c.ContextServers = e.Version, e.ContextServerIDs()
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b extCard) int {
		return cmp.Or(strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), strings.Compare(a.ID, b.ID))
	})
	return out
}

// storeCards are the extensions of a kind the store listed, or of every
// kind, the most downloaded first.
func storeCards(r extSearch, installed []zed.Extension, kind string) []extCard {
	var out []extCard
	for _, l := range r.Listings {
		// Cut to length only once picked: cut first, the kinds downloaded
		// less, MCP servers among them, would hardly show at all.
		if len(out) == maxListings {
			break
		}
		if kind != "" && !slices.Contains(l.Provides, kind) && !(kind == "languages" && slices.Contains(l.Provides, "grammars")) {
			continue
		}
		c := listedCard(l)
		if i := slices.IndexFunc(installed, func(e zed.Extension) bool { return e.ID == l.ID }); i >= 0 {
			c.Installed, c.ContextServers = installed[i].Version, installed[i].ContextServerIDs()
		}
		out = append(out, c)
	}
	return out
}

// pluginList is the daemon's plugins, a card each.
func pluginList(m *model) ggui.Widget {
	return ggui.View(m.plugins.List, func(list []*protocol.PluginInfo) ggui.Widget {
		if len(list) == 0 {
			return noteCard(T("No plugins are in this node's plugins folder."))
		}
		cards := make([]ggui.Widget, len(list))
		for i, p := range list {
			cards[i] = pluginCard(m, p)
		}
		return widget.Column(cards...).Gap(12).Stretch()
	})
}
