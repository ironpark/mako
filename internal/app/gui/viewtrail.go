package gui

import (
	"slices"
	"strings"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

// What a window showed before: an agent's number pressed again hides the
// agent and goes back to it.

// viewPlace is what a window's center shows: the settings, a sidebar page,
// or a tab among the panes of a layout key.
type viewPlace struct {
	Settings bool
	Page     string
	Key, Tab string
}

// viewTrail is the places a window has shown, each once, the latest first.
type viewTrail []viewPlace

// viewTrailMax is how many places a trail keeps: enough to have one still
// open after others closed.
const viewTrailMax = 32

// note puts p, the place shown now, first.
func (t viewTrail) note(p viewPlace) viewTrail {
	if p == (viewPlace{}) || len(t) > 0 && t[0] == p {
		return t
	}
	out := append(viewTrail{p}, slices.DeleteFunc(slices.Clone(t), func(q viewPlace) bool { return q == p })...)
	return out[:min(len(out), viewTrailMax)]
}

// back shows the latest place other than tab that show can still show.
func (t viewTrail) back(tab string, show func(viewPlace) bool) bool {
	for _, p := range t {
		if p.Tab != tab && show(p) {
			return true
		}
	}
	return false
}

// followViews keeps the main window's trails, one for each space: it runs
// under the window's owner.
func followViews(m *model) {
	signal.Effect(func(ggui.Read) ggui.Cleanup {
		space, p := m.shownPlace()
		signal.UntrackDo(func() { m.viewTrails[space] = m.viewTrails[space].note(p) })
		return nil
	})
}

// shownPlace is what the main window shows, and the space it is in.
func (m *model) shownPlace() (space string, p viewPlace) {
	set := m.spaces()
	space = set.spaceID(set.Space)
	page, onPage := activeSidebarPageDef(m, m.chrome.SidebarPage)
	m.layout.tree()
	tab, key := m.layout.activeTab(), m.ws.layoutKey
	switch {
	case signal.Get(m.settings.Page) == "settings":
		p.Settings = true
	case onPage:
		p.Page = page.Block
	case tab != "" && keySpace(key) == space:
		p.Key, p.Tab = key, tab
	}
	return space, p
}

// showPlace shows p in the main window, or reports false when it has closed.
func (m *model) showPlace(p viewPlace) bool {
	switch {
	case p.Settings:
		m.settings.enter("")
	case p.Page != "":
		if !m.hasSidebarPage(p.Page) {
			return false
		}
		m.openSidebarPage(p.Page)
	default:
		if m.peekLayoutForKey(p.Key).groupOf(p.Tab) == nil {
			return false
		}
		space, context, _ := strings.Cut(p.Key, "|")
		m.ws.contexts[space] = context
		m.showLayout(p.Key)
		m.showTab(p.Tab)
		m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
	}
	return true
}

// followSpaceWindowViews is followViews of Space window sw.
func followSpaceWindowViews(m *model, sw *spaceWindowState) {
	signal.Effect(func(ggui.Read) ggui.Cleanup {
		p := m.shownSpaceWindowPlace(sw)
		signal.UntrackDo(func() { sw.trail = sw.trail.note(p) })
		return nil
	})
}

// shownSpaceWindowPlace is what Space window sw shows.
func (m *model) shownSpaceWindowPlace(sw *spaceWindowState) viewPlace {
	if page, ok := activeSidebarPageDef(m, sw.sidebarPage); ok {
		return viewPlace{Page: page.Block}
	}
	if tab := m.spaceWindowActiveTab(sw); tab != "" {
		return viewPlace{Key: sw.layoutKey(), Tab: tab}
	}
	return viewPlace{}
}

// showPlaceInSpaceWindow is showPlace in Space window sw, whose dialog owner
// is owner.
func (m *model) showPlaceInSpaceWindow(owner string, sw *spaceWindowState, p viewPlace) bool {
	if p.Page != "" {
		if !m.hasSidebarPage(p.Page) {
			return false
		}
		signal.Set(sw.sidebarPage, p.Page)
		return true
	}
	if m.peekLayoutForKey(p.Key).groupOf(p.Tab) == nil {
		return false
	}
	_, context, _ := strings.Cut(p.Key, "|")
	signal.Set(sw.sidebarPage, "")
	signal.Set(sw.context, context)
	m.ws.contexts[sw.spaceID] = context
	signal.Set(sw.focusGroup, m.activateTabInKey(p.Key, signal.Peek(sw.focusGroup), p.Tab))
	m.syncSpaceWindowScope(sw, p.Tab)
	m.requestPaneKeyboardFocus(owner, p.Key, signal.Peek(sw.focusGroup))
	return true
}

// hasSidebarPage reports whether the sidebar's menu has the page named block.
func (m *model) hasSidebarPage(block string) bool {
	_, ok := findSidebarPage(allSidebarPages(signal.Peek(m.plugins.List)), block)
	return ok
}

// firstSidebarPage is the page at the top of the sidebar's menu, which goes
// first when a window has shown nothing else.
func (m *model) firstSidebarPage() viewPlace {
	return viewPlace{Page: signal.Peek(sidebarOrder(m))[0]}
}
