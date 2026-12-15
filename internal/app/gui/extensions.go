package gui

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/dev/zed"
)

// Settings ▸ Extensions installs Zed extensions from Zed's store, for the
// languages they give the editor and the MCP servers they give agents.

// extSearch is the store's answer to a search.
type extSearch struct {
	Query    string
	Listings []zed.Listing
	Err      string
	Loading  bool
}

// searchExtensions asks the store for the extensions matching query.
func (m *model) searchExtensions(query string) {
	query = strings.TrimSpace(query)
	signal.Set(m.ext.Results, extSearch{Query: query, Listings: signal.Peek(m.ext.Results).Listings, Loading: true})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		found, err := extensionStore().Search(ctx, query)
		m.post(func() {
			if signal.Peek(m.ext.Results).Query != query {
				return // another search went out meanwhile
			}
			r := extSearch{Query: query, Listings: found}
			if err != nil {
				r.Err = err.Error()
			}
			signal.Set(m.ext.Results, r)
		})
	}()
}

// setExtBusy marks an extension as being installed or removed, or done.
func (m *model) setExtBusy(id string, busy bool) {
	next := maps.Clone(signal.Peek(m.ext.Busy))
	if busy {
		next[id] = true
	} else {
		delete(next, id)
	}
	signal.Set(m.ext.Busy, next)
}

// installExtension downloads an extension and highlights with it.
func (m *model) installExtension(id string) {
	m.setExtBusy(id, true)
	signal.Set(m.ext.Err, "")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_, err := extensionStore().Install(ctx, id)
		m.post(func() {
			m.setExtBusy(id, false)
			if err != nil {
				signal.Set(m.ext.Err, err.Error())
			}
			m.loadExtensions()
		})
	}()
}

// uninstallExtension removes an extension.
func (m *model) uninstallExtension(id string) {
	if err := extensionStore().Uninstall(id); err != nil {
		signal.Set(m.ext.Err, err.Error())
	}
	m.loadExtensions()
}

// maxListings is how many of the store's extensions the page lists.
const maxListings = 40

// Which extensions the list shows: all of them, those installed or those
// not, and of every kind or one.
const (
	extShowAll       = "all"
	extShowInstalled = "installed"
	extShowAvailable = "available"
)

// extKinds are the kinds the list can be narrowed to, by what the store
// says an extension provides.
var extKinds = []struct{ Provides, Label string }{
	{"", "All"},
	{"languages", "Languages"},
	{"context-servers", "MCP Servers"},
}

// providesLabels name what an extension provides, as its badges show.
var providesLabels = map[string]string{
	"languages":        "Languages",
	"grammars":         "Grammars",
	"language-servers": "Language Servers",
	"context-servers":  "MCP Servers",
	"themes":           "Themes",
	"icon-themes":      "Icon Themes",
	"debug-adapters":   "Debug Adapters",
	"snippets":         "Snippets",
	"slash-commands":   "Slash Commands",
}

// extCard is an extension as the list shows it: the store's listing, an
// installed one's manifest, or both.
type extCard struct {
	ID, Name, Version, Description, Repository string
	Authors, Provides                          []string
	Downloads                                  int
	Installed                                  string // the version installed, "" for none
	ContextServers                             []string
}

// installedCard is an installed extension as a card, for when the store
// has not listed it.
func installedCard(e zed.Extension) extCard {
	var provides []string
	if len(e.Languages) > 0 || len(e.Grammars) > 0 {
		provides = append(provides, "languages")
	}
	if len(e.Grammars) > 0 {
		provides = append(provides, "grammars")
	}
	if len(e.LanguageServers) > 0 {
		provides = append(provides, "language-servers")
	}
	if len(e.ContextServers) > 0 {
		provides = append(provides, "context-servers")
	}
	return extCard{ID: e.ID, Name: e.Name, Version: e.Version, Description: e.Description, Repository: e.Repository,
		Authors: e.Authors, Provides: provides, Installed: e.Version, ContextServers: e.ContextServerIDs()}
}

// extCards are the extensions the list shows for what is searched and
// the filters picked: the store's, most downloaded first, after those
// installed it has not listed.
func extCards(r extSearch, installed []zed.Extension, show, kind string) []extCard {
	have := map[string]zed.Extension{}
	for _, e := range installed {
		have[e.ID] = e
	}
	// The filters pick from all the store listed, and then the most
	// downloaded of what they keep are shown: capped first, the kinds
	// downloaded less, MCP servers among them, would hardly show at all.
	hidden := func(c extCard) bool {
		switch {
		case show == extShowInstalled && c.Installed == "", show == extShowAvailable && c.Installed != "":
			return true
		case kind != "" && !slices.Contains(c.Provides, kind) && !(kind == "languages" && slices.Contains(c.Provides, "grammars")):
			return true
		}
		return false
	}
	listed := map[string]bool{}
	var store []extCard
	for _, l := range r.Listings {
		c := extCard{ID: l.ID, Name: l.Name, Version: l.Version, Description: l.Description, Repository: l.Repository,
			Authors: l.Authors, Provides: l.Provides, Downloads: l.DownloadCount}
		if e, ok := have[l.ID]; ok {
			c.Installed, c.ContextServers = e.Version, e.ContextServerIDs()
		}
		if !hidden(c) && len(store) < maxListings {
			listed[l.ID] = true
			store = append(store, c)
		}
	}
	var out []extCard
	q := strings.ToLower(r.Query)
	for _, e := range installed {
		c := installedCard(e)
		if !listed[e.ID] && !hidden(c) && strings.Contains(strings.ToLower(c.Name+" "+c.ID+" "+c.Description), q) {
			out = append(out, c)
		}
	}
	return append(out, store...)
}

func extensionSettings(m *model) ggui.Widget {
	return listPage(T("Extensions"), extensionsAbout(), extensionsHeader(m), extensionsList(m))
}

func extensionsAbout() string {
	return T("Languages for the editor and MCP servers for the agents, from Zed's extensions. Go, Rust, Python, TypeScript and the other languages Zed builds in come with mako.")
}

// extSearchDelay is how long typing pauses before the store is asked.
const extSearchDelay = 300 * time.Millisecond

// extensionsDialog is Settings ▸ Extensions in a window of its own, as
// the palette opens it: the search and filters stay as the list scrolls.
func extensionsDialog(m *model) ggui.Widget {
	content := ggui.If(m.ext.Open, func() ggui.Widget {
		list := skin.Scroll(extensionsList(m)).Gutter()
		return widget.Box(widget.Column(extensionsHeader(m), widget.Expanded(list)).Gap(16).Stretch()).Height(600)
	})
	return surface.Present(m.ext.Open, ui.Dialog(T("Extensions"), content).Width(880))
}

// extensionsHeader is the search over the list and its filters, as Zed's
// extensions page has them: what is installed or not beside the field,
// and the kinds under it.
func extensionsHeader(m *model) ggui.Widget {
	// The most downloaded show before anything is searched for.
	if r := signal.Peek(m.ext.Results); r.Query == "" && r.Listings == nil && !r.Loading && r.Err == "" {
		m.searchExtensions("")
	}
	// What is typed is asked for once typing pauses.
	var pending *time.Timer
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		q := strings.TrimSpace(read.Get(m.ext.Query))
		if q == signal.Peek(m.ext.Results).Query {
			return nil
		}
		pending = time.AfterFunc(extSearchDelay, func() {
			m.post(func() {
				if strings.TrimSpace(signal.Peek(m.ext.Query)) == q {
					m.searchExtensions(q)
				}
			})
		})
		return func() { pending.Stop() }
	})
	search := widget.Box(widget.Row(
		icon("search").Size(15).Color(skin.Muted),
		widget.Expanded(widget.TextInput(m.ext.Query).Placeholder(T("Search extensions…")).Name(T("Search extensions")).
			Style(ggui.TextStyle{Size: 13.5}).OnSubmit(m.searchExtensions)),
	).Gap(8).Align(widget.AlignCenter)).Pad(8, 12).Border(1, skin.Border).Radius(8).Fill(skin.Surface0)
	show := ui.ToggleGroup[string](m.ext.Show).Options([]string{extShowAll, extShowInstalled, extShowAvailable}).
		Format(func(v string) string {
			return T(map[string]string{extShowAll: "All", extShowInstalled: "Installed", extShowAvailable: "Not Installed"}[v])
		}).Name(T("Show extensions"))
	kinds := ggui.Reactive(func() ggui.Widget {
		cur := signal.Get(m.ext.Kind)
		tabs := make([]ggui.Widget, 0, len(extKinds))
		for _, k := range extKinds {
			fg := skin.Muted
			if k.Provides == cur {
				fg = skin.AccentBright
			}
			tabs = append(tabs, ui.ButtonWith(widget.Text(T(k.Label)).Size(13.5).Color(fg).NoWrap(), func(turn ggui.UI) { turn.Set(m.ext.Kind, k.Provides) }).
				Ghost().Pad(4, 8).Radius(6).Name(T(k.Label)))
		}
		return widget.Row(tabs...).Gap(4)
	})
	errNote := ggui.View(m.ext.Err, func(e string) ggui.Widget {
		if e == "" {
			return widget.EmptyBox()
		}
		return widget.Text(e).Size(12.5).Color(uitheme.Destructive)
	})
	return widget.Column(
		widget.Responsive(460,
			widget.Row(widget.Expanded(search), show).Gap(10).Align(widget.AlignCenter),
			widget.Column(search, show).Gap(8).Stretch(),
		),
		kinds,
		errNote,
	).Gap(10).Stretch()
}

// extensionsList is the extensions for what is searched, a card each.
func extensionsList(m *model) ggui.Widget {
	// The cards are built again only when they change: not as a search
	// goes out over the same listings, which would close a card's
	// settings for nothing.
	type shown struct {
		Cards   []extCard
		Err     string
		Loading bool
	}
	list := ggui.Derived(func(read ggui.Read) shown {
		r := read.Get(m.ext.Results)
		cards := extCards(r, read.Get(m.ext.Installed), read.Get(m.ext.Show), read.Get(m.ext.Kind))
		if len(cards) > 0 {
			return shown{Cards: cards}
		}
		return shown{Err: r.Err, Loading: r.Loading}
	}).WithEqual(func(a, b shown) bool { return reflect.DeepEqual(a, b) })
	return ggui.View(list, func(v shown) ggui.Widget {
		switch {
		case v.Err != "":
			return noteCard(v.Err)
		case v.Loading:
			return widget.Box(ui.Spinner()).Pad(14, 16)
		case len(v.Cards) == 0:
			return noteCard(T("No extensions found."))
		}
		out := make([]ggui.Widget, len(v.Cards))
		for i, c := range v.Cards {
			out[i] = extensionCard(m, c)
		}
		return widget.Column(out...).Gap(12).Stretch()
	})
}

// extensionCard is an extension as Zed's list shows one: its name,
// version and what it provides over its description and authors, with
// what can be done with it at the right.
func extensionCard(m *model, c extCard) ggui.Widget {
	id := c.ID
	head := []ggui.Widget{
		widget.Text(c.Name).Size(15).Weight(ggui.WeightMedium),
		muted(widget.Text("v" + strings.TrimPrefix(c.Version, "v")).Size(13).NoWrap()),
	}
	for _, p := range c.Provides {
		head = append(head, providesBadge(p))
	}

	description := strings.TrimSpace(c.Description)
	second := []ggui.Widget{widget.Expanded(widget.Text(description).Size(13).MaxLines(2).Ellipsis())}
	if c.Downloads > 0 {
		second = append(second, muted(widget.Text(Tf("Downloads: %s", thousands(c.Downloads))).Size(12.5).NoWrap()))
	}

	third := []ggui.Widget{}
	if len(c.Authors) > 0 {
		third = append(third, icon("user").Size(13).Color(skin.ExtraMuted),
			widget.Expanded(widget.Text(strings.Join(c.Authors, ", ")).Size(12.5).Color(skin.Muted).NoWrap().Ellipsis()))
	} else {
		third = append(third, widget.Spacer())
	}
	open := ggui.State(false)
	if len(c.ContextServers) > 0 {
		third = append(third, ui.Button(T("Configure"), func(turn ggui.UI) { turn.Toggle(open) }).Ghost())
	}
	if c.Repository != "" {
		repo := c.Repository
		third = append(third, ui.Tooltip(ui.ButtonWith(icon(pick(strings.Contains(repo, "github.com"), "github", "external-link")).Size(15).Color(skin.Muted),
			func(ggui.UI) { openURLAsync(repo) }).Ghost().Pad(5).Radius(6).Name(T("Open the repository")), T("Open the repository")))
	}
	// Uninstall is the action of one that is up to date; one with an
	// update offers it here.
	if c.Installed != "" && c.Version != "" && c.Installed != c.Version {
		third = append(third, iconMenu(ui.MenuWith(icon("ellipsis").Size(15).Color(skin.Muted),
			ui.MenuItem(T("Uninstall"), func(ggui.UI) { m.uninstallExtension(id) }),
		).Name(Tf("%s actions", c.Name)), 5))
	}

	rows := []ggui.Widget{
		widget.Row(
			widget.Expanded(widget.Wrap(head...).Gap(8).RunGap(6).Align(widget.AlignCenter)),
			extensionAction(m, c),
		).Gap(8).Align(widget.AlignCenter),
		widget.Row(second...).Gap(12).Align(widget.AlignCenter),
		widget.Row(third...).Gap(6).Align(widget.AlignCenter),
	}
	if len(c.ContextServers) > 0 {
		servers := c.ContextServers
		rows = append(rows, ggui.If(open, func() ggui.Widget {
			cards := []ggui.Widget{muted(widget.Text(T("Sessions on this node of agents that take MCP servers get these servers. Their settings, such as keys, stay in this node's config.json.")).Size(12.5))}
			for _, s := range servers {
				cards = append(cards, mcpServerCard(m, s, c.Name))
			}
			return widget.Column(cards...).Gap(10).Stretch()
		}))
	}
	return widget.Box(widget.Column(rows...).Gap(10).Stretch()).Pad(14, 16).Fill(skin.Surface1).Border(1, skin.Border).Radius(10)
}

// extensionAction is what can be done with an extension: install it,
// update it, or remove it, or nothing while one of those is under way.
func extensionAction(m *model, c extCard) ggui.Widget {
	id := c.ID
	return ggui.Reactive(func() ggui.Widget {
		switch {
		case signal.Get(m.ext.Busy)[id]:
			return ui.Spinner()
		case c.Installed == "":
			return ui.ButtonWith(widget.Row(icon("download").Size(14), widget.Text(T("Install")).Size(13)).Gap(6).Align(widget.AlignCenter),
				func(ggui.UI) { m.installExtension(id) }).Secondary().Name(Tf("Install %s", c.Name))
		case c.Version != "" && c.Installed != c.Version:
			return ui.Button(T("Update"), func(ggui.UI) { m.installExtension(id) }).Secondary().Name(Tf("Update %s", c.Name))
		}
		return ui.Button(T("Uninstall"), func(ggui.UI) { m.uninstallExtension(id) }).Outline().Name(Tf("Uninstall %s", c.Name))
	})
}

// providesBadge names a kind an extension provides, in a small box.
func providesBadge(p string) ggui.Widget {
	label := p
	if l, ok := providesLabels[p]; ok {
		label = T(l)
	}
	return widget.Box(widget.Text(label).Size(11).Font(ggui.DefaultMonoFont()).Color(skin.Muted).NoWrap()).
		Pad(2, 6).Border(1, skin.Border).Radius(4)
}

// noteCard is a card holding a line of muted text.
func noteCard(s string) ggui.Widget {
	return card(widget.Box(muted(widget.Text(s).Size(13))).Pad(14, 16))
}

// thousands writes n with its thousands grouped, as Zed's list does.
func thousands(n int) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
