package gui

import (
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// layoutState owns the UI-goroutine-only tab, split-pane, drag-and-drop,
// multi-window view, open-tab document, and window-layout document state.
//
// Thread ownership: every field and method on layoutState MUST be accessed on
// the UI goroutine only. Cross-goroutine secondary window tracking lives in
// windowRegistry (window_registry.go) so mutex-guarded state is never mixed
// with UI-only signals.
type layoutState struct {
	// Active workspace panes, tabs, and selection (see layout.go).
	Selected         *ggui.StateValue[string]      // the tab the current pane shows
	Tabs             *ggui.StateValue[[]string]    // every pane's tabs, in order
	Layout           *ggui.StateValue[*layoutNode] // the panes; see layout.go
	FocusGroup       *ggui.StateValue[int]         // the current pane
	pendingPaneFocus paneRef                       // pane awaiting ggui keyboard focus transfer
	pendingPaneOwner string                        // window owner ("", spaceID, "pane:...") for pendingPaneFocus
	focusingPane     paneRef                       // pane whose RequestFocus is in flight this frame

	// Tab and stack drag-and-drop state (see layoutview.go, stackdrag.go).
	Dragging      *ggui.StateValue[bool]       // a tab is being dragged
	StackDragging *ggui.StateValue[bool]       // a right-panel / stack tab is being dragged
	DragItem      *ggui.StateValue[tabDrag]    // tab or project chip currently dragged from a tab bar
	DragGhost     *ggui.StateValue[*dragGhost] // floating preview of the dragged tab or chip
	ChipHeld      *ggui.StateValue[string]     // foldKey of a project chip currently held down
	TabHint       *ggui.StateValue[tabHint]    // where in a tab bar it would drop

	// Tab bar presentation, folding, width easing, and interaction state.
	// FoldedTabs are the projects' runs of tabs folded away under their
	// labels, by pane and project (foldKey); hiddenTabs how many of each
	// pane's tabs are out of sight, scrolled or folded away.
	FoldedTabs *ggui.StateValue[map[string]bool]
	hiddenTabs map[int]*ggui.StateValue[int]
	// tabEases is each pane's tabs' widths, easing as they come and go, keyed
	// by layout key and pane ID so switching layouts starts fresh.
	tabEases map[paneRef]*tabEase
	// revealedTab is the tab each pane last scrolled its tab bar to, so it
	// does so once per tab it comes to show.
	revealedTab map[int]string
	// lastSession is the session tab shown last, which a note from a diff
	// goes to first; lastTap is the last tap on a diff's, file's, or plugin's
	// tab, which a second keeps.
	lastSession string
	lastTap     tabTap

	// Multi-window UI-goroutine state: detached split panes (ephemeral
	// view-only; never persisted into Layout or workspace.json) and
	// independent Space windows (see multiwindow.go).
	DetachedPanes *ggui.StateValue[map[paneRef]bool]
	SpaceWindows  *ggui.StateValue[map[string]bool]
	paneWindows   map[paneRef]*paneWindow
	paneOwners    map[paneRef]*spaceWindowState
	spaceWindows  map[string]*spaceWindowState
	wsRev         *ggui.StateValue[uint64]

	// Window layout document, block registry, per-device node state, agent
	// block overlays, and staged layout changes (see winsync.go, winstate.go,
	// agentblocks.go).
	WinDoc      *ggui.StateValue[*layoutdoc.Doc]
	ShownDoc    ggui.Readable[*layoutdoc.Doc]
	blocks      *blockRegistry
	winStates   map[string]*nodeState
	winDocBody  string
	winDocBad   string
	LayoutStage *ggui.StateValue[*protocol.LayoutStage]
	AgentBlocks *ggui.StateValue[[]*protocol.AgentBlock]
	winBase     *layoutdoc.Doc

	// Non-session tabs open in panes: files, diffs, and plugin tabs.
	Docs       *ggui.StateValue[map[string]docInfo]
	Diffs      *ggui.StateValue[map[string]diffTab]
	PluginTabs *ggui.StateValue[map[string]pluginTab]
	docs       map[string]*document

	// Session tab membership, leftover pruning, and external adoption tracking
	// (see leftover.go, external_tabs.go).
	tabNodes       map[string]string
	missing        map[string]time.Time
	seenSessions   map[string]bool
	seenNodes      map[string]bool
	detachedTabs   map[string]string // session ID -> node ID explicitly detached by the user
	sessionsPolled bool
	wsAdopted      bool
}

func newLayoutState(doc *layoutdoc.Doc, blocks *blockRegistry, prefsSig *ggui.StateValue[prefs]) *layoutState {
	if doc == nil {
		doc = layoutdoc.Default()
	}
	if blocks == nil {
		blocks = builtinBlocks()
	}
	winDoc := ggui.State(doc)
	var shownDoc ggui.Readable[*layoutdoc.Doc] = winDoc
	if prefsSig != nil {
		shownDoc = ggui.Combine(winDoc, ggui.Map(prefsSig, func(p prefs) bool { return p.SwapSidebars }), func(d *layoutdoc.Doc, swapped bool) *layoutdoc.Doc {
			if !swapped {
				return d
			}
			return swapSidebars(d)
		})
	}
	return &layoutState{
		Selected:      ggui.State(""),
		Tabs:          ggui.State([]string(nil)).WithEqual(slices.Equal),
		Layout:        ggui.State(newLayout()).WithEqual(func(a, b *layoutNode) bool { return reflect.DeepEqual(a, b) }),
		FocusGroup:    ggui.State(1),
		Dragging:      ggui.State(false),
		StackDragging: ggui.State(false),
		DragItem:      ggui.State(tabDrag{}).WithEqual(tabDragEqual),
		DragGhost:     ggui.State((*dragGhost)(nil)),
		ChipHeld:      ggui.State(""),
		TabHint:       ggui.State(tabHint{}),
		FoldedTabs:    ggui.State(map[string]bool{}).WithEqual(maps.Equal[map[string]bool]),
		hiddenTabs:    map[int]*ggui.StateValue[int]{},
		tabEases:      map[paneRef]*tabEase{},
		revealedTab:   map[int]string{},
		DetachedPanes: ggui.State(map[paneRef]bool{}).WithEqual(maps.Equal[map[paneRef]bool]),
		SpaceWindows:  ggui.State(map[string]bool{}).WithEqual(maps.Equal[map[string]bool]),
		paneWindows:   map[paneRef]*paneWindow{},
		paneOwners:    map[paneRef]*spaceWindowState{},
		spaceWindows:  map[string]*spaceWindowState{},
		wsRev:         ggui.State(uint64(0)),
		WinDoc:        winDoc,
		ShownDoc:      shownDoc,
		blocks:        blocks,
		winStates:     map[string]*nodeState{},
		LayoutStage:   ggui.State((*protocol.LayoutStage)(nil)).WithEqual(func(a, b *protocol.LayoutStage) bool { return proto.Equal(a, b) }),
		AgentBlocks:   ggui.State([]*protocol.AgentBlock(nil)).WithEqual(protocol.Equal),
		Docs:          ggui.State(map[string]docInfo{}).WithEqual(maps.Equal),
		Diffs:         ggui.State(map[string]diffTab{}).WithEqual(deepEqual),
		PluginTabs:    ggui.State(map[string]pluginTab{}).WithEqual(deepEqual),
		docs:          map[string]*document{},
		tabNodes:      map[string]string{},
		missing:       map[string]time.Time{},
		seenSessions:  map[string]bool{},
		seenNodes:     map[string]bool{},
		detachedTabs:  map[string]string{},
	}
}

// Active tab, tabs, pane tree & focus ----------------------------------------

// activeTab returns the active tab ID reactively.
func (l *layoutState) activeTab() string { return l.Selected.Get() }

// peekActiveTab returns the active tab ID without subscribing.
func (l *layoutState) peekActiveTab() string {
	if l == nil || l.Selected == nil {
		return ""
	}
	return ggui.Peek(l.Selected)
}

// peekTabs returns every tab in the active layout tree without subscribing.
func (l *layoutState) peekTabs() []string { return ggui.Peek(l.Tabs) }

// hasTab reports whether id is open in the active layout tree without subscribing.
func (l *layoutState) hasTab(id string) bool { return slices.Contains(ggui.Peek(l.Tabs), id) }

// tree returns the active layout tree reactively.
func (l *layoutState) tree() *layoutNode { return l.Layout.Get() }

// peekTree returns the active layout tree without subscribing.
func (l *layoutState) peekTree() *layoutNode { return ggui.Peek(l.Layout) }

// peekFocusGroup returns the focused pane ID without subscribing.
func (l *layoutState) peekFocusGroup() int { return ggui.Peek(l.FocusGroup) }

// isGroupFocused reports whether pane id is focused reactively.
func (l *layoutState) isGroupFocused(id int) bool { return l.FocusGroup.Get() == id }

// peekGroupFocused reports whether pane id is focused without subscribing.
func (l *layoutState) peekGroupFocused(id int) bool { return ggui.Peek(l.FocusGroup) == id }

// focusedPane returns the focused pane in the active layout tree without subscribing.
func (l *layoutState) focusedPane() *tabGroup {
	return ggui.Peek(l.Layout).group(ggui.Peek(l.FocusGroup))
}

// activeTabOfFocusedPane returns the active tab ID of the focused pane,
// falling back to Selected. Reactive: reads Selected, FocusGroup, and Layout.
func (l *layoutState) activeTabOfFocusedPane() string {
	selected := l.Selected.Get()
	focusID := l.FocusGroup.Get()
	if g := l.Layout.Get().group(focusID); g != nil && g.Active != "" {
		return g.Active
	}
	return selected
}

// commitTree applies fn to a clone of the active layout tree, prunes empty
// panes, groups each pane's tabs by project via tabKeys, updates Layout,
// FocusGroup, Tabs, Selected, prunes stale tab eases for layoutKey, bumps
// wsRev, and returns the newly active tab ID.
func (l *layoutState) commitTree(layoutKey string, fn func(root *layoutNode) int, tabKeys func(tabs []string) func(string) string) string {
	prev := ggui.Peek(l.Layout)
	root := prev.clone()
	prevZoomed := root.Zoomed
	focus := fn(root)
	root = root.prune()
	if root == nil {
		root = newLayout()
	}
	var all []string
	for _, g := range root.groups() {
		all = append(all, g.Tabs...)
	}
	key := tabKeys(all)
	for _, g := range root.groups() {
		g.Tabs = tabsByProject(g.Tabs, key)
	}
	if focus == 0 || root.group(focus) == nil {
		focus = ggui.Peek(l.FocusGroup)
	}
	if root.group(focus) == nil {
		focus = root.groups()[0].ID
	}
	if root.Zoomed != 0 {
		if root.group(root.Zoomed) == nil {
			root.Zoomed = 0
		} else if root.Zoomed == prevZoomed && (!samePaneTopology(prev, root) || focus != root.Zoomed) {
			root.Zoomed = 0
		} else if root.Focused != 0 && root.Focused != root.Zoomed {
			root.Focused = root.Zoomed
		}
	}
	var tabs []string
	for _, g := range root.groups() {
		tabs = append(tabs, g.Tabs...)
	}
	active := root.group(focus).Active
	l.Layout.Set(root)
	l.FocusGroup.Set(focus)
	l.Tabs.Set(tabs)
	l.Selected.Set(active)
	l.pruneTabEases(layoutKey, root)
	l.bumpRev()
	return active
}

// replaceTree installs a newly loaded or synced layout tree for layoutKey
// without comparing topology against whichever layout tree was shown previously.
func (l *layoutState) replaceTree(layoutKey string, next *layoutNode, focus int, tabKeys func(tabs []string) func(string) string) string {
	root := next.clone().prune()
	if root == nil {
		root = newLayout()
	}
	var all []string
	for _, g := range root.groups() {
		all = append(all, g.Tabs...)
	}
	key := tabKeys(all)
	for _, g := range root.groups() {
		g.Tabs = tabsByProject(g.Tabs, key)
	}
	if focus == 0 || root.group(focus) == nil {
		if root.Zoomed != 0 && root.group(root.Zoomed) != nil {
			focus = root.Zoomed
		} else if root.Focused != 0 && root.group(root.Focused) != nil {
			focus = root.Focused
		} else {
			focus = root.groups()[0].ID
		}
	}
	if root.Zoomed != 0 && (root.group(root.Zoomed) == nil || focus != root.Zoomed) {
		root.Zoomed = 0
	}
	var tabs []string
	for _, g := range root.groups() {
		tabs = append(tabs, g.Tabs...)
	}
	active := root.group(focus).Active
	l.Layout.Set(root)
	l.FocusGroup.Set(focus)
	l.Tabs.Set(tabs)
	l.Selected.Set(active)
	l.pruneTabEases(layoutKey, root)
	l.bumpRev()
	return active
}

// setSplitRatio updates a split divider's ratio in the active layout tree.
func (l *layoutState) setSplitRatio(node int, r float64) {
	root := ggui.Peek(l.Layout)
	if n := root.node(node); n == nil || n.Ratio == r {
		return
	}
	next := root.clone()
	next.node(node).Ratio = r
	l.Layout.Set(next)
	l.bumpRev()
}

// Drag & drop state ----------------------------------------------------------

// startSessionDrag marks a sidebar session drag as active.
func (l *layoutState) startSessionDrag() {
	l.Dragging.Set(true)
}

// startTabDrag marks val as actively dragged from a tab bar and sets its ghost.
func (l *layoutState) startTabDrag(val tabDrag, ghost *dragGhost) {
	l.ChipHeld.Set("")
	l.DragItem.Set(val)
	l.DragGhost.Set(ghost)
	l.Dragging.Set(true)
}

// endDrag clears all active tab-drag state.
func (l *layoutState) endDrag() {
	l.Dragging.Set(false)
	l.DragItem.Set(tabDrag{})
	l.DragGhost.Set(nil)
	l.ChipHeld.Set("")
	l.TabHint.Set(tabHint{})
}

// setStackDragging sets whether a right-panel / stack tab is being dragged.
func (l *layoutState) setStackDragging(on bool) {
	l.StackDragging.Set(on)
}

// holdChip records key as the currently held project chip.
func (l *layoutState) holdChip(key string) {
	l.ChipHeld.Set(key)
}

// releaseChip releases key if it is the currently held project chip.
func (l *layoutState) releaseChip(key string) {
	if ggui.Peek(l.ChipHeld) == key {
		l.ChipHeld.Set("")
	}
}

// setTabHint sets the drop gap indicator for group at index.
func (l *layoutState) setTabHint(group, index int) {
	l.TabHint.Set(tabHint{Group: group, Index: index})
}

// clearTabHint clears the drop gap indicator when leaving group's tab bar.
func (l *layoutState) clearTabHint(group int) {
	if ggui.Peek(l.TabHint).Group == group {
		l.TabHint.Set(tabHint{})
	}
}

// Tab presentation, folding, easing & interaction ----------------------------

// toggleFold folds or unfolds the run of tabs identified by key.
func (l *layoutState) toggleFold(key string) {
	ggui.ToggleKey(l.FoldedTabs, key)
}

// clearFold unfolds the run of tabs identified by key.
func (l *layoutState) clearFold(key string) {
	ggui.SetKeys(l.FoldedTabs, false, key)
}

// hiddenTabsOf returns the hidden-tab count signal for pane, creating it on demand.
func (l *layoutState) hiddenTabsOf(pane int) *ggui.StateValue[int] {
	h := l.hiddenTabs[pane]
	if h == nil {
		h = ggui.State(0)
		l.hiddenTabs[pane] = h
	}
	return h
}

// tabEaseOf returns the tab width easing state for pane in layoutKey, creating it on demand.
func (l *layoutState) tabEaseOf(layoutKey string, pane int) *tabEase {
	ref := paneRef{Key: layoutKey, GroupID: pane}
	e := l.tabEases[ref]
	if e == nil {
		e = &tabEase{tabs: map[string]*easedTab{}}
		l.tabEases[ref] = e
	}
	return e
}

// clearTabEases drops every cached tabEase entry so switching layouts starts fresh.
func (l *layoutState) clearTabEases() {
	clear(l.tabEases)
}

// pruneTabEases deletes tabEase entries that do not belong to layoutKey or
// whose split pane no longer exists in root.
func (l *layoutState) pruneTabEases(layoutKey string, root *layoutNode) {
	for ref := range l.tabEases {
		if ref.Key != layoutKey || root.group(ref.GroupID) == nil {
			delete(l.tabEases, ref)
		}
	}
}

// rekeyTabEases moves tabEase entries from oldKey to newKey when the currently
// shown layout is rekeyed in place.
func (l *layoutState) rekeyTabEases(oldKey, newKey string) {
	if oldKey == newKey || len(l.tabEases) == 0 {
		return
	}
	var moved []paneRef
	for ref := range l.tabEases {
		if ref.Key == oldKey {
			moved = append(moved, ref)
		}
	}
	for _, ref := range moved {
		e := l.tabEases[ref]
		delete(l.tabEases, ref)
		l.tabEases[paneRef{Key: newKey, GroupID: ref.GroupID}] = e
	}
}

// isTabRevealed reports whether pane has already revealed tabID.
func (l *layoutState) isTabRevealed(pane int, tabID string) bool {
	return l.revealedTab[pane] == tabID
}

// markTabRevealed records that pane's tab bar has scrolled to reveal tabID.
func (l *layoutState) markTabRevealed(pane int, tabID string) {
	l.revealedTab[pane] = tabID
}

// tapTab records a tap on tab id at now and reports whether it completed a
// double-tap on the same tab within doubleTap.
func (l *layoutState) tapTab(id string, now time.Time) bool {
	double := l.lastTap.id == id && now.Sub(l.lastTap.at) < doubleTap
	l.lastTap = tabTap{id: id, at: now}
	return double
}

// noteSessionTab remembers id as the most recently shown session tab.
func (l *layoutState) noteSessionTab(id string) {
	if isSessionTab(id) {
		l.lastSession = id
	}
}

// lastSessionID returns the session tab shown last.
func (l *layoutState) lastSessionID() string { return l.lastSession }

// Multi-window UI-goroutine layout state -------------------------------------

// bumpRev increments the workspace layout revision signal for secondary windows.
func (l *layoutState) bumpRev() {
	if l.wsRev != nil {
		ggui.Add(l.wsRev, 1)
	}
}

// watchRev subscribes the current reactive computation to layout revisions.
func (l *layoutState) watchRev() {
	if l.wsRev != nil {
		l.wsRev.Get()
	}
}

// isPaneDetached reports whether ref is currently popped out into its own window.
func (l *layoutState) isPaneDetached(ref paneRef) bool {
	return ggui.Peek(l.DetachedPanes)[ref]
}

// hasDetachedPanes reports whether any split pane is currently detached.
func (l *layoutState) hasDetachedPanes() bool {
	return len(ggui.Peek(l.DetachedPanes)) > 0
}

// paneWindow returns the detached pane window for ref, or nil.
func (l *layoutState) paneWindow(ref paneRef) *paneWindow {
	return l.paneWindows[ref]
}

// spaceWindow returns the open Space window state for spaceID, or nil.
func (l *layoutState) spaceWindow(spaceID string) *spaceWindowState {
	return l.spaceWindows[spaceID]
}

// ownerOpen reports whether the dialog owner window is currently open.
func (l *layoutState) ownerOpen(owner string) bool {
	if owner == "" {
		return true
	}
	if ref, ok := paneOfOwner(owner); ok {
		return ggui.Peek(l.DetachedPanes)[ref]
	}
	return l.spaceWindows[owner] != nil
}

// focusedPaneWindowOwner returns the dialog owner key of whichever detached
// pane OS window currently has focus, or "" if none does.
func (l *layoutState) focusedPaneWindowOwner() string {
	for ref, pw := range l.paneWindows {
		if pw != nil && pw.win != nil && ggui.Peek(pw.win.Focused()) {
			return paneWindowOwner(ref)
		}
	}
	return ""
}

// Window layout document, node states & staging ------------------------------

// peekWinDoc returns the current window layout document without subscribing.
func (l *layoutState) peekWinDoc() *layoutdoc.Doc { return ggui.Peek(l.WinDoc) }

// winDoc returns the current window layout document reactively.
func (l *layoutState) winDoc() *layoutdoc.Doc { return l.WinDoc.Get() }

// initNodeStates installs the built-in sidebar and details node states.
func (l *layoutState) initNodeStates(states map[string]*nodeState) {
	l.winStates = states
}

// nodeState returns n's per-device state, creating it on first access.
func (l *layoutState) nodeState(n *layoutdoc.Node, p prefs) *nodeState {
	if st, ok := l.winStates[n.ID]; ok {
		return st
	}
	id := n.ID
	st := &nodeState{open: ggui.State(true), active: ggui.State(n.ActiveBlock()), lo: minPanelSize, hi: maxPanelSize,
		kept: func(p prefs) float64 { return p.LayoutSizes[id] },
		keep: func(p *prefs, size float64) {
			p.LayoutSizes = maps.Clone(p.LayoutSizes)
			if p.LayoutSizes == nil {
				p.LayoutSizes = map[string]float64{}
			}
			p.LayoutSizes[id] = size
		}}
	st.size = ggui.State(st.resting(n, p))
	l.winStates[id] = st
	return st
}

// restingSize returns the size node id takes until dragged, or fallback when
// the document does not size it.
func (l *layoutState) restingSize(id string, p prefs, fallback float64) float64 {
	n := ggui.Peek(l.WinDoc).Node(id)
	if n == nil || !n.Sized() {
		return fallback
	}
	return l.nodeState(n, p).resting(n, p)
}

// setWindowDoc installs d as the active window document while preserving
// sidebar/details per-device state and resetting all other node states.
func (l *layoutState) setWindowDoc(d *layoutdoc.Doc, p prefs) {
	prev := ggui.Peek(l.WinDoc)
	for id := range l.winStates {
		if id != layoutdoc.SidebarNode && id != layoutdoc.DetailsNode {
			delete(l.winStates, id)
		}
	}
	for _, id := range []string{layoutdoc.SidebarNode, layoutdoc.DetailsNode} {
		st, n := l.winStates[id], d.Node(id)
		if st == nil || n == nil {
			continue
		}
		if n.Sized() {
			st.size.Set(st.resting(n, p))
		}
		if n.Kind == layoutdoc.KindStack && (changedStack(prev.Node(id), n) || layoutdoc.StackIndex(n, ggui.Peek(st.active)) == n.Active) {
			st.active.Set(n.ActiveBlock())
		}
	}
	l.WinDoc.Set(d)
}

// revealBlock opens every collapsible ancestor and selects every stack tab
// along the path to block name in the current window document.
func (l *layoutState) revealBlock(name string, p prefs) {
	path := ggui.Peek(l.WinDoc).BlockPath(name)
	for i, n := range path {
		if n.Collapsible {
			l.nodeState(n, p).open.Set(true)
		}
		if n.Kind == layoutdoc.KindStack {
			l.nodeState(n, p).active.Set(path[i+1].Block)
		}
	}
}

// parseWindowDoc deduplicates body against the last applied window document
// JSON and parses it against the block registry. When body is invalid,
// reportErr is non-nil only the first time that invalid body is seen.
func (l *layoutState) parseWindowDoc(body string) (doc *layoutdoc.Doc, changed bool, reportErr error) {
	if body == l.winDocBody {
		return nil, false, nil
	}
	l.winDocBody = body
	d := layoutdoc.Default()
	if body != "" {
		read, err := layoutdoc.Parse([]byte(body), l.blocks)
		switch {
		case err == nil:
			d = read
		case body != l.winDocBad:
			l.winDocBad = body
			reportErr = err
		}
	}
	return d, true, reportErr
}

// overlayAgentBlocks overlays active agent blocks onto d without mutating d.
func (l *layoutState) overlayAgentBlocks(d *layoutdoc.Doc, shownLayout func() string) *layoutdoc.Doc {
	list := ggui.Peek(l.AgentBlocks)
	if len(list) == 0 || d == nil {
		return d
	}
	shown := shownLayout()
	for _, b := range list {
		if d.BlockPath(b.GetName()) != nil {
			continue
		}
		if next, err := layoutdoc.Apply(d, []layoutdoc.Op{placeOp(d, b, shown)}, l.blocks); err == nil {
			d = next
		}
	}
	return d
}

// drawWindowDoc records d as the base window document and applies active agent
// blocks over it.
func (l *layoutState) drawWindowDoc(d *layoutdoc.Doc, shownLayout func() string, p prefs) {
	l.winBase = d
	l.setWindowDoc(l.overlayAgentBlocks(d, shownLayout), p)
}

// stage returns the staged layout change reactively.
func (l *layoutState) stage() *protocol.LayoutStage { return l.LayoutStage.Get() }

// peekStage returns the staged layout change without subscribing.
func (l *layoutState) peekStage() *protocol.LayoutStage { return ggui.Peek(l.LayoutStage) }

// setStage updates the staged layout change.
func (l *layoutState) setStage(st *protocol.LayoutStage) { l.LayoutStage.Set(st) }

// clearStage clears any staged layout change.
func (l *layoutState) clearStage() { l.LayoutStage.Set(nil) }

// Open non-session tab documents & metadata ----------------------------------

// docInfo returns the open file tab metadata for id without subscribing.
func (l *layoutState) docInfo(id string) (docInfo, bool) {
	d, ok := ggui.Peek(l.Docs)[id]
	return d, ok
}

// updateDocInfo mutates the open file tab metadata for id if present.
func (l *layoutState) updateDocInfo(id string, fn func(*docInfo)) {
	docs := ggui.Peek(l.Docs)
	d, ok := docs[id]
	if !ok {
		return
	}
	fn(&d)
	next := maps.Clone(docs)
	next[id] = d
	l.Docs.Set(next)
}

// docModel returns the open document state for tab id, or nil.
func (l *layoutState) docModel(id string) *document { return l.docs[id] }

// diffInfo returns the open diff tab metadata for id without subscribing.
func (l *layoutState) diffInfo(id string) (diffTab, bool) {
	d, ok := ggui.Peek(l.Diffs)[id]
	return d, ok
}

// pluginTabInfo returns the open plugin tab metadata for id without subscribing.
func (l *layoutState) pluginTabInfo(id string) (pluginTab, bool) {
	pt, ok := ggui.Peek(l.PluginTabs)[id]
	return pt, ok
}

// Session tab membership, leftover & external adoption tracking --------------

// markDetachedTab records that the user explicitly closed session tab id.
func (l *layoutState) markDetachedTab(id, nodeID string) {
	if l.detachedTabs == nil {
		l.detachedTabs = map[string]string{}
	}
	l.detachedTabs[id] = nodeID
}

// clearDetachedTab clears any explicit-detach marker for tab id.
func (l *layoutState) clearDetachedTab(id string) {
	delete(l.detachedTabs, id)
}

// resetExternalTabAdoption resets external session adoption tracking state.
func (l *layoutState) resetExternalTabAdoption() {
	l.seenSessions = map[string]bool{}
	l.seenNodes = map[string]bool{}
	l.detachedTabs = map[string]string{}
	l.sessionsPolled = false
	l.wsAdopted = false
}

// isSessionsPolled reports whether the first session poll has completed.
func (l *layoutState) isSessionsPolled() bool { return l.sessionsPolled }

// keptTabNodes returns the subset of tabNodes referenced by any layout in layouts.
func (l *layoutState) keptTabNodes(layouts map[string]*layoutNode) map[string]string {
	kept := map[string]string{}
	for _, root := range layouts {
		for _, g := range root.groups() {
			for _, id := range g.Tabs {
				if node, ok := l.tabNodes[id]; ok {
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
