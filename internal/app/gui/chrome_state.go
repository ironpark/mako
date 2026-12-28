package gui

import (
	"fmt"
	"maps"
	"os"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

// chromeState owns the UI-goroutine-only window chrome: sidebar and details
// panels, sidebar scope/scroll tracking, scaled bar heights, backdrop sizes,
// tray/window visibility, Dock/tray badge, global toggle shortcut, and quit
// lifecycle state.
//
// Thread ownership: every field and method on chromeState MUST be accessed on
// the UI goroutine only. Cross-goroutine secondary window tracking stays in
// windowRegistry (window_registry.go).
type chromeState struct {
	// Sidebar, details panel, and split dimensions.
	panelBudget   *ggui.StateValue[float64] // available width beside the workspace
	preferDetails *ggui.StateValue[bool]
	SidebarOpen   *ggui.StateValue[bool]
	SidebarPage   *ggui.StateValue[string] // "" for Projects/Agents, or "plugin:<id>/<block>" / "builtin:inbox"
	lastPage      string                   // the SidebarPage open last, "" for none yet
	DetailsOpen   *ggui.StateValue[bool]
	DetailsWidth  *ggui.StateValue[float64]        // right panel width following edge drag
	SidebarWidth  *ggui.StateValue[float64]        // left sidebar width following edge drag
	SidebarSplit  *ggui.StateValue[float64]        // sidebar projects' height
	SidebarMenu   *ggui.StateValue[float64]        // height the sidebar's pages scroll from
	menuScroll    *widget.ScrollController         // the main window's, while its pages scroll; nil while they do not
	agentScrolls  map[int]*widget.ScrollController // the agents' lists, by the index of their space
	DetailTab     *ggui.StateValue[string]         // active block in details stack
	AgentsSplit   *ggui.StateValue[float64]        // agents panel's agents over messages split

	// Sidebar project/folder scope and scroll reveal state (see sidebartree.go).
	scopes        *ggui.StateValue[map[string]scopeKey] // scope picked in each space, by the space's ID
	lastScopes    map[string]scopeKey                   // scope picked last in each space, here or in its own window
	Scope         *ggui.DerivedValue[sidebarScope]      // that of the space shown; set by newModel
	pickingScope  bool                                  // true inside setScope so syncing tabs to a sidebar pick doesn't bounce back
	syncedTab     map[string]string                     // last tab synced to each space's scope, by the space's ID
	revealedScope map[int]scopeKey                      // last scope each space's project tree scrolled into view

	// Reactive chrome dimensions scaled by Prefs.UIScale and backdrop sizes.
	uiScale      *ggui.DerivedValue[float64]
	headerH      *ggui.DerivedValue[float64]
	tabBarH      *ggui.DerivedValue[float64]
	footerH      *ggui.DerivedValue[float64]
	backdropSeen [2]ggui.Size

	// Tray icon, hide/show visibility, badge, global shortcut, and quit flow (see tray.go).
	quitting             bool
	quitAsked            bool                     // a quit, not the close button, is closing the window
	quitDaemon           quitDaemonAction         // local daemon action chosen for this quit
	windowHidden         bool                     // main window is hidden into the tray
	tray                 *ggui.Tray               // menu bar / system tray icon, in tray mode
	badge                string                   // count of sessions waiting, as shown on Dock/tray
	GlobalToggleShortcut *ggui.StateValue[string] // optional OS-wide toggle-window shortcut; "" disables it
}

func newChromeState(prefsSig *ggui.StateValue[prefs], initialSidebarSplit, initialSidebarMenu float64) *chromeState {
	c := &chromeState{
		panelBudget:          ggui.State(float64(ggui.Unbounded)),
		agentScrolls:         map[int]*widget.ScrollController{},
		preferDetails:        ggui.State(false),
		SidebarOpen:          ggui.State(true),
		SidebarPage:          ggui.State(""),
		DetailsOpen:          ggui.State(true),
		DetailsWidth:         ggui.State(float64(detailsWidth)),
		SidebarWidth:         ggui.State(float64(sidebarWidth)),
		SidebarSplit:         ggui.State(initialSidebarSplit),
		SidebarMenu:          ggui.State(initialSidebarMenu),
		DetailTab:            ggui.State(""),
		AgentsSplit:          ggui.State(0.4),
		scopes:               ggui.State(map[string]scopeKey{}),
		lastScopes:           map[string]scopeKey{},
		syncedTab:            map[string]string{},
		revealedScope:        map[int]scopeKey{},
		GlobalToggleShortcut: ggui.State(strings.TrimSpace(os.Getenv("MAKO_GLOBAL_SHORTCUT"))),
	}
	if prefsSig != nil {
		c.uiScale = ggui.Derived(func(read ggui.Read) float64 { return read.Get(prefsSig).uiScaleFactor() })
		c.headerH = ggui.Derived(func(read ggui.Read) float64 { return scaledHeaderHeight(read.Get(c.uiScale)) })
		c.tabBarH = ggui.Derived(func(read ggui.Read) float64 { return scaledChromeHeight(tabBarHeight, read.Get(c.uiScale)) })
		c.footerH = ggui.Derived(func(read ggui.Read) float64 { return scaledChromeHeight(52, read.Get(c.uiScale)) })
	}
	return c
}

// Sidebar, details & scope ---------------------------------------------------

func (c *chromeState) peekSidebarPage() string {
	if c == nil || c.SidebarPage == nil {
		return ""
	}
	return signal.Peek(c.SidebarPage)
}

func (c *chromeState) sidebarPage() string {
	if c == nil || c.SidebarPage == nil {
		return ""
	}
	return signal.Get(c.SidebarPage)
}

// In a compact window both panels can remain requested. Only the last
// one selected is visible until the window has room for both again.
func (c *chromeState) panelVisible(details bool) bool {
	if !signal.Get(pick(details, c.DetailsOpen, c.SidebarOpen)) {
		return false
	}
	if !signal.Get(pick(details, c.SidebarOpen, c.DetailsOpen)) {
		return true
	}
	return signal.Get(c.panelBudget) >= signal.Get(c.SidebarWidth)+signal.Get(c.DetailsWidth)+2*panelEdgeWidth || signal.Get(c.preferDetails) == details
}

func (c *chromeState) toggleSidebar() {
	open := !signal.Untrack(func() bool { return c.panelVisible(false) })
	if open {
		signal.Set(c.preferDetails, false)
	}
	signal.Set(c.SidebarOpen, open)
}

func (c *chromeState) toggleDetails() {
	if signal.Untrack(func() bool { return c.panelVisible(true) }) {
		signal.Set(c.DetailsOpen, false)
	} else {
		c.showDetails()
	}
}

func (c *chromeState) showDetails() {
	signal.Set(c.preferDetails, true)
	signal.Set(c.DetailsOpen, true)
}

func (c *chromeState) scope() sidebarScope { return signal.Get(c.Scope) }

// scopeOf is the scope picked in the space of ID space, shown or not.
func (c *chromeState) scopeOf(space string) scopeKey { return signal.Get(c.scopes)[space] }

// setScope picks s in its space, leaving those of the others as they are.
func (c *chromeState) setScope(s sidebarScope) {
	c.lastScopes[s.Space] = s.scopeKey
	if signal.Peek(c.scopes)[s.Space] == s.scopeKey {
		return
	}
	signal.Update(c.scopes, func(scopes map[string]scopeKey) map[string]scopeKey {
		scopes = maps.Clone(scopes)
		scopes[s.Space] = s.scopeKey
		return scopes
	})
}

// moveScopes has the scope picked in each space be the one now maps it to, as
// projects merge, are keyed anew or are archived.
func (c *chromeState) moveScopes(now func(space string, k scopeKey) scopeKey) {
	move := func(scopes map[string]scopeKey) map[string]scopeKey {
		scopes = maps.Clone(scopes)
		for space, k := range scopes {
			if k.Section != "" {
				scopes[space] = now(space, k)
			}
		}
		return scopes
	}
	c.lastScopes = move(c.lastScopes)
	if was := signal.Peek(c.scopes); !maps.Equal(was, move(was)) {
		signal.Set(c.scopes, move(was))
	}
}

func (c *chromeState) peekScope() sidebarScope { return signal.Peek(c.Scope) }

// withPickingScope runs fn while pickingScope is suppressed, then records the
// resulting sync key returned by after.
func (c *chromeState) withPickingScope(fn func(), after func() scopeSync) {
	c.pickingScope = true
	defer func() {
		c.pickingScope = false
		sync := after()
		c.syncedTab[sync.space] = sync.tab
	}()
	fn()
}

func (c *chromeState) shouldSyncScope(syncKey scopeSync, force bool) bool {
	return !c.pickingScope && (force || c.syncedTab[syncKey.space] != syncKey.tab)
}

func (c *chromeState) markScopeSynced(syncKey scopeSync, want sidebarScope) {
	c.syncedTab[syncKey.space] = syncKey.tab
	c.setScope(want)
}

func (c *chromeState) claimRevealScope(space int, scope scopeKey) bool {
	if c.revealedScope == nil {
		c.revealedScope = map[int]scopeKey{}
	}
	if c.revealedScope[space] == scope {
		return false
	}
	c.revealedScope[space] = scope
	return true
}

// Scaled chrome metrics & backdrop sizing ------------------------------------

func (c *chromeState) headerHeightVal() ggui.Readable[float64] {
	if c != nil && c.headerH != nil {
		return c.headerH
	}
	return ggui.Const(float64(headerHeight))
}

func (c *chromeState) tabBarHeightVal() ggui.Readable[float64] {
	if c != nil && c.tabBarH != nil {
		return c.tabBarH
	}
	return ggui.Const(float64(tabBarHeight))
}

func (c *chromeState) footerHeightVal() ggui.Readable[float64] {
	if c != nil && c.footerH != nil {
		return c.footerH
	}
	return ggui.Const(52.0)
}

func (c *chromeState) backdropSeenPtr(slot backdropSlot) *ggui.Size { return &c.backdropSeen[slot] }

func (c *chromeState) backdropSeenSize(slot backdropSlot) ggui.Size { return c.backdropSeen[slot] }

// Tray, visibility, badge, global shortcut & quit flow -----------------------

func (c *chromeState) markQuitAsked() { c.quitAsked = true }

func (c *chromeState) isQuitting() bool { return c.quitting }

func (c *chromeState) setQuitDaemon(action quitDaemonAction) { c.quitDaemon = action }

func (c *chromeState) beginQuit(action quitDaemonAction) {
	c.quitDaemon = action
	c.quitting = true
	c.quitAsked = true
}

func (c *chromeState) markQuitting() {
	c.quitting = true
	c.quitAsked = true
}

// consumeCloseToTray consumes quitAsked and reports whether a close-button
// request should hide to the tray instead of quitting.
func (c *chromeState) consumeCloseToTray(trayEnabled, traySupported bool) bool {
	quit := c.quitAsked
	c.quitAsked = false
	return !quit && !c.quitting && trayEnabled && traySupported
}

func (c *chromeState) isWindowHidden() bool { return c.windowHidden }

func (c *chromeState) markHidden() { c.windowHidden = true }

func (c *chromeState) markShown() { c.windowHidden = false }

func (c *chromeState) setTray(t *ggui.Tray) { c.tray = t }

func (c *chromeState) trayHandle() *ggui.Tray { return c.tray }

func (c *chromeState) currentBadge() string { return c.badge }

func (c *chromeState) setBadge(label string) {
	c.badge = label
	if c.tray != nil {
		c.tray.SetTitle(label)
	}
}

func (c *chromeState) daemonStopPlan(prefDaemonOnQuit string) (stop, killSessions bool) {
	switch c.quitDaemon {
	case quitDaemonKeep:
		return false, false
	case quitDaemonStopOnly:
		return true, false
	case quitDaemonStopAll:
		return true, true
	default:
		switch prefDaemonOnQuit {
		case daemonOnQuitStop:
			return true, false
		case daemonOnQuitStopAll:
			return true, true
		default:
			return false, false
		}
	}
}

func (c *chromeState) setGlobalToggleShortcut(chord string) error {
	if c == nil || c.GlobalToggleShortcut == nil {
		return nil
	}
	chord = strings.TrimSpace(chord)
	if chord == "" {
		signal.Set(c.GlobalToggleShortcut, "")
		return nil
	}
	canon, ok := canonicalShortcutChord(chord)
	if !ok {
		return fmt.Errorf("invalid global shortcut chord %q", chord)
	}
	signal.Set(c.GlobalToggleShortcut, canon)
	return nil
}
