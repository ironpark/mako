package gui

import (
	"cmp"
	"maps"
	"slices"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
	shared "github.com/ironpark/mako/internal/wire/workspace"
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

// visitLayoutTabs invokes fn for every tab ID in root without allocating
// intermediate leaf or group slices.
func visitLayoutTabs(root *layoutNode, fn func(id string)) {
	if root == nil {
		return
	}
	if root.Group != nil {
		for _, id := range root.Group.Tabs {
			fn(id)
		}
		return
	}
	visitLayoutTabs(root.First, fn)
	visitLayoutTabs(root.Second, fn)
}

// forEachTab invokes fn for every tab ID across the active layout and all
// background space layouts without allocating.
func (m *model) forEachTab(fn func(id string)) {
	for _, id := range m.layout.peekTabs() {
		fn(id)
	}
	for _, root := range m.ws.layouts {
		visitLayoutTabs(root, fn)
	}
}

// allTabs are the tabs of every layout, the one shown and those of the
// spaces not shown.
func (m *model) allTabs() []string {
	tabs := slices.Clone(m.layout.peekTabs())
	for _, root := range m.ws.layouts {
		visitLayoutTabs(root, func(id string) { tabs = append(tabs, id) })
	}
	return tabs
}

// subagentParentID returns the remembered parent session ID for id, or "".
func (m *model) subagentParentID(id string) string { return m.sessions.subagentParentID(id) }

// noteSubagentParent remembers parent and node metadata for a single subagent
// session. UI goroutine.
func (m *model) noteSubagentParent(s *protocol.SessionInfo) { m.sessions.noteSubagentParent(s) }

// noteSubagentParents remembers parent-child links for subagent sessions so
// that when a subagent exits or its node goes offline it stays grouped with
// its parent (without surfacing as a bare shell tab) and focus returns to its
// parent tab if it was active. UI goroutine.
func (m *model) noteSubagentParents(sessions []*protocol.SessionInfo) {
	m.sessions.noteSubagentParents(sessions)
}

// pruneSubagentParents keeps every remembered parent entry reachable along
// subagentParents chains from any session currently present or in open
// non-gone tabs, preserving multi-hop chains like lead -> mid -> leaf even
// when intermediate sessions are not open as tabs. Those of the sessions a
// kept one spawned stay, for tidyKeptSessions to let go of.
func (m *model) pruneSubagentParents(sessions []*protocol.SessionInfo, tabs []string, gone map[string]bool) {
	if len(m.sessions.subagentParents) == 0 {
		return
	}
	// Fast path: if every remembered subagent is still present in sessions,
	// nothing can be pruned.
	allListed := true
	for id := range m.sessions.subagentParents {
		if _, ok := sessionIn(sessions, id); !ok {
			allListed = false
			break
		}
	}
	if allListed {
		return
	}
	from := slices.DeleteFunc(slices.Clone(tabs), func(id string) bool { return gone[id] })
	set := m.spacesNow()
	hasKept := false
	for _, sp := range set.Spaces {
		if len(sp.Sessions) > 0 {
			hasKept = true
			break
		}
	}
	if hasKept {
		if kept := set.placement().Kept(); len(kept) > 0 {
			parents := m.sessions.rememberedParents()
			for key := range parents {
				if _, ok := kept.Nearest(key, parents); ok {
					_, id, _ := shared.SplitLocation(key)
					from = append(from, id)
				}
			}
		}
	}
	m.sessions.pruneSubagentParents(sessions, from, nil)
}

// dropLeftoverTabs notes the node of each session tab the list has, and
// closes, in every layout, the tabs whose sessions have been gone long
// enough. Spawned subagent tabs on the local node leave immediately once
// their session disappears from the list, while remote subagents keep the
// leftoverAfter grace period so a reconnecting node never loses live tabs
// before its sessions arrive. UI goroutine.
func (m *model) dropLeftoverTabs(sessions []*protocol.SessionInfo, live map[string]bool, now time.Time) {
	m.noteSubagentParents(sessions)
	var cfgNodeID string
	if m.cfg != nil {
		cfgNodeID = m.cfg.NodeID
	}
	selfID := cmp.Or(m.sessions.selfID(), cfgNodeID)

	var seenMissing map[string]bool
	if len(m.layout.missing) > 0 {
		seenMissing = make(map[string]bool, len(m.layout.missing))
	}
	var gone map[string]bool
	m.forEachTab(func(id string) {
		if !isSessionTab(id) {
			return
		}
		if seenMissing != nil {
			seenMissing[id] = true
		}
		if s, ok := sessionIn(sessions, id); ok {
			delete(m.layout.missing, id)
			if m.layout.tabNodes[id] != s.GetNodeId() {
				m.layout.tabNodes[id] = s.GetNodeId()
				m.workspaceChanged()
			}
			return
		}
		node, known := m.layout.tabNodes[id]
		if !known {
			if meta, ok := m.sessions.subagentMeta(id); ok && meta.nodeID != "" {
				node, known = meta.nodeID, true
			}
		}
		if known && !live[node] {
			delete(m.layout.missing, id) // out of reach, not gone
			return
		}
		if _, isSubagent := m.sessions.subagentMeta(id); isSubagent && known && selfID != "" && node == selfID {
			if gone == nil {
				gone = map[string]bool{}
			}
			gone[id] = true
			return
		}
		since, ok := m.layout.missing[id]
		if !ok {
			m.layout.missing[id] = now
			return
		}
		if now.Sub(since) >= leftoverAfter {
			if gone == nil {
				gone = map[string]bool{}
			}
			gone[id] = true
		}
	})
	if seenMissing != nil {
		maps.DeleteFunc(m.layout.missing, func(id string, _ time.Time) bool { return !seenMissing[id] })
	}
	if len(gone) == 0 {
		if len(m.sessions.subagentParents) > 0 {
			// Only collect session tabs when pruning is actually needed.
			allListed := true
			for id := range m.sessions.subagentParents {
				if _, ok := sessionIn(sessions, id); !ok {
					allListed = false
					break
				}
			}
			if !allListed {
				tabs := slices.DeleteFunc(m.allTabs(), func(id string) bool { return !isSessionTab(id) })
				m.pruneSubagentParents(sessions, tabs, nil)
			}
		}
		return
	}
	tabs := slices.DeleteFunc(m.allTabs(), func(id string) bool { return !isSessionTab(id) })
	if slices.ContainsFunc(m.layout.peekTabs(), func(id string) bool { return gone[id] }) {
		m.editLayout(func(root *layoutNode) int {
			removeGoneTabs(root, gone, m.sessions.subagentParents)
			return 0
		})
	}
	bgChanged := false
	for key, root := range m.ws.layouts {
		if root == nil {
			continue
		}
		hasGone := false
		visitLayoutTabs(root, func(id string) {
			if gone[id] {
				hasGone = true
			}
		})
		if !hasGone {
			continue
		}
		next := root.clone()
		removeGoneTabs(next, gone, m.sessions.subagentParents)
		m.ws.layouts[key] = next.prune()
		bgChanged = true
	}
	if bgChanged {
		m.bumpWorkspaceRev()
	}
	for id := range gone {
		delete(m.layout.missing, id)
		delete(m.layout.tabNodes, id)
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
	return m.layout.keptTabNodes(layouts)
}
