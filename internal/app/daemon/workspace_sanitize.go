package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/wire/crdtwire"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
	"github.com/ironpark/mako/pkg/crdt"
)

var errAgentBlockInWindowLayout = errors.New("agent blocks cannot be persisted in window layouts")

// layoutDocHasAgentBlock reports whether doc's root or compact tree places any
// "agent:" block. Agent blocks are rendered exclusively through the in-memory
// overlay and must never be persisted into shared WindowLayouts.
func layoutDocHasAgentBlock(doc *layoutdoc.Doc) bool {
	if doc == nil {
		return false
	}
	found := false
	for _, root := range []*layoutdoc.Node{doc.Root, doc.Compact} {
		if root == nil {
			continue
		}
		root.Walk(nil, func(path []*layoutdoc.Node) bool {
			n := path[len(path)-1]
			if n.Kind == layoutdoc.KindBlock && strings.HasPrefix(strings.TrimSpace(n.Block), "agent:") {
				found = true
				return false
			}
			return true
		})
		if found {
			return true
		}
	}
	return false
}

// stripAgentBlockNode returns n with every "agent:" block removed, pruning
// containers left empty and adjusting stack active indices.
func stripAgentBlockNode(n *layoutdoc.Node) *layoutdoc.Node {
	if n == nil {
		return nil
	}
	if n.Kind == layoutdoc.KindBlock {
		if strings.HasPrefix(strings.TrimSpace(n.Block), "agent:") {
			return nil
		}
		return n
	}
	if len(n.Children) == 0 {
		return n
	}
	chosen := n.Active
	kids := make([]*layoutdoc.Node, 0, len(n.Children))
	active, gone := -1, 0
	for i, c := range n.Children {
		kept := stripAgentBlockNode(c)
		if kept == nil {
			if i < chosen {
				gone++
			}
			continue
		}
		if i == chosen {
			active = len(kids)
		}
		kids = append(kids, kept)
	}
	if len(kids) == 0 {
		return nil
	}
	if active < 0 {
		active = min(max(chosen-gone, 0), len(kids)-1)
	}
	n.Children, n.Active = kids, active
	return n
}

func jsonContainsAgentBlockPrefix(raw []byte) bool {
	if bytes.Contains(raw, []byte("agent:")) {
		return true
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	var walk func(any) bool
	walk = func(x any) bool {
		switch x := x.(type) {
		case string:
			return strings.HasPrefix(strings.TrimSpace(x), "agent:")
		case []any:
			return slices.ContainsFunc(x, walk)
		case map[string]any:
			for k, val := range x {
				if strings.HasPrefix(strings.TrimSpace(k), "agent:") || walk(val) {
					return true
				}
			}
		}
		return false
	}
	return walk(v)
}

// stripAgentBlocksFromLayoutJSON removes all "agent:" blocks from a serialized
// layoutdoc JSON payload. When raw contains no agent blocks it is returned
// untouched with changed == false. If stripping leaves no drawable root,
// deleteEntry is true.
func stripAgentBlocksFromLayoutJSON(raw []byte) (cleaned []byte, changed bool, deleteEntry bool) {
	if len(raw) == 0 {
		return raw, false, false
	}
	cat := layoutdoc.BuiltinCatalog()
	doc, err := layoutdoc.Parse(raw, cat)
	if err != nil {
		if jsonContainsAgentBlockPrefix(raw) {
			return nil, true, true
		}
		return raw, false, false
	}
	if !layoutDocHasAgentBlock(doc) {
		return raw, false, false
	}
	doc.Root = stripAgentBlockNode(doc.Root)
	if doc.Compact != nil {
		doc.Compact = stripAgentBlockNode(doc.Compact)
	}
	if doc.Root == nil {
		return nil, true, true
	}
	if err := doc.Check(cat); err != nil {
		if doc.Compact != nil {
			doc.Compact = nil
			if doc.Check(cat) != nil {
				return nil, true, true
			}
		} else {
			return nil, true, true
		}
	}
	body, err := json.Marshal(doc)
	if err != nil {
		return nil, true, true
	}
	return body, true, false
}

// isSSHWorkspaceKey reports whether a workspace map key (location, section,
// pinned project, or scoped layout key) references a node-local SSH host.
func isSSHWorkspaceKey(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	if isSSHNodeID(key) {
		return true
	}
	if _, ctx, ok := strings.Cut(key, "|"); ok {
		if sec, ok := strings.CutPrefix(ctx, "project:"); ok {
			key = sec
		}
	}
	// A project's ID can be a folder's key, with a NUL of its own, so the node
	// may come after any of them, or after the mark of a folder in a layout key.
	return slices.ContainsFunc(strings.FieldsFunc(key, func(c rune) bool { return c == 0 || c == '\x1f' }), func(part string) bool {
		return isSSHNodeID(strings.TrimPrefix(part, "free:"))
	})
}

type paneLayoutDoc struct {
	ID       int            `json:"ID"`
	Group    *paneGroupDoc  `json:"Group,omitempty"`
	Vertical bool           `json:"Vertical,omitempty"`
	Ratio    float64        `json:"Ratio,omitempty"`
	First    *paneLayoutDoc `json:"First,omitempty"`
	Second   *paneLayoutDoc `json:"Second,omitempty"`
	Focused  int            `json:"Focused,omitempty"`
	Zoomed   int            `json:"Zoomed,omitempty"`
}

func (n *paneLayoutDoc) hasGroup(id int) bool {
	if n == nil || id <= 0 {
		return false
	}
	if n.Group != nil {
		return n.Group.ID == id
	}
	return n.First.hasGroup(id) || n.Second.hasGroup(id)
}
func (n *paneLayoutDoc) groupCount() int {
	if n == nil {
		return 0
	}
	if n.Group != nil {
		return 1
	}
	return n.First.groupCount() + n.Second.groupCount()
}

func clearInnerPaneRootFlags(n *paneLayoutDoc) {
	if n == nil {
		return
	}
	n.Focused = 0
	n.Zoomed = 0
	clearInnerPaneRootFlags(n.First)
	clearInnerPaneRootFlags(n.Second)
}

type paneGroupDoc struct {
	ID     int      `json:"ID"`
	Tabs   []string `json:"Tabs,omitempty"`
	Active string   `json:"Active,omitempty"`
}

func stripSSHTabsFromPaneTree(n *paneLayoutDoc, hidden func(string) bool) (*paneLayoutDoc, bool) {
	if n == nil {
		return nil, false
	}
	if n.Group != nil {
		kept := make([]string, 0, len(n.Group.Tabs))
		removed := false
		for _, tab := range n.Group.Tabs {
			if hidden(tab) {
				removed = true
				continue
			}
			kept = append(kept, tab)
		}
		if hidden(n.Group.Active) || (removed && n.Group.Active != "" && !slices.Contains(kept, n.Group.Active)) {
			removed = true
			if len(kept) > 0 {
				n.Group.Active = kept[0]
			} else {
				n.Group.Active = ""
			}
		}
		if !removed {
			return n, false
		}
		if len(kept) == 0 {
			return nil, true
		}
		n.Group.Tabs = kept
		return n, true
	}
	first, c1 := stripSSHTabsFromPaneTree(n.First, hidden)
	second, c2 := stripSSHTabsFromPaneTree(n.Second, hidden)
	if !c1 && !c2 {
		return n, false
	}
	switch {
	case first == nil && second == nil:
		return nil, true
	case first == nil:
		return second, true
	case second == nil:
		return first, true
	default:
		n.First, n.Second = first, second
		return n, true
	}
}

func stripSSHTabsFromPaneEntry(doc []byte, tabNodes map[string]string, isHidden func(string) bool) ([]byte, map[string]string, bool, bool) {
	hidden := func(id string) bool {
		if id == "" {
			return false
		}
		if isHidden != nil && isHidden(id) {
			return true
		}
		return isSSHNodeID(tabNodes[id])
	}
	changed := false
	cleanedNodes := tabNodes
	for tab, node := range tabNodes {
		if isSSHNodeID(node) || hidden(tab) {
			if !changed {
				cleanedNodes = maps.Clone(tabNodes)
				changed = true
			}
			delete(cleanedNodes, tab)
		}
	}
	if len(cleanedNodes) == 0 && changed {
		cleanedNodes = nil
	}
	if len(doc) == 0 {
		return doc, cleanedNodes, changed, false
	}
	var root paneLayoutDoc
	if err := json.Unmarshal(doc, &root); err != nil {
		return doc, cleanedNodes, changed, false
	}
	origFocused, origZoomed := root.Focused, root.Zoomed
	pruned, docChanged := stripSSHTabsFromPaneTree(&root, hidden)
	if !docChanged {
		return doc, cleanedNodes, changed, false
	}
	if pruned == nil {
		return nil, nil, true, true
	}
	clearInnerPaneRootFlags(pruned)
	if pruned.hasGroup(origFocused) {
		pruned.Focused = origFocused
	}
	if pruned.groupCount() > 1 && pruned.hasGroup(origZoomed) && (pruned.Focused == 0 || pruned.Focused == origZoomed) {
		pruned.Zoomed = origZoomed
	}
	out, err := json.Marshal(pruned)
	if err != nil {
		return nil, nil, true, true
	}
	return out, cleanedNodes, true, false
}

func collectSSHTabsFromLayouts(states ...*protocol.WorkspaceState) map[string]bool {
	out := map[string]bool{}
	for _, st := range states {
		if st == nil {
			continue
		}
		for _, l := range st.GetLayouts() {
			for tab, node := range l.GetTabNodes() {
				if isSSHNodeID(node) {
					out[tab] = true
				}
			}
		}
	}
	return out
}

// sanitizeWorkspaceDelta strips any "agent:" window-layout blocks and any
// direct-SSH tabs, tab-node mappings, names, pins, or project locations from a
// front-end or peer delta before stamping and merging it into shared CRDT state.
func sanitizeWorkspaceDelta(delta, existing *protocol.WorkspaceState, isSSHSession func(string) bool) {
	if delta == nil {
		return
	}
	sshTabs := collectSSHTabsFromLayouts(delta, existing)
	isHiddenSession := func(id string) bool {
		id = strings.TrimSpace(id)
		return id != "" && (sshTabs[id] || (isSSHSession != nil && isSSHSession(id)))
	}
	isSSHKey := func(k string) bool {
		return isHiddenSession(k) || isSSHWorkspaceKey(k)
	}
	isSSHSessionKey := func(k string) bool { // a workspace.SessionKey
		node, id, _ := workspace.SplitLocation(k)
		return isSSHNodeID(node) || isHiddenSession(id)
	}

	for name, l := range delta.GetWindowLayouts() {
		if l == nil || l.GetDeleted() || len(l.GetDoc()) == 0 {
			continue
		}
		cleaned, stripped, del := stripAgentBlocksFromLayoutJSON(l.GetDoc())
		if !stripped {
			continue
		}
		if del {
			if existing != nil && workspace.WindowLayout(existing, name) != nil {
				l.Deleted = true
				l.Doc = nil
			} else {
				delete(delta.WindowLayouts, name)
			}
		} else {
			l.Doc = cleaned
		}
	}

	for key, l := range delta.GetLayouts() {
		if l == nil {
			continue
		}
		if isSSHWorkspaceKey(key) {
			if !l.GetDeleted() {
				delete(delta.Layouts, key)
			} else {
				l.Doc = nil
				l.TabNodes = nil
			}
			continue
		}
		if l.GetDeleted() {
			for tab, node := range l.GetTabNodes() {
				if isSSHNodeID(node) || isHiddenSession(tab) {
					delete(l.TabNodes, tab)
				}
			}
			continue
		}
		cleaned, cleanedNodes, stripped, del := stripSSHTabsFromPaneEntry(l.GetDoc(), l.GetTabNodes(), isHiddenSession)
		if !stripped {
			continue
		}
		if del {
			if existing != nil && workspace.Layout(existing, key) != nil {
				l.Deleted = true
				l.Doc = nil
				l.TabNodes = nil
			} else {
				delete(delta.Layouts, key)
			}
		} else {
			l.Doc = cleaned
			l.TabNodes = cleanedNodes
		}
	}

	for key, reg := range delta.GetNames() {
		if isSSHKey(key) && reg.GetValue() != "" {
			delete(delta.Names, key)
		}
	}
	for key := range delta.GetLooks() {
		if isSSHKey(key) {
			delete(delta.Looks, key)
		}
	}
	for _, sessions := range []map[string]*protocol.ElementMeta{delta.GetPinnedSessions(), delta.GetArchivedSessions()} {
		for key, meta := range sessions {
			if isHiddenSession(key) && meta.GetAddedAt() != nil {
				delete(sessions, key)
			}
		}
	}
	for _, projects := range []map[string]*protocol.ElementMeta{delta.GetPinnedProjects(), delta.GetArchivedProjects()} {
		for key, meta := range projects {
			if isSSHKey(key) && meta.GetAddedAt() != nil {
				delete(projects, key)
			}
		}
	}
	for _, sp := range delta.GetSpaces() {
		if sp == nil {
			continue
		}
		for key, meta := range sp.GetProjects() {
			if isSSHKey(key) && meta.GetAddedAt() != nil {
				delete(sp.Projects, key)
			}
		}
		for key, meta := range sp.GetHidden() {
			if isSSHKey(key) && meta.GetAddedAt() != nil {
				delete(sp.Hidden, key)
			}
		}
		for key, meta := range sp.GetSessions() {
			if isSSHSessionKey(key) && meta.GetAddedAt() != nil {
				delete(sp.Sessions, key)
			}
		}
	}
	for _, p := range delta.GetProjects() {
		if p == nil {
			continue
		}
		for _, r := range p.GetRoots() {
			if r == nil {
				continue
			}
			for locKey, meta := range r.GetLocations() {
				if node, _, ok := workspace.SplitLocation(locKey); ok && isSSHNodeID(node) && meta.GetAddedAt() != nil {
					delete(r.Locations, locKey)
				}
			}
			for locKey, meta := range r.GetDeclined() {
				if node, _, ok := workspace.SplitLocation(locKey); ok && isSSHNodeID(node) && meta.GetAddedAt() != nil {
					delete(r.Declined, locKey)
				}
			}
		}
	}
}

// normalizeWorkspaceState strips any persisted "agent:" blocks from
// WindowLayouts and any direct-SSH tabs, tab-node mappings, names, pins, or
// project locations from st in place. Whenever a layout entry is rewritten,
// its HLC is advanced with clock.Now(now) so LWW deterministically overwrites
// stale contaminated peer documents and the cluster converges to one Digest
// without sync storms or zombie resurrection.
func normalizeWorkspaceState(st *protocol.WorkspaceState, clock *crdt.Clock, now int64, isSSHSession func(string) bool) (changed bool) {
	if st == nil {
		return false
	}
	sshTabs := collectSSHTabsFromLayouts(st)
	isHiddenSession := func(id string) bool {
		id = strings.TrimSpace(id)
		return id != "" && (sshTabs[id] || (isSSHSession != nil && isSSHSession(id)))
	}
	isSSHKey := func(k string) bool {
		return isHiddenSession(k) || isSSHWorkspaceKey(k)
	}
	isSSHSessionKey := func(k string) bool { // a workspace.SessionKey
		node, id, _ := workspace.SplitLocation(k)
		return isSSHNodeID(node) || isHiddenSession(id)
	}
	stamp := func() *protocol.HLC {
		if clock == nil {
			return nil
		}
		return crdtwire.FromHLC(clock.Now(now))
	}

	for _, name := range slices.Sorted(maps.Keys(st.GetWindowLayouts())) {
		l := st.WindowLayouts[name]
		if l == nil || l.GetDeleted() || len(l.GetDoc()) == 0 {
			continue
		}
		cleaned, stripped, del := stripAgentBlocksFromLayoutJSON(l.GetDoc())
		if !stripped {
			continue
		}
		if del {
			l.Deleted = true
			l.Doc = nil
		} else {
			l.Doc = cleaned
		}
		if h := stamp(); h != nil {
			l.Clock = h
		}
		changed = true
	}

	for _, key := range slices.Sorted(maps.Keys(st.GetLayouts())) {
		l := st.Layouts[key]
		if l == nil {
			continue
		}
		if isSSHWorkspaceKey(key) {
			delete(st.Layouts, key)
			changed = true
			continue
		}
		if l.GetDeleted() {
			strippedNodes := false
			for tab, node := range l.GetTabNodes() {
				if isSSHNodeID(node) || isHiddenSession(tab) {
					delete(l.TabNodes, tab)
					strippedNodes = true
				}
			}
			if strippedNodes {
				if len(l.TabNodes) == 0 {
					l.TabNodes = nil
				}
				if h := stamp(); h != nil {
					l.Clock = h
				}
				changed = true
			}
			continue
		}
		cleaned, cleanedNodes, stripped, del := stripSSHTabsFromPaneEntry(l.GetDoc(), l.GetTabNodes(), isHiddenSession)
		if !stripped {
			continue
		}
		if del {
			l.Deleted = true
			l.Doc = nil
			l.TabNodes = nil
		} else {
			l.Doc = cleaned
			l.TabNodes = cleanedNodes
		}
		if h := stamp(); h != nil {
			l.Clock = h
		}
		changed = true
	}

	for _, key := range slices.Sorted(maps.Keys(st.GetNames())) {
		if isSSHWorkspaceKey(key) {
			delete(st.Names, key)
			changed = true
			continue
		}
		if isHiddenSession(key) {
			reg := st.Names[key]
			if reg != nil && reg.GetValue() != "" {
				reg.Value = ""
				if h := stamp(); h != nil {
					reg.Clock = h
				}
				changed = true
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(st.GetLooks())) {
		if isSSHWorkspaceKey(key) {
			delete(st.Looks, key)
			changed = true
			continue
		}
		if isHiddenSession(key) {
			l := st.Looks[key]
			if l == nil {
				continue
			}
			if l.GetIcon() != nil && l.GetIcon().GetValue() != "" {
				l.Icon.Value = ""
				if h := stamp(); h != nil {
					l.Icon.Clock = h
				}
				changed = true
			}
			if l.GetColor() != nil && l.GetColor().GetValue() != "" {
				l.Color.Value = ""
				if h := stamp(); h != nil {
					l.Color.Clock = h
				}
				changed = true
			}
		}
	}
	for _, sessions := range []map[string]*protocol.ElementMeta{st.GetPinnedSessions(), st.GetArchivedSessions()} {
		for _, key := range slices.Sorted(maps.Keys(sessions)) {
			if isSSHWorkspaceKey(key) {
				delete(sessions, key)
				changed = true
				continue
			}
			if isHiddenSession(key) {
				meta := sessions[key]
				if meta == nil {
					continue
				}
				em := crdt.ElementMeta{
					AddedAt:   crdtwire.ToHLC(meta.GetAddedAt()),
					RemovedAt: crdtwire.ToHLC(meta.GetRemovedAt()),
				}
				if em.Active(key) {
					if h := stamp(); h != nil {
						meta.RemovedAt = h
					}
					changed = true
				}
			}
		}
	}
	for _, projects := range []map[string]*protocol.ElementMeta{st.GetPinnedProjects(), st.GetArchivedProjects()} {
		for key := range projects {
			if isSSHKey(key) {
				delete(projects, key)
				changed = true
			}
		}
	}
	for _, sp := range st.GetSpaces() {
		if sp == nil {
			continue
		}
		for key := range sp.GetProjects() {
			if isSSHKey(key) {
				delete(sp.Projects, key)
				changed = true
			}
		}
		for key := range sp.GetHidden() {
			if isSSHKey(key) {
				delete(sp.Hidden, key)
				changed = true
			}
		}
		for key := range sp.GetSessions() {
			if isSSHSessionKey(key) {
				delete(sp.Sessions, key)
				changed = true
			}
		}
	}
	for _, p := range st.GetProjects() {
		if p == nil {
			continue
		}
		for _, r := range p.GetRoots() {
			if r == nil {
				continue
			}
			for locKey := range r.GetLocations() {
				if node, _, ok := workspace.SplitLocation(locKey); ok && isSSHNodeID(node) {
					delete(r.Locations, locKey)
					changed = true
				}
			}
			for locKey := range r.GetDeclined() {
				if node, _, ok := workspace.SplitLocation(locKey); ok && isSSHNodeID(node) {
					delete(r.Declined, locKey)
					changed = true
				}
			}
		}
	}
	return changed
}
