package gui

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/dev/zed"
)

// The extensions of Zed's store, which Settings ▸ Add-ons (addons.go)
// installs for the languages they give the editor and the MCP servers they
// give agents.

// extSearch is the store's answer to a search.
type extSearch struct {
	Query    string
	Listings []zed.Listing
	Err      string
	Loading  bool
}

// unasked is whether the store has not been asked for anything yet.
func (r extSearch) unasked() bool {
	return r.Query == "" && r.Listings == nil && !r.Loading && r.Err == ""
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

// listedCard is an extension as a card, as the store lists it.
func listedCard(l zed.Listing) extCard {
	return extCard{ID: l.ID, Name: l.Name, Version: l.Version, Description: l.Description, Repository: l.Repository,
		Authors: l.Authors, Provides: l.Provides, Downloads: l.DownloadCount}
}

// extensionResults is the extensions of a kind the store found, a card each.
func extensionResults(m *model, kind string) ggui.Widget {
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
		if cards := storeCards(r, read.Get(m.ext.Installed), kind); len(cards) > 0 && r.Err == "" {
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
			out[i] = extensionCard(m, c, nil) // it is set up where it is installed
		}
		return widget.Column(out...).Gap(12).Stretch()
	})
}

// extensionCard is an extension as Zed's list shows one: its name,
// version and what it provides over its description and authors, with
// what can be done with it at the right. setup, unless nil, is what the
// card opens to set the extension up.
func extensionCard(m *model, c extCard, setup func(extCard) ggui.Widget) ggui.Widget {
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
	if setup != nil {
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
	if setup != nil {
		rows = append(rows, ggui.If(open, func() ggui.Widget { return setup(c) }))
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
