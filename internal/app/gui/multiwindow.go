package gui

import (
	"cmp"
	"fmt"
	"image/color"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	uitheme "github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
)

// Multi-window support:
//
//  1. Detached split panes: any pane in a split layout can be popped out into
//     its own OS window without mutating m.layout.Layout, m.ws.layouts, workspace.json,
//     or CRDT state. While detached, visibleLayoutNode hides that pane from the
//     parent window's rendered tree (collapsing splits in view-only rendering).
//     Closing the OS window — or clicking Return — restores the pane to its
//     exact original position.
//
//  2. Detached space windows: any space (including "All sessions") can be
//     opened in its own independent OS window with its own sidebar, scope,
//     project context, and split pane view, without changing the main window's
//     active space.

// paneRef identifies a split pane by its workspace layout key and group ID.
type paneRef struct {
	Key     string
	GroupID int
}

// spaceWindowState holds the local UI state of an independent Space OS window.
type spaceWindowState struct {
	spaceID       string
	context       *ggui.StateValue[string]
	scope         *ggui.StateValue[scopeKey]
	focusGroup    *ggui.StateValue[int]
	sidebarOpen   *ggui.StateValue[bool]
	sidebarPage   *ggui.StateValue[string]
	sidebarWidth  *ggui.StateValue[float64]
	sidebarSplit  *ggui.StateValue[float64]
	sidebarMenu   *ggui.StateValue[float64]
	detailsOpen   *ggui.StateValue[bool]
	detailsWidth  *ggui.StateValue[float64]
	stackDragging *ggui.StateValue[bool]
	nodeStates    map[string]*nodeState
	docCacheKey   spaceWinSourceKey
	docCache      *layoutdoc.Doc
	filePreview   *ggui.StateValue[filePreview]
	win           *ggui.Window
	toaster       *toaster // notices over this window, such as a file trusted
	lastPage      string   // the sidebarPage open last, "" for none yet
}

func (sw *spaceWindowState) detailsOpenState() *ggui.StateValue[bool] {
	if sw.detailsOpen == nil {
		sw.detailsOpen = ggui.State(true)
	}
	return sw.detailsOpen
}

func (sw *spaceWindowState) detailsWidthState() *ggui.StateValue[float64] {
	if sw.detailsWidth == nil {
		sw.detailsWidth = ggui.State(float64(detailsWidth))
	}
	return sw.detailsWidth
}

func (sw *spaceWindowState) filePreviewState() *ggui.StateValue[filePreview] {
	if sw.filePreview == nil {
		sw.filePreview = ggui.State(filePreview{})
	}
	return sw.filePreview
}

func (sw *spaceWindowState) stackDraggingState() *ggui.StateValue[bool] {
	if sw.stackDragging == nil {
		sw.stackDragging = ggui.State(false)
	}
	return sw.stackDragging
}

func (sw *spaceWindowState) nodeState(n *layoutdoc.Node, docName string, p prefs) *nodeState {
	if sw.nodeStates == nil {
		sw.nodeStates = map[string]*nodeState{}
	}
	if st, ok := sw.nodeStates[n.ID]; ok && st.kind == n.Kind && st.sizeKey == layoutSizeKey(docName, n.ID) {
		return st
	}
	st := newDynamicNodeState(n, docName, p)
	sw.nodeStates[n.ID] = st
	return st
}

func (sw *spaceWindowState) syncNodeStates(d *layoutdoc.Doc, docName string, p prefs) {
	if d == nil {
		return
	}
	for id, st := range sw.nodeStates {
		n := d.Node(id)
		if n == nil || st.kind != n.Kind || st.sizeKey != layoutSizeKey(docName, id) {
			delete(sw.nodeStates, id)
			continue
		}
		if n.Sized() {
			signal.Set(st.size, st.resting(n, p))
		}
		if n.Kind == layoutdoc.KindStack && !stackHasBlock(n, signal.Peek(st.active)) {
			signal.Set(st.active, n.ActiveBlock())
		}
	}
}

func (m *model) stackDraggingState(sw *spaceWindowState) *ggui.StateValue[bool] {
	if sw != nil {
		return sw.stackDraggingState()
	}
	return m.layout.StackDragging
}

func (m *model) setStackDraggingIn(sw *spaceWindowState, on bool) {
	signal.Set(m.stackDraggingState(sw), on)
}

func (m *model) nodeStateIn(sw *spaceWindowState, docName string, n *layoutdoc.Node) *nodeState {
	if sw != nil {
		return sw.nodeState(n, docName, signal.Peek(m.Prefs))
	}
	return m.layout.nodeState(n, docName, signal.Peek(m.Prefs))
}

// paneWindow is a detached pane's OS window and the notices shown over it.
type paneWindow struct {
	win     *ggui.Window // nil until the window opens
	toaster *toaster
}

// paneOwnerPrefix starts the dialog owner key of a detached pane's window;
// a Space window's is its spaceID, and the main window's "".
const paneOwnerPrefix = "pane:"

// paneWindowOwner is the dialog owner key of detached pane ref's window:
// a confirmation asked there opens there.
func paneWindowOwner(ref paneRef) string {
	return paneOwnerPrefix + ref.Key + "#" + strconv.Itoa(ref.GroupID)
}

// paneOfOwner is the detached pane whose window owner names, if it names one.
func paneOfOwner(owner string) (paneRef, bool) {
	rest, ok := strings.CutPrefix(owner, paneOwnerPrefix)
	if !ok {
		return paneRef{}, false
	}
	i := strings.LastIndexByte(rest, '#')
	if i < 0 {
		return paneRef{}, false
	}
	id, err := strconv.Atoi(rest[i+1:])
	if err != nil {
		return paneRef{}, false
	}
	return paneRef{Key: rest[:i], GroupID: id}, true
}

// focusedWindow is the window the user is in, as a dialog owner: a
// detached pane's window, a Space window's spaceID, or "" for the main
// window, as when none has the focus.
func (m *model) focusedWindow() string {
	if owner := m.layout.focusedPaneWindowOwner(); owner != "" {
		return owner
	}
	return m.focusedOwner()
}

// activeWindowOwner returns the dialog/overlay owner key of the window
// currently handling a UI event (via ggui.LookupHost), falling back to
// m.focusedWindow() when no event window is active.
func (m *model) activeWindowOwner() string {
	if h, ok := ggui.LookupHost(); ok {
		if win, ok := h.(*ggui.Window); ok && win != nil {
			if win == m.window {
				return ""
			}
			for ref, pw := range m.layout.paneWindows {
				if pw != nil && pw.win == win {
					return paneWindowOwner(ref)
				}
			}
			for id, sw := range m.layout.spaceWindows {
				if sw != nil && sw.win == win {
					return id
				}
			}
		}
	}
	return m.focusedWindow()
}

// ownerOpen reports whether the window owner names is open: the main
// window always is.
func (m *model) ownerOpen(owner string) bool {
	return m.layout.ownerOpen(owner)
}

func (sw *spaceWindowState) layoutKey() string {
	return layoutKey(sw.spaceID, signal.Get(sw.context))
}

func (sw *spaceWindowState) peekLayoutKey() string {
	return layoutKey(sw.spaceID, signal.Peek(sw.context))
}

// Secondary window shortcuts -------------------------------------------------

// windowShortcuts are the customizable shortcuts a secondary window binds:
// those that act on the tab it shows. The main window's others act on its
// own selection, its sidebar or its panels, and a detached window has none
// of them to act on.
var windowShortcuts = [...]string{
	"close_tab",
	"rename_session",
	"archive_chat",
	"toggle_chat",
	"side_question",
	"find_in_session",
	"save_file",
	"toggle_preview",
	"find_next",
	"find_prev",
	"zoom_in",
	"zoom_out",
	"zoom_reset",
}

// closeTabOfWindow closes tab id of layout key from the tab bar of a
// window, sw's or, nil, the main window's or a detached pane's, leaving
// the session running: a plugin tab through the window that shows it, and
// any other out of that layout alone.
func (m *model) closeTabOfWindow(sw *spaceWindowState, key, id string) {
	switch tabKindOf(id) {
	case tabKindPlugin:
		if sw != nil && sw.peekLayoutKey() == key {
			m.closePluginTabIn(sw, id)
			return
		}
		if sw == nil && key == m.ws.layoutKey {
			m.closePluginTab(id)
			return
		}
	case tabKindWeb:
		m.closeWebTabIn(sw, key, id)
		return
	}
	m.closeTabInKey(key, id)
}

// closeTabByShortcut is close_tab in a secondary window, owner, whose
// tabs are layout key's: a session's tab asks to kill it there, as in the
// main window; another closes as the window's tab bar closes it.
func (m *model) closeTabByShortcut(owner string, sw *spaceWindowState, key, id string) {
	if isSessionTab(id) {
		m.askKillIn(owner, id)
		return
	}
	m.closeTabOfWindow(sw, key, id)
}

// bindWindowShortcuts binds on w, a secondary window, the customizable
// shortcuts, multi-step key sequences, and modal key modes for the tab tab
// names, of layout key, asking what they ask in the window owner; sw is the
// Space window the tabs belong to, nil for the main one. Closing a session's
// tab asks to kill it, as in the main window; another tab closes as the
// window's tab bar closes it, in its own layout. They follow the settings
// while the window is open, and go with it. Call it as the window builds its
// root.
func (m *model) bindWindowShortcuts(w ggui.Host, owner string, sw *spaceWindowState, tab func() (key, id string)) {
	paneRefTarget, isDetachedPane := paneOfOwner(owner)
	isSpaceWindow := sw != nil && !isDetachedPane

	primaryIDs := slices.Clone(windowShortcuts[:])
	if isSpaceWindow {
		primaryIDs = append(primaryIDs, "new_session", "toggle_sidebar", "toggle_details", "open_inbox", "search_project")
		primaryIDs = append(primaryIDs, agentSlotActions...)
	}

	activeLayoutAndGroup := func() (string, int) {
		if isDetachedPane {
			return paneRefTarget.Key, paneRefTarget.GroupID
		}
		if isSpaceWindow {
			return sw.peekLayoutKey(), signal.Peek(sw.focusGroup)
		}
		key, _ := tab()
		return key, 1
	}

	actionLookup := func(actionID string) func() {
		switch actionID {
		case "close_tab":
			return func() {
				if m.closeViewerFor(owner) {
					return
				}
				if key, id := tab(); id != "" {
					m.closeTabByShortcut(owner, sw, key, id)
				}
			}
		case "rename_session":
			return func() {
				_, id := tab()
				m.askRenameIn(owner, id)
			}
		case "archive_chat":
			return func() {
				_, id := tab()
				m.toggleArchived(id)
			}
		case "toggle_chat":
			return func() {
				if key, id := tab(); id != "" {
					m.toggleChatOf(id)
					_, gid := activeLayoutAndGroup()
					m.requestPaneKeyboardFocus(owner, key, gid)
				}
			}
		case "side_question":
			return func() {
				if _, id := tab(); id != "" && isSessionTab(id) && m.chatOn(id) {
					m.openSideQuestion(id)
				}
			}
		case "find_in_session":
			return func() {
				if _, id := tab(); id != "" {
					m.openFindForTab(owner, id)
				}
			}
		case "save_file":
			return func() {
				if _, id := tab(); id != "" && isDocTab(id) {
					m.saveDoc(id, false)
				}
			}
		case "toggle_preview":
			return func() {
				if _, id := tab(); id != "" {
					m.togglePreview(id)
				}
			}
		case "find_next":
			return func() { m.stepFindIn(owner, 1) }
		case "find_prev":
			return func() { m.stepFindIn(owner, -1) }
		case "zoom_in":
			return m.zoomIn
		case "zoom_out":
			return m.zoomOut
		case "zoom_reset":
			return m.zoomReset
		case "new_session":
			return func() {
				key, gid := activeLayoutAndGroup()
				if gid <= 0 {
					return
				}
				m.openNewInKey(key, gid, "", "")
				m.requestPaneKeyboardFocus(owner, key, gid)
			}
		case "next_tab":
			return func() {
				key, gid := activeLayoutAndGroup()
				m.stepPaneTabInKey(owner, sw, key, gid, 1)
			}
		case "prev_tab":
			return func() {
				key, gid := activeLayoutAndGroup()
				m.stepPaneTabInKey(owner, sw, key, gid, -1)
			}
		case "detach_tab":
			return func() {
				if key, id := tab(); isSessionTab(id) {
					m.closeTabOfWindow(sw, key, id)
					_, gid := activeLayoutAndGroup()
					m.requestPaneKeyboardFocus(owner, key, gid)
				}
			}
		}
		if !isSpaceWindow {
			return nil
		}
		switch actionID {
		case "toggle_sidebar":
			return func() { signal.Toggle(sw.sidebarOpen) }
		case "toggle_details":
			return func() { signal.Toggle(sw.detailsOpenState()) }
		case "search_project":
			return func() { m.openSearchIn(sw.spaceID) }
		case "open_inbox":
			return func() {
				if signal.Peek(sw.sidebarPage) == sidebarPageInbox {
					signal.Set(sw.sidebarPage, "")
				} else {
					signal.Set(sw.sidebarPage, sidebarPageInbox)
				}
			}
		case "resize_pane_left":
			return func() { m.resizePaneInKey(sw.peekLayoutKey(), signal.Peek(sw.focusGroup), false, -paneResizeStep) }
		case "resize_pane_right":
			return func() { m.resizePaneInKey(sw.peekLayoutKey(), signal.Peek(sw.focusGroup), false, paneResizeStep) }
		case "resize_pane_up":
			return func() { m.resizePaneInKey(sw.peekLayoutKey(), signal.Peek(sw.focusGroup), true, -paneResizeStep) }
		case "resize_pane_down":
			return func() { m.resizePaneInKey(sw.peekLayoutKey(), signal.Peek(sw.focusGroup), true, paneResizeStep) }
		case "reset_pane_sizes":
			return func() { m.equalizePanesInKey(sw.peekLayoutKey()) }
		case "focus_pane_left":
			return func() { m.focusNeighborPaneInSpaceWindow(owner, sw, paneDirLeft) }
		case "focus_pane_right":
			return func() { m.focusNeighborPaneInSpaceWindow(owner, sw, paneDirRight) }
		case "focus_pane_up":
			return func() { m.focusNeighborPaneInSpaceWindow(owner, sw, paneDirUp) }
		case "focus_pane_down":
			return func() { m.focusNeighborPaneInSpaceWindow(owner, sw, paneDirDown) }
		case "focus_next_pane":
			return func() { m.cyclePaneFocusInSpaceWindow(owner, sw, 1) }
		case "focus_prev_pane":
			return func() { m.cyclePaneFocusInSpaceWindow(owner, sw, -1) }
		case "split_pane_right":
			return func() { m.splitPaneInSpaceWindow(owner, sw, dropRight) }
		case "split_pane_down":
			return func() { m.splitPaneInSpaceWindow(owner, sw, dropBottom) }
		default:
			if slot, ok := agentSlotOf(actionID); ok {
				return func() { m.goToAgentInSpaceWindow(owner, sw, slot) }
			}
			return nil
		}
	}

	st := m.bindHostKeymap(w, owner, primaryIDs, actionLookup)
	if win := ggui.CurrentWindow(); win != nil {
		m.watchWindowKeymapFocus(owner, win.Focused())
	}
	signal.Watch(m.Prefs, func(p prefs) {
		m.syncShortcutState(st, p)
	})
	signal.OnCleanup(func() {
		m.cleanupShortcutsFor(owner)
		m.closeFindIn(owner)
	})
}

func (m *model) stepPaneTabInKey(owner string, sw *spaceWindowState, key string, groupID, delta int) bool {
	if groupID <= 0 {
		return false
	}
	if key == m.ws.layoutKey && owner == "" {
		return m.stepPaneTab(delta)
	}
	g := m.peekLayoutForKey(key).group(groupID)
	if g == nil || len(g.Tabs) < 2 {
		return false
	}
	idx := slices.Index(g.Tabs, g.Active)
	if idx < 0 {
		idx = 0
	}
	next := (idx + delta%len(g.Tabs) + len(g.Tabs)) % len(g.Tabs)
	tabID := g.Tabs[next]
	focus := m.activateTabInKey(key, groupID, tabID)
	if sw != nil && sw.peekLayoutKey() == key {
		signal.Set(sw.focusGroup, focus)
		m.syncSpaceWindowScope(sw, tabID)
	}
	m.requestPaneKeyboardFocus(owner, key, focus)
	return true
}

func (m *model) focusNeighborPaneInSpaceWindow(owner string, sw *spaceWindowState, dir paneDir) bool {
	key := sw.peekLayoutKey()
	vis := visibleLayoutNode(m.peekLayoutForKey(key), signal.Peek(m.layout.DetachedPanes), key)
	bestID := neighborPaneGroupID(vis, signal.Peek(sw.focusGroup), dir)
	if bestID == 0 {
		return false
	}
	signal.Set(sw.focusGroup, bestID)
	if g := m.peekLayoutForKey(key).group(bestID); g != nil && g.Active != "" {
		m.syncSpaceWindowScope(sw, g.Active)
	}
	m.requestPaneKeyboardFocus(owner, key, bestID)
	return true
}

func (m *model) cyclePaneFocusInSpaceWindow(owner string, sw *spaceWindowState, delta int) bool {
	key := sw.peekLayoutKey()
	vis := visibleLayoutNode(m.peekLayoutForKey(key), signal.Peek(m.layout.DetachedPanes), key)
	nextID := cyclePaneGroupID(vis, signal.Peek(sw.focusGroup), delta)
	if nextID == 0 {
		return false
	}
	signal.Set(sw.focusGroup, nextID)
	if g := m.peekLayoutForKey(key).group(nextID); g != nil && g.Active != "" {
		m.syncSpaceWindowScope(sw, g.Active)
	}
	m.requestPaneKeyboardFocus(owner, key, nextID)
	return true
}

func (m *model) splitPaneInSpaceWindow(owner string, sw *spaceWindowState, edge dropEdge) {
	key := sw.peekLayoutKey()
	groupID := signal.Peek(sw.focusGroup)
	g := m.peekLayoutForKey(key).group(groupID)
	if g == nil {
		return
	}
	if len(g.Tabs) >= 2 && g.Active != "" {
		m.splitTabInKey(key, g.Active, groupID, edge)
		if gNew := m.peekLayoutForKey(key).groupOf(g.Active); gNew != nil {
			signal.Set(sw.focusGroup, gNew.ID)
			m.requestPaneKeyboardFocus(owner, key, gNew.ID)
		}
		return
	}
	m.openNewInKey(key, groupID, "", "")
	if gAfter := m.peekLayoutForKey(key).group(groupID); gAfter != nil && len(gAfter.Tabs) >= 2 && gAfter.Active != "" {
		active := gAfter.Active
		m.splitTabInKey(key, active, groupID, edge)
		if gNew := m.peekLayoutForKey(key).groupOf(active); gNew != nil {
			signal.Set(sw.focusGroup, gNew.ID)
			m.requestPaneKeyboardFocus(owner, key, gNew.ID)
			return
		}
	}
	m.requestPaneKeyboardFocus(owner, key, signal.Peek(sw.focusGroup))
}

// closeAllSecondaryWindows closes every open detached pane and space window.
func (m *model) closeAllSecondaryWindows() {
	for ref, pw := range maps.Clone(m.layout.paneWindows) {
		delete(m.layout.paneWindows, ref)
		if pw != nil && pw.win != nil {
			m.windows.unregister(pw.win)
			pw.win.Close()
		}
	}
	clear(m.layout.paneOwners)
	if _, ok := paneOfOwner(signal.Peek(m.overlays.Confirmation).Owner); ok {
		signal.Set(m.overlays.Confirmation, confirmation{})
	}
	if signal.Peek(m.overlays.Renaming).Owner != "" {
		m.overlays.closeRename()
	}
	for id, sw := range maps.Clone(m.layout.spaceWindows) {
		delete(m.layout.spaceWindows, id)
		if sw != nil && sw.win != nil {
			m.windows.unregister(sw.win)
			sw.win.Close()
		}
		if signal.Peek(m.Races.Owner) == id {
			signal.Set(m.Races.Open, false)
			signal.Set(m.Races.Owner, "")
		}
		if signal.Peek(m.overlays.SwitchAgent.WindowID) == id {
			signal.Set(m.overlays.SwitchAgent.Open, false)
			signal.Set(m.overlays.SwitchAgent.WindowID, "")
		}
		if signal.Peek(m.overlays.Branch.WindowID) == id {
			signal.Set(m.overlays.Branch.Open, false)
			signal.Set(m.overlays.Branch.WindowID, "")
		}
		if signal.Peek(m.overlays.PromoteWorktree.WindowID) == id {
			signal.Set(m.overlays.PromoteWorktree.Open, false)
			signal.Set(m.overlays.PromoteWorktree.WindowID, "")
		}
	}
	if m.layout.hasDetachedPanes() {
		signal.Set(m.layout.DetachedPanes, map[paneRef]bool{})
	}
	if len(signal.Peek(m.layout.SpaceWindows)) > 0 {
		signal.Set(m.layout.SpaceWindows, map[string]bool{})
	}
}

// Keyed layout accessors -----------------------------------------------------

func (m *model) bumpWorkspaceRev() {
	m.layout.bumpRev()
}

// peekLayoutForKey returns the layout tree for key without subscribing.
func (m *model) peekLayoutForKey(key string) *layoutNode {
	if key == m.ws.layoutKey {
		return m.layout.peekTree()
	}
	if root := m.ws.layouts[key]; root != nil {
		return root
	}
	return newLayout()
}

// layoutForKey returns the layout tree for key reactively.
func (m *model) layoutForKey(key string) *layoutNode {
	m.layout.watchRev()
	if key == m.ws.layoutKey {
		return m.layout.tree()
	}
	if root := m.ws.layouts[key]; root != nil {
		return root
	}
	return newLayout()
}

// editLayoutForKey edits the layout tree for key. When key is the main
// window's active layout, it delegates to editLayout; otherwise it updates
// m.ws.layouts[key] directly, persists via workspaceChanged, and notifies
// secondary windows through wsRev.
func (m *model) editLayoutForKey(key string, fn func(root *layoutNode) int) int {
	if key == m.ws.layoutKey {
		m.editLayout(fn)
		return m.layout.peekFocusGroup()
	}
	base := m.ws.layouts[key]
	if base == nil {
		base = newLayout()
	}
	prevZoomed := base.Zoomed
	root := base.clone()
	rawFocus := fn(root)
	focus := rawFocus
	root = root.prune()
	if root == nil {
		root = newLayout()
	}
	var all []string
	for _, g := range root.groups() {
		all = append(all, g.Tabs...)
	}
	keys := m.tabKeys(all)
	for _, g := range root.groups() {
		g.Tabs = tabsByProject(g.Tabs, keys)
	}
	if focus == 0 || root.group(focus) == nil {
		focus = root.groups()[0].ID
	}
	if root.Zoomed != 0 {
		if root.group(root.Zoomed) == nil {
			root.Zoomed = 0
		} else if root.Zoomed == prevZoomed && (!samePaneTopology(base, root) || (rawFocus != 0 && focus != root.Zoomed)) {
			root.Zoomed = 0
		} else if root.Focused != 0 && root.Focused != root.Zoomed {
			root.Focused = root.Zoomed
		}
	}
	m.ws.layouts[key] = root
	m.bumpWorkspaceRev()
	m.workspaceChanged()
	m.attachVisible()
	return focus
}

func (m *model) focusGroupInKey(key string, focusGroup *ggui.StateValue[int], id int) {
	if focusGroup != nil {
		signal.Set(focusGroup, id)
	}
	if root := m.peekLayoutForKey(key); root != nil && root.Zoomed != 0 && root.Zoomed != id {
		f := m.editLayoutForKey(key, func(r *layoutNode) int {
			r.Zoomed = 0
			return id
		})
		if focusGroup != nil {
			signal.Set(focusGroup, f)
		}
	}
}

// setRatioForKey updates a split divider ratio in key's layout.
func (m *model) setRatioForKey(key string, node int, r float64) {
	if key == m.ws.layoutKey {
		m.setRatio(node, r)
		return
	}
	root := m.ws.layouts[key]
	if root == nil {
		return
	}
	n := root.node(node)
	if n == nil || n.Ratio == r {
		return
	}
	next := root.clone()
	next.node(node).Ratio = r
	m.ws.layouts[key] = next
	m.bumpWorkspaceRev()
	m.workspaceChanged()
}

// activateTabInKey shows tabID in key's layout (in groupID when not already
// open there) and attaches its terminal. Unlike selectSession, this does not
// switch the main window's space or project when key != m.ws.layoutKey.
func (m *model) activateTabInKey(key string, groupID int, tabID string) int {
	if tabID == "" {
		return groupID
	}
	m.layout.clearDetachedTab(tabID)
	focus := m.editLayoutForKey(key, func(root *layoutNode) int {
		g := root.groupOf(tabID)
		if g == nil {
			var at int
			g, at = indexSessions(m.sessions.peekList()).familyPlace(root, tabID)
			if g == nil {
				g = root.group(groupID)
				if g == nil {
					g = root.groups()[0]
				}
				at = m.newTabPlace(g, tabID)
			}
			g.insert(tabID, at)
		}
		g.Active = tabID
		return g.ID
	})
	m.noteOpened(key, tabID)
	m.layout.noteSessionTab(tabID)
	m.attach(tabID)
	m.seen()
	return focus
}

// closeTabInKey removes tabID from key's layout and forgets its resources if
// no other layout still holds it.
func (m *model) closeTabInKey(key, tabID string) {
	if key == m.ws.layoutKey {
		m.closeTab(tabID)
		return
	}
	root := m.ws.layouts[key]
	if root == nil || root.groupOf(tabID) == nil {
		return
	}
	m.clearFindForTab(tabID)
	if isSessionTab(tabID) {
		if s, ok := m.session(tabID); ok {
			m.markDetachedTab(tabID, s.GetNodeId())
		}
	}
	m.editLayoutForKey(key, func(r *layoutNode) int {
		r.remove(tabID)
		return 0
	})
	m.forgetLaunch(tabID)
	m.forgetClosedTabs()
}

// moveTabInKey moves tabID into group at index i inside key's layout.
func (m *model) moveTabInKey(key, tabID string, group, i int) {
	if key == m.ws.layoutKey {
		m.moveTab(tabID, group, i)
		return
	}
	m.editLayoutForKey(key, func(root *layoutNode) int {
		target := root.group(group)
		if target == nil {
			return 0
		}
		if from := slices.Index(target.Tabs, tabID); from >= 0 && from < i {
			i--
		}
		root.remove(tabID)
		target.insert(tabID, i)
		return group
	})
	m.leaveOtherLayouts(key, tabID)
	m.attach(tabID)
}

// leaveOtherLayouts takes tab id, just put in the layout of key, out of the
// others if it is a new session's: that has one tab, closed as it starts.
func (m *model) leaveOtherLayouts(key, id string) {
	if !isLaunchTab(id) || m.peekLayoutForKey(key).groupOf(id) == nil {
		return
	}
	for _, other := range append(slices.Collect(maps.Keys(m.ws.layouts)), m.ws.layoutKey) {
		if other != key && m.peekLayoutForKey(other).groupOf(id) != nil {
			m.removeTabFrom(id, []string{other})
		}
	}
}

// moveTabsInKey moves a run of tabs into group at index i inside key's layout.
func (m *model) moveTabsInKey(key string, ids []string, group, i int) {
	if key == m.ws.layoutKey {
		m.moveTabs(ids, group, i)
		return
	}
	clean, idSet := cleanTabIDs(ids)
	if len(clean) == 0 {
		return
	}
	m.editLayoutForKey(key, func(root *layoutNode) int {
		target := root.group(group)
		if target == nil {
			return 0
		}
		active := preferredActiveTab(root, group, idSet)
		limit := min(max(i, 0), len(target.Tabs))
		shift := 0
		for _, id := range target.Tabs[:limit] {
			if idSet[id] {
				shift++
			}
		}
		i = max(0, i-shift)
		root.removeSet(idSet)
		target.insertAll(clean, i, active)
		return group
	})
}

// splitTabInKey splits tabID to edge of group inside key's layout.
func (m *model) splitTabInKey(key, tabID string, group int, edge dropEdge) {
	if key == m.ws.layoutKey {
		m.splitTab(tabID, group, edge)
		return
	}
	if edge == dropCenter {
		if g := m.peekLayoutForKey(key).group(group); g != nil {
			m.moveTabInKey(key, tabID, group, len(g.Tabs))
		}
		return
	}
	if g := m.peekLayoutForKey(key).group(group); g == nil || (len(g.Tabs) == 1 && g.Tabs[0] == tabID) {
		return
	}
	focus := m.editLayoutForKey(key, func(root *layoutNode) int {
		root.remove(tabID)
		root.split(tabID, group, edge)
		return root.groupOf(tabID).ID
	})
	for _, sw := range m.layout.spaceWindows {
		if sw.peekLayoutKey() == key {
			signal.Set(sw.focusGroup, focus)
		}
	}
	m.leaveOtherLayouts(key, tabID)
	m.attach(tabID)
}

// splitTabsInKey splits a run of tabs to edge of group inside key's layout.
func (m *model) splitTabsInKey(key string, ids []string, group int, edge dropEdge) {
	if key == m.ws.layoutKey {
		m.splitTabs(ids, group, edge)
		return
	}
	clean, idSet := cleanTabIDs(ids)
	if len(clean) == 0 {
		return
	}
	if edge == dropCenter {
		if g := m.peekLayoutForKey(key).group(group); g != nil {
			m.moveTabsInKey(key, clean, group, len(g.Tabs))
		}
		return
	}
	g := m.peekLayoutForKey(key).group(group)
	if g == nil {
		return
	}
	hasOther := false
	for _, t := range g.Tabs {
		if !idSet[t] {
			hasOther = true
			break
		}
	}
	if !hasOther {
		return
	}
	m.editLayoutForKey(key, func(root *layoutNode) int {
		active := preferredActiveTab(root, group, idSet)
		root.removeSet(idSet)
		root.splitAll(clean, active, group, edge)
		return root.groupOf(clean[0]).ID
	})
}

// openNewInKey opens a new-session launch tab directly inside key / groupID.
func (m *model) openNewInKey(key string, groupID int, nodeID, project string) *launchState {
	if key == m.ws.layoutKey {
		m.focusGroup(groupID)
		return m.openNew(nodeID, project)
	}
	nodeID, project = m.launchLocation(nodeID, project)
	f := newSession{Agent: m.defaultSessionAgent(nodeID), NodeID: nodeID, Project: project}
	id, l := m.sessions.nextLaunch(f)
	m.activateTabInKey(key, groupID, id)
	return l
}

// findLayoutOfTab returns the layout key holding tabID, or "" if none does.
func (m *model) findLayoutOfTab(tabID string) string {
	if tabID == "" {
		return ""
	}
	if m.layout.peekTree().groupOf(tabID) != nil {
		return m.ws.layoutKey
	}
	for key, root := range m.ws.layouts {
		if root != nil && root.groupOf(tabID) != nil {
			return key
		}
	}
	return ""
}

// View-only layout filtering (never mutates layout data) ---------------------

// visibleLayoutNode returns a view-only layout tree for key with all panes in
// detached omitted. The original root tree is NEVER modified: splits whose one
// side is detached collapse cleanly to the other side, and if every leaf pane
// is detached, nil is returned.
func visibleLayoutNode(root *layoutNode, detached map[paneRef]bool, key string) *layoutNode {
	if root == nil {
		return nil
	}
	if root.isPaneZoomed(root.Zoomed) && !detached[paneRef{Key: key, GroupID: root.Zoomed}] {
		for _, l := range root.leaves() {
			if l.Group != nil && l.Group.ID == root.Zoomed {
				return l
			}
		}
	}
	return visibleLayoutSubtree(root, detached, key)
}

func visibleLayoutSubtree(root *layoutNode, detached map[paneRef]bool, key string) *layoutNode {
	if root == nil {
		return nil
	}
	if root.Group != nil {
		if detached[paneRef{Key: key, GroupID: root.Group.ID}] {
			return nil
		}
		return root
	}
	first := visibleLayoutSubtree(root.First, detached, key)
	second := visibleLayoutSubtree(root.Second, detached, key)
	switch {
	case first == nil:
		return second
	case second == nil:
		return first
	case first == root.First && second == root.Second:
		return root
	default:
		return &layoutNode{
			ID:       root.ID,
			Vertical: root.Vertical,
			Ratio:    root.Ratio,
			First:    first,
			Second:   second,
		}
	}
}

// detachedRefsInLayout returns the detached pane references belonging to key
// that still exist in root, in layout order.
func detachedRefsInLayout(root *layoutNode, detached map[paneRef]bool, key string) []paneRef {
	if root == nil || len(detached) == 0 {
		return nil
	}
	var out []paneRef
	for _, g := range root.groups() {
		ref := paneRef{Key: key, GroupID: g.ID}
		if detached[ref] {
			out = append(out, ref)
		}
	}
	return out
}

// Feature A: Detached Split Pane Windows -------------------------------------

// isPaneDetached reports whether ref is currently popped out into its own window.
func (m *model) isPaneDetached(ref paneRef) bool {
	return m.layout.isPaneDetached(ref)
}

// popoutCurrentPane pops out the main window's currently focused split pane.
func (m *model) popoutCurrentPane() {
	id := m.layout.peekFocusGroup()
	ref := paneRef{Key: m.ws.layoutKey, GroupID: id}
	if g := m.layout.peekTree().group(id); g == nil || len(g.Tabs) == 0 {
		return
	}
	m.popoutPaneIn(nil, ref)
}

// popoutPane opens split pane ref in a dedicated OS window without mutating
// persisted layout data. Closing that window automatically returns the pane to
// its original position.
func (m *model) popoutPane(ref paneRef) {
	var sw *spaceWindowState
	if cand := m.layout.spaceWindow(keySpace(ref.Key)); cand != nil && cand.peekLayoutKey() == ref.Key && ref.Key != m.ws.layoutKey {
		sw = cand
	}
	m.popoutPaneIn(sw, ref)
}

// popoutPaneIn opens split pane ref in a dedicated OS window owned by sw (or
// the main window when sw is nil) without mutating persisted layout data.
func (m *model) popoutPaneIn(sw *spaceWindowState, ref paneRef) {
	if m.peekLayoutForKey(ref.Key).group(ref.GroupID) == nil {
		return
	}
	if pw := m.layout.paneWindow(ref); pw != nil {
		if pw.win != nil {
			pw.win.Focus()
		}
		return
	}
	if m.layout.paneOwners == nil {
		m.layout.paneOwners = map[paneRef]*spaceWindowState{}
	}
	m.layout.paneOwners[ref] = sw
	setKeys(m.layout.DetachedPanes, true, ref)
	m.attachVisible()
	if m.window == nil {
		return // headless probe/test has no OS window manager
	}
	var gone bool
	var win *ggui.Window
	pw := &paneWindow{toaster: newToaster()}
	m.layout.paneWindows[ref] = pw // before the window builds its root, which shows the toaster
	closed := func() {
		if gone {
			return
		}
		gone = true
		delete(m.layout.paneWindows, ref)
		m.windows.unregister(win)
		pw.toaster.Close()
		m.returnPane(ref)
	}
	w, err := m.window.App().OpenWindow(ggui.Config{
		Title:     m.paneWindowTitle(ref),
		Width:     960,
		Height:    680,
		MinWidth:  420,
		MinHeight: 300,
		Resizable: true,
	}, func() ggui.Widget {
		w := ggui.CurrentWindow()
		win = w
		m.windows.register(w)
		title := ggui.Derived(func(read ggui.Read) string { return m.paneWindowTitleReactive(ref) })
		signal.Watch(title, func(t string) { w.SetTitle(t) })
		signal.Watch(w.Focused(), func(focused bool) {
			if focused {
				m.seen()
			}
		})
		exists := ggui.Derived(func(read ggui.Read) bool { return m.layoutForKey(ref.Key).group(ref.GroupID) != nil })
		signal.Watch(exists, func(ok bool) {
			if !ok {
				w.Close()
			}
		})
		owner := paneWindowOwner(ref)
		hEsc := w.Shortcut("escape", func() {
			if m.pendingKeySequenceFor(owner) != "" {
				m.cancelPendingKeySequenceFor(owner)
				return
			}
			if m.isKeymapActiveFor(owner) {
				m.exitKeyModeFor(owner)
				return
			}
			if sem := w.Semantics(); sem != nil {
				if escapeCapturedByPopup(sem) {
					return
				}
				if m.closeFindIn(owner) {
					return
				}
				if escapeCapturedInSemantics(sem) {
					return
				}
			} else if m.closeFindIn(owner) {
				return
			}
			if m.closeViewerFor(owner) {
				return
			}
			if g := m.peekLayoutForKey(ref.Key).group(ref.GroupID); g != nil && isSessionTab(g.Active) && m.chatOn(g.Active) {
				m.handleSideQuestionEscape(g.Active)
			}
		})
		signal.OnCleanup(hEsc.Remove)
		m.bindWindowShortcuts(w, paneWindowOwner(ref), sw, func() (string, string) {
			if g := m.peekLayoutForKey(ref.Key).group(ref.GroupID); g != nil {
				return ref.Key, g.Active
			}
			return ref.Key, ""
		})
		signal.OnCleanup(closed)
		return detachedPaneRoot(m, ref, func() { w.Close() })
	})
	if err != nil {
		closed()
		if m.toaster != nil {
			m.toaster.Push(ui.Toast(T("Could not open window"), err.Error()).Destructive())
		}
		return
	}
	pw.win = w
}

// returnPane restores a detached pane back into its parent layout view without
// touching persisted layout data.
func (m *model) returnPane(ref paneRef) {
	delete(m.layout.paneOwners, ref)
	// What was asked in the pane's window goes with it.
	owner := paneWindowOwner(ref)
	m.closeViewerFor(owner)
	m.closeRewindIn(owner)
	m.overlays.closeGoalIn(owner)
	m.overlays.closeRenameIn(owner)
	if signal.Peek(m.overlays.Confirmation).Owner == owner {
		signal.Set(m.overlays.Confirmation, confirmation{})
	}
	if signal.Peek(m.overlays.SwitchAgent.WindowID) == owner {
		signal.Set(m.overlays.SwitchAgent.Open, false)
		signal.Set(m.overlays.SwitchAgent.WindowID, "")
	}
	if signal.Peek(m.overlays.Branch.WindowID) == owner {
		signal.Set(m.overlays.Branch.Open, false)
		signal.Set(m.overlays.Branch.WindowID, "")
	}
	if signal.Peek(m.overlays.PromoteWorktree.WindowID) == owner {
		signal.Set(m.overlays.PromoteWorktree.Open, false)
		signal.Set(m.overlays.PromoteWorktree.WindowID, "")
	}
	m.repoTrustClosed(owner)
	if !m.layout.isPaneDetached(ref) {
		return
	}
	setKeys(m.layout.DetachedPanes, false, ref)
	m.attachVisible()
}

// dockPane closes the detached pane's OS window (if open) and returns the pane
// to its parent layout.
func (m *model) dockPane(ref paneRef) {
	if pw := m.layout.paneWindow(ref); pw != nil && pw.win != nil {
		pw.win.Close()
		return
	}
	delete(m.layout.paneOwners, ref)
	m.returnPane(ref)
}

// focusPaneWindow brings the OS window for detached pane ref to the front.
func (m *model) focusPaneWindow(ref paneRef) {
	if pw := m.layout.paneWindow(ref); pw != nil && pw.win != nil {
		pw.win.Focus()
	}
}

// returnAllPanes docks every detached pane belonging to layout key.
func (m *model) returnAllPanes(key string) {
	for ref := range maps.Clone(signal.Peek(m.layout.DetachedPanes)) {
		if ref.Key == key {
			m.dockPane(ref)
		}
	}
}

// returnAllDetachedPanes docks every detached pane across all layouts.
func (m *model) returnAllDetachedPanes() {
	for ref := range maps.Clone(signal.Peek(m.layout.DetachedPanes)) {
		m.dockPane(ref)
	}
}

// dockOwnedPanes docks every detached pane owned by sw.
func (m *model) dockOwnedPanes(sw *spaceWindowState) {
	if m == nil || sw == nil {
		return
	}
	for ref, owner := range maps.Clone(m.layout.paneOwners) {
		if owner == sw {
			m.dockPane(ref)
		}
	}
}

func (m *model) paneWindowTitle(ref paneRef) string {
	g := m.peekLayoutForKey(ref.Key).group(ref.GroupID)
	if g != nil && g.Active != "" {
		label := tabLabel(g.Active, m.sessions.peekList(), m.sessions.peekTitles(), m.layout.peekTabMeta())
		if label != "" {
			return label + " — mako"
		}
	}
	return m.spaceTitleByID(keySpace(ref.Key)) + " — mako"
}

func (m *model) paneWindowTitleReactive(ref paneRef) string {
	g := m.layoutForKey(ref.Key).group(ref.GroupID)
	if g != nil && g.Active != "" {
		label := tabLabel(g.Active, m.sessions.list(), m.sessions.titles(), m.layout.tabMeta())
		if label != "" {
			return label + " — mako"
		}
	}
	return m.spaceTitleByIDReactive(keySpace(ref.Key)) + " — mako"
}

// detachedPaneRoot builds the root widget of a detached pane OS window.
func detachedPaneRoot(m *model, ref paneRef, dock func()) ggui.Widget {
	lang := ggui.Map(m.Prefs, func(p prefs) string { return i18n.Resolve(p.Language) })
	return m.themed(ggui.Remount(lang, func(_ ggui.Build, code string) ggui.Widget {
		i18n.Set(code)
		return m.withWindowShaders(backdropped(m, windowBackdrop, detachedPaneWindow(m, ref, dock), ggui.Const(false)))
	}))
}

// detachedPaneWindow renders a single detached split pane in its own window.
func detachedPaneWindow(m *model, ref paneRef, dock func()) ggui.Widget {
	group := paneGroupForKey(m, ref.Key, ref.GroupID)
	if dock == nil {
		dock = func() { m.dockPane(ref) }
	}
	var sw *spaceWindowState
	if m != nil {
		var ok bool
		sw, ok = m.layout.paneOwners[ref]
		if !ok {
			if sid := keySpace(ref.Key); sid != "" {
				if cand := m.layout.spaceWindow(sid); cand != nil && cand.peekLayoutKey() == ref.Key && ref.Key != m.ws.layoutKey {
					sw = cand
				}
			}
		}
	}
	owner := paneWindowOwner(ref)
	layers := []ggui.Widget{
		widget.Column(
			keyedPaneTabBar(m, ref.Key, ref.GroupID, group, true, dock, nil, sw),
			hline(),
			widget.Expanded(keyedPaneBodyIn(m, ref.Key, ref.GroupID, group, nil, sw)),
		).Stretch(),
		keyCaptureOverlayFor(m, owner),
		// What is asked in this window, as killing its session, opens here.
		renameDialogFor(m, owner),
		teamPicker(m, owner),
		goalDialogFor(m, owner),
		switchAgentDialogIn(m, owner),
		branchDialogIn(m, owner),
		promoteWorktreeDialogIn(m, owner),
		rewindDialogIn(m, owner),
		confirmDialogFor(m, owner),
		repoTrustDialogFor(m, owner),
		imageViewerFor(m, owner),
	}
	if pw := m.layout.paneWindow(ref); pw != nil && pw.toaster != nil {
		layers = append(layers, pw.toaster.Widget())
	}
	return trackWindowKeyFocus(m, owner, ggui.Provide(windowOwnerKey, owner, widget.Stack(layers...).Expand()))
}

// detachedPanesPlaceholder is shown when every split pane in key is currently
// open in separate windows, offering one-click Focus or Return actions.
func detachedPanesPlaceholder(m *model, key string) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		root := m.layoutForKey(key)
		detached := signal.Get(m.layout.DetachedPanes)
		refs := detachedRefsInLayout(root, detached, key)
		sessions, titles := m.sessions.list(), m.sessions.titles()
		meta := m.layout.tabMeta()

		rows := []ggui.Widget{
			icon("external-link").Size(32).Color(skin.ExtraMuted),
			widget.Text(pick(len(refs) > 1, T("Panes opened in separate windows"), T("Pane opened in a separate window"))).
				Size(15).Weight(ggui.WeightMedium),
			muted(widget.Text(T("Closing a pane window returns it to its original position here.")).Size(12.5)),
		}
		if len(refs) > 0 {
			var cards []ggui.Widget
			for _, ref := range refs {
				r := ref
				g := root.group(r.GroupID)
				name := Tf("Pane %d", r.GroupID)
				if g != nil && g.Active != "" {
					name = tabLabel(g.Active, sessions, titles, meta)
				}
				tabCount := 0
				if g != nil {
					tabCount = len(g.Tabs)
				}
				meta := pick(tabCount == 1, T("1 tab"), Tf("%d tabs", tabCount))
				actions := []ggui.Widget{}
				if m.layout.paneWindow(r) != nil {
					actions = append(actions, ui.Button(T("Focus window"), func(ggui.UI) { m.focusPaneWindow(r) }).Outline())
				}
				actions = append(actions, ui.Button(T("Return here"), func(ggui.UI) { m.dockPane(r) }).Outline())
				cards = append(cards, widget.Box(widget.Row(
					widget.Expanded(widget.Column(
						ui.OverflowTooltip(widget.Text(name).Size(13).Weight(ggui.WeightMedium).NoWrap().Ellipsis()),
						muted(widget.Text(meta).Size(11.5).NoWrap()),
					).Gap(2).Stretch()),
					widget.Row(actions...).Gap(6),
				).Gap(12).Align(widget.AlignCenter)).Pad(10, 14).Radius(8).Fill(skin.Surface1).Border(1, skin.Border))
			}
			rows = append(rows, widget.Box(widget.Column(cards...).Gap(8).Stretch()).MaxWidth(440))
		}
		if len(refs) > 1 {
			rows = append(rows, ui.Button(T("Return all panes"), func(ggui.UI) { m.returnAllPanes(key) }))
		}
		return widget.Center(widget.Column(rows...).Gap(12).Align(widget.AlignCenter))
	})
}

// Feature B: Independent Space Windows ---------------------------------------

// spaceByID finds the index (0 for allSpaceID, 1..N for user spaces) and space
// metadata in set.
func spaceIndexInSet(set spaceSet, spaceID string) (int, space, bool) {
	if spaceID == "" || spaceID == allSpaceID {
		return allSpace, space{ID: allSpaceID}, true
	}
	if i := spaceIndex(set.Spaces, spaceID); i >= 0 {
		return i + 1, set.Spaces[i], true
	}
	return -1, space{}, false
}

func (m *model) spaceTitleByID(spaceID string) string {
	set := m.spacesNow()
	if idx, _, ok := spaceIndexInSet(set, spaceID); ok {
		return set.spaceName(idx)
	}
	return T("All sessions")
}

func (m *model) spaceTitleByIDReactive(spaceID string) string {
	set := m.spaces()
	if idx, _, ok := spaceIndexInSet(set, spaceID); ok {
		return set.spaceName(idx)
	}
	return T("All sessions")
}

// openCurrentSpaceWindow opens the main window's active Space in a new OS window.
func (m *model) openCurrentSpaceWindow() {
	set := m.spacesNow()
	m.openSpaceWindow(set.spaceID(set.Space))
}

// openSpaceWindow opens spaceID (or focuses its existing window) in its own
// independent OS window without modifying the main window's active space.
func (m *model) openSpaceWindow(spaceID string) *spaceWindowState {
	if spaceID == "" {
		spaceID = allSpaceID
	}
	if _, _, ok := spaceIndexInSet(m.spacesNow(), spaceID); !ok {
		return nil
	}
	if existing := m.layout.spaceWindow(spaceID); existing != nil {
		if existing.win != nil {
			existing.win.Focus()
		}
		return existing
	}
	ctx := m.ws.contexts[spaceID]
	if !fits(ctx) {
		ctx = ""
	}
	initKey := layoutKey(spaceID, ctx)
	initFocus := 1
	initTree := m.peekLayoutForKey(initKey)
	if initTree.Zoomed != 0 && initTree.group(initTree.Zoomed) != nil {
		initFocus = initTree.Zoomed
	} else if initTree.Focused != 0 && initTree.group(initTree.Focused) != nil {
		initFocus = initTree.Focused
	} else if groups := initTree.groups(); len(groups) > 0 {
		initFocus = groups[0].ID
	}
	dw := float64(detailsWidth)
	if saved := signal.Peek(m.Prefs).DetailsWidth; saved >= minDetailsWidth && saved <= maxDetailsWidth {
		dw = saved
	}
	sw := &spaceWindowState{
		spaceID:      spaceID,
		context:      ggui.State(ctx),
		scope:        ggui.State(m.chrome.lastScopes[spaceID]),
		focusGroup:   ggui.State(initFocus),
		sidebarOpen:  ggui.State(true),
		sidebarPage:  ggui.State(""),
		sidebarWidth: ggui.State(float64(sidebarWidth)),
		sidebarSplit: ggui.State(signal.Peek(m.Prefs).SidebarSplit),
		sidebarMenu:  ggui.State(signal.Peek(m.Prefs).SidebarMenu),
		detailsOpen:  ggui.State(signal.Peek(m.chrome.DetailsOpen)),
		detailsWidth: ggui.State(dw),
		nodeStates:   map[string]*nodeState{},
		filePreview:  ggui.State(filePreview{}),
		toaster:      newToaster(),
	}
	m.layout.spaceWindows[spaceID] = sw
	setKeys(m.layout.SpaceWindows, true, spaceID)
	m.attachVisible()
	if m.window == nil {
		return sw // headless probe/test
	}
	var gone bool
	closed := func() {
		if gone {
			return
		}
		gone = true
		delete(m.layout.spaceWindows, spaceID)
		m.windows.unregister(sw.win)
		sw.win = nil
		setKeys(m.layout.SpaceWindows, false, spaceID)
		m.closeSpaceWindowDialogs(spaceID)
		sw.toaster.Close()
		m.dockOwnedPanes(sw)
	}
	w, err := m.window.App().OpenWindow(ggui.Config{
		Title:     m.spaceTitleByID(spaceID) + " — mako",
		Width:     1180,
		Height:    760,
		MinWidth:  640,
		MinHeight: 440,
		Resizable: true,
	}, func() ggui.Widget {
		w := ggui.CurrentWindow()
		sw.win = w
		m.windows.register(w)
		hEsc := w.Shortcut("escape", func() {
			if m.pendingKeySequenceFor(spaceID) != "" {
				m.cancelPendingKeySequenceFor(spaceID)
				return
			}
			if m.isKeymapActiveFor(spaceID) {
				m.exitKeyModeFor(spaceID)
				return
			}
			if m.closeOpenGraphCtxPopupIn(sw) {
				return
			}
			if sem := w.Semantics(); sem != nil {
				if escapeCapturedByPopup(sem) {
					return
				}
				if m.closeFindIn(spaceID) {
					return
				}
				if escapeCapturedInSemantics(sem) {
					return
				}
			} else if m.closeFindIn(spaceID) {
				return
			}
			if m.closeViewerFor(spaceID) {
				return
			}
			if id := m.spaceWindowActiveTab(sw); id != "" && isSessionTab(id) && m.chatOn(id) && m.handleSideQuestionEscape(id) {
				return
			}
			if signal.Peek(sw.sidebarPage) == "" {
				return
			}
			signal.Set(sw.sidebarPage, "")
		})
		m.bindWindowShortcuts(w, spaceID, sw, func() (string, string) { return sw.peekLayoutKey(), m.spaceWindowActiveTab(sw) })
		title := ggui.Derived(func(read ggui.Read) string { return m.spaceTitleByIDReactive(spaceID) + " — mako" })
		signal.Watch(title, func(t string) { w.SetTitle(t) })
		signal.Watch(w.Focused(), func(focused bool) {
			if focused {
				m.seen()
			}
		})
		signal.Watch(sw.sidebarPage, func(page string) {
			if page == "" {
				m.seen()
			}
		})
		exists := ggui.Derived(func(read ggui.Read) bool {
			_, _, ok := spaceIndexInSet(m.spaces(), spaceID)
			return ok
		})
		signal.Watch(exists, func(ok bool) {
			if !ok {
				w.Close()
			}
		})
		signal.OnCleanup(func() {
			if hEsc != nil {
				hEsc.Remove()
			}
			closed()
		})
		return spaceWindowRoot(m, sw)
	})
	if err != nil {
		closed()
		if m.toaster != nil {
			m.toaster.Push(ui.Toast(T("Could not open window"), err.Error()).Destructive())
		}
		return nil
	}
	sw.win = w
	return sw
}

// closeSpaceWindow closes the OS window for spaceID if open.
func (m *model) closeSpaceWindow(spaceID string) {
	sw := m.layout.spaceWindow(spaceID)
	if sw == nil {
		return
	}
	if sw.win != nil {
		sw.win.Close()
		return
	}
	delete(m.layout.spaceWindows, spaceID)
	setKeys(m.layout.SpaceWindows, false, spaceID)
	m.closeSpaceWindowDialogs(spaceID)
	sw.toaster.Close()
	m.dockOwnedPanes(sw)
}

// dialogOwnerForSpace returns the dialog owner key for an action launched from
// spaceID: the detached Space window's spaceID when that window is open, or ""
// for the main window.
func (m *model) dialogOwnerForSpace(spaceID string) string {
	if spaceID != "" && m.layout.spaceWindow(spaceID) != nil {
		return spaceID
	}
	return ""
}

// windowOwnerForSession resolves which window currently owns session id: the
// spaceID of an open Space window, or "" for the main window.
func (m *model) windowOwnerForSession(id string) string {
	if id == "" || len(m.layout.spaceWindows) == 0 {
		return ""
	}
	if owner := m.focusedOwner(); owner != "" {
		return owner
	}
	if m.window != nil && signal.Peek(m.window.Focused()) {
		return ""
	}
	mainRoot := visibleLayoutNode(m.layout.peekTree(), signal.Peek(m.layout.DetachedPanes), m.ws.layoutKey)
	mainActive := layoutHasActiveTab(mainRoot, id)
	mainHas := mainRoot != nil && mainRoot.groupOf(id) != nil

	spaceIDs := make([]string, 0, len(m.layout.spaceWindows))
	for sid := range m.layout.spaceWindows {
		spaceIDs = append(spaceIDs, sid)
	}
	slices.Sort(spaceIDs)

	for _, sid := range spaceIDs {
		sw := m.layout.spaceWindow(sid)
		if sw == nil {
			continue
		}
		key := sw.peekLayoutKey()
		vis := visibleLayoutNode(m.peekLayoutForKey(key), signal.Peek(m.layout.DetachedPanes), key)
		if layoutHasActiveTab(vis, id) && !mainActive {
			return sid
		}
	}
	if !mainHas {
		for _, sid := range spaceIDs {
			sw := m.layout.spaceWindow(sid)
			if sw == nil {
				continue
			}
			if root := m.peekLayoutForKey(sw.peekLayoutKey()); root != nil && root.groupOf(id) != nil {
				return sid
			}
		}
	}
	for ref, sw := range m.layout.paneOwners {
		if sw == nil || m.layout.spaceWindow(sw.spaceID) == nil {
			continue
		}
		if g := m.peekLayoutForKey(ref.Key).group(ref.GroupID); g != nil && g.Active == id {
			return sw.spaceID
		}
	}
	return ""
}

func layoutHasActiveTab(root *layoutNode, tabID string) bool {
	if root == nil || tabID == "" {
		return false
	}
	for _, g := range root.groups() {
		if g.Active == tabID {
			return true
		}
	}
	return false
}

func (m *model) closeSpaceWindowDialogs(spaceID string) {
	if spaceID == "" {
		return
	}
	m.closeViewerFor(spaceID)
	m.closeRewindIn(spaceID)
	m.overlays.closeGoalIn(spaceID)
	m.closeFileDialogsIn(spaceID)
	m.overlays.closeSearchIn(spaceID)
	m.web.closeSpacePanelTabs(spaceID)
	m.overlays.closeRenameIn(spaceID)
	if signal.Peek(m.overlays.Confirmation).Owner == spaceID {
		signal.Set(m.overlays.Confirmation, confirmation{})
	}
	if signal.Peek(m.Proj.AddOwner) == spaceID {
		m.cancelAddFolder()
		signal.Set(m.Proj.AddOwner, "")
	}
	if signal.Peek(m.settings.SSH.Owner) == spaceID {
		m.settings.SSH.leave()
		m.settings.SSH.onSaved = nil
		m.settings.SSH.onClose = nil
		signal.Set(m.settings.SSH.Open, false)
		signal.Set(m.settings.SSH.Owner, "")
	}
	if signal.Peek(m.Pick.Owner) == spaceID {
		m.Pick.pickGen++
		m.Pick.done = nil
		signal.Set(m.Pick.On, false)
		signal.Set(m.Pick.Owner, "")
	}
	if signal.Peek(m.Races.Owner) == spaceID {
		signal.Set(m.Races.Open, false)
		signal.Set(m.Races.Owner, "")
	}
	if signal.Peek(m.overlays.SwitchAgent.WindowID) == spaceID {
		signal.Set(m.overlays.SwitchAgent.Open, false)
		signal.Set(m.overlays.SwitchAgent.WindowID, "")
	}
	if signal.Peek(m.overlays.Branch.WindowID) == spaceID {
		signal.Set(m.overlays.Branch.Open, false)
		signal.Set(m.overlays.Branch.WindowID, "")
	}
	if signal.Peek(m.overlays.PromoteWorktree.WindowID) == spaceID {
		signal.Set(m.overlays.PromoteWorktree.Open, false)
		signal.Set(m.overlays.PromoteWorktree.WindowID, "")
	}
	m.repoTrustClosed(spaceID)
}

// Space window actions (scoped strictly to sw, never mutating main window) ---

func (m *model) spaceWindowSetScope(sw *spaceWindowState, k scopeKey) {
	if sw == nil {
		return
	}
	if sw.sidebarPage != nil && signal.Peek(sw.sidebarPage) != "" {
		signal.Set(sw.sidebarPage, "")
	}
	m.noteSpaceWindowScope(sw, k)
	if k.Section != "" {
		k = m.folderShown(sw.spaceID, k)
		ctx := k.context()
		signal.Set(sw.context, ctx)
		m.ws.contexts[sw.spaceID] = ctx
		key := sw.peekLayoutKey()
		if groups := m.peekLayoutForKey(key).groups(); len(groups) > 0 {
			signal.Set(sw.focusGroup, groups[0].ID)
		}
		m.spaceWindowActivateScopedSession(sw, k)
	}
}

// noteSpaceWindowScope sets the scope picked in sw, which the space's window
// opened again, or the app started again, picks.
func (m *model) noteSpaceWindowScope(sw *spaceWindowState, k scopeKey) {
	signal.Set(sw.scope, k)
	m.chrome.lastScopes[sw.spaceID] = k
	m.workspaceChanged()
}

func (m *model) spaceWindowPickScope(sw *spaceWindowState, k scopeKey) {
	if signal.Peek(sw.scope) == k {
		k = scopeKey{}
	}
	m.spaceWindowSetScope(sw, k)
}

func (m *model) spaceWindowActivateScopedSession(sw *spaceWindowState, k scopeKey) {
	if k.Section == "" {
		return
	}
	defs := m.spacesNow().Projects
	key := sw.peekLayoutKey()
	root := m.peekLayoutForKey(key)
	fg := signal.Peek(sw.focusGroup)
	if g := root.group(fg); g != nil {
		if s, ok := m.session(g.Active); ok && m.opensIn(k, defs, s) {
			return
		}
	}
	for _, g := range root.groups() {
		for _, id := range g.Tabs {
			if s, ok := m.session(id); ok && m.opensIn(k, defs, s) {
				signal.Set(sw.focusGroup, m.activateTabInKey(key, g.ID, id))
				return
			}
		}
	}
	for _, s := range m.sessions.peekList() {
		if m.opensIn(k, defs, s) {
			signal.Set(sw.focusGroup, m.activateTabInKey(key, fg, s.GetId()))
			return
		}
	}
}

func (m *model) syncSpaceWindowScope(sw *spaceWindowState, tabID string) {
	if sw == nil || tabID == "" {
		return
	}
	p := m.spacesNow()
	idx := spaceIndex(p.Spaces, sw.spaceID)
	if idx < 0 {
		return
	}
	k, ok := m.tabScope(tabID, idx+1)
	if !ok {
		return
	}
	cur := signal.Peek(sw.scope)
	if cur.holds(k) {
		return
	}
	if k = m.shownScope(sw.spaceID, k); !cur.holds(k) {
		m.noteSpaceWindowScope(sw, k)
	}
}

func (m *model) spaceWindowSelectSession(sw *spaceWindowState, id string) {
	if id == "" {
		return
	}
	if sw.sidebarPage != nil && signal.Peek(sw.sidebarPage) != "" {
		signal.Set(sw.sidebarPage, "")
	}
	if s, ok := m.session(id); ok {
		ctx := sessionScope(m.projectsNow(), s).context()
		signal.Set(sw.context, ctx)
		m.ws.contexts[sw.spaceID] = ctx
	} else if ctx, ok := m.launchContext(sw.spaceID, id); ok {
		signal.Set(sw.context, ctx)
		m.ws.contexts[sw.spaceID] = ctx
	}
	key := sw.peekLayoutKey()
	focus := m.activateTabInKey(key, signal.Peek(sw.focusGroup), id)
	signal.Set(sw.focusGroup, focus)
	m.syncSpaceWindowScope(sw, id)
}

func (m *model) spaceWindowActiveTab(sw *spaceWindowState) string {
	root := m.layoutForKey(sw.layoutKey())
	fg := signal.Get(sw.focusGroup)
	if g := root.group(fg); g != nil {
		return g.Active
	}
	if groups := root.groups(); len(groups) > 0 {
		return groups[0].Active
	}
	return ""
}

// peekSpaceWindowActiveTab is spaceWindowActiveTab safe to call from imperative
// event handlers outside a ggui reactive owner.
func (m *model) peekSpaceWindowActiveTab(sw *spaceWindowState) string {
	if sw == nil || sw.context == nil || sw.focusGroup == nil {
		return ""
	}
	key := sw.peekLayoutKey()
	var root *layoutNode
	if key == m.ws.layoutKey {
		root = m.layout.peekTree()
	} else if r := m.ws.layouts[key]; r != nil {
		root = r
	} else {
		root = newLayout()
	}
	fg := signal.Peek(sw.focusGroup)
	if g := root.group(fg); g != nil {
		return g.Active
	}
	if groups := root.groups(); len(groups) > 0 {
		return groups[0].Active
	}
	return ""
}

// Space window views ---------------------------------------------------------

func spaceWindowRoot(m *model, sw *spaceWindowState) ggui.Widget {
	followPages(m, sw.sidebarPage, &sw.lastPage)
	lang := ggui.Map(m.Prefs, func(p prefs) string { return i18n.Resolve(p.Language) })
	return m.themed(ggui.Remount(lang, func(_ ggui.Build, code string) ggui.Widget {
		i18n.Set(code)
		return m.withWindowShaders(backdropped(m, windowBackdrop, spaceWindowView(m, sw), ggui.Const(false)))
	}))
}

func spaceWindowView(m *model, sw *spaceWindowState) ggui.Widget {
	left := ggui.If(sw.sidebarOpen, func() ggui.Widget {
		return widget.Row(
			widget.Box(spaceWindowSidebar(m, sw)).BindWidth(sw.sidebarWidth),
			spaceWindowSidebarEdge(sw),
		).Stretch()
	})
	activePage := activeSidebarPageDerived(m, sw.sidebarPage)
	center := crossfade(activePage, func(blockName string) ggui.Widget {
		if blockName == "" {
			return keyedLayoutViewIn(m, sw.layoutKey, sw.focusGroup, sw)
		}
		pg, ok := findSidebarPage(allSidebarPages(signal.Peek(m.plugins.List)), blockName)
		if !ok {
			return keyedLayoutViewIn(m, sw.layoutKey, sw.focusGroup, sw)
		}
		return renderSidebarPageView(m, pg, sw)
	})
	mainCol := widget.Column(
		spaceWindowHeader(m, sw),
		hline(),
		widget.Expanded(center),
	).Stretch()
	details := spaceWindowDetailsPanel(m, sw)
	layers := []ggui.Widget{
		widget.Row(left, widget.Expanded(mainCol), details).Stretch(),
		diffSearchOverlayIn(m, sw),
		keyCaptureOverlayFor(m, sw.spaceID),
		folderPickerDialogFor(m, sw.spaceID),
		addFolderDialogFor(m, sw.spaceID),
		sshHostDialogFor(m, sw.spaceID),
		renameDialogFor(m, sw.spaceID),
		teamPicker(m, sw.spaceID),
		goalDialogFor(m, sw.spaceID),
		// Below the confirmation, which picking a race's winner asks in.
		raceDialogFor(m, sw.spaceID),
		switchAgentDialogIn(m, sw.spaceID),
		branchDialogIn(m, sw.spaceID),
		promoteWorktreeDialogIn(m, sw.spaceID),
		rewindDialogIn(m, sw.spaceID),
		fileDialogsFor(m, sw.spaceID),
		searchDialogFor(m, sw.spaceID),
		confirmDialogFor(m, sw.spaceID),
		repoTrustDialogFor(m, sw.spaceID),
		imageViewerFor(m, sw.spaceID),
	}
	if sw.toaster != nil {
		layers = append(layers, sw.toaster.Widget())
	}
	return trackWindowKeyFocus(m, sw.spaceID, ggui.Provide(windowOwnerKey, sw.spaceID, widget.Stack(layers...).Expand()))
}

func spaceWindowDetailsEdge(sw *spaceWindowState) ggui.Widget {
	var from, start float64
	return widget.Pointer(widget.Box(vline()).Width(panelEdgeWidth)).
		Cursor(ggui.CursorShapeEWResize).
		OnDown(func(ev ggui.PointerEvent) { from, start = ev.Pos.X, signal.Peek(sw.detailsWidthState()) }).
		OnDrag(func(ev ggui.PointerEvent) {
			signal.Set(sw.detailsWidthState(), min(max(start-(ev.Pos.X-from), minDetailsWidth), maxDetailsWidth))
		})
}

func spaceWindowSidebarEdge(sw *spaceWindowState) ggui.Widget {
	var from, start float64
	return widget.Pointer(widget.Box(vline()).Width(panelEdgeWidth)).
		Cursor(ggui.CursorShapeEWResize).
		OnDown(func(ev ggui.PointerEvent) { from, start = ev.Pos.X, signal.Peek(sw.sidebarWidth) }).
		OnDrag(func(ev ggui.PointerEvent) {
			signal.Set(sw.sidebarWidth, min(max(start+ev.Pos.X-from, minSidebarWidth), maxSidebarWidth))
		})
}

func spaceWindowSidebar(m *model, sw *spaceWindowState) ggui.Widget {
	return ggui.Component(func(ggui.Build) ggui.Widget {
		st := newSidebarState(m)
		header := ggui.Reactive(func() ggui.Widget {
			set := m.spaces()
			idx, sp, ok := spaceIndexInSet(set, sw.spaceID)
			if !ok {
				return widget.EmptyBox().BindHeight(m.headerHeightVal())
			}
			parts := []ggui.Widget{}
			if sp.color() != nil {
				parts = append(parts, widget.Box(spaceMark(sp)).Pad(0, 2, 0, 0))
			}
			parts = append(parts, widget.Shrinkable(ui.OverflowTooltip(widget.Text(set.spaceName(idx)).Size(14).Weight(ggui.WeightSemibold).NoWrap().Ellipsis())))
			return widget.Box(widget.Row(
				widget.Expanded(widget.Row(parts...).Gap(6).Align(widget.AlignCenter)),
				addProjectMenuFor(m, sw.spaceID),
			).Gap(6).Align(widget.AlignCenter)).Pad(0, 8, 0, 12).BindHeight(m.headerHeightVal())
		})
		grip := spaceWindowSidebarGrip(sw)
		body := &sidebarBody{
			top:    spaceWindowProjectsPanel(m, st, sw),
			grip:   grip,
			bottom: spaceWindowAgentsPanel(m, st, sw),
			split:  sw.sidebarSplit,
		}
		column := widget.Column(
			header,
			hline(),
			sidebarPluginMenuIn(m, sw.sidebarPage, sw),
			widget.Expanded(surface.Widget(body)),
		).Stretch()
		washed := ggui.Reactive(func() ggui.Widget {
			set := m.spaces()
			_, sp, _ := spaceIndexInSet(set, sw.spaceID)
			var tint color.NRGBA
			if c := sp.color(); c != nil {
				tint = color.NRGBAModel.Convert(c).(color.NRGBA)
			}
			return widget.EmptyBox().Fill(skin.Sidebar).Gradient(spaceWash(tint))
		})
		return uitheme.Override(func(t *uitheme.Tokens) { t.Bg = t.Sidebar }, washedSidebar(washed, column))
	})
}

func spaceWindowSidebarGrip(sw *spaceWindowState) ggui.Widget {
	return heightGrip(signal.Getter(sw.sidebarSplit), func(h float64) {
		signal.Set(sw.sidebarSplit, min(max(h, minSidebarSplit), maxSidebarSplit))
	}, nil)
}

func spaceWindowProjectsPanel(m *model, st sidebarState, sw *spaceWindowState) ggui.Widget {
	headState := ggui.Derived(func(read ggui.Read) projectMachineBarState {
		set := m.spaces()
		idx, _, ok := spaceIndexInSet(set, sw.spaceID)
		if !ok {
			return projectMachineBarState{}
		}
		return buildProjectMachineBarState(projectsOf(m.spaceSections(st, idx)), m.sessions.nodes(), read.Get(st.projectMachine))
	}).WithEqual(projectMachineBarState.equal)
	head := ggui.View(headState, func(s projectMachineBarState) ggui.Widget {
		return renderProjectMachineBar(m, s)
	})
	tree := skin.Scroll(widget.Padding(spaceWindowProjectTree(m, st, sw), 6, 8, 10, 8))
	return widget.Column(head, widget.Expanded(tree)).Stretch()
}

func spaceWindowProjectTree(m *model, st sidebarState, sw *spaceWindowState) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		set := m.spaces()
		idx, sp, ok := spaceIndexInSet(set, sw.spaceID)
		if !ok {
			return widget.EmptyBox()
		}
		allGroups := projectsOf(m.spaceSections(st, idx))
		nodes := m.sessions.nodes()
		machine := signal.Get(st.projectMachine)
		groups := filterGroupsByMachine(allGroups, machine)
		scope := signal.Get(sw.scope)
		looks := set.Looks
		if len(allGroups) == 0 {
			empty := T("No projects yet. Add a folder with +.")
			if sw.spaceID != allSpaceID {
				empty = T("No projects in this space. Add a folder with +, or move a project here from its menu.")
			}
			return widget.Box(muted(widget.Text(empty).Size(12))).Pad(8)
		}
		if len(groups) == 0 {
			return widget.Box(widget.Column(
				muted(widget.Text(Tf("No projects on %s.", nodeName(nodes, machine))).Size(12)),
				widget.HugY(widget.Align(ui.ButtonWith(widget.Text(T("Show all machines")).Size(12).Color(skin.Fg).NoWrap(), func(ggui.UI) { m.setProjectMachine("") }).Outline().Pad(4, 8).Radius(6).Name(T("Show all machines"))).Left()),
			).Gap(6)).Pad(8)
		}
		labels := projectLabels(groups, nodes)
		launches := m.launchTargets(sw.spaceID, sw.layoutKey(), allGroups)
		spColor := sp.color()
		var rows []ggui.Widget
		sections := byOwner(groups)
		if sections == nil {
			sections = []ownerSection{{Groups: groups}}
		}
		selectedRow := func(w ggui.Widget, on bool) ggui.Widget {
			if !on {
				return w
			}
			fill := color.Color(skin.SidebarSel)
			if spColor != nil {
				fill = uitheme.Fade(spColor, float64(0x26)/255)
			}
			return widget.Box(w).Fill(fill).Radius(7)
		}
		for _, o := range sections {
			if o.Owner != "" && len(o.Groups) > 0 {
				name, host := ownerName(o.Owner)
				var end ggui.Widget
				if host != "" {
					end = widget.Text(host).Size(11.5).Color(skin.ExtraMuted).NoWrap()
				}
				rows = append(rows, treeHeading(icon(ownerGlyph(host)).Size(14), name, end))
			}
			for _, g := range o.Groups {
				grp := g
				name := cmp.Or(grp.Name, labels[grp.Key], groupName(grp))
				key := scopeKey{Section: grp.Key}
				look := lookOf(looks, grp.Key)
				title := []ggui.Widget{
					look.glyph(14),
					widget.Expanded(widget.HugY(widget.Align(ui.OverflowTooltip(widget.Text(name).Size(13.5).
						Weight(pick(scope.Section == grp.Key, ggui.WeightSemibold, ggui.WeightMedium)).
						Color(pick[color.Color](scope.Section == grp.Key, skin.Fg, skin.Muted)).NoWrap().Ellipsis())).Left())),
				}
				if working(grp.Sessions) {
					title = append(title, workingDot())
				}
				if fresh := launches[grp.Key]; len(grp.Sessions)+len(fresh) > 0 {
					title = append(title, kindBadges(grp.Sessions, fresh))
				}
				btn := ui.ButtonWith(widget.Row(title...).Gap(6).Align(widget.AlignCenter), func(ggui.UI) {
					m.spaceWindowPickScope(sw, key)
				}).Ghost().Pad(6, 8, 6, 6).Radius(7).Name(name)
				rows = append(rows, sectionDrop(m, selectedRow(btn, scope == key), grp))
				if grp.multiRoot() {
					shown := m.shownRoots(grp, machine)
					for n, j := range shown {
						root := grp.Def.Roots[j]
						rKey := scopeKey{Section: grp.Key, Root: rootKey(root)}
						rSel := scope == rKey
						rLabel := root.label()
						rBtn := ui.ButtonWith(widget.Row(
							hashMark(13),
							widget.Shrinkable(ui.OverflowTooltip(widget.Text(rLabel).Size(13).Color(pick[color.Color](rSel, skin.Fg, skin.Muted)).NoWrap().Ellipsis())),
						).Gap(6).Align(widget.AlignCenter), func(ggui.UI) {
							m.spaceWindowPickScope(sw, rKey)
						}).Ghost().Start().Pad(5, 8, 5, 6).Radius(7).Name("#" + rLabel)
						rows = append(rows, surface.Widget(&treeBranch{child: selectedRow(rBtn, rSel), last: n == len(shown)-1}))
					}
				}
			}
		}
		return widget.Column(rows...).Gap(1).Stretch()
	})
}

// spaceWindowAgents lists the agents of Space window sw, whose space is at
// i, as the main window's sidebar does, but for its filter and the pins of
// projects, which a Space window does not show.
func (m *model) spaceWindowAgents(st sidebarState, sw *spaceWindowState, i int) agentList {
	v := signal.Get(st.view)
	v.Filter = ""
	return m.listAgentsOf(st, i, signal.Get(sw.scope), nil, v, m.sessions.list(), nil)
}

func spaceWindowAgentsPanel(m *model, st sidebarState, sw *spaceWindowState) ggui.Widget {
	drags := agentDrags{}
	scroll := &widget.ScrollController{}
	reveal, opened := &rowReveal{}, &launchReveal{list: scroll}
	return ggui.Reactive(func() ggui.Widget {
		m.sessions.unread()
		set := m.spaces()
		idx, _, ok := spaceIndexInSet(set, sw.spaceID)
		if !ok {
			return widget.EmptyBox()
		}
		groups := m.spaceSections(st, idx)
		v := signal.Get(st.view)
		l := m.spaceWindowAgents(st, sw, idx)
		scope := l.scope
		launches := m.spaceWindowLaunches(sw)
		listed := m.listedRows(l, launches)
		keys := agentSlotKeys(signal.Get(st.slotLabels), listed)
		nodes, titles := m.sessions.nodes(), m.sessions.titles()
		activeTab := m.tabInView(m.spaceWindowActiveTab(sw), sw.sidebarPage)

		head := widget.Box(widget.Row(
			widget.Text(T("Agents")).Size(13).Weight(ggui.WeightSemibold).NoWrap(),
			widget.Box(widget.Text(fmt.Sprint(l.shown())).Size(11).Color(skin.Muted).NoWrap()).Pad(1, 6).Radius(9).Fill(skin.Surface2),
			widget.Spacer(),
			iconButton("plus", T("New session"), func() {
				node, dir := "", ""
				if scope.Section != "" {
					if at := slices.IndexFunc(groups, func(g sessionGroup) bool { return g.Key == scope.Section }); at >= 0 {
						g := groups[at]
						if scope.Root != "" && g.Def != nil {
							if j := slices.IndexFunc(g.Def.Roots, func(r projectRoot) bool { return rootKey(r) == scope.Root }); j >= 0 {
								node, dir = m.rootLocation(g, g.Def.Roots[j])
							}
						}
						if node == "" && dir == "" {
							node, dir = m.groupLocation(g)
						}
					}
				}
				m.openNewInKey(sw.peekLayoutKey(), signal.Peek(sw.focusGroup), node, dir)
			}),
		).Gap(4).Align(widget.AlignCenter)).Pad(8, 6, 6, 14)

		if l.shown() == 0 && len(launches) == 0 {
			empty := widget.Box(widget.Center(muted(widget.Text(T("No agents here.")).Size(12.5)))).Pad(24, 12)
			return widget.Column(head, widget.Expanded(skin.Scroll(widget.Padding(empty, 0, 8, 12, 8)))).Stretch()
		}
		rows := agentGroupRows(m, l, listed, launches, nodes, set.Looks, nil, drags, sw.spaceID, func(sid string, rowKey agentRowKey) ggui.Widget {
			sess, _ := m.session(sid)
			label := sessionTitle(sess, titles[sid])
			titleText := widget.Text(label).Size(pick(v.Compact, 13.0, 13.5)).NoWrap().Ellipsis()
			if !v.Compact {
				titleText.Weight(ggui.WeightMedium)
			}
			tag := agentTagOf(m, l, sess, nodes)
			var head ggui.Widget
			ask := signal.Get(m.overlays.Renaming)
			editing := ask.inRowOf(sw.spaceID, sid)
			if editing {
				head = renameField(m, ask, v.Compact)
			} else {
				h := &agentHead{title: foldedTeam(m, ui.OverflowTooltip(titleText), tag.Folded)}
				if left := jobLeftText(m, sid); left != nil {
					h.when = left
				}
				if key := keys[sid]; key != "" {
					h.key = agentKeyHint(key)
				}
				head = surface.Widget(h)
			}
			line := []ggui.Widget{
				widget.Expanded(head),
				widget.Box(widget.Center(surface.Widget(&activityDot{state: m.dotFor(sid)}))).Size(18, 18),
			}
			sub := tag.Where
			if tag.Host != "" && !tag.Here {
				sub = joinNonEmpty(sub, tag.Host)
			}
			col := []ggui.Widget{widget.Row(line...).Gap(8).Align(widget.AlignCenter)}
			if !v.Compact && sub != "" {
				col = append(col, ui.OverflowTooltip(widget.Text(sub).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()))
			}
			rowContent := widget.Row(
				sessionProfileAvatar(m, sess, v.Compact),
				widget.Expanded(widget.Column(col...).Gap(2).Stretch()),
			).Gap(pick(v.Compact, 8.0, 10.0)).Align(widget.AlignCenter)
			if editing {
				return reveal.row(renamingRow(rowContent, pick(v.Compact, 5.0, 7.0)), ask.Turn)
			}
			btn := ui.ButtonWith(rowContent, func(ggui.UI) {
				m.spaceWindowSelectSession(sw, sid)
			}).Ghost().Pad(pick(v.Compact, 5.0, 7.0), tag.side()).Radius(8).Name(label).Key(rowKey)
			row := rowProgress(m, sid, "space", tag.InTeam, btn)
			if sid == activeTab {
				return widget.Box(row).Fill(skin.SidebarSel).Radius(8)
			}
			return row
		}, func(id string, rowKey agentRowKey) ggui.Widget {
			on := id == activeTab
			return opened.row(launchRow(m, id, rowKey, on, keys[id], v.Compact, 1, func(id string) { m.spaceWindowSelectSession(sw, id) }), m.sessions.peekLaunch(id), on)
		})
		list := skin.Scroll(widget.Padding(reveal.rows(rows), 0, 8, 12, 8)).Controller(scroll)
		return widget.Column(head, widget.Expanded(list)).Stretch()
	})
}

func spaceWindowHeader(m *model, sw *spaceWindowState) ggui.Widget {
	title := ggui.Reactive(func() ggui.Widget {
		if pg, ok := activeSidebarPageDef(m, sw.sidebarPage); ok {
			return pluginMainPageHeaderBar(m, pg, func() {
				if sw.sidebarPage != nil {
					signal.Set(sw.sidebarPage, "")
				}
			})
		}
		id := m.spaceWindowActiveTab(sw)
		switch tabKindOf(id) {
		case tabKindDoc:
			if d, ok := signal.Get(m.layout.Docs)[id]; ok {
				return ui.OverflowTooltip(widget.Text(d.Name()).Size(13.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis())
			}
		case tabKindDiff:
			if d, ok := signal.Get(m.layout.Diffs)[id]; ok {
				return ui.OverflowTooltip(widget.Text(d.Name()).Size(13.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis())
			}
		case tabKindPlugin:
			if pt, ok := signal.Get(m.layout.PluginTabs)[id]; ok {
				return ui.OverflowTooltip(widget.Text(pt.Name()).Size(13.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis())
			}
		case tabKindWeb:
			if wt, ok := signal.Get(m.layout.WebTabs)[id]; ok {
				return ui.OverflowTooltip(widget.Text(wt.Name()).Size(13.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis())
			}
		}
		if s, ok := sessionIn(m.sessions.list(), id); ok {
			sid := s.GetId()
			row := []ggui.Widget{
				widget.Shrinkable(sessionHeading(m, s, m.sessionPlace(s))),
			}
			if chip := worktreeSetupChip(s); chip != nil {
				row = append(row, chip)
			}
			var menuEntries []ui.MenuEntry
			if ok, _ := m.canSwitchAgent(sid); ok {
				menuEntries = append(menuEntries, ui.MenuItem(T("Switch agent…"), func(ggui.UI) { m.askSwitchAgentIn(sw.spaceID, sid, "", "") }))
			}
			if ok, _ := m.canPromoteToWorktree(sid); ok {
				menuEntries = append(menuEntries, ui.MenuItem(T("Move to worktree…"), func(ggui.UI) { m.askPromoteWorktreeIn(sw.spaceID, sid) }))
			}
			if mv := signal.Get(m.sessions.Moves)[sid]; m.canMoveNow(sid) {
				menuEntries = append(menuEntries, ui.MenuItem(T("Move now"), func(ggui.UI) { m.moveNow(mv) }))
			}
			if m.canCancelMove(sid) {
				menuEntries = append(menuEntries, ui.MenuItem(T("Cancel move"), func(ggui.UI) { m.cancelMove(sid) }))
			}
			menuEntries = append(menuEntries,
				ui.MenuItem(T("Detach tab"), func(ggui.UI) { m.closeTabInKey(sw.peekLayoutKey(), sid) }),
				ui.MenuSeparator(),
				m.deleteItem(func() string { return sw.spaceID }, sid),
			)
			row = append(row, iconMenu(ui.MenuWith(icon("ellipsis"), menuEntries...).Name(T("Session actions")), 6))
			return widget.Row(row...).Gap(10).Align(widget.AlignCenter)
		}
		return widget.Text(m.spaceTitleByIDReactive(sw.spaceID)).Size(13.5).Weight(ggui.WeightMedium).NoWrap()
	})
	detailsToggle := ggui.Reactive(func() ggui.Widget {
		if !hasDetailsPanel(m.spaceWinDoc(sw.spaceID)) {
			return widget.EmptyBox()
		}
		return iconButton("panel-right", T("Toggle details"), func() { signal.Toggle(sw.detailsOpenState()) })
	})
	return widget.Box(widget.Row(
		iconButton("panel-left", T("Toggle sidebar"), func() { signal.Toggle(sw.sidebarOpen) }),
		widget.Expanded(title),
		keymapStatusBadgeFor(m, sw.spaceID),
		raceButtonFor(m, sw.spaceID),
		detailsToggle,
	).Gap(8).Align(widget.AlignCenter)).Pad(0, 10, 0, 8).BindHeight(m.headerHeightVal())
}

// Keyed layout & pane views (used by Space windows and Detached pane windows) -

func paneGroupForKey(m *model, key string, id int) ggui.Readable[tabGroup] {
	return ggui.Distinct(ggui.Derived(func(read ggui.Read) tabGroup {
		if g := m.layoutForKey(key).group(id); g != nil {
			return *g
		}
		return tabGroup{ID: id}
	}), func(a, b tabGroup) bool {
		return a.ID == b.ID && a.Active == b.Active && slices.Equal(a.Tabs, b.Tabs)
	})
}

func keyedLayoutViewIn(m *model, keyFn func() string, focusGroup *ggui.StateValue[int], sw *spaceWindowState) ggui.Widget {
	type layoutKeyShape struct {
		Key   string
		Shape string
	}
	ks := ggui.Derived(func(read ggui.Read) layoutKeyShape {
		key := keyFn()
		vis := visibleLayoutNode(m.layoutForKey(key), read.Get(m.layout.DetachedPanes), key)
		if vis == nil {
			return layoutKeyShape{Key: key, Shape: ""}
		}
		return layoutKeyShape{Key: key, Shape: layoutShape(vis)}
	})
	return widget.Stack(
		ggui.Remount(ks, func(_ ggui.Build, s layoutKeyShape) ggui.Widget {
			if s.Shape == "" {
				return detachedPanesPlaceholder(m, s.Key)
			}
			vis := visibleLayoutNode(m.peekLayoutForKey(s.Key), signal.Peek(m.layout.DetachedPanes), s.Key)
			if vis == nil {
				return detachedPanesPlaceholder(m, s.Key)
			}
			return keyedLayoutNodeViewIn(m, s.Key, vis, focusGroup, sw)
		}),
		surface.Widget(&dragGhostOverlay{m: m}),
	).Expand()
}

func keyedLayoutNodeViewIn(m *model, key string, n *layoutNode, focusGroup *ggui.StateValue[int], sw *spaceWindowState) ggui.Widget {
	if n.Group != nil {
		return keyedPaneViewIn(m, key, n.Group.ID, focusGroup, sw)
	}
	id := n.ID
	ratio := ggui.Bind(func(read ggui.Read) float64 {
		if nd := m.layoutForKey(key).node(id); nd != nil {
			return nd.Ratio
		}
		return 0.5
	}, func(turn ggui.UI, r float64) { m.setRatioForKey(key, id, r) })
	split := ui.Resizable(ratio, keyedLayoutNodeViewIn(m, key, n.First, focusGroup, sw), keyedLayoutNodeViewIn(m, key, n.Second, focusGroup, sw)).
		MinSizes(160, 120).Hairline().Name(T("Pane divider"))
	if n.Vertical {
		split = split.Vertical()
	}
	return split
}

func keyedPaneViewIn(m *model, key string, id int, focusGroup *ggui.StateValue[int], sw *spaceWindowState) ggui.Widget {
	group := paneGroupForKey(m, key, id)
	return paneWatchFor(m, paneRef{Key: key, GroupID: id}, widget.Column(
		keyedPaneTabBar(m, key, id, group, false, nil, focusGroup, sw),
		hline(),
		widget.Expanded(widget.Stack(keyedPaneBodyIn(m, key, id, group, focusGroup, sw), surface.Widget(&paneGlow{on: func() bool {
			return signal.Get(m.Prefs).PaneGlow && focusGroup != nil && signal.Get(focusGroup) == id
		}})).Expand()),
	).Stretch(), func() {
		if focusGroup != nil {
			m.focusGroupInKey(key, focusGroup, id)
		}
		if sw != nil {
			if g := m.peekLayoutForKey(key).group(id); g != nil && g.Active != "" {
				m.syncSpaceWindowScope(sw, g.Active)
			}
		}
	})
}

func keyedPaneTabBar(m *model, key string, id int, group ggui.Readable[tabGroup], detached bool, onDock func(), focusGroup *ggui.StateValue[int], sw *spaceWindowState) ggui.Widget {
	tabs := ggui.Reactive(func() ggui.Widget {
		g := signal.Get(group)
		sessions := m.sessions.list()
		titles := m.sessions.titles()
		meta := m.layout.tabMeta()
		docs, diffs, ptabs, wtabs := meta.Docs, meta.Diffs, meta.Plugins, meta.Web
		focused := detached || focusGroup == nil || signal.Get(focusGroup) == id
		index := indexSessions(sessions)
		hosts := m.sessions.tabHosts(index, g.Tabs)
		active := cmp.Or(hosts[g.Active], g.Active)

		self := m.launchSelf()
		defs := signal.Get(m.Spaces).Projects
		kept := signal.Get(m.Prefs).Projects
		nodeID := self
		var project string
		if cur, ok := sessionIn(sessions, g.Active); ok {
			nodeID, project = localLocationOf(self, cur.GetNodeId(), cur.GetProject(), cur.GetRepo(), cur.GetRemote(), defs, sessions, kept)
		} else if d, ok := docs[g.Active]; ok && d.Root.Path != "" {
			nodeID, project = localLocationOf(self, d.Root.Node, d.Root.Path, "", "", defs, sessions, kept)
		} else if d, ok := diffs[g.Active]; ok && d.Root.Path != "" {
			nodeID, project = localLocationOf(self, d.Root.Node, d.Root.Path, "", "", defs, sessions, kept)
		} else if pt, ok := ptabs[g.Active]; ok && pt.Root.Path != "" {
			nodeID, project = localLocationOf(self, pt.Root.Node, pt.Root.Path, "", "", defs, sessions, kept)
		} else if wt, ok := wtabs[g.Active]; ok && wt.Root.Path != "" {
			nodeID, project = localLocationOf(self, wt.Root.Node, wt.Root.Path, "", "", defs, sessions, kept)
		}

		owner := ""
		if detached {
			owner = paneWindowOwner(paneRef{Key: key, GroupID: id})
		} else if sw != nil {
			owner = sw.spaceID
		}

		var children []ggui.Widget
		for idx, tabID := range g.Tabs {
			if hosts[tabID] != "" {
				continue
			}
			tid := tabID
			tabIdx := idx
			label := tabLabel(tid, sessions, titles, meta)
			selected := tid == active
			fg := pick[color.Color](selected, skin.Fg, skin.Muted)
			var glyph ggui.Widget
			switch tabKindOf(tid) {
			case tabKindLaunch:
				// No icon, as in launchTabFace.
			case tabKindDoc:
				glyph = icon(fileIconName(docs[tid].Name())).Size(14).Color(fg)
			case tabKindDiff:
				glyph = statusIcon(diffs[tid].File.GetStatus())
			case tabKindPlugin:
				glyph = namedBlockIcon(m, ptabs[tid].Block, ptabs[tid].Icon, 14, fg)
			case tabKindWeb:
				glyph = icon("globe").Size(14).Color(fg)
			default:
				s, _ := sessionIn(sessions, tid)
				glyph = agentGlyph(s.GetAgent(), fg).Size(14)
				if kids := index.spawned(tid); len(kids) > 0 {
					glyph = widget.Row(glyph, familyMarks(m, kids)).Gap(6).Align(widget.AlignCenter)
				}
			}
			t := ui.EditorTab(label, func() {
				if isDocTab(tid) || isDiffTab(tid) || isPluginTab(tid) {
					if m.layout.tapTab(tid, time.Now()) {
						switch {
						case isDocTab(tid):
							m.keepDoc(tid)
						case isDiffTab(tid):
							m.keepDiff(tid)
						case isPluginTab(tid):
							m.keepPluginTab(tid)
						}
					}
				}
				f := m.activateTabInKey(key, id, tid)
				if focusGroup != nil {
					signal.Set(focusGroup, f)
				}
				if sw != nil {
					m.syncSpaceWindowScope(sw, tid)
				}
			}).Icon(glyph).MaxLabelWidth(168).Selected(selected).Current(focused).
				Preview(docs[tid].Preview || diffs[tid].Preview || ptabs[tid].Preview).
				Dirty(docs[tid].Dirty).
				OnClose(func() { m.closeTabOfWindow(sw, key, tid) }).CloseName(Tf("Close %s", label))
			if isSessionTab(tid) {
				dot := m.dotFor(tid)
				t = t.Status(surface.Widget(&activityDot{state: dot, quiet: true})).StatusWhile(func() bool { return dot() != dotRest })
			}
			var cell ggui.Widget = t
			switch {
			case isDocTab(tid):
				cell = docTabMenu(m, cell, owner, tid, func() { m.closeTabOfWindow(sw, key, tid) })
			case isDiffTab(tid):
				cell = diffTabMenu(m, cell, tid, func() { m.closeTabOfWindow(sw, key, tid) })
			}
			if !detached {
				cell = keyedTabDrop(m, key, tabBarDrag(m, cell, tid), id, func(d widget.Dropped[tabDrag]) int {
					if d.Pos.X >= d.Size.W/2 {
						return tabIdx + 1
					}
					return tabIdx
				})
			}
			children = append(children, cell)
		}

		bar := widget.Scroll(widget.Box(widget.Row(children...).Gap(2).Align(widget.AlignCenter)).Pad(0, 4).BindHeight(m.tabBarHeightVal())).
			Horizontal().Bar(color.Transparent).Overscroll(widget.OverscrollBounce).FadeEdges(24)

		plus := widget.Box(widget.Column(
			iconButton("plus", T("New session…"), func() {
				if focusGroup != nil {
					signal.Set(focusGroup, id)
				}
				m.openNewInKey(key, id, nodeID, project)
			}),
		).Justify(widget.JustifyCenter)).BindHeight(m.tabBarHeightVal()).Pad(0, 4)

		var zoomBtn, endBtn ggui.Widget
		if !detached && m.canTogglePaneZoomInKey(key, id) {
			zoomed := m.isPaneZoomedInKey(key, id)
			zoomBtn = widget.Box(widget.Column(
				iconButton(pick(zoomed, "minimize-2", "maximize-2"), pick(zoomed, T("Restore pane"), T("Maximize pane")), func() {
					f := m.togglePaneZoomInKey(key, id)
					if focusGroup != nil && f != 0 {
						signal.Set(focusGroup, f)
					}
				}),
			).Justify(widget.JustifyCenter)).BindHeight(m.tabBarHeightVal()).Pad(0, 2, 0, 0)
		}
		if detached {
			endBtn = widget.Box(widget.Row(
				keymapStatusBadgeFor(m, owner),
				ui.Tooltip(ui.ButtonWith(widget.Row(
					icon("arrow-up-to-line").Size(14),
					widget.Text(T("Return")).Size(12).NoWrap(),
				).Gap(5).Align(widget.AlignCenter), signal.Action(onDock)).Ghost().Pad(4, 8).Radius(6).Name(T("Return to main window")),
					T("Return to main window")),
			).Gap(4).Align(widget.AlignCenter)).BindHeight(m.tabBarHeightVal()).Pad(0, 6, 0, 2)
		} else if len(g.Tabs) > 0 {
			ref := paneRef{Key: key, GroupID: id}
			endBtn = widget.Box(widget.Column(
				iconButton("external-link", T("Open pane in new window"), func() { m.popoutPaneIn(sw, ref) }),
			).Justify(widget.JustifyCenter)).BindHeight(m.tabBarHeightVal()).Pad(0, 4, 0, 0)
		}

		tabsAndPlus := ggui.Widget(widget.Row(widget.Shrinkable(widget.HugX(bar)), plus).Stretch())
		if !detached {
			end := len(g.Tabs)
			tabsAndPlus = keyedTabDrop(m, key, tabsAndPlus, id, func(widget.Dropped[tabDrag]) int { return end })
		}
		row := []ggui.Widget{
			widget.Expanded(tabsAndPlus),
		}
		if zoomBtn != nil {
			row = append(row, zoomBtn)
		}
		if endBtn != nil {
			row = append(row, endBtn)
		}
		return widget.Row(row...).Stretch()
	})
	return widget.Box(tabs).BindHeight(m.tabBarHeightVal())
}

func keyedPaneBodyIn(m *model, key string, id int, group ggui.Readable[tabGroup], focusGroup *ggui.StateValue[int], sw *spaceWindowState) ggui.Widget {
	current := ggui.Combine(group, m.sessions.Attached, func(g tabGroup, attached []string) pane {
		tab := g.Active
		return pane{ID: tab, Ready: !isSessionTab(tab) || slices.Contains(attached, tab)}
	})
	ref := paneRef{Key: key, GroupID: id}
	owner := ""
	if focusGroup == nil {
		owner = paneWindowOwner(ref)
	} else if sw != nil {
		owner = sw.spaceID
	}
	content := ggui.Remount(current, func(build ggui.Build, p pane) ggui.Widget {
		// A window of one pane has nothing beside it to type in.
		focus := func() bool {
			return focusGroup == nil || signal.Peek(focusGroup) == id && m.mayTakeKeys(owner, ref, p.ID)
		}
		if p.Ready {
			m.notePaneShows(build, ref, p.ID)
		}
		switch tabKindOf(p.ID) {
		case tabKindNone:
			return widget.Center(widget.Column(
				icon("square-terminal").Size(36).Color(skin.ExtraMuted),
				widget.Text(T("No session open")).Size(16).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Pick a session in the sidebar, or start an agent on any node in the mesh.")).Size(13)),
				widget.EmptyBox().Height(4),
				ui.Button(T("New session"), func(ggui.UI) { m.openNewInKey(key, id, "", "") }),
			).Gap(10).Align(widget.AlignCenter))
		case tabKindDoc:
			if m.layout.docModel(p.ID) == nil {
				return widget.EmptyBox()
			}
			return docViewIn(m, owner, p.ID, focus)
		case tabKindDiff:
			return diffTabView(m, p.ID)
		case tabKindPlugin:
			return pluginTabViewIn(m, p.ID, sw)
		case tabKindLaunch:
			return launchView(m, p.ID)
		case tabKindWeb:
			return webTabView(m, p.ID)
		}
		if !p.Ready {
			return ggui.View(m.sessions.Conn, func(c connState) ggui.Widget {
				if !c.OK && c.Err != "" && !signal.Peek(m.settings.DaemonState).Starting {
					return widget.Center(widget.Column(
						icon("server").Size(28).Color(skin.ExtraMuted),
						muted(widget.Text(c.Err).Size(13)),
						ui.Button(T("Daemon settings"), func(ggui.UI) { m.openSettings("computer") }).Outline(),
					).Gap(12).Align(widget.AlignCenter))
				}
				return widget.Center(widget.Column(ui.Spinner(), muted(widget.Text(T("Attaching…")).Size(13))).Gap(12).Align(widget.AlignCenter))
			})
		}
		return sessionView(m, p.ID, id, focus)
	})
	provided := ggui.Provide(paneRefKey, ref, ggui.View(current, func(p pane) ggui.Widget {
		if !p.Ready {
			return content
		}
		return panePrimaryFocus(m, content)
	}))
	if focusGroup == nil {
		return provided
	}
	return widget.Stack(
		provided,
		ggui.If(m.layout.Dragging, func() ggui.Widget { return surface.Widget(newKeyedDropZones(m, key, id)) }),
	).Expand()
}

func keyedTabDrop(m *model, key string, w ggui.Widget, group int, index func(widget.Dropped[tabDrag]) int) *widget.DropZoneWidget[tabDrag] {
	return widget.DropZone(w, func(d widget.Dropped[tabDrag]) {
		m.endDrag()
		idx := index(d)
		if len(d.Value.Tabs) > 0 {
			m.moveTabsInKey(key, d.Value.Tabs, group, idx)
			if d.Value.FromGroup != "" {
				m.clearFold(d.Value.FromGroup)
			}
			return
		}
		m.moveTabInKey(key, d.Value.ID, group, idx)
	}).Accept(func(d tabDrag) bool { return len(d.ids()) > 0 })
}

func newKeyedDropZones(m *model, key string, group int) *dropZones {
	z := &dropZones{hint: ggui.State(dropEdge(-1))}
	for e := range z.zones {
		edge := dropEdge(e)
		z.zones[e] = widget.DropZone(widget.EmptyBox(), func(d widget.Dropped[tabDrag]) {
			m.endDrag()
			if len(d.Value.Tabs) > 0 {
				m.splitTabsInKey(key, d.Value.Tabs, group, edge)
				if d.Value.FromGroup != "" {
					m.clearFold(d.Value.FromGroup)
				}
				return
			}
			m.splitTabInKey(key, d.Value.ID, group, edge)
		}).Accept(func(d tabDrag) bool { return len(d.ids()) > 0 }).OnHover(func(over bool) {
			if over {
				signal.Set(z.hint, edge)
			} else if signal.Peek(z.hint) == edge {
				signal.Set(z.hint, -1)
			}
		})
	}
	z.shade = surface.Widget(&dropShade{hint: z.hint})
	return z
}

// attachVisibleMultiWindow attaches active session tabs across all detached
// pane windows and open Space windows.
func (m *model) attachVisibleMultiWindow() {
	attachActive := func(id string) {
		if id == "" || m.sessions.peekResuming(id) {
			return
		}
		conn := m.sessions.connOf(id)
		switch {
		case conn != nil && !conn.Failed():
			m.heldUp(id)
		case conn != nil && !m.sessionLive(id):
		default:
			if _, ok := m.session(id); ok && m.redialDue(id) {
				m.attach(id)
			}
		}
	}
	ensureDocs := func(g *tabGroup) {
		for _, id := range g.Tabs {
			if isDocTab(id) {
				m.bringBack(id)
			}
		}
	}
	for ref := range signal.Peek(m.layout.DetachedPanes) {
		if g := m.peekLayoutForKey(ref.Key).group(ref.GroupID); g != nil {
			ensureDocs(g)
			attachActive(g.Active)
		}
	}
	for _, sw := range m.layout.spaceWindows {
		if sw == nil {
			continue
		}
		for _, g := range m.peekLayoutForKey(sw.peekLayoutKey()).groups() {
			ensureDocs(g)
			attachActive(g.Active)
		}
	}
}

// openSpaceWindowMenu builds the "Open in new window" submenu items for spaces.
func openSpaceWindowItems(m *model, p spaceSet) []ui.MenuEntry {
	open := signal.Get(m.layout.SpaceWindows)
	items := make([]ui.MenuEntry, 0, len(p.Spaces)+1)
	for i := p.firstSpace(); i <= len(p.Spaces); i++ {
		id := p.spaceID(i)
		item := ui.MenuItem(p.spaceName(i), func(ggui.UI) { m.openSpaceWindow(id) }).Checked(open[id])
		if sp, ok := p.spaceOf(i); ok {
			item = item.Leading(spaceMark(sp))
		}
		items = append(items, item)
	}
	return items
}
