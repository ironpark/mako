package gui

import (
	"fmt"
	"os"
	"strings"

	"github.com/ironpark/ggui"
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
	DetailsOpen   *ggui.StateValue[bool]
	DetailsWidth  *ggui.StateValue[float64] // right panel width following edge drag
	SidebarWidth  *ggui.StateValue[float64] // left sidebar width following edge drag
	SidebarSplit  *ggui.StateValue[float64] // sidebar projects' height
	DetailTab     *ggui.StateValue[string]  // active block in details stack
	AgentsSplit   *ggui.StateValue[float64] // agents panel's agents over messages split

	// Sidebar project/folder scope and scroll reveal state (see sidebartree.go).
	Scope         *ggui.StateValue[sidebarScope]
	pickingScope  bool             // true inside setScope so syncing tabs to a sidebar pick doesn't bounce back
	lastScopeSync scopeSync        // last (space, tab) synced to Scope
	revealedScope map[int]scopeKey // last scope each space's project tree scrolled into view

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

func newChromeState(prefsSig *ggui.StateValue[prefs], initialSidebarSplit float64) *chromeState {
	c := &chromeState{
		panelBudget:          ggui.State(float64(ggui.Unbounded)),
		preferDetails:        ggui.State(false),
		SidebarOpen:          ggui.State(true),
		SidebarPage:          ggui.State(""),
		DetailsOpen:          ggui.State(true),
		DetailsWidth:         ggui.State(float64(detailsWidth)),
		SidebarWidth:         ggui.State(float64(sidebarWidth)),
		SidebarSplit:         ggui.State(initialSidebarSplit),
		DetailTab:            ggui.State(""),
		AgentsSplit:          ggui.State(0.4),
		Scope:                ggui.State(sidebarScope{}),
		revealedScope:        map[int]scopeKey{},
		GlobalToggleShortcut: ggui.State(strings.TrimSpace(os.Getenv("MAKO_GLOBAL_SHORTCUT"))),
	}
	if prefsSig != nil {
		c.uiScale = ggui.Derived(func() float64 { return prefsSig.Get().uiScaleFactor() })
		c.headerH = ggui.Derived(func() float64 { return scaledHeaderHeight(c.uiScale.Get()) })
		c.tabBarH = ggui.Derived(func() float64 { return scaledChromeHeight(tabBarHeight, c.uiScale.Get()) })
		c.footerH = ggui.Derived(func() float64 { return scaledChromeHeight(52, c.uiScale.Get()) })
	}
	return c
}

// Sidebar, details & scope ---------------------------------------------------

func (c *chromeState) peekSidebarPage() string {
	if c == nil || c.SidebarPage == nil {
		return ""
	}
	return ggui.Peek(c.SidebarPage)
}

func (c *chromeState) sidebarPage() string {
	if c == nil || c.SidebarPage == nil {
		return ""
	}
	return c.SidebarPage.Get()
}

// In a compact window both panels can remain requested. Only the last
// one selected is visible until the window has room for both again.
func (c *chromeState) panelVisible(details bool) bool {
	if !pick(details, c.DetailsOpen, c.SidebarOpen).Get() {
		return false
	}
	if !pick(details, c.SidebarOpen, c.DetailsOpen).Get() {
		return true
	}
	return c.panelBudget.Get() >= c.SidebarWidth.Get()+c.DetailsWidth.Get()+2*panelEdgeWidth || c.preferDetails.Get() == details
}

func (c *chromeState) toggleSidebar() {
	open := !ggui.Untrack(func() bool { return c.panelVisible(false) })
	if open {
		c.preferDetails.Set(false)
	}
	c.SidebarOpen.Set(open)
}

func (c *chromeState) toggleDetails() {
	if ggui.Untrack(func() bool { return c.panelVisible(true) }) {
		c.DetailsOpen.Set(false)
	} else {
		c.showDetails()
	}
}

func (c *chromeState) showDetails() {
	c.preferDetails.Set(true)
	c.DetailsOpen.Set(true)
}

func (c *chromeState) scope() sidebarScope { return c.Scope.Get() }

func (c *chromeState) peekScope() sidebarScope { return ggui.Peek(c.Scope) }

// withPickingScope runs fn while pickingScope is suppressed, then records the
// resulting sync key returned by after.
func (c *chromeState) withPickingScope(fn func(), after func() scopeSync) {
	c.pickingScope = true
	defer func() {
		c.pickingScope = false
		c.lastScopeSync = after()
	}()
	fn()
}

func (c *chromeState) shouldSyncScope(syncKey scopeSync, force bool) bool {
	return !c.pickingScope && (force || c.lastScopeSync != syncKey)
}

func (c *chromeState) markScopeSynced(syncKey scopeSync, want sidebarScope) {
	c.lastScopeSync = syncKey
	if ggui.Peek(c.Scope) != want {
		c.Scope.Set(want)
	}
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
		c.GlobalToggleShortcut.Set("")
		return nil
	}
	canon, ok := canonicalShortcutChord(chord)
	if !ok {
		return fmt.Errorf("invalid global shortcut chord %q", chord)
	}
	c.GlobalToggleShortcut.Set(canon)
	return nil
}
