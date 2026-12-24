package gui

import (
	"strconv"
	"strings"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The agents by number: ⌘1 through ⌘9 go to the agents the sidebar lists,
// counted from its top as it is sorted, grouped and filtered, and each row
// says the shortcut that goes to it.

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

// agentSlotKeys are the labels of the shortcuts that go to the agents ids
// lists, by agent: the lowest slot's where several go to one.
func agentSlotKeys(p prefs, ids []string) map[string]string {
	keys := map[string]string{}
	for i, action := range agentSlotActions {
		id, ok := agentAtSlot(ids, i+1)
		if !ok || keys[id] != "" {
			continue
		}
		if chord := shortcutChordOf(p, action); chord != "" {
			keys[id] = chordLabel(chord)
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

// goToAgent shows the agent of slot in the main window, ready to type to.
func (m *model) goToAgent(slot int) {
	ids := signal.Untrack(func() []string {
		st := newSidebarState(m)
		return m.listAgents(st, m.spaces().Space, signal.Get(st.view)).ids()
	})
	if id, ok := agentAtSlot(ids, slot); ok {
		m.selectSession(id)
		m.requestPaneKeyboardFocus("", m.ws.layoutKey, m.layout.peekFocusGroup())
	}
}

// goToAgentInSpaceWindow is goToAgent in Space window sw, by its own list.
func (m *model) goToAgentInSpaceWindow(owner string, sw *spaceWindowState, slot int) {
	ids := signal.Untrack(func() []string {
		idx, _, ok := spaceIndexInSet(m.spaces(), sw.spaceID)
		if !ok {
			return nil
		}
		st := newSidebarState(m)
		sessions, _ := m.spaceWindowAgents(sw, m.spaceSections(st, idx), signal.Get(st.view).Sort)
		return sessionIDs(sessions)
	})
	if id, ok := agentAtSlot(ids, slot); ok {
		m.spaceWindowSelectSession(sw, id)
		m.requestPaneKeyboardFocus(owner, sw.peekLayoutKey(), signal.Peek(sw.focusGroup))
	}
}
