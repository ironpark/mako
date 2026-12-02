package gui

import (
	"cmp"
	"maps"
	"slices"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// Leftover tabs: a layout written down, or another node's, can hold tabs
// of sessions that are gone, killed while the window was closed or by
// another window. Such a tab has nothing to attach to; it leaves once its
// session has been missing from the mesh's list for leftoverAfter while
// the session's node was live. A tab whose node is not live stays, as its
// session may run on, out of reach. The node of each session tab is
// written down with the workspace for this, as a tab's ID does not say it;
// a tab whose node was never written down is taken for gone as one whose
// node is live.

// leftoverAfter is how long a tab's session is missing before the tab
// leaves: longer than a peer's state stays fresh (stateFresh in the
// daemon), so that a node just come back has sent its sessions.
const leftoverAfter = 30 * time.Second

// liveWithin is how recently a node was seen to be taken for live.
const liveWithin = 20 * time.Second

// liveNodes are the nodes whose sessions the mesh's list would hold: this
// daemon's, and those the window can drive and has seen of late.
func liveNodes(self *protocol.Node, nodes []*protocol.Node, now time.Time) map[string]bool {
	live := map[string]bool{self.GetId(): true}
	for _, n := range nodes {
		if reachable(n) && now.Sub(protocol.TimeOf(n.GetLastSeen())) <= liveWithin {
			live[n.GetId()] = true
		}
	}
	return live
}

// allTabs are the tabs of every layout, the one shown and those of the
// spaces not shown.
func (m *model) allTabs() []string {
	tabs := slices.Clone(ggui.Peek(m.Tabs))
	for _, root := range m.ws.layouts {
		for _, g := range root.groups() {
			tabs = append(tabs, g.Tabs...)
		}
	}
	return tabs
}

// subagentParentID returns the remembered parent session ID for id, or "".
func (m *model) subagentParentID(id string) string {
	return m.subagentParents[id].parentID
}

// noteSubagentParent remembers parent and node metadata for a single subagent
// session. UI goroutine.
func (m *model) noteSubagentParent(s *protocol.SessionInfo) {
	if s == nil || s.GetId() == "" || s.GetParentSessionId() == "" {
		return
	}
	if m.subagentParents == nil {
		m.subagentParents = map[string]subagentParent{}
	}
	m.subagentParents[s.GetId()] = subagentParent{
		parentID:     s.GetParentSessionId(),
		parentNodeID: cmp.Or(s.GetParentNodeId(), s.GetNodeId()),
		nodeID:       s.GetNodeId(),
	}
}

// noteSubagentParents remembers parent-child links for subagent sessions so
// that when a subagent exits or its node goes offline it stays grouped with
// its parent (without surfacing as a bare shell tab) and focus returns to its
// parent tab if it was active. UI goroutine.
func (m *model) noteSubagentParents(sessions []*protocol.SessionInfo) {
	if m.subagentParents == nil {
		m.subagentParents = map[string]subagentParent{}
	}
	for _, s := range sessions {
		m.noteSubagentParent(s)
	}
}

// pruneSubagentParents keeps every remembered parent entry reachable along
// subagentParents chains from any session currently present or in open
// non-gone tabs, preserving multi-hop chains like lead -> mid -> leaf even
// when intermediate sessions are not open as tabs.
func (m *model) pruneSubagentParents(sessions []*protocol.SessionInfo, tabs []string, gone map[string]bool) {
	if len(m.subagentParents) == 0 {
		return
	}
	keep := map[string]bool{}
	markChain := func(id string) {
		for cur := id; cur != "" && !keep[cur]; {
			keep[cur] = true
			meta, ok := m.subagentParents[cur]
			if !ok {
				break
			}
			cur = meta.parentID
		}
	}
	for _, s := range sessions {
		if id := s.GetId(); id != "" {
			markChain(id)
		}
	}
	for _, id := range tabs {
		if !gone[id] {
			markChain(id)
		}
	}
	maps.DeleteFunc(m.subagentParents, func(id string, _ subagentParent) bool {
		return !keep[id]
	})
}

// dropLeftoverTabs notes the node of each session tab the list has, and
// closes, in every layout, the tabs whose sessions have been gone long
// enough. Spawned subagent tabs on the local node leave immediately once
// their session disappears from the list, while remote subagents keep the
// leftoverAfter grace period so a reconnecting node never loses live tabs
// before its sessions arrive. UI goroutine.
func (m *model) dropLeftoverTabs(sessions []*protocol.SessionInfo, live map[string]bool, now time.Time) {
	m.noteSubagentParents(sessions)
	tabs := slices.DeleteFunc(m.allTabs(), func(id string) bool { return !isSessionTab(id) })
	maps.DeleteFunc(m.missing, func(id string, _ time.Time) bool { return !slices.Contains(tabs, id) })
	var cfgNodeID string
	if m.cfg != nil {
		cfgNodeID = m.cfg.NodeID
	}
	selfID := cmp.Or(ggui.Peek(m.Conn).Self.GetId(), cfgNodeID)
	gone := map[string]bool{}
	for _, id := range tabs {
		if s, ok := sessionIn(sessions, id); ok {
			delete(m.missing, id)
			if m.tabNodes[id] != s.GetNodeId() {
				m.tabNodes[id] = s.GetNodeId()
				m.workspaceChanged()
			}
			continue
		}
		node, known := m.tabNodes[id]
		if !known {
			if meta, ok := m.subagentParents[id]; ok && meta.nodeID != "" {
				node, known = meta.nodeID, true
			}
		}
		if known && !live[node] {
			delete(m.missing, id) // out of reach, not gone
			continue
		}
		if _, isSubagent := m.subagentParents[id]; isSubagent && known && selfID != "" && node == selfID {
			gone[id] = true
			continue
		}
		since, ok := m.missing[id]
		if !ok {
			m.missing[id] = now
			continue
		}
		if now.Sub(since) >= leftoverAfter {
			gone[id] = true
		}
	}
	if len(gone) == 0 {
		m.pruneSubagentParents(sessions, tabs, nil)
		return
	}
	if slices.ContainsFunc(ggui.Peek(m.Tabs), func(id string) bool { return gone[id] }) {
		m.editLayout(func(root *layoutNode) int {
			removeGoneTabs(root, gone, m.subagentParents)
			return 0
		})
	}
	bgChanged := false
	for key, root := range m.ws.layouts {
		if root == nil {
			continue
		}
		hasGone := false
		for _, g := range root.groups() {
			if slices.ContainsFunc(g.Tabs, func(id string) bool { return gone[id] }) {
				hasGone = true
				break
			}
		}
		if !hasGone {
			continue
		}
		next := root.clone()
		removeGoneTabs(next, gone, m.subagentParents)
		m.ws.layouts[key] = next.prune()
		bgChanged = true
	}
	if bgChanged {
		m.bumpWorkspaceRev()
	}
	for id := range gone {
		delete(m.missing, id)
		delete(m.tabNodes, id)
	}
	m.pruneSubagentParents(sessions, tabs, gone)
	m.forgetClosedTabs()
	m.workspaceChanged()
}

// removeGoneTabs removes every tab in gone from every pane in root. If a
// pane's active tab was a subagent that left and an ancestor of it remains in
// the pane, focus returns to that ancestor instead of an unrelated neighbour.
func removeGoneTabs(root *layoutNode, gone map[string]bool, parents map[string]subagentParent) {
	if root == nil {
		return
	}
	preferred := map[int]string{}
	for _, g := range root.groups() {
		if g.Active == "" || !gone[g.Active] {
			continue
		}
		seen := map[string]bool{g.Active: true}
		for cur := parents[g.Active].parentID; cur != "" && !seen[cur]; cur = parents[cur].parentID {
			seen[cur] = true
			if !gone[cur] && slices.Contains(g.Tabs, cur) {
				preferred[g.ID] = cur
				break
			}
		}
	}
	root.removeSet(gone)
	for id, want := range preferred {
		if g := root.group(id); g != nil && slices.Contains(g.Tabs, want) {
			g.Active = want
		}
	}
}

// keptTabNodes are the nodes of the session tabs among layouts, as the
// workspace writes them down.
func (m *model) keptTabNodes(layouts map[string]*layoutNode) map[string]string {
	kept := map[string]string{}
	for _, root := range layouts {
		for _, g := range root.groups() {
			for _, id := range g.Tabs {
				if node, ok := m.tabNodes[id]; ok {
					kept[id] = node
				}
			}
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}
