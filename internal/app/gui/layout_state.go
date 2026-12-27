package gui

import (
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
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
	panesWithKeys    map[paneRef]bool              // panes the keyboard's focus is in, one a window at most
	paneShows        map[paneRef]string            // tab each pane drawn has up, its terminal attached
	openedTab        string                        // tab the user opened, to take the keyboard as it comes up
	panelFocus       *panelFocus                   // the right panel's wait for the keyboard, nil without one
	panelKeys        []ggui.KeyHandler             // key handlers the right panel was painted with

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
	// arranged holds per-document user placements of active agent blocks over
	// each saved document body (see arrange). arrangedRev bumps when any
	// arrangement changes so Space windows redraw.
	arranged    map[string]arrangedDoc
	arrangedRev *ggui.StateValue[uint64]
	// agentClosing are the agents' blocks taken away ahead of the daemon's
	// listing: true once the daemon has closed them.
	agentClosing map[string]bool
	// agentCover is the tab each agent's block came over, to go back to.
	agentCover map[string]string

	// Non-session tabs open in panes: files, diffs, plugin tabs, and browser tabs.
	Docs       *ggui.StateValue[map[string]docInfo]
	Diffs      *ggui.StateValue[map[string]diffTab]
	PluginTabs *ggui.StateValue[map[string]pluginTab]
	WebTabs    *ggui.StateValue[map[string]webTabInfo]
	docs       map[string]*document
	webTabs    map[string]*webTab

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
		arranged:      map[string]arrangedDoc{},
		arrangedRev:   ggui.State(uint64(0)),
		LayoutStage:   ggui.State((*protocol.LayoutStage)(nil)).WithEqual(func(a, b *protocol.LayoutStage) bool { return proto.Equal(a, b) }),
		AgentBlocks:   ggui.State([]*protocol.AgentBlock(nil)).WithEqual(protocol.Equal),
		Docs:          ggui.State(map[string]docInfo{}).WithEqual(maps.Equal),
		Diffs:         ggui.State(map[string]diffTab{}).WithEqual(deepEqual),
		PluginTabs:    ggui.State(map[string]pluginTab{}).WithEqual(deepEqual),
		WebTabs:       ggui.State(map[string]webTabInfo{}).WithEqual(maps.Equal),
		docs:          map[string]*document{},
		webTabs:       map[string]*webTab{},
		tabNodes:      map[string]string{},
		missing:       map[string]time.Time{},
		seenSessions:  map[string]bool{},
		seenNodes:     map[string]bool{},
		detachedTabs:  map[string]string{},
	}
}

// Active tab, tabs, pane tree & focus ----------------------------------------

// activeTab returns the active tab ID reactively.
func (l *layoutState) activeTab() string { return signal.Get(l.Selected) }

// peekActiveTab returns the active tab ID without subscribing.
func (l *layoutState) peekActiveTab() string {
	if l == nil || l.Selected == nil {
		return ""
	}
	return signal.Peek(l.Selected)
}

// peekTabs returns every tab in the active layout tree without subscribing.
func (l *layoutState) peekTabs() []string { return signal.Peek(l.Tabs) }

// hasTab reports whether id is open in the active layout tree without subscribing.
func (l *layoutState) hasTab(id string) bool { return slices.Contains(signal.Peek(l.Tabs), id) }

// tree returns the active layout tree reactively.
func (l *layoutState) tree() *layoutNode { return signal.Get(l.Layout) }

// peekTree returns the active layout tree without subscribing.
func (l *layoutState) peekTree() *layoutNode { return signal.Peek(l.Layout) }

// peekFocusGroup returns the focused pane ID without subscribing.
func (l *layoutState) peekFocusGroup() int { return signal.Peek(l.FocusGroup) }

// isGroupFocused reports whether pane id is focused reactively.
func (l *layoutState) isGroupFocused(id int) bool { return signal.Get(l.FocusGroup) == id }

// peekGroupFocused reports whether pane id is focused without subscribing.
func (l *layoutState) peekGroupFocused(id int) bool { return signal.Peek(l.FocusGroup) == id }

// focusedPane returns the focused pane in the active layout tree without subscribing.
func (l *layoutState) focusedPane() *tabGroup {
	return signal.Peek(l.Layout).group(signal.Peek(l.FocusGroup))
}

// activeTabOfFocusedPane returns the active tab ID of the focused pane,
// falling back to Selected. Reactive: reads Selected, FocusGroup, and Layout.
func (l *layoutState) activeTabOfFocusedPane() string {
	selected := signal.Get(l.Selected)
	focusID := signal.Get(l.FocusGroup)
	if g := signal.Get(l.Layout).group(focusID); g != nil && g.Active != "" {
		return g.Active
	}
	return selected
}

// commitTree applies fn to a clone of the active layout tree, prunes empty
// panes, groups each pane's tabs by project via tabKeys, updates Layout,
// FocusGroup, Tabs, Selected, prunes stale tab eases for layoutKey, bumps
// wsRev, and returns the newly active tab ID.
func (l *layoutState) commitTree(layoutKey string, fn func(root *layoutNode) int, tabKeys func(tabs []string) func(string) string) string {
	prev := signal.Peek(l.Layout)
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
		focus = signal.Peek(l.FocusGroup)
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
	signal.Set(l.Layout, root)
	signal.Set(l.FocusGroup, focus)
	signal.Set(l.Tabs, tabs)
	signal.Set(l.Selected, active)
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
	signal.Set(l.Layout, root)
	signal.Set(l.FocusGroup, focus)
	signal.Set(l.Tabs, tabs)
	signal.Set(l.Selected, active)
	l.pruneTabEases(layoutKey, root)
	l.bumpRev()
	return active
}

// setSplitRatio updates a split divider's ratio in the active layout tree.
func (l *layoutState) setSplitRatio(node int, r float64) {
	root := signal.Peek(l.Layout)
	if n := root.node(node); n == nil || n.Ratio == r {
		return
	}
	next := root.clone()
	next.node(node).Ratio = r
	signal.Set(l.Layout, next)
	l.bumpRev()
}

// Drag & drop state ----------------------------------------------------------

// startSessionDrag marks a sidebar session drag as active.
func (l *layoutState) startSessionDrag() {
	signal.Set(l.Dragging, true)
}

// startTabDrag marks val as actively dragged from a tab bar and sets its ghost.
func (l *layoutState) startTabDrag(val tabDrag, ghost *dragGhost) {
	signal.Set(l.ChipHeld, "")
	signal.Set(l.DragItem, val)
	signal.Set(l.DragGhost, ghost)
	signal.Set(l.Dragging, true)
}

// endDrag clears all active tab-drag state.
func (l *layoutState) endDrag() {
	signal.Set(l.Dragging, false)
	signal.Set(l.DragItem, tabDrag{})
	signal.Set(l.DragGhost, nil)
	signal.Set(l.ChipHeld, "")
	signal.Set(l.TabHint, tabHint{})
}

// setStackDragging sets whether a right-panel / stack tab is being dragged.
func (l *layoutState) setStackDragging(on bool) {
	signal.Set(l.StackDragging, on)
}

// holdChip records key as the currently held project chip.
func (l *layoutState) holdChip(key string) {
	signal.Set(l.ChipHeld, key)
}

// releaseChip releases key if it is the currently held project chip.
func (l *layoutState) releaseChip(key string) {
	if signal.Peek(l.ChipHeld) == key {
		signal.Set(l.ChipHeld, "")
	}
}

// setTabHint sets the drop gap indicator for group at index.
func (l *layoutState) setTabHint(group, index int) {
	signal.Set(l.TabHint, tabHint{Group: group, Index: index})
}

// clearTabHint clears the drop gap indicator when leaving group's tab bar.
func (l *layoutState) clearTabHint(group int) {
	if signal.Peek(l.TabHint).Group == group {
		signal.Set(l.TabHint, tabHint{})
	}
}

// Tab presentation, folding, easing & interaction ----------------------------

// toggleFold folds or unfolds the run of tabs identified by key.
func (l *layoutState) toggleFold(key string) {
	toggleKey(l.FoldedTabs, key)
}

// clearFold unfolds the run of tabs identified by key.
func (l *layoutState) clearFold(key string) {
	setKeys(l.FoldedTabs, false, key)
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
		signal.Add(l.wsRev, 1)
	}
}

// watchRev subscribes the current reactive computation to layout revisions.
func (l *layoutState) watchRev() {
	if l.wsRev != nil {
		signal.Get(l.wsRev)
	}
}

// isPaneDetached reports whether ref is currently popped out into its own window.
func (l *layoutState) isPaneDetached(ref paneRef) bool {
	return signal.Peek(l.DetachedPanes)[ref]
}

// hasDetachedPanes reports whether any split pane is currently detached.
func (l *layoutState) hasDetachedPanes() bool {
	return len(signal.Peek(l.DetachedPanes)) > 0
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
		return signal.Peek(l.DetachedPanes)[ref]
	}
	return l.spaceWindows[owner] != nil
}

// focusedPaneWindowOwner returns the dialog owner key of whichever detached
// pane OS window currently has focus, or "" if none does.
func (l *layoutState) focusedPaneWindowOwner() string {
	for ref, pw := range l.paneWindows {
		if pw != nil && pw.win != nil && signal.Peek(pw.win.Focused()) {
			return paneWindowOwner(ref)
		}
	}
	return ""
}

// Window layout document, node states & staging ------------------------------

// peekWinDoc returns the current window layout document without subscribing.
func (l *layoutState) peekWinDoc() *layoutdoc.Doc { return signal.Peek(l.WinDoc) }

// winDoc returns the current window layout document reactively.
func (l *layoutState) winDoc() *layoutdoc.Doc { return signal.Get(l.WinDoc) }

// initNodeStates installs the built-in sidebar and details node states.
func (l *layoutState) initNodeStates(states map[string]*nodeState) {
	l.winStates = states
}

// nodeState returns n's per-device state, creating it on first access or
// replacing it when a non-builtin node changes kind or layout document scope.
func (l *layoutState) nodeState(n *layoutdoc.Node, docName string, p prefs) *nodeState {
	if st, ok := l.winStates[n.ID]; ok {
		if n.ID == layoutdoc.SidebarNode || n.ID == layoutdoc.DetailsNode {
			return st
		}
		if st.kind == n.Kind && st.sizeKey == layoutSizeKey(docName, n.ID) {
			return st
		}
	}
	st := newDynamicNodeState(n, docName, p)
	l.winStates[n.ID] = st
	return st
}

// restingSize returns the size node id takes until dragged, or fallback when
// the document does not size it.
func (l *layoutState) restingSize(id, docName string, p prefs, fallback float64) float64 {
	n := signal.Peek(l.WinDoc).Node(id)
	if n == nil || !n.Sized() {
		return fallback
	}
	return l.nodeState(n, docName, p).resting(n, p)
}

// setWindowDoc installs d as the active window document while preserving
// surviving per-device node states (sizes, open flags, active tabs) and
// pruning states for nodes removed from d or whose kind/document scope changed.
// When preserveActive is true (e.g. a shared layout edited from another window),
// surviving stacks keep their current active tab unless that block left the stack.
func (l *layoutState) setWindowDoc(d *layoutdoc.Doc, docName string, p prefs, preserveActive bool) {
	prev := signal.Peek(l.WinDoc)
	for id, st := range l.winStates {
		builtin := id == layoutdoc.SidebarNode || id == layoutdoc.DetailsNode
		n := d.Node(id)
		if n == nil || (!builtin && (st.kind != n.Kind || st.sizeKey != layoutSizeKey(docName, id))) {
			if !builtin {
				delete(l.winStates, id)
			}
			continue
		}
		if n.Sized() {
			signal.Set(st.size, st.resting(n, p))
		}
		if n.Kind == layoutdoc.KindStack {
			cur := signal.Peek(st.active)
			if !stackHasBlock(n, cur) || (!preserveActive && changedStack(prev.Node(id), n)) {
				signal.Set(st.active, n.ActiveBlock())
			}
		}
	}
	signal.Set(l.WinDoc, d)
}

// revealBlock opens every collapsible ancestor and selects every stack tab
// along the path to block name in the current window document.
func (l *layoutState) revealBlock(name, docName string, p prefs) {
	path := signal.Peek(l.WinDoc).BlockPath(name)
	for i, n := range path {
		if n.Collapsible {
			signal.Set(l.nodeState(n, docName, p).open, true)
		}
		if n.Kind == layoutdoc.KindStack {
			signal.Set(l.nodeState(n, docName, p).active, path[i+1].Block)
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

// overlayAgentBlocks overlays active agent blocks onto d for layout docName
// without mutating d.
func (l *layoutState) overlayAgentBlocks(d *layoutdoc.Doc, docName string) *layoutdoc.Doc {
	list := signal.Peek(l.AgentBlocks)
	if len(list) == 0 || d == nil {
		clear(l.arranged)
		return d
	}
	if a, ok := l.arranged[docName]; ok && a.doc != nil && docKey(d) == a.over {
		d = a.doc
	}
	for _, b := range list {
		if d.BlockPath(b.GetName()) != nil {
			continue
		}
		if next, err := layoutdoc.Apply(d, []layoutdoc.Op{placeOp(d, b, docName)}, l.blocks); err == nil {
			d = next
		}
	}
	return d
}

// drawWindowDoc records d as the base window document and applies active agent
// blocks over it.
func (l *layoutState) drawWindowDoc(d *layoutdoc.Doc, docName string, p prefs, preserveActive bool) {
	l.winBase = d
	l.setWindowDoc(l.overlayAgentBlocks(d, docName), docName, p, preserveActive)
}

// stage returns the staged layout change reactively.
func (l *layoutState) stage() *protocol.LayoutStage { return signal.Get(l.LayoutStage) }

// peekStage returns the staged layout change without subscribing.
func (l *layoutState) peekStage() *protocol.LayoutStage { return signal.Peek(l.LayoutStage) }

// setStage updates the staged layout change.
func (l *layoutState) setStage(st *protocol.LayoutStage) { signal.Set(l.LayoutStage, st) }

// clearStage clears any staged layout change.
func (l *layoutState) clearStage() { signal.Set(l.LayoutStage, nil) }

// Open non-session tab documents & metadata ----------------------------------

// docInfo returns the open file tab metadata for id without subscribing.
func (l *layoutState) docInfo(id string) (docInfo, bool) {
	d, ok := signal.Peek(l.Docs)[id]
	return d, ok
}

// updateDocInfo mutates the open file tab metadata for id if present.
func (l *layoutState) updateDocInfo(id string, fn func(*docInfo)) {
	docs := signal.Peek(l.Docs)
	d, ok := docs[id]
	if !ok {
		return
	}
	fn(&d)
	next := maps.Clone(docs)
	next[id] = d
	signal.Set(l.Docs, next)
}

// docModel returns the open document state for tab id, or nil.
func (l *layoutState) docModel(id string) *document { return l.docs[id] }

// diffInfo returns the open diff tab metadata for id without subscribing.
func (l *layoutState) diffInfo(id string) (diffTab, bool) {
	d, ok := signal.Peek(l.Diffs)[id]
	return d, ok
}

// pluginTabInfo returns the open plugin tab metadata for id without subscribing.
func (l *layoutState) pluginTabInfo(id string) (pluginTab, bool) {
	pt, ok := signal.Peek(l.PluginTabs)[id]
	return pt, ok
}

// webTabInfo returns the open browser tab metadata for id without subscribing.
func (l *layoutState) webTabInfo(id string) (webTabInfo, bool) {
	wt, ok := signal.Peek(l.WebTabs)[id]
	return wt, ok
}

// webTab returns the live logical browser tab state for id, or nil.
func (l *layoutState) webTab(id string) *webTab {
	if l == nil {
		return nil
	}
	return l.webTabs[id]
}

// tabMeta returns a reactive snapshot of all non-session tab metadata maps.
func (l *layoutState) tabMeta() tabMeta {
	return tabMeta{
		Docs:    signal.Get(l.Docs),
		Diffs:   signal.Get(l.Diffs),
		Plugins: signal.Get(l.PluginTabs),
		Web:     signal.Get(l.WebTabs),
	}
}

// peekTabMeta returns a non-reactive snapshot of all non-session tab metadata maps.
func (l *layoutState) peekTabMeta() tabMeta {
	return tabMeta{
		Docs:    signal.Peek(l.Docs),
		Diffs:   signal.Peek(l.Diffs),
		Plugins: signal.Peek(l.PluginTabs),
		Web:     signal.Peek(l.WebTabs),
	}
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

func setKeys[K comparable](dst *ggui.StateValue[map[K]bool], on bool, key K) {
	old := signal.Peek(dst)
	if old[key] == on {
		return
	}
	next := maps.Clone(old)
	if on {
		if next == nil {
			next = make(map[K]bool)
		}
		next[key] = true
	} else {
		delete(next, key)
	}
	signal.Set(dst, next)
}
func toggleKey[K comparable](dst *ggui.StateValue[map[K]bool], key K) {
	setKeys(dst, !signal.Peek(dst)[key], key)
}
