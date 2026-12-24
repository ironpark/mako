package gui

import (
	"cmp"
	"slices"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The settings' pages, as the sidebar lists them. A page is one section, or
// several as tabs. A section is what the rest of the app names: what a link,
// a search or `open_settings` leads to, and what settingsContent builds.

// settingsSection is a page's content, or one of its tabs, which label and
// icon name, and about explains where the page's own words do not.
type settingsSection struct {
	id, label, icon, about string
}

type settingsPage struct {
	label, icon, about string
	sections           []settingsSection
}

type settingsGroup struct {
	title  string
	pages  []settingsPage
	bottom bool // pinned at the bottom of the sidebar
}

// single is the one section of a page without tabs.
func single(id string) []settingsSection { return []settingsSection{{id: id}} }

var settingsNav = []settingsGroup{
	{title: "App", pages: []settingsPage{
		{"General", "settings", "How a session starts, the shell it runs, and how Mako behaves.", single("general")},
		{"Appearance", "palette", "How the window, chat and terminal look.", []settingsSection{
			{"appearance", "Theme", "palette", ""},
			{"text", "Text & layout", "type", ""},
			{"chat", "Chat", "message-square", ""},
			{"terminal", "Terminal", "square-terminal", ""},
			{"avatars", "Avatars", "smile", ""},
		}},
		{"Browser", "globe", "The browser inside Mako, and what agents can see through it.", single("browser")},
		{"Shortcuts", "keyboard", "The keys Mako takes. Every other goes to the terminal.", []settingsSection{
			{"shortcuts", "Mako", "keyboard", "Click a shortcut to change it. Every other key goes to the terminal."},
			{"terminalkeys", "Terminal", "square-terminal", "How text is selected, copied and pasted in a terminal."},
			{"sequences", "Sequences & modes", "list", "Keys pressed one after another, and sets of keys that hold until you leave them, as gui.json has them."},
		}},
		{"Spaces", "layout-grid", "Groups of projects in the sidebar, in the order you swipe through them.", single("spaces")},
	}},
	{title: "AI", pages: []settingsPage{
		{"Agents", "bot", "The programs a session can start, and what each starts with.", []settingsSection{
			{"agents", "Agents & profiles", "bot", "The programs a session can start on this node, the flags and environment each starts with, and profiles: named variations of an agent, such as claude on another model or account. A session picks one as agent:profile. Changes apply to the next session started."},
			{"teams", "Teams", "users", "Agents to start together: from a session's tab, as ones the session spawned, or with a new session, under the agent it starts."},
			{"usage", "Usage", "gauge", "How much of a session's context and its account's limits is used, and where that shows."},
		}},
		{"Models & API keys", "key-round", "Keys for the providers you use, and the models Mako and your scripts call.", single("models")},
		{"Permissions", "shield", "What agents may do without asking, and where they ask.", single("permissions")},
		{"Automation", "wand-sparkles", "Prompts you reuse, skills agents load, and runs that start themselves.", []settingsSection{
			{"metaprompts", "Meta prompts", "file-text", "Prompts and workflows invoked in Chat with //name, resolved across project, user, and built-in scopes. Use {{name}} for arguments or built-in variables (agent, profile, model, project, branch, repo, date), Svelte-style control flow, {@use}, and sandboxed JavaScript."},
			{"skills", "Skills", "sparkles", "Built-in skills are synced to your agents' skills directories so they discover Mako workflows automatically. Edit any skill below to override it locally, or reset it to restore the default."},
			{"routines", "Routines", "clock", "Self-hosted scheduled and Forge-triggered agent runs executed by this node's daemon."},
		}},
		{"Add-ons", "package", "Plugins, MCP servers and editor languages.", []settingsSection{
			{pluginsSection, "Plugins", "package", "The plugins this node's daemon runs, each in a sandbox of its own, from the plugins folder beside its configuration. A plugin runs once you allow what it asks for."},
			{"extensions", "MCP servers & languages", "layers", "Languages for the editor and MCP servers for the agents, from Zed's extensions. Go, Rust, Python, TypeScript and the other languages Zed builds in come with mako."},
		}},
	}},
	{title: "Devices", pages: []settingsPage{
		{"Your devices", "monitor", "Your other computers, phones and servers, and which can use which.", single("devices")},
		{"This computer", "server", "The daemon that runs your sessions, and how other devices know this computer.", single("computer")},
		{"Sync", "refresh-cw", "What this computer shares with devices you trust.", single("sync")},
		{"Network", "network", "How your devices find and reach each other.", single("network")},
	}},
	{bottom: true, pages: []settingsPage{
		{"Diagnostics", "activity", "What to check when something goes wrong, and tools for working on Mako.", []settingsSection{
			{"diagnostics", "Health", "activity", ""},
			{"developer", "Developer", "code-xml", ""},
		}},
		{"About", "info", "Your version of Mako, and its updates.", single("about")},
	}},
}

// pluginsSection is listed only while there are plugins (settingsHasPlugins).
const pluginsSection = "plugins"

// movedSettingsSections are the sections that have become part of another,
// which links and scripts may still name.
var movedSettingsSections = map[string]string{
	"shell":     "general",
	"host":      "computer",
	"daemon":    "computer",
	"discovery": "network",
	"nodes":     "devices",
	"access":    "devices",
	"apikeys":   "models",
	"policies":  "permissions",
	"templates": "metaprompts",
}

// canonicalSettingsSection is the section that has what id had.
func canonicalSettingsSection(id string) string {
	if to, ok := movedSettingsSections[id]; ok {
		return to
	}
	return id
}

// settingsGroups are the settings' pages, without Plugins unless there are
// any, or a store to install one from.
func settingsGroups(hasPlugins bool) []settingsGroup {
	if hasPlugins {
		return settingsNav
	}
	out := slices.Clone(settingsNav)
	for i := range out {
		out[i].pages = slices.Clone(out[i].pages)
		for j, p := range out[i].pages {
			out[i].pages[j].sections = slices.DeleteFunc(slices.Clone(p.sections), func(s settingsSection) bool { return s.id == pluginsSection })
		}
	}
	return out
}

// has reports whether section id is one of the page's.
func (p settingsPage) has(id string) bool {
	return slices.ContainsFunc(p.sections, func(s settingsSection) bool { return s.id == id })
}

// settingsPageOf is the page section id is on.
func settingsPageOf(id string) (settingsPage, bool) {
	for _, g := range settingsNav {
		for _, p := range g.pages {
			if p.has(id) {
				return p, true
			}
		}
	}
	return settingsPage{}, false
}

// settingsHasPlugins is whether Plugins is listed: while the daemon has
// one, or registries to install one from.
func settingsHasPlugins(m *model) bool {
	return len(signal.Get(m.plugins.List)) > 0 || m.sessions.conn().Self.GetRevision() >= protocol.RevisionPluginStore
}

// settingsShown is the sections the sidebar leads to, by id.
func settingsShown(m *model) map[string]bool {
	shown := map[string]bool{}
	for _, g := range settingsGroups(signal.Untrack(func() bool { return settingsHasPlugins(m) })) {
		for _, p := range g.pages {
			for _, s := range p.sections {
				shown[s.id] = true
			}
		}
	}
	return shown
}

// settingsSidebar is the search over the settings' pages.
func settingsSidebar(m *model) ggui.Widget {
	search := widget.Box(widget.Row(
		icon("search").Size(14).Color(skin.Muted),
		widget.Expanded(widget.AutoFocus(widget.TextInput(m.settings.Query).Placeholder(T("Search settings")).Name(T("Search settings")).
			OnSubmit(func(q string) {
				if hits := searchSettings(q, settingsShown(m)); len(hits) > 0 {
					m.settings.show(hits[0].Section, hits[0].Title)
				}
			}))),
	).Gap(8).Align(widget.AlignCenter)).Pad(7, 10).Fill(skin.Surface1).Border(1, skin.Border).Radius(7)

	groups := func(bottom bool) ggui.Widget {
		return ggui.Reactive(func() ggui.Widget {
			current := canonicalSettingsSection(signal.Get(m.settings.Section))
			var rows []ggui.Widget
			for _, g := range settingsGroups(settingsHasPlugins(m)) {
				if g.bottom != bottom {
					continue
				}
				if g.title != "" {
					rows = append(rows, widget.Box(widget.Text(T(g.title)).Size(11.5).Color(skin.ExtraMuted)).Pad(14, 10, 4, 10))
				}
				for _, p := range g.pages {
					rows = append(rows, settingsNavItem(m, p, p.has(current)))
				}
			}
			return widget.Column(rows...).Gap(2).Stretch()
		})
	}
	return widget.Box(widget.Column(
		widget.Padding(search, 14, 12, 8, 12),
		widget.Expanded(skin.Scroll(widget.Padding(groups(false), 0, 0, 4, 8)).Gutter()),
		hline(),
		widget.Padding(groups(true), 8, 8),
	).Stretch()).Width(settingsNavWidth).Fill(skin.Sidebar)
}

// settingsNavItem is a page's line in the sidebar, which leads to its first
// section.
func settingsNavItem(m *model, p settingsPage, current bool) ggui.Widget {
	fg := pick(current, skin.Fg, skin.Muted)
	label := []ggui.Widget{
		iconColored(p.icon, fg).Size(15),
		widget.Expanded(widget.Text(T(p.label)).Size(13).Color(fg).NoWrap().Ellipsis()),
	}
	if n := settingsWaiting(m, p); n > 0 {
		label = append(label, widget.Box(widget.Center(widget.Textf("%d", n).Size(11).Weight(ggui.WeightSemibold).Color(skin.Surface0))).
			Height(18).MinWidth(18).Pad(0, 5).Radius(9).Fill(skin.Fg))
	}
	item := ui.ButtonWith(widget.Row(label...).Gap(10).Align(widget.AlignCenter), func(ggui.UI) {
		// The page shown keeps its tab.
		if !p.has(canonicalSettingsSection(signal.Peek(m.settings.Section))) || signal.Peek(m.settings.Query) != "" {
			m.settings.show(p.sections[0].id, "")
		}
	}).Ghost().Start().Pad(7, 10).Radius(7).Name(T(p.label))
	if current {
		// The column stretches the button to the row, as the list does the
		// others: a box alone leaves it at its label's width, where a label
		// of two words wraps.
		return widget.Box(widget.Column(item).Stretch()).Fill(skin.SidebarSel).Radius(7)
	}
	return item
}

// settingsWaiting is how many things on page p wait for the user.
func settingsWaiting(m *model, p settingsPage) int {
	if !p.has("devices") {
		return 0
	}
	return len(signal.Get(m.settings.Access).GetRequests())
}

// settingsHead is a page's title and what it is for, over its tabs.
func settingsHead(m *model, id string) ggui.Widget {
	p, ok := settingsPageOf(id)
	if !ok {
		return widget.EmptyBox()
	}
	at := slices.IndexFunc(p.sections, func(s settingsSection) bool { return s.id == id })
	title := widget.Column(
		widget.Text(T(p.label)).Size(20).Weight(ggui.WeightSemibold),
		// As wide as a line reads well, however wide the page.
		widget.Box(muted(widget.Text(T(cmp.Or(p.sections[at].about, p.about))).Size(13))).MaxWidth(840),
	).Gap(6).Stretch()
	tabs := ggui.Reactive(func() ggui.Widget {
		shown := settingsShownTabs(p, settingsHasPlugins(m))
		if len(shown) < 2 {
			return widget.EmptyBox()
		}
		items := make([]ggui.Widget, len(shown))
		for i, s := range shown {
			items[i] = settingsTab(m, s, s.id == id)
		}
		return widget.Padding(widget.Column(widget.Wrap(items...).Gap(4).RunGap(settingsTabGap), hline()).Gap(settingsTabGap).Stretch(), 14, 0, 0, 0)
	})
	return widget.Column(title, tabs).Stretch()
}

// settingsShownTabs is the page's sections, without Plugins unless there are
// any.
func settingsShownTabs(p settingsPage, hasPlugins bool) []settingsSection {
	if hasPlugins {
		return p.sections
	}
	return slices.DeleteFunc(slices.Clone(p.sections), func(s settingsSection) bool { return s.id == pluginsSection })
}

// settingsTabGap is the room under a tab, for the line that marks it.
const settingsTabGap = 5

// settingsTab is a tab of a page, underlined while it is the one shown.
func settingsTab(m *model, s settingsSection, current bool) ggui.Widget {
	fg := pick(current, skin.Fg, skin.Muted)
	face := ui.ButtonWith(widget.Row(
		iconColored(s.icon, fg).Size(14),
		widget.Text(T(s.label)).Size(13).Weight(pick(current, ggui.WeightMedium, ggui.WeightRegular)).Color(fg).NoWrap(),
	).Gap(7).Align(widget.AlignCenter), func(ggui.UI) { m.settings.show(s.id, "") }).Ghost().Pad(7, 9).Radius(6).Name(T(s.label))
	if !current {
		return face
	}
	return ggui.FromFuncs(face.Layout, func(dst *ggui.Canvas, r ggui.Rect) {
		dst.Paint(face, r)
		dst.FillRect(ggui.Rct(ggui.Pt(r.Origin.X, r.Origin.Y+r.Size.H+settingsTabGap-2), ggui.Sz(r.Size.W, 2)), skin.Fg)
	})
}
