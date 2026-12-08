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
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Multi-window support:
//
//  1. Detached split panes: any pane in a split layout can be popped out into
//     its own OS window without mutating m.Layout, m.ws.layouts, workspace.json,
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
	spaceID      string
	context      *ggui.StateValue[string]
	scope        *ggui.StateValue[scopeKey]
	focusGroup   *ggui.StateValue[int]
	sidebarOpen  *ggui.StateValue[bool]
	sidebarPage  *ggui.StateValue[string]
	sidebarWidth *ggui.StateValue[float64]
	sidebarSplit *ggui.StateValue[float64]
	win          *ggui.Window
	toaster      *ui.ToasterWidget // notices over this window, such as a file trusted
}

// paneWindow is a detached pane's OS window and the notices shown over it.
type paneWindow struct {
	win     *ggui.Window // nil until the window opens
	toaster *ui.ToasterWidget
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
	for ref, pw := range m.paneWindows {
		if pw != nil && pw.win != nil && ggui.Peek(pw.win.Focused()) {
			return paneWindowOwner(ref)
		}
	}
	return m.focusedOwner()
}

// ownerOpen reports whether the window owner names is open: the main
// window always is.
func (m *model) ownerOpen(owner string) bool {
	if owner == "" {
		return true
	}
	if ref, ok := paneOfOwner(owner); ok {
		return ggui.Peek(m.DetachedPanes)[ref]
	}
	return m.spaceWindows[owner] != nil
}

func (sw *spaceWindowState) layoutKey() string {
	return layoutKey(sw.spaceID, sw.context.Get())
}

func (sw *spaceWindowState) peekLayoutKey() string {
	return layoutKey(sw.spaceID, ggui.Peek(sw.context))
}

// Secondary window tracking & repaint ----------------------------------------

func (m *model) registerSecondaryWindow(w *ggui.Window) {
	if w == nil {
		return
	}
	m.secWinMu.Lock()
	m.secWins[w] = struct{}{}
	m.secWinMu.Unlock()
}

func (m *model) unregisterSecondaryWindow(w *ggui.Window) {
	if w == nil {
		return
	}
	m.secWinMu.Lock()
	delete(m.secWins, w)
	m.secWinMu.Unlock()
}

func (m *model) repaintSecondaryWindows() {
	m.secWinMu.RLock()
	if len(m.secWins) == 0 {
		m.secWinMu.RUnlock()
		return
	}
	wins := make([]*ggui.Window, 0, len(m.secWins))
	for w := range m.secWins {
		wins = append(wins, w)
	}
	m.secWinMu.RUnlock()
	for _, w := range wins {
		w.Repaint()
	}
}

// Secondary window shortcuts -------------------------------------------------

// windowShortcuts are the customizable shortcuts a secondary window binds:
// those that act on the tab it shows. The main window's others act on its
// own selection, its sidebar or its panels, and a detached window has none
// of them to act on.
var windowShortcuts = [...]string{
	"close_tab",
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
	if isPluginTab(id) {
		if sw != nil && sw.peekLayoutKey() == key {
			m.closePluginTabIn(sw, id)
			return
		}
		if sw == nil && key == m.ws.layoutKey {
			m.closePluginTab(id)
			return
		}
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

// bindWindowShortcuts binds on w, a secondary window, the windowShortcuts
// for the tab tab names, of layout key, asking what they ask in the window
// owner; sw is the Space window the tabs belong to, nil for the main one.
// Closing a session's tab asks to kill it, as in the main window; another
// tab closes as the window's tab bar closes it, in its own layout. They
// follow the settings while the window is open, and go with it. Call it as
// the window builds its root.
func (m *model) bindWindowShortcuts(w ggui.Host, owner string, sw *spaceWindowState, tab func() (key, id string)) {
	actions := [len(windowShortcuts)]func(key, id string){
		func(key, id string) { m.closeTabByShortcut(owner, sw, key, id) },
		func(_, id string) { m.toggleChatOf(id) },
		func(_, id string) {
			if isSessionTab(id) && m.chatOn(id) {
				m.openSideQuestion(id)
			}
		},
		func(_, id string) { m.openFindForTab(owner, id) },
		func(_, id string) {
			if isDocTab(id) {
				m.saveDoc(id, false)
			}
		},
		func(_, id string) { m.togglePreview(id) },
		func(_, _ string) { m.stepFindIn(owner, 1) },
		func(_, _ string) { m.stepFindIn(owner, -1) },
		func(_, _ string) { m.zoomIn() },
		func(_, _ string) { m.zoomOut() },
		func(_, _ string) { m.zoomReset() },
	}
	needsTab := [len(windowShortcuts)]bool{
		true, true, true, true, true, true, true, true,
		false, false, false,
	}
	var handles []*ggui.ShortcutHandle
	bind := func(chords [len(windowShortcuts)]string) {
		for _, h := range handles {
			h.Remove()
		}
		handles = handles[:0]
		claimed := func(chord string) bool {
			for _, c := range chords {
				if c != "" && sameShortcutChord(c, chord) {
					return true
				}
			}
			return false
		}
		for i, chord := range chords {
			if _, err := ggui.ParseChord(chord); err != nil {
				continue
			}
			act := actions[i]
			reqTab := needsTab[i]
			handles = append(handles, w.Shortcut(chord, func() {
				if m.isRecordingShortcut() {
					return
				}
				if !reqTab {
					act("", "")
					return
				}
				if key, id := tab(); id != "" {
					act(key, id)
				}
			}))
		}
		for _, sec := range secondaryShortcuts {
			idx := -1
			for i, id := range windowShortcuts {
				if id == sec.forID {
					idx = i
					break
				}
			}
			if idx < 0 || claimed(sec.chord) || !sameShortcutChord(chords[idx], sec.defaultRef) {
				continue
			}
			if _, err := ggui.ParseChord(sec.chord); err != nil {
				continue
			}
			act := actions[idx]
			reqTab := needsTab[idx]
			handles = append(handles, w.Shortcut(sec.chord, func() {
				if m.isRecordingShortcut() {
					return
				}
				if !reqTab {
					act("", "")
					return
				}
				if key, id := tab(); id != "" {
					act(key, id)
				}
			}))
		}
	}
	chords := ggui.Map(m.Prefs, func(p prefs) (c [len(windowShortcuts)]string) {
		for i, id := range windowShortcuts {
			c[i] = shortcutChordOf(p, id)
		}
		return c
	})
	bind(ggui.Peek(chords))
	ggui.Watch(chords, bind)
	ggui.OnCleanup(func() {
		bind([len(windowShortcuts)]string{})
		m.closeFindIn(owner)
	})
}

// closeAllSecondaryWindows closes every open detached pane and space window.
func (m *model) closeAllSecondaryWindows() {
	for ref, pw := range maps.Clone(m.paneWindows) {
		delete(m.paneWindows, ref)
		if pw != nil && pw.win != nil {
			m.unregisterSecondaryWindow(pw.win)
			pw.win.Close()
		}
	}
	clear(m.paneOwners)
	if _, ok := paneOfOwner(ggui.Peek(m.Confirmation).Owner); ok {
		m.Confirmation.Set(confirmation{})
	}
	for id, sw := range maps.Clone(m.spaceWindows) {
		delete(m.spaceWindows, id)
		if sw != nil && sw.win != nil {
			m.unregisterSecondaryWindow(sw.win)
			sw.win.Close()
		}
		if ggui.Peek(m.Races.Owner) == id {
			m.Races.Open.Set(false)
			m.Races.Owner.Set("")
		}
		if ggui.Peek(m.SwitchAgent.WindowID) == id {
			m.SwitchAgent.Open.Set(false)
			m.SwitchAgent.WindowID.Set("")
		}
		if ggui.Peek(m.Branch.WindowID) == id {
			m.Branch.Open.Set(false)
			m.Branch.WindowID.Set("")
		}
		if ggui.Peek(m.PromoteWorktree.WindowID) == id {
			m.PromoteWorktree.Open.Set(false)
			m.PromoteWorktree.WindowID.Set("")
		}
	}
	if len(ggui.Peek(m.DetachedPanes)) > 0 {
		m.DetachedPanes.Set(map[paneRef]bool{})
	}
	if len(ggui.Peek(m.SpaceWindows)) > 0 {
		m.SpaceWindows.Set(map[string]bool{})
	}
}

// Keyed layout accessors -----------------------------------------------------

func (m *model) bumpWorkspaceRev() {
	if m.wsRev != nil {
		ggui.Add(m.wsRev, 1)
	}
}

// peekLayoutForKey returns the layout tree for key without subscribing.
func (m *model) peekLayoutForKey(key string) *layoutNode {
	if key == m.ws.layoutKey {
		return ggui.Peek(m.Layout)
	}
	if root := m.ws.layouts[key]; root != nil {
		return root
	}
	return newLayout()
}

// layoutForKey returns the layout tree for key reactively.
func (m *model) layoutForKey(key string) *layoutNode {
	if m.wsRev != nil {
		m.wsRev.Get()
	}
	if key == m.ws.layoutKey {
		return m.Layout.Get()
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
		return ggui.Peek(m.FocusGroup)
	}
	base := m.ws.layouts[key]
	if base == nil {
		base = newLayout()
	}
	root := base.clone()
	focus := fn(root)
	root = root.prune()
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
	m.ws.layouts[key] = root
	m.bumpWorkspaceRev()
	m.workspaceChanged()
	m.attachVisible()
	return focus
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
	delete(m.detachedTabs, tabID)
	focus := m.editLayoutForKey(key, func(root *layoutNode) int {
		g := root.groupOf(tabID)
		if g == nil {
			var at int
			g, at = indexSessions(ggui.Peek(m.Sessions)).familyPlace(root, tabID)
			if g == nil {
				g = root.group(groupID)
				if g == nil {
					g = root.groups()[0]
				}
				at = slices.Index(g.Tabs, g.Active) + 1
			}
			g.insert(tabID, at)
		}
		g.Active = tabID
		return g.ID
	})
	if isSessionTab(tabID) {
		m.lastSession = tabID
	}
	m.attach(tabID)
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
	delete(m.launches, tabID)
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
	m.attach(tabID)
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
	m.editLayoutForKey(key, func(root *layoutNode) int {
		root.remove(tabID)
		root.split(tabID, group, edge)
		return root.groupOf(tabID).ID
	})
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
	m.launchSeq++
	id := launchPrefix + strconv.Itoa(m.launchSeq)
	l := m.launchOf(id)
	l.Form.Set(f)
	m.activateTabInKey(key, groupID, id)
	return l
}

// findLayoutOfTab returns the layout key holding tabID, or "" if none does.
func (m *model) findLayoutOfTab(tabID string) string {
	if tabID == "" {
		return ""
	}
	if ggui.Peek(m.Layout).groupOf(tabID) != nil {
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
	if root.Group != nil {
		if detached[paneRef{Key: key, GroupID: root.Group.ID}] {
			return nil
		}
		return root
	}
	first := visibleLayoutNode(root.First, detached, key)
	second := visibleLayoutNode(root.Second, detached, key)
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
	return ggui.Peek(m.DetachedPanes)[ref]
}

// popoutCurrentPane pops out the main window's currently focused split pane.
func (m *model) popoutCurrentPane() {
	id := ggui.Peek(m.FocusGroup)
	ref := paneRef{Key: m.ws.layoutKey, GroupID: id}
	if g := ggui.Peek(m.Layout).group(id); g == nil || len(g.Tabs) == 0 {
		return
	}
	m.popoutPaneIn(nil, ref)
}

// popoutPane opens split pane ref in a dedicated OS window without mutating
// persisted layout data. Closing that window automatically returns the pane to
// its original position.
func (m *model) popoutPane(ref paneRef) {
	var sw *spaceWindowState
	if cand := m.spaceWindows[keySpace(ref.Key)]; cand != nil && cand.peekLayoutKey() == ref.Key && ref.Key != m.ws.layoutKey {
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
	if pw := m.paneWindows[ref]; pw != nil {
		if pw.win != nil {
			pw.win.Focus()
		}
		return
	}
	if m.paneOwners == nil {
		m.paneOwners = map[paneRef]*spaceWindowState{}
	}
	m.paneOwners[ref] = sw
	ggui.SetKeys(m.DetachedPanes, true, ref)
	m.attachVisible()
	if m.window == nil {
		return // headless probe/test has no OS window manager
	}
	var gone bool
	var win *ggui.Window
	pw := &paneWindow{toaster: ui.NewToaster()}
	m.paneWindows[ref] = pw // before the window builds its root, which shows the toaster
	closed := func() {
		if gone {
			return
		}
		gone = true
		delete(m.paneWindows, ref)
		m.unregisterSecondaryWindow(win)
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
		m.registerSecondaryWindow(w)
		title := ggui.Derived(func() string { return m.paneWindowTitleReactive(ref) })
		ggui.Watch(title, func(t string) { w.SetTitle(t) })
		exists := ggui.Derived(func() bool { return m.layoutForKey(ref.Key).group(ref.GroupID) != nil })
		ggui.Watch(exists, func(ok bool) {
			if !ok {
				w.Close()
			}
		})
		owner := paneWindowOwner(ref)
		hEsc := w.Shortcut("escape", func() {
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
			if g := m.peekLayoutForKey(ref.Key).group(ref.GroupID); g != nil && isSessionTab(g.Active) && m.chatOn(g.Active) {
				m.handleSideQuestionEscape(g.Active)
			}
		})
		ggui.OnCleanup(hEsc.Remove)
		m.bindWindowShortcuts(w, paneWindowOwner(ref), sw, func() (string, string) {
			if g := m.peekLayoutForKey(ref.Key).group(ref.GroupID); g != nil {
				return ref.Key, g.Active
			}
			return ref.Key, ""
		})
		ggui.OnCleanup(closed)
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
	delete(m.paneOwners, ref)
	// A confirmation asked in the pane's window goes with it.
	if ggui.Peek(m.Confirmation).Owner == paneWindowOwner(ref) {
		m.Confirmation.Set(confirmation{})
	}
	if !ggui.Peek(m.DetachedPanes)[ref] {
		return
	}
	ggui.SetKeys(m.DetachedPanes, false, ref)
	m.attachVisible()
}

// dockPane closes the detached pane's OS window (if open) and returns the pane
// to its parent layout.
func (m *model) dockPane(ref paneRef) {
	if pw := m.paneWindows[ref]; pw != nil && pw.win != nil {
		pw.win.Close()
		return
	}
	delete(m.paneOwners, ref)
	m.returnPane(ref)
}

// focusPaneWindow brings the OS window for detached pane ref to the front.
func (m *model) focusPaneWindow(ref paneRef) {
	if pw := m.paneWindows[ref]; pw != nil && pw.win != nil {
		pw.win.Focus()
	}
}

// returnAllPanes docks every detached pane belonging to layout key.
func (m *model) returnAllPanes(key string) {
	for ref := range maps.Clone(ggui.Peek(m.DetachedPanes)) {
		if ref.Key == key {
			m.dockPane(ref)
		}
	}
}

// returnAllDetachedPanes docks every detached pane across all layouts.
func (m *model) returnAllDetachedPanes() {
	for ref := range maps.Clone(ggui.Peek(m.DetachedPanes)) {
		m.dockPane(ref)
	}
}

// dockOwnedPanes docks every detached pane owned by sw.
func (m *model) dockOwnedPanes(sw *spaceWindowState) {
	if m == nil || sw == nil {
		return
	}
	for ref, owner := range maps.Clone(m.paneOwners) {
		if owner == sw {
			m.dockPane(ref)
		}
	}
}

func (m *model) paneWindowTitle(ref paneRef) string {
	g := m.peekLayoutForKey(ref.Key).group(ref.GroupID)
	if g != nil && g.Active != "" {
		label := tabLabel(g.Active, ggui.Peek(m.Sessions), ggui.Peek(m.Titles), ggui.Peek(m.Docs), ggui.Peek(m.Diffs), ggui.Peek(m.PluginTabs))
		if label != "" {
			return label + " — mako"
		}
	}
	return m.spaceTitleByID(keySpace(ref.Key)) + " — mako"
}

func (m *model) paneWindowTitleReactive(ref paneRef) string {
	g := m.layoutForKey(ref.Key).group(ref.GroupID)
	if g != nil && g.Active != "" {
		label := tabLabel(g.Active, m.Sessions.Get(), m.Titles.Get(), m.Docs.Get(), m.Diffs.Get(), m.PluginTabs.Get())
		if label != "" {
			return label + " — mako"
		}
	}
	return m.spaceTitleByIDReactive(keySpace(ref.Key)) + " — mako"
}

// detachedPaneRoot builds the root widget of a detached pane OS window.
func detachedPaneRoot(m *model, ref paneRef, dock func()) ggui.Widget {
	lang := ggui.Map(m.Prefs, func(p prefs) string { return i18n.Resolve(p.Language) })
	return ggui.Keyed(lang, func(code string) ggui.Widget {
		i18n.Set(code)
		return backdropped(m, windowBackdrop, detachedPaneWindow(m, ref, dock), ggui.Const(false))
	})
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
		sw, ok = m.paneOwners[ref]
		if !ok {
			if sid := keySpace(ref.Key); sid != "" {
				if cand := m.spaceWindows[sid]; cand != nil && cand.peekLayoutKey() == ref.Key && ref.Key != m.ws.layoutKey {
					sw = cand
				}
			}
		}
	}
	layers := []ggui.Widget{
		widget.Column(
			keyedPaneTabBar(m, ref.Key, ref.GroupID, group, true, dock, nil, sw),
			hline(),
			keyedAgentLane(m, ref.Key, ref.GroupID, group, nil),
			widget.Expanded(keyedPaneBodyIn(m, ref.Key, ref.GroupID, group, nil, sw)),
		).Stretch(),
		// What is asked in this window, as killing its session, opens here.
		confirmDialogFor(m, paneWindowOwner(ref)),
	}
	if pw := m.paneWindows[ref]; pw != nil && pw.toaster != nil {
		layers = append(layers, pw.toaster)
	}
	return ggui.Provide(windowOwnerKey, paneWindowOwner(ref), widget.Stack(layers...).Expand())
}

// detachedPanesPlaceholder is shown when every split pane in key is currently
// open in separate windows, offering one-click Focus or Return actions.
func detachedPanesPlaceholder(m *model, key string) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		root := m.layoutForKey(key)
		detached := m.DetachedPanes.Get()
		refs := detachedRefsInLayout(root, detached, key)
		sessions, titles := m.Sessions.Get(), m.Titles.Get()
		docs, diffs, ptabs := m.Docs.Get(), m.Diffs.Get(), m.PluginTabs.Get()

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
					name = tabLabel(g.Active, sessions, titles, docs, diffs, ptabs)
				}
				tabCount := 0
				if g != nil {
					tabCount = len(g.Tabs)
				}
				meta := pick(tabCount == 1, T("1 tab"), Tf("%d tabs", tabCount))
				actions := []ggui.Widget{}
				if m.paneWindows[r] != nil {
					actions = append(actions, ui.Button(T("Focus window"), func() { m.focusPaneWindow(r) }).Outline())
				}
				actions = append(actions, ui.Button(T("Return here"), func() { m.dockPane(r) }).Outline())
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
			rows = append(rows, ui.Button(T("Return all panes"), func() { m.returnAllPanes(key) }))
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
	if existing := m.spaceWindows[spaceID]; existing != nil {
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
	if groups := m.peekLayoutForKey(initKey).groups(); len(groups) > 0 {
		initFocus = groups[0].ID
	}
	var initScope scopeKey
	if sec, ok := strings.CutPrefix(ctx, "project:"); ok && sec != "" {
		initScope = scopeKey{Section: sec}
	}
	sw := &spaceWindowState{
		spaceID:      spaceID,
		context:      ggui.State(ctx),
		scope:        ggui.State(initScope),
		focusGroup:   ggui.State(initFocus),
		sidebarOpen:  ggui.State(true),
		sidebarPage:  ggui.State(""),
		sidebarWidth: ggui.State(float64(sidebarWidth)),
		sidebarSplit: ggui.State(ggui.Peek(m.Prefs).SidebarSplit),
		toaster:      ui.NewToaster(),
	}
	m.spaceWindows[spaceID] = sw
	ggui.SetKeys(m.SpaceWindows, true, spaceID)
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
		delete(m.spaceWindows, spaceID)
		m.unregisterSecondaryWindow(sw.win)
		sw.win = nil
		ggui.SetKeys(m.SpaceWindows, false, spaceID)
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
		m.registerSecondaryWindow(w)
		hEsc := w.Shortcut("escape", func() {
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
			if id := m.spaceWindowActiveTab(sw); id != "" && isSessionTab(id) && m.chatOn(id) && m.handleSideQuestionEscape(id) {
				return
			}
			if ggui.Peek(sw.sidebarPage) == "" {
				return
			}
			sw.sidebarPage.Set("")
		})
		m.bindWindowShortcuts(w, spaceID, sw, func() (string, string) { return sw.peekLayoutKey(), m.spaceWindowActiveTab(sw) })
		title := ggui.Derived(func() string { return m.spaceTitleByIDReactive(spaceID) + " — mako" })
		ggui.Watch(title, func(t string) { w.SetTitle(t) })
		exists := ggui.Derived(func() bool {
			_, _, ok := spaceIndexInSet(m.spaces(), spaceID)
			return ok
		})
		ggui.Watch(exists, func(ok bool) {
			if !ok {
				w.Close()
			}
		})
		ggui.OnCleanup(func() {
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
	sw := m.spaceWindows[spaceID]
	if sw == nil {
		return
	}
	if sw.win != nil {
		sw.win.Close()
		return
	}
	delete(m.spaceWindows, spaceID)
	ggui.SetKeys(m.SpaceWindows, false, spaceID)
	m.closeSpaceWindowDialogs(spaceID)
	sw.toaster.Close()
	m.dockOwnedPanes(sw)
}

// dialogOwnerForSpace returns the dialog owner key for an action launched from
// spaceID: the detached Space window's spaceID when that window is open, or ""
// for the main window.
func (m *model) dialogOwnerForSpace(spaceID string) string {
	if spaceID != "" && m.spaceWindows[spaceID] != nil {
		return spaceID
	}
	return ""
}

// windowOwnerForSession resolves which window currently owns session id: the
// spaceID of an open Space window, or "" for the main window.
func (m *model) windowOwnerForSession(id string) string {
	if id == "" || len(m.spaceWindows) == 0 {
		return ""
	}
	if owner := m.focusedOwner(); owner != "" {
		return owner
	}
	if m.window != nil && ggui.Peek(m.window.Focused()) {
		return ""
	}
	mainRoot := visibleLayoutNode(ggui.Peek(m.Layout), ggui.Peek(m.DetachedPanes), m.ws.layoutKey)
	mainActive := layoutHasActiveTab(mainRoot, id)
	mainHas := mainRoot != nil && mainRoot.groupOf(id) != nil

	spaceIDs := make([]string, 0, len(m.spaceWindows))
	for sid := range m.spaceWindows {
		spaceIDs = append(spaceIDs, sid)
	}
	slices.Sort(spaceIDs)

	for _, sid := range spaceIDs {
		sw := m.spaceWindows[sid]
		if sw == nil {
			continue
		}
		key := sw.peekLayoutKey()
		vis := visibleLayoutNode(m.peekLayoutForKey(key), ggui.Peek(m.DetachedPanes), key)
		if layoutHasActiveTab(vis, id) && !mainActive {
			return sid
		}
	}
	if !mainHas {
		for _, sid := range spaceIDs {
			sw := m.spaceWindows[sid]
			if sw == nil {
				continue
			}
			if root := m.peekLayoutForKey(sw.peekLayoutKey()); root != nil && root.groupOf(id) != nil {
				return sid
			}
		}
	}
	for ref, sw := range m.paneOwners {
		if sw == nil || m.spaceWindows[sw.spaceID] == nil {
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
	if ggui.Peek(m.Confirmation).Owner == spaceID {
		m.Confirmation.Set(confirmation{})
	}
	if ggui.Peek(m.Proj.AddOwner) == spaceID {
		m.cancelAddFolder()
		m.Proj.AddOwner.Set("")
	}
	if ggui.Peek(m.SSH.Owner) == spaceID {
		m.SSH.onSaved = nil
		m.SSH.onClose = nil
		m.SSH.Open.Set(false)
		m.SSH.Owner.Set("")
	}
	if ggui.Peek(m.Pick.Owner) == spaceID {
		m.Pick.pickGen++
		m.Pick.done = nil
		m.Pick.On.Set(false)
		m.Pick.Owner.Set("")
	}
	if ggui.Peek(m.Races.Owner) == spaceID {
		m.Races.Open.Set(false)
		m.Races.Owner.Set("")
	}
	if ggui.Peek(m.SwitchAgent.WindowID) == spaceID {
		m.SwitchAgent.Open.Set(false)
		m.SwitchAgent.WindowID.Set("")
	}
	if ggui.Peek(m.Branch.WindowID) == spaceID {
		m.Branch.Open.Set(false)
		m.Branch.WindowID.Set("")
	}
	if ggui.Peek(m.PromoteWorktree.WindowID) == spaceID {
		m.PromoteWorktree.Open.Set(false)
		m.PromoteWorktree.WindowID.Set("")
	}
	m.repoTrustClosed(spaceID)
}

// Space window actions (scoped strictly to sw, never mutating main window) ---

func (m *model) spaceWindowSetScope(sw *spaceWindowState, k scopeKey) {
	if sw == nil {
		return
	}
	if sw.sidebarPage != nil && ggui.Peek(sw.sidebarPage) != "" {
		sw.sidebarPage.Set("")
	}
	sw.scope.Set(k)
	if k.Section != "" {
		ctx := projectContext(k.Section)
		sw.context.Set(ctx)
		m.ws.contexts[sw.spaceID] = ctx
		key := sw.peekLayoutKey()
		if groups := m.peekLayoutForKey(key).groups(); len(groups) > 0 {
			sw.focusGroup.Set(groups[0].ID)
		}
		m.spaceWindowActivateScopedSession(sw, k)
	}
}

func (m *model) spaceWindowPickScope(sw *spaceWindowState, k scopeKey) {
	if ggui.Peek(sw.scope) == k {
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
	fg := ggui.Peek(sw.focusGroup)
	if g := root.group(fg); g != nil {
		if s, ok := m.session(g.Active); ok && k.holds(sessionScope(defs, s)) {
			return
		}
	}
	for _, g := range root.groups() {
		for _, id := range g.Tabs {
			if s, ok := m.session(id); ok && k.holds(sessionScope(defs, s)) {
				sw.focusGroup.Set(m.activateTabInKey(key, g.ID, id))
				return
			}
		}
	}
	for _, s := range ggui.Peek(m.Sessions) {
		if k.holds(sessionScope(defs, s)) {
			sw.focusGroup.Set(m.activateTabInKey(key, fg, s.GetId()))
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
	if k, ok := m.tabScope(tabID, idx+1); ok && ggui.Peek(sw.scope) != k {
		sw.scope.Set(k)
	}
}

func (m *model) spaceWindowSelectSession(sw *spaceWindowState, id string) {
	if id == "" {
		return
	}
	if sw.sidebarPage != nil && ggui.Peek(sw.sidebarPage) != "" {
		sw.sidebarPage.Set("")
	}
	if s, ok := m.session(id); ok {
		sec := sectionID(m.projectsNow(), s)
		ctx := projectContext(sec)
		sw.context.Set(ctx)
		m.ws.contexts[sw.spaceID] = ctx
	}
	key := sw.peekLayoutKey()
	focus := m.activateTabInKey(key, ggui.Peek(sw.focusGroup), id)
	sw.focusGroup.Set(focus)
	m.syncSpaceWindowScope(sw, id)
}

func (m *model) spaceWindowActiveTab(sw *spaceWindowState) string {
	root := m.layoutForKey(sw.layoutKey())
	fg := sw.focusGroup.Get()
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
		root = ggui.Peek(m.Layout)
	} else if r := m.ws.layouts[key]; r != nil {
		root = r
	} else {
		root = newLayout()
	}
	fg := ggui.Peek(sw.focusGroup)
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
	lang := ggui.Map(m.Prefs, func(p prefs) string { return i18n.Resolve(p.Language) })
	return ggui.Keyed(lang, func(code string) ggui.Widget {
		i18n.Set(code)
		return backdropped(m, windowBackdrop, spaceWindowView(m, sw), ggui.Const(false))
	})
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
		if blockName == sidebarPageInbox {
			return inboxView(m, sw)
		}
		pg, ok := findSidebarPage(sidebarPluginBlocks(ggui.Peek(m.plugins.List)), blockName)
		if !ok {
			return keyedLayoutViewIn(m, sw.layoutKey, sw.focusGroup, sw)
		}
		return mainPluginPageViewIn(m, pg, sw)
	})
	right := widget.Column(
		spaceWindowHeader(m, sw),
		hline(),
		widget.Expanded(center),
	).Stretch()
	layers := []ggui.Widget{
		widget.Row(left, widget.Expanded(right)).Stretch(),
		diffSearchOverlayIn(m, sw),
		folderPickerDialogFor(m, sw.spaceID),
		addFolderDialogFor(m, sw.spaceID),
		sshHostDialogFor(m, sw.spaceID),
		// Below the confirmation, which picking a race's winner asks in.
		raceDialogFor(m, sw.spaceID),
		switchAgentDialogIn(m, sw.spaceID),
		branchDialogIn(m, sw.spaceID),
		promoteWorktreeDialogIn(m, sw.spaceID),
		confirmDialogFor(m, sw.spaceID),
		repoTrustDialogFor(m, sw.spaceID),
	}
	if sw.toaster != nil {
		layers = append(layers, sw.toaster)
	}
	return ggui.Provide(windowOwnerKey, sw.spaceID, widget.Stack(layers...).Expand())
}

func spaceWindowSidebarEdge(sw *spaceWindowState) ggui.Widget {
	var from, start float64
	return widget.Pointer(widget.Box(vline()).Width(panelEdgeWidth)).
		Cursor(ggui.CursorShapeEWResize).
		OnDown(func(ev ggui.PointerEvent) { from, start = ev.Pos.X, ggui.Peek(sw.sidebarWidth) }).
		OnDrag(func(ev ggui.PointerEvent) {
			sw.sidebarWidth.Set(min(max(start+ev.Pos.X-from, minSidebarWidth), maxSidebarWidth))
		})
}

func spaceWindowSidebar(m *model, sw *spaceWindowState) ggui.Widget {
	return ggui.Component(func() ggui.Widget {
		st := newSidebarState(m)
		header := ggui.Reactive(func() ggui.Widget {
			set := m.spaces()
			idx, sp, ok := spaceIndexInSet(set, sw.spaceID)
			if !ok {
				return widget.Box().BindHeight(m.headerHeightVal())
			}
			parts := []ggui.Widget{}
			if sp.color() != nil {
				parts = append(parts, widget.Box(spaceMark(sp)).Pad(0, 2, 0, 0))
			}
			parts = append(parts, widget.Shrinkable(ui.OverflowTooltip(widget.Text(set.spaceName(idx)).Size(14).Weight(ggui.WeightSemibold).NoWrap().Ellipsis())))
			return widget.Box(widget.Row(
				icon("messages-square").Size(17),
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
			widget.Expanded(body),
		).Stretch()
		washed := ggui.Reactive(func() ggui.Widget {
			set := m.spaces()
			_, sp, _ := spaceIndexInSet(set, sw.spaceID)
			var tint color.NRGBA
			if c := sp.color(); c != nil {
				tint = color.NRGBAModel.Convert(c).(color.NRGBA)
			}
			return widget.Box(column).Fill(skin.Sidebar).Gradient(spaceWash(tint))
		})
		return uitheme.Override(func(t *uitheme.Theme) { t.Bg = t.Sidebar }, washed)
	})
}

func spaceWindowSidebarGrip(sw *spaceWindowState) ggui.Widget {
	hover := ggui.State(false)
	handle := ggui.View(hover, func(h bool) ggui.Widget {
		c := pick[color.Color](h, skin.Surface3, color.Transparent)
		return widget.Box(widget.Center(widget.Box().Size(32, 3).Radius(1.5).Fill(c))).Height(8)
	})
	var from, start float64
	return widget.Pointer(widget.Column(hline(), handle).Stretch()).Cursor(ggui.CursorShapeNSResize).OnHover(hover.Set).
		OnDown(func(ev ggui.PointerEvent) { from, start = ev.Pos.Y, ggui.Peek(sw.sidebarSplit) }).
		OnDrag(func(ev ggui.PointerEvent) {
			sw.sidebarSplit.Set(min(max(start+ev.Pos.Y-from, minSidebarSplit), maxSidebarSplit))
		})
}

func spaceWindowProjectsPanel(m *model, st sidebarState, sw *spaceWindowState) ggui.Widget {
	head := ggui.Reactive(func() ggui.Widget {
		set := m.spaces()
		idx, _, ok := spaceIndexInSet(set, sw.spaceID)
		if !ok {
			return widget.Box().Height(4)
		}
		return projectMachineBar(m, m.spaceSections(st, idx), m.Nodes.Get(), st.projectMachine.Get())
	})
	tree := widget.Scroll(widget.Padding(spaceWindowProjectTree(m, st, sw), 6, 8, 10, 8)).Bar(skin.Surface3)
	return widget.Column(head, widget.Expanded(tree)).Stretch()
}

func spaceWindowProjectTree(m *model, st sidebarState, sw *spaceWindowState) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		set := m.spaces()
		idx, sp, ok := spaceIndexInSet(set, sw.spaceID)
		if !ok {
			return widget.Box()
		}
		allGroups := m.spaceSections(st, idx)
		nodes := m.Nodes.Get()
		machine := st.projectMachine.Get()
		groups := filterGroupsByMachine(allGroups, machine)
		scope := sw.scope.Get()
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
				widget.Align(ui.ButtonWith(widget.Text(T("Show all machines")).Size(12).Color(skin.Fg).NoWrap(), func() { m.setProjectMachine("") }).Outline().Pad(4, 8).Radius(6).Name(T("Show all machines"))).Left().ShrinkHeight(),
			).Gap(6)).Pad(8)
		}
		labels := projectLabels(groups, nodes)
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
					widget.Expanded(widget.Align(ui.OverflowTooltip(widget.Text(name).Size(13.5).
						Weight(pick(scope.Section == grp.Key, ggui.WeightSemibold, ggui.WeightMedium)).
						Color(pick[color.Color](scope.Section == grp.Key, skin.Fg, skin.Muted)).NoWrap().Ellipsis())).Left().ShrinkHeight()),
				}
				if working(grp.Sessions) {
					title = append(title, workingDot())
				}
				if len(grp.Sessions) > 0 {
					title = append(title, kindBadges(grp.Sessions))
				}
				btn := ui.ButtonWith(widget.Row(title...).Gap(6).Align(widget.AlignCenter), func() {
					m.spaceWindowPickScope(sw, key)
				}).Ghost().Pad(6, 8, 6, 6).Radius(7).Name(name)
				rows = append(rows, selectedRow(btn, scope == key))
				if grp.multiRoot() {
					var shown []int
					for j, r := range grp.Def.Roots {
						if rootHasMachine(grp, j, r, machine) {
							shown = append(shown, j)
						}
					}
					if len(shown) == 0 {
						for j := range grp.Def.Roots {
							shown = append(shown, j)
						}
					}
					for n, j := range shown {
						root := grp.Def.Roots[j]
						rKey := scopeKey{Section: grp.Key, Root: rootKey(root)}
						rSel := scope == rKey
						rLabel := root.label()
						rBtn := ui.ButtonWith(widget.Row(
							hashMark(13),
							widget.Shrinkable(ui.OverflowTooltip(widget.Text(rLabel).Size(13).Color(pick[color.Color](rSel, skin.Fg, skin.Muted)).NoWrap().Ellipsis())),
						).Gap(6).Align(widget.AlignCenter), func() {
							m.spaceWindowPickScope(sw, rKey)
						}).Ghost().Start().Pad(5, 8, 5, 6).Radius(7).Name("#" + rLabel)
						rows = append(rows, &treeBranch{child: selectedRow(rBtn, rSel), last: n == len(shown)-1})
					}
				}
			}
		}
		return widget.Column(rows...).Gap(1).Stretch()
	})
}

func spaceWindowAgentsPanel(m *model, st sidebarState, sw *spaceWindowState) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		m.Unread.Get()
		set := m.spaces()
		idx, _, ok := spaceIndexInSet(set, sw.spaceID)
		if !ok {
			return widget.Box()
		}
		groups := m.spaceSections(st, idx)
		scope := sw.scope.Get()
		defs := set.Projects
		var sessions []*protocol.SessionInfo
		where := map[string]string{}
		for _, g := range groups {
			for _, s := range g.Sessions {
				if !scope.holds(sessionScope(defs, s)) {
					continue
				}
				sessions = append(sessions, s)
				where[s.GetId()] = groupName(g)
			}
		}
		v := st.view.Get()
		m.sortAgents(sessions, v.Sort)
		nodes, titles := m.Nodes.Get(), m.Titles.Get()
		activeTab := m.spaceWindowActiveTab(sw)

		head := widget.Box(widget.Row(
			widget.Text(T("Agents")).Size(13).Weight(ggui.WeightSemibold).NoWrap(),
			widget.Box(widget.Text(fmt.Sprint(len(sessions))).Size(11).Color(skin.Muted).NoWrap()).Pad(1, 6).Radius(9).Fill(skin.Surface2),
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
				m.openNewInKey(sw.peekLayoutKey(), ggui.Peek(sw.focusGroup), node, dir)
			}),
		).Gap(4).Align(widget.AlignCenter)).Pad(8, 6, 6, 14)

		var rows []ggui.Widget
		if len(sessions) == 0 {
			rows = append(rows, widget.Box(widget.Center(muted(widget.Text(T("No agents here.")).Size(12.5)))).Pad(24, 12))
		} else {
			for _, s := range sessions {
				sess := s
				sid := sess.GetId()
				label := sessionTitle(sess, titles[sid])
				sel := sid == activeTab
				titleText := widget.Text(label).Size(pick(v.Compact, 13.0, 13.5)).NoWrap().Ellipsis()
				if !v.Compact {
					titleText.Weight(ggui.WeightMedium)
				}
				line := []ggui.Widget{
					widget.Expanded(ui.OverflowTooltip(titleText)),
					widget.Box(widget.Center(&activityDot{state: m.dotFor(sid)})).Size(18, 18),
				}
				sub := where[sid]
				if n := nodeName(nodes, sess.GetNodeId()); n != "" && !m.onThisMachine(sess.GetNodeId()) {
					sub = joinNonEmpty(sub, n)
				}
				col := []ggui.Widget{widget.Row(line...).Gap(8).Align(widget.AlignCenter)}
				if !v.Compact && sub != "" {
					col = append(col, ui.OverflowTooltip(widget.Text(sub).Size(11.5).Color(skin.ExtraMuted).NoWrap().Ellipsis()))
				}
				rowContent := widget.Row(
					sessionProfileAvatar(m, sess, v.Compact),
					widget.Expanded(widget.Column(col...).Gap(2).Stretch()),
				).Gap(pick(v.Compact, 8.0, 10.0)).Align(widget.AlignCenter)
				btn := ui.ButtonWith(rowContent, func() {
					m.spaceWindowSelectSession(sw, sid)
				}).Ghost().Pad(pick(v.Compact, 5.0, 7.0), 10).Radius(8).Name(label)
				var rowW ggui.Widget = btn
				if sel {
					rowW = widget.Box(btn).Fill(skin.SidebarSel).Radius(8)
				}
				rows = append(rows, sessionDrag(m, rowW, sid))
			}
		}
		list := widget.Scroll(widget.Padding(widget.Column(rows...).Gap(1).Stretch(), 0, 8, 12, 8)).Bar(skin.Surface3)
		return widget.Column(head, widget.Expanded(list)).Stretch()
	})
}

func spaceWindowHeader(m *model, sw *spaceWindowState) ggui.Widget {
	title := ggui.Reactive(func() ggui.Widget {
		if pg, ok := activeSidebarPageDef(m, sw.sidebarPage); ok {
			return pluginMainPageHeaderBar(m, pg, func() {
				if sw.sidebarPage != nil {
					sw.sidebarPage.Set("")
				}
			})
		}
		id := m.spaceWindowActiveTab(sw)
		if isDocTab(id) {
			if d, ok := m.Docs.Get()[id]; ok {
				return ui.OverflowTooltip(widget.Text(d.Name()).Size(13.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis())
			}
		}
		if isDiffTab(id) {
			if d, ok := m.Diffs.Get()[id]; ok {
				return ui.OverflowTooltip(widget.Text(d.Name()).Size(13.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis())
			}
		}
		if isPluginTab(id) {
			if pt, ok := m.PluginTabs.Get()[id]; ok {
				return ui.OverflowTooltip(widget.Text(pt.Name()).Size(13.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis())
			}
		}
		if s, ok := sessionIn(m.Sessions.Get(), id); ok {
			host, path := nodeName(m.Nodes.Get(), s.GetNodeId()), prettyPath(s.GetProject())
			sid := s.GetId()
			row := []ggui.Widget{
				widget.Shrinkable(ui.OverflowTooltip(widget.Text(projectName(s.GetProject())).Size(13.5).Weight(ggui.WeightMedium).NoWrap().Ellipsis())),
				widget.Shrinkable(whereCrumb(host, path)),
			}
			if chip := worktreeSetupChip(s); chip != nil {
				row = append(row, chip)
			}
			var menuEntries []ggui.Widget
			if ok, _ := m.canSwitchAgent(sid); ok {
				menuEntries = append(menuEntries, ui.MenuItem(T("Switch agent…"), func() { m.askSwitchAgentIn(sw.spaceID, sid, "", "") }))
			}
			if ok, _ := m.canPromoteToWorktree(sid); ok {
				menuEntries = append(menuEntries, ui.MenuItem(T("Move to worktree…"), func() { m.askPromoteWorktreeIn(sw.spaceID, sid) }))
			}
			menuEntries = append(menuEntries,
				ui.MenuItem(T("Detach tab"), func() { m.closeTabInKey(sw.peekLayoutKey(), sid) }),
				ui.MenuSeparator(),
				ui.MenuItem(T("Kill session"), func() { m.askKillIn(sw.spaceID, sid) }),
			)
			row = append(row, iconMenu(ui.MenuWith(icon("ellipsis"), menuEntries...).Name(T("Session actions")), 6))
			return widget.Row(row...).Gap(10).Align(widget.AlignCenter)
		}
		return widget.Text(m.spaceTitleByIDReactive(sw.spaceID)).Size(13.5).Weight(ggui.WeightMedium).NoWrap()
	})
	return widget.Box(widget.Row(
		iconButton("panel-left", T("Toggle sidebar"), func() { ggui.Toggle(sw.sidebarOpen) }),
		widget.Expanded(title),
		raceButtonFor(m, sw.spaceID),
	).Gap(8).Align(widget.AlignCenter)).Pad(0, 10, 0, 8).BindHeight(m.headerHeightVal())
}

// Keyed layout & pane views (used by Space windows and Detached pane windows) -

func paneGroupForKey(m *model, key string, id int) ggui.Readable[tabGroup] {
	return ggui.Distinct(ggui.Derived(func() tabGroup {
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
	ks := ggui.Derived(func() layoutKeyShape {
		key := keyFn()
		vis := visibleLayoutNode(m.layoutForKey(key), m.DetachedPanes.Get(), key)
		if vis == nil {
			return layoutKeyShape{Key: key, Shape: ""}
		}
		return layoutKeyShape{Key: key, Shape: layoutShape(vis)}
	})
	return widget.Stack(
		ggui.Keyed(ks, func(s layoutKeyShape) ggui.Widget {
			if s.Shape == "" {
				return detachedPanesPlaceholder(m, s.Key)
			}
			vis := visibleLayoutNode(m.peekLayoutForKey(s.Key), ggui.Peek(m.DetachedPanes), s.Key)
			if vis == nil {
				return detachedPanesPlaceholder(m, s.Key)
			}
			return keyedLayoutNodeViewIn(m, s.Key, vis, focusGroup, sw)
		}),
		&dragGhostOverlay{m: m},
	).Expand()
}

func keyedLayoutNodeViewIn(m *model, key string, n *layoutNode, focusGroup *ggui.StateValue[int], sw *spaceWindowState) ggui.Widget {
	if n.Group != nil {
		return keyedPaneViewIn(m, key, n.Group.ID, focusGroup, sw)
	}
	id := n.ID
	ratio := ggui.Bind(func() float64 {
		if nd := m.layoutForKey(key).node(id); nd != nil {
			return nd.Ratio
		}
		return 0.5
	}, func(r float64) { m.setRatioForKey(key, id, r) })
	split := ui.Resizable(ratio, keyedLayoutNodeViewIn(m, key, n.First, focusGroup, sw), keyedLayoutNodeViewIn(m, key, n.Second, focusGroup, sw)).
		MinSizes(160, 120).Hairline().Name(T("Pane divider"))
	if n.Vertical {
		split = split.Vertical()
	}
	return split
}

func keyedPaneViewIn(m *model, key string, id int, focusGroup *ggui.StateValue[int], sw *spaceWindowState) ggui.Widget {
	group := paneGroupForKey(m, key, id)
	return paneWatch(widget.Column(
		keyedPaneTabBar(m, key, id, group, false, nil, focusGroup, sw),
		hline(),
		keyedAgentLane(m, key, id, group, focusGroup),
		widget.Expanded(widget.Stack(keyedPaneBodyIn(m, key, id, group, focusGroup, sw), &paneGlow{on: func() bool {
			return m.Prefs.Get().PaneGlow && focusGroup != nil && focusGroup.Get() == id
		}}).Expand()),
	).Stretch(), func() {
		if focusGroup != nil {
			focusGroup.Set(id)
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
		g := group.Get()
		sessions := m.Sessions.Get()
		titles := m.Titles.Get()
		docs, diffs, ptabs := m.Docs.Get(), m.Diffs.Get(), m.PluginTabs.Get()
		focused := detached || focusGroup == nil || focusGroup.Get() == id
		index := indexSessions(sessions)
		hosts := index.tabHostsWithParents(g.Tabs, m.subagentParents)
		active := cmp.Or(hosts[g.Active], g.Active)

		self := m.launchSelf()
		defs := m.Spaces.Get().Projects
		kept := m.Prefs.Get().Projects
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
			label := tabLabel(tid, sessions, titles, docs, diffs, ptabs)
			selected := tid == active
			fg := pick[color.Color](selected, skin.Fg, skin.Muted)
			var glyph ggui.Widget
			switch {
			case isLaunchTab(tid):
				glyph = icon("plus").Size(14).Color(fg)
			case docs[tid].Path != "":
				glyph = icon(fileIconName(docs[tid].Name())).Size(14).Color(fg)
			case diffs[tid].File != nil:
				glyph = statusIcon(diffs[tid].File.GetStatus())
			case ptabs[tid].Block != "":
				glyph = pluginIcon(cmp.Or(ptabs[tid].Icon, "package")).Size(14).Color(fg)
			default:
				s, _ := sessionIn(sessions, tid)
				glyph = agentGlyph(s.GetAgent(), fg).Size(14)
				if kids := index.spawned(tid); len(kids) > 0 {
					glyph = widget.Row(glyph, familyMarks(m, kids)).Gap(6).Align(widget.AlignCenter)
				}
			}
			t := ui.EditorTab(label, func() {
				if isDocTab(tid) || isDiffTab(tid) || isPluginTab(tid) {
					if last := m.lastTap; last.id == tid && time.Since(last.at) < doubleTap {
						switch {
						case isDocTab(tid):
							m.keepDoc(tid)
						case isDiffTab(tid):
							m.keepDiff(tid)
						case isPluginTab(tid):
							m.keepPluginTab(tid)
						}
					}
					m.lastTap = tabTap{tid, time.Now()}
				}
				f := m.activateTabInKey(key, id, tid)
				if focusGroup != nil {
					focusGroup.Set(f)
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
				t = t.Status(&activityDot{state: dot, quiet: true}).StatusWhile(func() bool { return dot() != dotRest })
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
			Horizontal().Shrink().Bar(color.Transparent).Overscroll(widget.OverscrollBounce).FadeEdges(24)

		plus := widget.Box(widget.Column(
			iconButton("plus", T("New session…"), func() {
				if focusGroup != nil {
					focusGroup.Set(id)
				}
				m.openNewInKey(key, id, nodeID, project)
			}),
		).Justify(widget.JustifyCenter)).BindHeight(m.tabBarHeightVal()).Pad(0, 4)

		var endBtn ggui.Widget
		if detached {
			endBtn = widget.Box(widget.Column(
				ui.Tooltip(ui.ButtonWith(widget.Row(
					icon("arrow-up-to-line").Size(14),
					widget.Text(T("Return")).Size(12).NoWrap(),
				).Gap(5).Align(widget.AlignCenter), onDock).Ghost().Pad(4, 8).Radius(6).Name(T("Return to main window")),
					T("Return to main window")),
			).Justify(widget.JustifyCenter)).BindHeight(m.tabBarHeightVal()).Pad(0, 6, 0, 2)
		} else if len(g.Tabs) > 0 {
			ref := paneRef{Key: key, GroupID: id}
			endBtn = widget.Box(widget.Column(
				iconButton("external-link", T("Open pane in new window"), func() { m.popoutPaneIn(sw, ref) }),
			).Justify(widget.JustifyCenter)).BindHeight(m.tabBarHeightVal()).Pad(0, 4, 0, 0)
		}

		tabsAndPlus := ggui.Widget(widget.Row(widget.Shrinkable(bar), plus).Stretch())
		if !detached {
			end := len(g.Tabs)
			tabsAndPlus = keyedTabDrop(m, key, tabsAndPlus, id, func(widget.Dropped[tabDrag]) int { return end })
		}
		row := []ggui.Widget{
			widget.Expanded(tabsAndPlus),
		}
		if endBtn != nil {
			row = append(row, endBtn)
		}
		return widget.Row(row...).Stretch()
	})
	return widget.Box(tabs).BindHeight(m.tabBarHeightVal())
}

func keyedAgentLane(m *model, key string, id int, group ggui.Readable[tabGroup], focusGroup *ggui.StateValue[int]) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		g := group.Get()
		titles := m.Titles.Get()
		if !isSessionTab(g.Active) {
			return widget.Box()
		}
		x := indexSessions(m.Sessions.Get())
		host := cmp.Or(x.hostInWithParents(g.Tabs, g.Active, m.subagentParents), g.Active)
		agents := x.family(host)
		if len(agents) < 2 {
			return widget.Box()
		}
		var chips []ggui.Widget
		for i, s := range agents {
			sid := s.GetId()
			on := sid == g.Active
			fg := pick[color.Color](on, skin.Fg, skin.Muted)
			title := sessionTitle(s, titles[sid])
			label := widget.Text(title).Size(12.5).Color(fg).NoWrap()
			if on {
				label.Weight(ggui.WeightMedium)
			}
			face := widget.Row(
				agentGlyph(s.GetAgent(), fg).Size(13),
				label,
				&activityDot{state: m.dotFor(sid), quiet: true},
			).Gap(6).Align(widget.AlignCenter)
			chip := ui.ButtonWith(face, func() {
				f := m.activateTabInKey(key, id, sid)
				if focusGroup != nil {
					focusGroup.Set(f)
				}
			}).Ghost().Pad(4, 9).Radius(7).Name(title)
			var w ggui.Widget = chip
			if on {
				w = widget.Box(chip).Fill(skin.Surface2).Radius(7)
			}
			chips = append(chips, w)
			if i == 0 {
				chips = append(chips, widget.Box(icon("git-fork").Size(14).Color(skin.ExtraMuted)).Pad(0, 2))
			}
		}
		row := widget.Scroll(widget.Box(widget.Row(chips...).Gap(2).Align(widget.AlignCenter)).Pad(0, 8)).
			Horizontal().Shrink().Bar(color.Transparent).FadeEdges(20)
		return widget.Column(widget.Box(row).Height(laneHeight), hline()).Stretch()
	})
}

func keyedPaneBodyIn(m *model, key string, id int, group ggui.Readable[tabGroup], focusGroup *ggui.StateValue[int], sw *spaceWindowState) ggui.Widget {
	current := ggui.Combine(group, m.Attached, func(g tabGroup, attached []string) pane {
		tab := g.Active
		return pane{ID: tab, Ready: !isSessionTab(tab) || slices.Contains(attached, tab)}
	})
	content := ggui.Keyed(current, func(p pane) ggui.Widget {
		switch {
		case p.ID == "":
			return widget.Center(widget.Column(
				icon("square-terminal").Size(36).Color(skin.ExtraMuted),
				widget.Text(T("No session open")).Size(16).Weight(ggui.WeightMedium),
				muted(widget.Text(T("Pick a session in the sidebar, or start an agent on any node in the mesh.")).Size(13)),
				widget.Box().Height(4),
				ui.Button(T("New session"), func() { m.openNewInKey(key, id, "", "") }),
			).Gap(10).Align(widget.AlignCenter))
		case isDocTab(p.ID):
			if m.docs[p.ID] == nil {
				return widget.Box()
			}
			owner := ""
			if focusGroup == nil {
				owner = paneWindowOwner(paneRef{Key: key, GroupID: id})
			} else if sw != nil {
				owner = sw.spaceID
			}
			return docViewIn(m, owner, p.ID, focusGroup == nil || ggui.Peek(focusGroup) == id)
		case isDiffTab(p.ID):
			return diffTabView(m, p.ID)
		case isPluginTab(p.ID):
			return pluginTabViewIn(m, p.ID, sw)
		case isLaunchTab(p.ID):
			return launchView(m, p.ID)
		case !p.Ready:
			return ggui.View(m.Conn, func(c connState) ggui.Widget {
				if !c.OK && c.Err != "" && !ggui.Peek(m.DaemonState).Starting {
					return widget.Center(widget.Column(
						icon("server").Size(28).Color(skin.ExtraMuted),
						muted(widget.Text(c.Err).Size(13)),
						ui.Button(T("Daemon settings"), func() { m.openSettings("daemon") }).Outline(),
					).Gap(12).Align(widget.AlignCenter))
				}
				return widget.Center(widget.Column(ui.Spinner(), muted(widget.Text(T("Attaching…")).Size(13))).Gap(12).Align(widget.AlignCenter))
			})
		default:
			return sessionView(m, p.ID, id)
		}
	})
	if focusGroup == nil {
		return content
	}
	return widget.Stack(
		content,
		ggui.If(m.Dragging, func() ggui.Widget { return newKeyedDropZones(m, key, id) }),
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
		z.zones[e] = widget.DropZone(widget.Box(), func(d widget.Dropped[tabDrag]) {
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
				z.hint.Set(edge)
			} else if ggui.Peek(z.hint) == edge {
				z.hint.Set(-1)
			}
		})
	}
	z.shade = ggui.View(z.hint, func(e dropEdge) ggui.Widget { return &dropShade{edge: e} })
	return z
}

// attachVisibleMultiWindow attaches active session tabs across all detached
// pane windows and open Space windows.
func (m *model) attachVisibleMultiWindow() {
	resuming := ggui.Peek(m.Resuming)
	attachActive := func(id string) {
		if id == "" || resuming[id] {
			return
		}
		conn := m.conns[id]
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
	for ref := range ggui.Peek(m.DetachedPanes) {
		if g := m.peekLayoutForKey(ref.Key).group(ref.GroupID); g != nil {
			attachActive(g.Active)
		}
	}
	for _, sw := range m.spaceWindows {
		if sw == nil {
			continue
		}
		for _, g := range m.peekLayoutForKey(sw.peekLayoutKey()).groups() {
			attachActive(g.Active)
		}
	}
}

// openSpaceWindowMenu builds the "Open in new window" submenu items for spaces.
func openSpaceWindowItems(m *model, p spaceSet) []ggui.Widget {
	open := m.SpaceWindows.Get()
	items := make([]ggui.Widget, 0, len(p.Spaces)+1)
	for i := p.firstSpace(); i <= len(p.Spaces); i++ {
		id := p.spaceID(i)
		item := ui.MenuItem(p.spaceName(i), func() { m.openSpaceWindow(id) }).Checked(open[id])
		if sp, ok := p.spaceOf(i); ok {
			item = item.Icon(spaceMark(sp))
		}
		items = append(items, item)
	}
	return items
}
