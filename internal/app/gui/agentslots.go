package gui

import (
	goruntime "runtime"
	"strconv"
	"strings"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/keymap"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The agents by number: ⌘1 through ⌘9 go to the agents the sidebar lists,
// counted from its top as it is sorted, grouped and filtered, and each row
// says the shortcut that goes to it. Pressed again, with its agent showing, a
// number opens the sidebar page as far down the menu above the projects.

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

// listedAgents are the agents the main window's sidebar lists, from the top.
func (m *model) listedAgents() []string {
	st := newSidebarState(m)
	return m.listAgents(st, m.spaces().Space, signal.Get(st.view)).ids()
}

// listedSpaceWindowAgents is listedAgents of Space window sw.
func (m *model) listedSpaceWindowAgents(sw *spaceWindowState) []string {
	idx, _, ok := spaceIndexInSet(m.spaces(), sw.spaceID)
	if !ok {
		return nil
	}
	st := newSidebarState(m)
	return m.spaceWindowAgents(st, sw, idx).ids()
}

// pageAtSlot is the sidebar page slot goes to, counted from the top of the
// menu as the user has ordered it; ok is false when it goes to none.
func (m *model) pageAtSlot(slot int) (block string, ok bool) {
	pages := signal.Peek(sidebarOrder(m))
	if slot > len(pages) {
		return "", false
	}
	return pages[slot-1], true
}

// showsPage reports, without subscribing, whether active, a window's sidebar
// page, covers its panes.
func (m *model) showsPage(active *ggui.StateValue[string]) bool {
	return signal.Untrack(func() bool {
		_, ok := activeSidebarPageDef(m, active)
		return ok
	})
}

// goToAgent shows the agent of slot in the main window, ready to type to, or
// the page of slot when that agent is what the window shows.
func (m *model) goToAgent(slot int) {
	id, ok := agentAtSlot(signal.Untrack(m.listedAgents), slot)
	if !ok {
		return
	}
	if m.settings.onWorkspace() && !m.showsPage(m.chrome.SidebarPage) && m.layout.peekActiveTab() == id {
		if page, ok := m.pageAtSlot(slot); ok {
			m.openSidebarPage(page)
			return
		}
	}
	m.settings.leaveSettings()
	m.selectSession(id)
	m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
}

// goToAgentInSpaceWindow is goToAgent in Space window sw, by its own list.
func (m *model) goToAgentInSpaceWindow(owner string, sw *spaceWindowState, slot int) {
	id, ok := agentAtSlot(signal.Untrack(func() []string { return m.listedSpaceWindowAgents(sw) }), slot)
	if !ok {
		return
	}
	if !m.showsPage(sw.sidebarPage) && m.peekSpaceWindowActiveTab(sw) == id {
		if page, ok := m.pageAtSlot(slot); ok {
			signal.Set(sw.sidebarPage, page)
			return
		}
	}
	m.spaceWindowSelectSession(sw, id)
	m.requestPaneKeyboardFocus(owner, sw.peekLayoutKey(), signal.Peek(sw.focusGroup))
}
