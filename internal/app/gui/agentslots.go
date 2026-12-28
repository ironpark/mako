package gui

import (
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/keymap"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The agents by number: ⌘1 through ⌘9 go to the agents the sidebar lists,
// counted from its top as it is sorted, grouped and filtered, and to the new
// sessions under or among them (launchrows.go), and each row says the shortcut that
// goes to it. Pressed again, with its tab showing, a number hides the tab: the
// window goes back to the page of the sidebar's menu it had open last.

const (
	agentSlots      = 9
	agentSlotPrefix = "go_to_agent_"
)

// agentSlotActions are the shortcuts' action IDs, that of slot 1 first.
var agentSlotActions = func() []string {
	out := make([]string, agentSlots)
	for i := range out {
		out[i] = agentSlotPrefix + strconv.Itoa(i+1)
	}
	return out
}()

// agentSlotOf is the slot, from 1, action id goes to.
func agentSlotOf(id string) (int, bool) {
	digits, ok := strings.CutPrefix(id, agentSlotPrefix)
	if !ok {
		return 0, false
	}
	slot, err := strconv.Atoi(digits)
	return slot, err == nil && slot >= 1 && slot <= agentSlots
}

// agentAtSlot is the agent slot, 1 through agentSlots, goes to among ids,
// the agents listed from the top; ok is false when it goes to none.
func agentAtSlot(ids []string, slot int) (id string, ok bool) {
	if slot > len(ids) {
		return "", false
	}
	return ids[slot-1], true
}

// agentSlotLabels are the labels of the keys that go to each slot, that of
// slot 1 first, "" for a slot whose keys do something else: what the user has
// bound, in the settings or in actions, comes before the defaults.
func agentSlotLabels(p prefs, actions []*protocol.CustomActionInfo) []string {
	labels := make([]string, agentSlots)
	resolved, err := keymap.Resolve(p.keymapConfig(), goruntime.GOOS)
	if err != nil {
		return labels
	}
	taken := actionFileChords(p, resolved, actions)
	for i, action := range agentSlotActions {
		if b, ok := resolved.BindingOf(action); ok && !taken.has(b.ParsedSequence()) {
			labels[i] = chordLabel(b.Sequence)
		}
	}
	return labels
}

// agentSlotKeys are the labels, of agentSlotLabels, of the shortcuts that go
// to the agents ids lists, by agent.
func agentSlotKeys(labels, ids []string) map[string]string {
	keys := map[string]string{}
	for i, label := range labels {
		if id, ok := agentAtSlot(ids, i+1); ok && label != "" {
			keys[id] = label
		}
	}
	return keys
}

func sessionIDs(sessions []*protocol.SessionInfo) []string {
	ids := make([]string, len(sessions))
	for i, s := range sessions {
		ids[i] = s.GetId()
	}
	return ids
}

// listedAgents are the agents the main window's sidebar has rows of, from the
// top.
func (m *model) listedAgents() []string {
	st := newSidebarState(m)
	return m.listAgents(st, m.spaces().Space, signal.Get(st.view)).rows()
}

// listedSpaceWindowAgents is listedAgents of Space window sw.
func (m *model) listedSpaceWindowAgents(sw *spaceWindowState) []string {
	idx, _, ok := spaceIndexInSet(m.spaces(), sw.spaceID)
	if !ok {
		return nil
	}
	st := newSidebarState(m)
	return m.spaceWindowAgents(st, sw, idx).rows()
}

// slotTabs are what the main window's numbers go to: the agents its sidebar
// lists, and the new sessions where it has them.
func (m *model) slotTabs() []string {
	st, i := newSidebarState(m), m.spaces().Space
	v := signal.Get(st.view)
	return m.listedRows(m.listAgents(st, i, v), m.spaceLaunches(i, v.Filter))
}

// spaceWindowSlotTabs is slotTabs of Space window sw.
func (m *model) spaceWindowSlotTabs(sw *spaceWindowState) []string {
	idx, _, ok := spaceIndexInSet(m.spaces(), sw.spaceID)
	if !ok {
		return nil
	}
	return m.listedRows(m.spaceWindowAgents(newSidebarState(m), sw, idx), m.spaceWindowLaunches(sw))
}

// followPages keeps in last the page open last in a window, whose sidebar page
// is active: it runs under the window's owner.
func followPages(m *model, active *ggui.StateValue[string], last *string) {
	signal.Watch(activeSidebarPageDerived(m, active), func(page string) {
		if page != "" {
			*last = page
		}
	})
}

// pageBehind is the page an agent hidden gives way to: last, the one open
// last in its window, or the menu's first when there is none.
func (m *model) pageBehind(last string) string {
	pages := signal.Peek(sidebarOrder(m))
	if slices.Contains(pages, last) {
		return last
	}
	return pages[0]
}

// showsPage reports, without subscribing, whether active, a window's sidebar
// page, covers its panes.
func (m *model) showsPage(active *ggui.StateValue[string]) bool {
	return signal.Peek(activeSidebarPageDerived(m, active)) != ""
}

// goToAgent shows the agent of slot in the main window, ready to type to, or
// hides it when it is what the window shows.
func (m *model) goToAgent(slot int) {
	id, ok := agentAtSlot(signal.Untrack(m.slotTabs), slot)
	if !ok {
		return
	}
	if m.settings.onWorkspace() && !m.showsPage(m.chrome.SidebarPage) && m.layout.peekActiveTab() == id {
		m.openSidebarPage(m.pageBehind(m.chrome.lastPage))
		return
	}
	m.settings.leaveSettings()
	m.selectSession(id)
	m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
}

// goToAgentInSpaceWindow is goToAgent in Space window sw, by its own list.
func (m *model) goToAgentInSpaceWindow(owner string, sw *spaceWindowState, slot int) {
	id, ok := agentAtSlot(signal.Untrack(func() []string { return m.spaceWindowSlotTabs(sw) }), slot)
	if !ok {
		return
	}
	if !m.showsPage(sw.sidebarPage) && m.peekSpaceWindowActiveTab(sw) == id {
		signal.Set(sw.sidebarPage, m.pageBehind(sw.lastPage))
		return
	}
	m.spaceWindowSelectSession(sw, id)
	m.requestPaneKeyboardFocus(owner, sw.peekLayoutKey(), signal.Peek(sw.focusGroup))
}
