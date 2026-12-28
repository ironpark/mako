package gui

import (
	"strings"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// External session tab adoption: sessions created outside this GUI window
// (for example via `mako run` or an external OpenSession RPC) appear in the
// sidebar project counts immediately via ListSessions, but do not write to the
// workspace CRDT. Without adoption, their project tab bar stays empty or omits
// them until the user manually clicks each session row in the sidebar.
//
// Adoption places un-tabbed active top-level sessions into their project's tab
// layout without stealing focus from an active tab, while respecting:
//   - subagents (ParentSessionId != ""), which render inside their parent tab
//   - deliberate tab detaches (closeTab / closeTabInKey, and workspace CRDT
//     layout timestamps across restarts)
//   - stopped or exited sessions
//   - tabs already present in any layout or synced from another GUI window

func (m *model) markDetachedTab(id, nodeID string) {
	m.layout.markDetachedTab(id, nodeID)
}

func (m *model) resetExternalTabAdoption() {
	m.layout.resetExternalTabAdoption()
}

// externalSessionLayoutKey returns the workspace layout key where an externally
// created session s belongs, w being where the sessions are.
func (m *model) externalSessionLayoutKey(s *protocol.SessionInfo, w whereabouts) string {
	set := m.spacesNow()
	sec := sectionID(set.Projects, s)
	if sec == "" {
		return ""
	}
	at := w.of(s)
	ctx := sessionScope(set.Projects, s).context()
	if set.Space == allSpace && len(set.Spaces) > 0 {
		allKey := layoutKey(allSpaceID, ctx)
		if m.ws.layoutKey == allKey || m.ws.layouts[allKey] != nil {
			return allKey
		}
		owningSpaceID := set.spaceID(at)
		owningKey := layoutKey(owningSpaceID, ctx)
		if m.layout.spaceWindow(owningSpaceID) != nil || m.ws.layouts[owningKey] != nil {
			return owningKey
		}
		return allKey
	}
	if set.Space == allSpace {
		at = allSpace
	}
	return layoutKey(set.spaceID(at), ctx)
}

// adoptExternalSessions adds newly discovered externally-created top-level
// running/starting sessions that are not archived to their project's layout
// without stealing focus.
// Call after takeWorkspace so tabs synced from other GUI windows are already
// present in m.allTabs(). UI goroutine.
func (m *model) adoptExternalSessions(sessions []*protocol.SessionInfo, live map[string]bool) {
	l := m.layout
	if l.seenSessions == nil {
		l.seenSessions = map[string]bool{}
	}
	if l.seenNodes == nil {
		l.seenNodes = map[string]bool{}
	}
	if l.detachedTabs == nil {
		l.detachedTabs = map[string]string{}
	}

	canCheckWorkspace := m.ws != nil && m.ws.state != nil && !m.ws.giving

	// Group eligible sessions by target layout key while preserving session order.
	// Lazily initialize openTabs, where, and byKey only when a session passes
	// the cheap eligibility checks so steady-state polls allocate nothing.
	var openTabs map[string]bool
	var where whereabouts
	var hasWhere bool
	var keyOrder []string
	var byKey map[string][]*protocol.SessionInfo

	for _, s := range sessions {
		id := s.GetId()
		if id == "" || s.GetParentSessionId() != "" {
			continue
		}
		if st := s.GetState(); st != protocol.StateRunning && st != protocol.StateStarting {
			continue
		}
		if _, detached := l.detachedTabs[id]; detached {
			continue
		}
		nodeID := s.GetNodeId()
		liveNew := l.sessionsPolled && l.seenNodes[nodeID] && !l.seenSessions[id]
		startupCheck := canCheckWorkspace && (!l.wsAdopted || !l.seenNodes[nodeID])
		if !liveNew && !startupCheck {
			continue
		}
		if m.archived(id) {
			continue
		}
		if openTabs == nil {
			openTabs = map[string]bool{}
			m.forEachTab(func(tab string) { openTabs[tab] = true })
		}
		if openTabs[id] {
			continue
		}
		if !hasWhere {
			where = m.whereaboutsOf(sessions)
			hasWhere = true
		}
		key := m.externalSessionLayoutKey(s, where)
		if key == "" {
			continue
		}

		adopt := false
		if liveNew {
			// Live discovery: a brand-new session appeared on an already-known node.
			adopt = true
		} else if startupCheck {
			// Startup / newly-connected-node discovery: adopt sessions created
			// after the target project layout was last edited, or when that
			// project has never had a layout entry (nor detach tombstone) yet.
			entry := m.ws.state.GetLayouts()[key]
			if whole, _, ok := strings.Cut(key, folderMark); ok && entry == nil {
				entry = m.ws.state.GetLayouts()[whole] // its folders' tabs together, until lately
			}
			if entry == nil {
				adopt = true
			} else if clockMs := entry.GetClock().GetWallTime(); clockMs > 0 {
				if started := protocol.TimeOf(s.GetStartedAt()); !started.IsZero() && started.UnixMilli() > clockMs {
					adopt = true
				}
			}
		}
		if !adopt {
			continue
		}
		if byKey == nil {
			byKey = map[string][]*protocol.SessionInfo{}
		}
		if _, exists := byKey[key]; !exists {
			keyOrder = append(keyOrder, key)
		}
		byKey[key] = append(byKey[key], s)
		openTabs[id] = true
	}

	activatedInCurrent := false
	for _, key := range keyOrder {
		list := byKey[key]
		isCurrent := key == m.ws.layoutKey
		m.editLayoutForKey(key, func(root *layoutNode) int {
			var g *tabGroup
			if isCurrent {
				g = root.group(l.peekFocusGroup())
			}
			if g == nil {
				g = root.groups()[0]
			}
			for _, s := range list {
				id := s.GetId()
				if root.groupOf(id) != nil {
					continue
				}
				g.Tabs = append(g.Tabs, id)
				if g.Active == "" {
					g.Active = id
					if isCurrent {
						activatedInCurrent = true
					}
				}
			}
			return 0
		})
		for _, s := range list {
			l.tabNodes[s.GetId()] = s.GetNodeId()
		}
	}
	if activatedInCurrent {
		m.attachVisible()
	}

	// Update tracking state for future polls.
	for nodeID := range live {
		if !l.seenNodes[nodeID] {
			l.seenNodes[nodeID] = true
		}
	}
	for _, s := range sessions {
		if id := s.GetId(); !l.seenSessions[id] {
			l.seenSessions[id] = true
		}
		if nodeID := s.GetNodeId(); nodeID != "" && !l.seenNodes[nodeID] {
			l.seenNodes[nodeID] = true
		}
	}
	if len(l.detachedTabs) > 0 {
		for id, nodeID := range l.detachedTabs {
			if _, ok := sessionIn(sessions, id); !ok && (nodeID == "" || live[nodeID]) {
				delete(l.detachedTabs, id)
			}
		}
	}
	l.sessionsPolled = true
	if canCheckWorkspace {
		l.wsAdopted = true
	}
}
