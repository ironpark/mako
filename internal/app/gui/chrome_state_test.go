package gui

import (
	"testing"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

func TestChromeStateScopeAndReveal(t *testing.T) {
	c := newChromeState(nil, 240, sidebarMenu)

	// Nil-safe height defaults when prefsSig is nil.
	if got := signal.Peek(c.headerHeightVal()); got != float64(headerHeight) {
		t.Fatalf("headerHeightVal = %v, want %v", got, float64(headerHeight))
	}
	if got := signal.Peek(c.tabBarHeightVal()); got != float64(tabBarHeight) {
		t.Fatalf("tabBarHeightVal = %v, want %v", got, float64(tabBarHeight))
	}
	if got := signal.Peek(c.footerHeightVal()); got != 52.0 {
		t.Fatalf("footerHeightVal = %v, want 52", got)
	}

	syncKey := scopeSync{space: "sp1", tab: "s1"}
	if !c.shouldSyncScope(syncKey, false) {
		t.Fatal("initial sync should be allowed")
	}
	want := sidebarScope{Space: "sp1", scopeKey: scopeKey{Section: "proj"}}
	c.markScopeSynced(syncKey, want)
	if got := c.scopeOf(want.Space); got != want.scopeKey {
		t.Fatalf("scopeOf(%q) = %+v, want %+v", want.Space, got, want.scopeKey)
	}
	if c.shouldSyncScope(syncKey, false) {
		t.Fatal("duplicate sync without force should be suppressed")
	}
	if !c.shouldSyncScope(syncKey, true) {
		t.Fatal("forced sync should proceed")
	}

	// withPickingScope suppresses bounce-back syncs during fn and records the synced tab after.
	c.withPickingScope(func() {
		if c.shouldSyncScope(scopeSync{space: "sp1", tab: "s2"}, true) {
			t.Fatal("shouldSyncScope must be false while pickingScope is active")
		}
	}, func() scopeSync {
		return scopeSync{space: "sp1", tab: "s2"}
	})
	if c.shouldSyncScope(scopeSync{space: "sp1", tab: "s2"}, false) {
		t.Fatal("synced tab from withPickingScope was not recorded")
	}

	if !c.claimRevealScope(0, scopeKey{Section: "proj"}) {
		t.Fatal("first reveal should trigger")
	}
	if c.claimRevealScope(0, scopeKey{Section: "proj"}) {
		t.Fatal("same scope reveal should be deduplicated")
	}
	if !c.claimRevealScope(0, scopeKey{Section: "other"}) {
		t.Fatal("new scope reveal should trigger")
	}
}

func TestChromeStateTrayQuitAndShortcut(t *testing.T) {
	c := newChromeState(nil, 200, sidebarMenu)

	// Close-to-tray honors quitAsked once and never hides while quitting.
	if !c.consumeCloseToTray(true, true) {
		t.Fatal("close button in tray mode should hide to tray")
	}
	c.markQuitAsked()
	if c.consumeCloseToTray(true, true) {
		t.Fatal("quitAsked must not hide to tray")
	}
	// quitAsked was consumed so a subsequent close button hides again.
	if !c.consumeCloseToTray(true, true) {
		t.Fatal("consumed quitAsked should not stick")
	}
	c.beginQuit(quitDaemonStopOnly)
	if !c.isQuitting() || c.consumeCloseToTray(true, true) {
		t.Fatal("quitting state must never hide to tray")
	}

	// Daemon stop plan honors explicit action over preference, falling back on auto.
	cases := []struct {
		action quitDaemonAction
		pref   string
		stop   bool
		kill   bool
	}{
		{quitDaemonKeep, daemonOnQuitStopAll, false, false},
		{quitDaemonStopOnly, daemonOnQuitKeep, true, false},
		{quitDaemonStopAll, daemonOnQuitKeep, true, true},
		{quitDaemonAuto, daemonOnQuitKeep, false, false},
		{quitDaemonAuto, daemonOnQuitStop, true, false},
		{quitDaemonAuto, daemonOnQuitStopAll, true, true},
	}
	for _, tc := range cases {
		c.setQuitDaemon(tc.action)
		stop, kill := c.daemonStopPlan(tc.pref)
		if stop != tc.stop || kill != tc.kill {
			t.Fatalf("daemonStopPlan(%v, %q) = (%v, %v), want (%v, %v)",
				tc.action, tc.pref, stop, kill, tc.stop, tc.kill)
		}
	}

	// Window hidden state & global shortcut validation.
	c.markHidden()
	if !c.isWindowHidden() {
		t.Fatal("expected windowHidden=true")
	}
	c.markShown()
	if c.isWindowHidden() {
		t.Fatal("markShown must clear windowHidden")
	}

	if err := c.setGlobalToggleShortcut("not-a-valid-chord!!!"); err == nil {
		t.Fatal("invalid chord should return error")
	}
	if err := c.setGlobalToggleShortcut(""); err != nil || signal.Peek(c.GlobalToggleShortcut) != "" {
		t.Fatalf("clearing global shortcut failed: err=%v val=%q", err, signal.Peek(c.GlobalToggleShortcut))
	}
}
