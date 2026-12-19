package gui

import (
	"cmp"
	"image/color"
	"slices"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Left sidebar navigation menu for plugin main views (revision 49).
//
// Any active plugin block whose manifest includes "sidebar" in its slots adds a
// navigation menu item to the left sidebar above Projects. Activating an item
// fills the central workspace content area with that plugin's view while the
// left sidebar (and its Projects/Agents lists) stays visible for instant
// navigation back. Clicking the active item again, selecting any project or
// session, or opening a tab returns the central area to the workspace panes.

type sidebarPageDef struct {
	Block    string
	PluginID string
	Title    string
	Icon     string
	Scope    string
	// Aside is the block the window shows beside the page while it is
	// open, "" for none: see asideOf.
	Aside string
	// Builtin marks a native Mako sidebar page (e.g. Needs You inbox) hosted
	// in the same registry as plugin sidebar pages.
	Builtin bool
	// RenderView and RenderHeader, when set, render a built-in sidebar page's
	// body and header; nil uses the default plugin page view/header.
	RenderView   func(m *model, sw *spaceWindowState) ggui.Widget
	RenderHeader func(m *model, onClose func()) ggui.Widget
}

// builtinSidebarPages returns the native built-in sidebar pages registered
// alongside plugin-contributed sidebar pages.
func builtinSidebarPages() []sidebarPageDef {
	return []sidebarPageDef{
		{
			Block:        sidebarPageInbox,
			Title:        T("Needs you"),
			Icon:         "shield-alert",
			Builtin:      true,
			RenderView:   func(m *model, sw *spaceWindowState) ggui.Widget { return inboxView(m, sw) },
			RenderHeader: func(m *model, onClose func()) ggui.Widget { return inboxHeaderBar(m, onClose) },
		},
	}
}

// allSidebarPages returns built-in sidebar pages followed by all active
// plugin-contributed sidebar pages.
func allSidebarPages(list []*protocol.PluginInfo) []sidebarPageDef {
	builtins := builtinSidebarPages()
	plugins := sidebarPluginBlocks(list)
	out := make([]sidebarPageDef, 0, len(builtins)+len(plugins))
	out = append(out, builtins...)
	out = append(out, plugins...)
	return out
}

// sidebarPluginBlocks returns all active plugin blocks that declare the
// "sidebar" slot, in plugin listing order.
func sidebarPluginBlocks(list []*protocol.PluginInfo) []sidebarPageDef {
	var out []sidebarPageDef
	for _, p := range list {
		if st := p.GetState(); st == protocol.PluginDisabled || st == protocol.PluginBlocked {
			continue
		}
		for _, b := range p.GetBlocks() {
			if !slices.Contains(b.GetSlots(), "sidebar") {
				continue
			}
			out = append(out, sidebarPageDef{
				Block:    b.GetName(),
				PluginID: p.GetId(),
				Title:    cmp.Or(b.GetTitle(), b.GetName()),
				Icon:     cmp.Or(b.GetIcon(), "package"),
				Scope:    b.GetScope(),
				Aside:    b.GetAside(),
			})
		}
	}
	return out
}

// findSidebarPage looks up blockName among pages.
func findSidebarPage(pages []sidebarPageDef, blockName string) (sidebarPageDef, bool) {
	if blockName == "" {
		return sidebarPageDef{}, false
	}
	for _, pg := range pages {
		if pg.Block == blockName {
			return pg, true
		}
	}
	return sidebarPageDef{}, false
}

// activeSidebarPageDef resolves the currently active sidebar plugin page for
// active, returning false when none is selected or its plugin is no longer
// active. Reactive: reads active and m.plugins.List.
func activeSidebarPageDef(m *model, active *ggui.StateValue[string]) (sidebarPageDef, bool) {
	if active == nil {
		return sidebarPageDef{}, false
	}
	cur := signal.Get(active)
	if cur == "" {
		return sidebarPageDef{}, false
	}
	return findSidebarPage(allSidebarPages(signal.Get(m.plugins.List)), cur)
}

// A sidebar page's aside (revision 71) is a second block of its plugin that
// the window shows beside the page for as long as the page is open: what
// the page's selection is about, say. It stands in the window's right
// panel, in place of what the panel holds, which is of the workspace's
// sessions and says nothing of the page; closing the page gives the panel
// back as it was. A window without that panel, a Space window or a layout
// that has none, shows the aside in a column of the page itself.

// asideOf is the block pg names as its aside, found among the blocks of
// pg's own plugin.
func asideOf(list []*protocol.PluginInfo, pg sidebarPageDef) (sidebarPageDef, bool) {
	if pg.Aside == "" {
		return sidebarPageDef{}, false
	}
	for _, p := range list {
		if p.GetId() != pg.PluginID {
			continue
		}
		for _, b := range p.GetBlocks() {
			if b.GetName() == pg.Aside {
				return sidebarPageDef{
					Block:    b.GetName(),
					PluginID: p.GetId(),
					Title:    cmp.Or(b.GetTitle(), b.GetName()),
					Icon:     cmp.Or(b.GetIcon(), pg.Icon),
					Scope:    b.GetScope(),
				}, true
			}
		}
	}
	return sidebarPageDef{}, false
}

// activeAsideDerived derives the name of the block that stands in the
// window's right panel: the active sidebar page's aside, or "".
func activeAsideDerived(m *model, active *ggui.StateValue[string]) *ggui.DerivedValue[string] {
	return ggui.Derived(func(read ggui.Read) string { return activeAside(m, active) })
}

// activeAside is the name activeAsideDerived derives. Reactive: reads
// active and m.plugins.List.
func activeAside(m *model, active *ggui.StateValue[string]) string {
	pg, ok := activeSidebarPageDef(m, active)
	if !ok {
		return ""
	}
	aside, _ := asideOf(signal.Get(m.plugins.List), pg)
	return aside.Block
}

// asidePanelView draws the aside named in the window's right panel: its
// title over the block, as a panel's block is drawn, without the handle
// that moves one, the aside being no node of the layout.
func asidePanelView(m *model, name string) ggui.Widget {
	pg, ok := activeSidebarPageDef(m, m.chrome.SidebarPage)
	if !ok {
		return widget.EmptyBox().Fill(skin.Surface0)
	}
	aside, ok := asideOf(signal.Peek(m.plugins.List), pg)
	if !ok || aside.Block != name {
		return widget.EmptyBox().Fill(skin.Surface0)
	}
	return asideView(m, aside, nil)
}

func asideView(m *model, aside sidebarPageDef, sw *spaceWindowState) ggui.Widget {
	head := widget.Box(widget.Row(
		pluginIcon(aside.Icon).Size(14).Color(skin.Muted),
		widget.Text(aside.Title).Size(13).Weight(ggui.WeightMedium).Color(skin.Fg).NoWrap().Ellipsis(),
	).Gap(6).Align(widget.AlignCenter)).BindHeight(m.headerHeightVal()).Pad(0, 12)
	return widget.Box(widget.Column(
		head,
		hline(),
		widget.Expanded(pluginPageBody(m, aside, sw)),
	).Stretch()).Fill(skin.Surface0)
}

// hasDetailsPanel reports whether the window's layout has the right panel
// an aside stands in.
func hasDetailsPanel(d *layoutdoc.Doc) bool {
	if d == nil {
		return false
	}
	n := d.Node(layoutdoc.DetailsNode)
	return n != nil && n.Sized()
}

// asideColumnWidth is how wide an aside is in a column of its page.
const asideColumnWidth = 320

// activeSidebarPageDerived derives the validated active block name ("", or
// "plugin:<id>/<block>") so callers can key on page transitions cleanly.
func activeSidebarPageDerived(m *model, active *ggui.StateValue[string]) *ggui.DerivedValue[string] {
	return ggui.Derived(func(read ggui.Read) string {
		if pg, ok := activeSidebarPageDef(m, active); ok {
			return pg.Block
		}
		return ""
	})
}

// openSidebarPage activates blockName in the central content area ("" returns
// to the workspace panes) and exits Settings if open.
func (m *model) openSidebarPage(blockName string) {
	m.settings.leaveSettings()
	if m.chrome.SidebarPage != nil {
		signal.Set(m.chrome.SidebarPage, blockName)
	}
}

// clearSidebarPage returns the central content area to the workspace panes.
func (m *model) clearSidebarPage() {
	if m.chrome.SidebarPage != nil && signal.Peek(m.chrome.SidebarPage) != "" {
		signal.Set(m.chrome.SidebarPage, "")
	}
}

// sidebarPluginMenu renders the left-sidebar navigation menu items contributed
// by active "sidebar"-slotted plugin blocks and the built-in Needs You inbox.
func sidebarPluginMenu(m *model, active *ggui.StateValue[string]) ggui.Widget {
	return sidebarPluginMenuIn(m, active, nil)
}

func sidebarPluginMenuIn(m *model, active *ggui.StateValue[string], sw *spaceWindowState) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		plugins := signal.Get(m.plugins.List)
		all := allSidebarPages(plugins)
		pages := sidebarPluginBlocks(plugins)
		cur := ""
		if active != nil {
			cur = signal.Get(active)
		}
		if cur != "" {
			if _, ok := findSidebarPage(all, cur); !ok {
				cur = ""
			}
		}
		rows := make([]ggui.Widget, 0, len(pages)+1)
		rows = append(rows, inboxSidebarRow(m, sw))
		for _, pg := range pages {
			p := pg
			selected := cur == p.Block
			iconCol := pick[color.Color](selected, skin.AccentBright, skin.Muted)
			textCol := pick[color.Color](selected, skin.Fg, skin.Muted)
			weight := pick(selected, ggui.WeightSemibold, ggui.WeightMedium)
			item := ui.ButtonWith(widget.Row(
				pluginIcon(p.Icon).Size(14).Color(iconCol),
				widget.Expanded(widget.Text(p.Title).Size(13).Weight(weight).Color(textCol).NoWrap().Ellipsis()),
			).Gap(9).Align(widget.AlignCenter), func(turn ggui.UI) {
				if active == nil {
					return
				}
				if turn.Peek(active) == p.Block {
					turn.Set(active, "")
				} else {
					if sw == nil {
						m.settings.leaveSettings()
					}
					turn.Set(active, p.Block)
				}
			}).Ghost().Pad(6, 10).Radius(7).Name(p.Title)
			var row ggui.Widget = item
			if selected {
				row = widget.Box(item).Fill(skin.SidebarSel).Radius(7)
			}
			rows = append(rows, row)
		}
		list := ggui.Widget(widget.Column(rows...).Gap(2).Stretch())
		if len(rows) > 5 {
			list = widget.Box(skin.Scroll(list)).MaxHeight(180)
		}
		return widget.HugY(widget.Column(
			widget.Box(list).Pad(6, 8),
			hline(),
		).Stretch())
	})
}

// renderSidebarPageView renders pg into the central workspace area for sw (or
// the main window when sw == nil), dispatching uniformly for both built-in
// pages and plugin-contributed sidebar pages.
func renderSidebarPageView(m *model, pg sidebarPageDef, sw *spaceWindowState) ggui.Widget {
	if pg.RenderView != nil {
		return pg.RenderView(m, sw)
	}
	return mainPluginPageViewIn(m, pg, sw)
}

// workspaceCenterView renders either the active sidebar page filling
// the central workspace area or the normal workspace panes when none is active.
func workspaceCenterView(m *model) ggui.Widget {
	active := activeSidebarPageDerived(m, m.chrome.SidebarPage)
	return crossfade(active, func(blockName string) ggui.Widget {
		if blockName == "" {
			return layoutView(m)
		}
		pg, ok := findSidebarPage(allSidebarPages(signal.Peek(m.plugins.List)), blockName)
		if !ok {
			return layoutView(m)
		}
		return renderSidebarPageView(m, pg, nil)
	})
}

// pluginMainPageHeaderBar renders the central workspace header bar when a
// sidebar plugin view or built-in sidebar page is active.
func pluginMainPageHeaderBar(m *model, pg sidebarPageDef, onClose func()) ggui.Widget {
	if pg.RenderHeader != nil {
		return pg.RenderHeader(m, onClose)
	}
	var items []ui.MenuEntry
	if pg.PluginID != "" {
		pid := pg.PluginID
		if p := m.pluginOf(pid); p != nil && !p.GetInstalled() && !p.GetBundled() {
			items = append(items, ui.MenuItem(T("Reload plugin"), func(ggui.UI) {
				m.actOnPlugin(&protocol.PluginAction{PluginId: pid, Op: protocol.PluginReload})
			}))
		}
	}
	if len(items) > 0 {
		items = append(items, ui.MenuSeparator())
	}
	items = append(items, ui.MenuItem(T("Close view"), signal.Action(onClose)))

	row := []ggui.Widget{
		iconButton("arrow-left", T("Back to workspace"), onClose),
		pluginIcon(pg.Icon).Size(14).Color(skin.AccentBright),
		widget.Text(pg.Title).Size(13.5).Weight(ggui.WeightSemibold).NoWrap().Ellipsis(),
		widget.Spacer(),
	}
	if badge := provenanceBadge(m, blockOrigin{plugin: pg.PluginID}); badge != nil {
		row = append(row, badge)
	}
	row = append(row, iconMenu(ui.MenuWith(icon("ellipsis"), items...).Name(T("View actions")), 6))
	return widget.Row(row...).Gap(8).Align(widget.AlignCenter)
}

// mainPluginPageView renders one sidebar-activated plugin block filling the
// full central workspace area, lifting any leading toolbar row into a sleek
// top action strip over the full-size body.
func mainPluginPageView(m *model, pg sidebarPageDef) ggui.Widget {
	return mainPluginPageViewIn(m, pg, nil)
}

func mainPluginPageViewIn(m *model, pg sidebarPageDef, sw *spaceWindowState) ggui.Widget {
	page := pluginPageBody(m, pg, sw)
	aside, ok := asideOf(signal.Peek(m.plugins.List), pg)
	if !ok || (sw == nil && hasDetailsPanel(m.layout.peekWinDoc())) {
		return page
	}
	return widget.Row(
		widget.Expanded(page),
		vline(),
		widget.Box(asideView(m, aside, sw)).Width(asideColumnWidth),
	).Stretch()
}

// pluginPageBody draws a block of a sidebar page, the page's own or its
// aside: any leading toolbar row lifted into a strip over the body.
func pluginPageBody(m *model, pg sidebarPageDef, sw *spaceWindowState) ggui.Widget {
	bv := treeBlockView(m, pg.Block, blockOrigin{plugin: pg.PluginID}, pg.Title, pg.Scope, nil, blockPlace{Solo: true, SpaceWindow: sw})
	showScope := isScoped(pg.Scope)
	toolbar := ggui.Reactive(func() ggui.Widget {
		hasBar := bv.hasToolbar != nil && signal.Get(bv.hasToolbar)
		if !hasBar && !showScope {
			return widget.EmptyBox()
		}
		var row []ggui.Widget
		if hasBar && bv.Tools != nil {
			row = append(row, widget.Expanded(bv.Tools))
		} else {
			row = append(row, widget.Spacer())
		}
		if showScope && bv.Accessory != nil {
			row = append(row, bv.Accessory)
		}
		return widget.Column(
			widget.Box(widget.Row(row...).Gap(8).Align(widget.AlignCenter)).Pad(6, 12).Fill(skin.Surface1),
			hline(),
		).Stretch()
	})
	return widget.Box(widget.Column(
		toolbar,
		widget.Expanded(bv.Body),
	).Stretch()).Fill(skin.Surface0)
}
