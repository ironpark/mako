package gui

import (
	"slices"

	"github.com/ironpark/ggui"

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
	if m.detachedTabs == nil {
		m.detachedTabs = map[string]string{}
	}
	m.detachedTabs[id] = nodeID
}

func (m *model) resetExternalTabAdoption() {
	m.seenSessions = map[string]bool{}
	m.seenNodes = map[string]bool{}
	m.detachedTabs = map[string]string{}
	m.sessionsPolled = false
	m.wsAdopted = false
}

// externalSessionLayoutKey returns the workspace layout key where an externally
// created session s belongs.
func (m *model) externalSessionLayoutKey(s *protocol.SessionInfo, sessions []*protocol.SessionInfo) string {
	set := m.spacesNow()
	sec := sectionID(set.Projects, s)
	if sec == "" {
		return ""
	}
	var owners []string
	if o := s.GetOwner(); o != "" {
		owners = append(owners, o)
	}
	for _, other := range sessions {
		if o := other.GetOwner(); o != "" && sectionID(set.Projects, other) == sec && !slices.Contains(owners, o) {
			owners = append(owners, o)
		}
	}
	ctx := projectContext(sec)
	if set.Space == allSpace && len(set.Spaces) > 0 {
		allKey := layoutKey(allSpaceID, ctx)
		if m.ws.layoutKey == allKey || m.ws.layouts[allKey] != nil {
			return allKey
		}
		idx, _ := set.placeOf(sec, owners)
		owningSpaceID := set.spaceID(idx)
		owningKey := layoutKey(owningSpaceID, ctx)
		if m.spaceWindows[owningSpaceID] != nil || m.ws.layouts[owningKey] != nil {
			return owningKey
		}
		return allKey
	}
	spaceID := set.spaceID(set.Space)
	if !set.showsSection(set.Space, sec, owners) {
		idx, _ := set.placeOf(sec, owners)
		spaceID = set.spaceID(idx)
	}
	return layoutKey(spaceID, ctx)
}

// adoptExternalSessions adds newly discovered externally-created top-level
// running/starting sessions to their project's layout without stealing focus.
// Call after takeWorkspace so tabs synced from other GUI windows are already
// present in m.allTabs(). UI goroutine.
func (m *model) adoptExternalSessions(sessions []*protocol.SessionInfo, live map[string]bool) {
	if m.seenSessions == nil {
		m.seenSessions = map[string]bool{}
	}
	if m.seenNodes == nil {
		m.seenNodes = map[string]bool{}
	}
	if m.detachedTabs == nil {
		m.detachedTabs = map[string]string{}
	}

	openTabs := map[string]bool{}
	for _, id := range m.allTabs() {
		openTabs[id] = true
	}

	present := make(map[string]bool, len(sessions))
	for _, s := range sessions {
		present[s.GetId()] = true
	}

	// Group eligible sessions by target layout key while preserving session order.
	var keyOrder []string
	byKey := map[string][]*protocol.SessionInfo{}
	canCheckWorkspace := m.ws != nil && m.ws.state != nil && !m.ws.giving

	for _, s := range sessions {
		id := s.GetId()
		if id == "" || openTabs[id] {
			continue
		}
		if s.GetParentSessionId() != "" {
			continue
		}
		if st := s.GetState(); st != protocol.StateRunning && st != protocol.StateStarting {
			continue
		}
		if _, detached := m.detachedTabs[id]; detached {
			continue
		}
		nodeID := s.GetNodeId()
		key := m.externalSessionLayoutKey(s, sessions)
		if key == "" {
			continue
		}

		adopt := false
		if m.sessionsPolled && m.seenNodes[nodeID] && !m.seenSessions[id] {
			// Live discovery: a brand-new session appeared on an already-known node.
			adopt = true
		} else if canCheckWorkspace && (!m.wsAdopted || !m.seenNodes[nodeID]) {
			// Startup / newly-connected-node discovery: adopt sessions created
			// after the target project layout was last edited, or when that
			// project has never had a layout entry (nor detach tombstone) yet.
			entry := m.ws.state.GetLayouts()[key]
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
				g = root.group(ggui.Peek(m.FocusGroup))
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
			m.tabNodes[s.GetId()] = s.GetNodeId()
		}
	}
	if activatedInCurrent {
		m.attachVisible()
	}

	// Update tracking state for future polls.
	for nodeID := range live {
		m.seenNodes[nodeID] = true
	}
	for _, s := range sessions {
		m.seenSessions[s.GetId()] = true
		if nodeID := s.GetNodeId(); nodeID != "" {
			m.seenNodes[nodeID] = true
		}
	}
	for id, nodeID := range m.detachedTabs {
		if !present[id] && (nodeID == "" || live[nodeID]) {
			delete(m.detachedTabs, id)
		}
	}
	m.sessionsPolled = true
	if canCheckWorkspace {
		m.wsAdopted = true
	}
}
