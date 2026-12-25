package gui

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/blockview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/webproxy"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/uiblock"
)

func callAgentBrowserJSON(t *testing.T, m *model, req protocol.BrowserActionRequest) (protocol.BrowserActionResponse, error) {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	resStr, err := m.handleBrowserAction(context.Background(), string(raw))
	if err != nil {
		return protocol.BrowserActionResponse{}, err
	}
	var out protocol.BrowserActionResponse
	if err := json.Unmarshal([]byte(resStr), &out); err != nil {
		t.Fatalf("decode response %q: %v", resStr, err)
	}
	return out, nil
}

func TestAgentBrowserSessionIsolationAndLifecycle(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(func() { m.shutdown() })
	m.post = func(fn func()) { fn() }

	// User opens a normal browser tab.
	userTabID := m.openWebTab(webTabOptions{URL: "https://example.com/private", Kind: webTabNormal})
	if userTabID == "" {
		t.Fatal("failed to open user tab")
	}

	// Agent A navigates to a local dev server -> creates an isolated webTabAgentVerify tab.
	navA, err := callAgentBrowserJSON(t, m, protocol.BrowserActionRequest{
		Op:        "navigate",
		SessionID: "sess-A",
		URL:       "http://localhost:3000/app",
	})
	if err != nil {
		t.Fatalf("agent A navigate failed: %v", err)
	}
	if !isWebTab(navA.TabID) {
		t.Fatalf("expected web tab ID, got %q", navA.TabID)
	}
	wantHost := webproxy.SyntheticHost("") + ":3000"
	if !strings.Contains(navA.URL, wantHost) {
		t.Fatalf("agent A URL = %q, want synthetic host %q", navA.URL, wantHost)
	}
	wtA := m.layout.webTab(navA.TabID)
	if wtA == nil || wtA.Info.Kind != webTabAgentVerify || wtA.Info.OwnerSession != "sess-A" {
		t.Fatalf("unexpected agent A tab metadata: %+v", wtA)
	}

	// Agent B MUST NOT list, select, navigate, or close Agent A's tab OR the user's normal tab.
	tabsB, err := callAgentBrowserJSON(t, m, protocol.BrowserActionRequest{
		Op:        "tabs",
		Action:    "list",
		SessionID: "sess-B",
	})
	if err != nil {
		t.Fatalf("agent B list failed: %v", err)
	}
	if len(tabsB.Tabs) != 0 {
		t.Fatalf("agent B saw tabs it does not own: %+v", tabsB.Tabs)
	}
	for _, forbiddenID := range []string{navA.TabID, userTabID} {
		if _, err := callAgentBrowserJSON(t, m, protocol.BrowserActionRequest{
			Op:        "tabs",
			Action:    "close",
			SessionID: "sess-B",
			TabID:     forbiddenID,
		}); err == nil {
			t.Fatalf("agent B was allowed to close tab %q", forbiddenID)
		}
		if _, err := callAgentBrowserJSON(t, m, protocol.BrowserActionRequest{
			Op:        "navigate",
			Action:    "reload",
			SessionID: "sess-B",
			TabID:     forbiddenID,
		}); err == nil {
			t.Fatalf("agent B was allowed to reload tab %q", forbiddenID)
		}
	}

	// Agent A CAN list and close its own tab.
	tabsA, err := callAgentBrowserJSON(t, m, protocol.BrowserActionRequest{
		Op:        "tabs",
		Action:    "list",
		SessionID: "sess-A",
	})
	if err != nil || len(tabsA.Tabs) != 1 || tabsA.Tabs[0].TabID != navA.TabID {
		t.Fatalf("agent A tabs = %+v, err=%v", tabsA, err)
	}
	if _, err := callAgentBrowserJSON(t, m, protocol.BrowserActionRequest{
		Op:        "tabs",
		Action:    "close",
		SessionID: "sess-A",
		TabID:     navA.TabID,
	}); err != nil {
		t.Fatalf("agent A close failed: %v", err)
	}
	if !wtA.Ctrl.Closed() {
		t.Fatal("closing agent tab did not permanently close WebViewController")
	}
	// User tab remains untouched.
	if m.layout.webTab(userTabID) == nil || m.layout.webTab(userTabID).Ctrl.Closed() {
		t.Fatal("user tab was unexpectedly affected")
	}
}

func TestAgentUIEmbeddedBrowserNodeInProbeAndCleanup(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }

	blockName := "agent:sess-embed/preview"
	tree, err := uiblock.Read([]byte(`{
		"kind": "column",
		"children": [
			{"kind": "text", "text": "Agent Live Preview"},
			{"kind": "browser", "key": "view", "url": "http://localhost:4173", "height": 380}
		]
	}`))
	if err != nil {
		t.Fatalf("uiblock.Read: %v", err)
	}

	form := blockview.NewForm()
	tv := blockview.NewTreeView(guiBlockHost{m: m}, blockName, "", form, tree.Root)
	p := ggui.NewProbe(tv.Node(tree.Root, false), ggui.Sz(700, 560))
	t.Cleanup(func() {
		p.Close()
		m.shutdown()
	})
	p.Frame()

	sem := p.Semantics().String()
	if !strings.Contains(sem, "Agent Live Preview") {
		t.Fatalf("missing heading text in Agent UI:\n%s", sem)
	}
	if !strings.Contains(sem, `textfield "Address"`) {
		t.Fatalf("embedded browser node missing Address toolbar in Agent UI:\n%s", sem)
	}
	// Embedded agent browser is restricted (agent-verify) so no external-browser escape button.
	if strings.Contains(sem, "Open in external browser") {
		t.Fatalf("embedded agent browser must NOT expose Open in external browser:\n%s", sem)
	}

	// Verify blockTabs created an embedded controller and setAgentBlocks(nil) cleans it up.
	if len(m.web.blockTabs) != 1 {
		t.Fatalf("expected 1 embedded blockTab, got %d", len(m.web.blockTabs))
	}
	var embedded *webTab
	for _, wt := range m.web.blockTabs {
		embedded = wt
	}
	if embedded == nil || embedded.Ctrl == nil || embedded.Ctrl.Closed() {
		t.Fatal("expected live embedded WebViewController")
	}

	// Register then remove the agent block -> embedded browser controller must close cleanly.
	m.setAgentBlocks([]*protocol.AgentBlock{{Name: blockName, SessionId: "sess-embed", Title: "Preview"}})
	if embedded.Ctrl.Closed() {
		t.Fatal("embedded browser closed while block is still active")
	}
	m.setAgentBlocks(nil)
	if !embedded.Ctrl.Closed() {
		t.Fatal("removing agent block did not close embedded WebViewController")
	}
	if len(m.web.blockTabs) != 0 {
		t.Fatalf("blockTabs not cleaned up: %d remaining", len(m.web.blockTabs))
	}

	// Also verify standalone blockview.Base fallback renders without crashing.
	baseView := blockview.NewTreeView(blockview.Base{}, "agent:x/y", "", blockview.NewForm(), tree.Root)
	pBase := ggui.NewProbe(baseView.Node(tree.Root, false), ggui.Sz(500, 480))
	defer pBase.Close()
	pBase.Frame()
	if !strings.Contains(pBase.Semantics().String(), "http://localhost:4173") {
		t.Fatalf("blockview.Base fallback missing URL:\n%s", pBase.Semantics().String())
	}
}

func TestSessionInlineBrowserPanelInAgentChatUI(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }

	const sessID = "sess-inline-ui"
	state := m.chatState(sessID)

	// Agent opens a URL via MCP -> docks INSIDE sessID's Chat UI, NOT as a top-level workspace tab.
	nav, err := callAgentBrowserJSON(t, m, protocol.BrowserActionRequest{
		Op:        "navigate",
		SessionID: sessID,
		URL:       "https://example.com",
	})
	if err != nil {
		t.Fatalf("navigate: %v", err)
	}
	if m.layout.hasTab(nav.TabID) {
		t.Fatalf("agent browser tab %q should stay inline inside Chat UI, not in top-level workspace tab bar", nav.TabID)
	}
	if !signal.Peek(state.browser.open) || signal.Peek(state.browser.activeTab) != nav.TabID {
		t.Fatalf("expected inline session browser panel open on %q, got open=%v active=%q",
			nav.TabID, signal.Peek(state.browser.open), signal.Peek(state.browser.activeTab))
	}

	p := ggui.NewProbe(
		widget.Row(widget.Expanded(widget.EmptyBox()), sessionBrowserPanel(m, sessID, state)).Stretch(),
		ggui.Sz(1200, 520),
	)
	t.Cleanup(func() {
		p.Close()
		m.shutdown()
	})
	p.Frame()

	sem := p.Semantics().String()
	for _, want := range []string{`textfield "Address"`, `button "Open in tab"`, `button "Close browser tab"`, `button "Hide browser"`} {
		if !strings.Contains(sem, want) {
			t.Fatalf("sessionBrowserPanel missing %q:\n%s", want, sem)
		}
	}

	// Drag the left resize edge leftward across multiple frames and confirm the
	// panel widens smoothly past 520px without losing drag anchor or capture.
	startW := state.browser.lastWidth
	edgeX := 1200 - startW + 2
	p.Press(ggui.Pt(edgeX, 200))
	p.Move(ggui.Pt(edgeX-80, 200))
	p.Frame()
	p.Move(ggui.Pt(edgeX-240, 200))
	p.Frame()
	p.Release(ggui.Pt(edgeX-240, 200))
	p.Frame()
	if state.browser.lastWidth < startW+200 {
		t.Fatalf("dragging browser resize handle did not widen panel: start=%v after=%v", startW, state.browser.lastWidth)
	}

	// Pop out to top-level workspace tab: controller must NOT close, and inline panel closes.
	wt := m.layout.webTab(nav.TabID)
	m.popoutSessionBrowserTab(sessID, nav.TabID)
	if wt.Ctrl.Closed() {
		t.Fatal("popoutSessionBrowserTab must not close WebViewController")
	}
	if !m.layout.hasTab(nav.TabID) {
		t.Fatal("popoutSessionBrowserTab did not move tab into workspace layout")
	}
	if signal.Peek(state.browser.open) {
		t.Fatal("inline browser panel should close once its only tab is popped out")
	}

	// Popped-out agent tab toolbar exposes "Dock to session".
	pTab := ggui.NewProbe(webTabView(m, nav.TabID), ggui.Sz(800, 520))
	defer pTab.Close()
	pTab.Frame()
	dockBtn, ok := pTab.Find("Dock to session")
	if !ok {
		t.Fatalf("popped-out agent browser tab missing 'Dock to session' button:\n%s", pTab.Semantics().String())
	}

	// Clicking "Dock to session" returns it back inside sessID without closing Ctrl.
	pTab.Click(dockBtn.Center())
	pTab.Frame()
	if wt.Ctrl.Closed() {
		t.Fatal("dockWebTabToSession must not close WebViewController")
	}
	if m.layout.hasTab(nav.TabID) {
		t.Fatal("dockWebTabToSession did not remove tab from top-level workspace tab bar")
	}
	if !signal.Peek(state.browser.open) || signal.Peek(state.browser.activeTab) != nav.TabID {
		t.Fatalf("dockWebTabToSession did not re-open inline browser panel on %q (open=%v active=%q)",
			nav.TabID, signal.Peek(state.browser.open), signal.Peek(state.browser.activeTab))
	}
}

func TestSessionBrowserPanelSlidesOnHideAndShow(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }

	const sessID = "sess-browser-slide"
	state := m.chatState(sessID)

	if _, err := callAgentBrowserJSON(t, m, protocol.BrowserActionRequest{
		Op:        "navigate",
		SessionID: sessID,
		URL:       "https://example.com",
	}); err != nil {
		t.Fatalf("navigate: %v", err)
	}

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Row(widget.Expanded(widget.EmptyBox()), sessionBrowserPanel(m, sessID, state)).Stretch()
	}, ggui.Sz(1200, 520))
	t.Cleanup(func() {
		p.Close()
		m.shutdown()
	})
	p.Frame()

	fullW := state.browser.lastWidth
	if fullW < minBrowserPanelWidth || state.browser.lastShownW != fullW {
		t.Fatalf("expected initially open browser panel at full width %v, got shown=%v", fullW, state.browser.lastShownW)
	}

	// Click "Hide browser" -> panel smoothly slides closed across intermediate frames to 0.
	hideBtn, ok := p.Find("Hide browser")
	if !ok {
		t.Fatalf("Hide browser button missing:\n%s", p.Semantics().String())
	}
	p.Click(hideBtn.Center())
	partlyClosing := false
	for range 8 {
		p.Advance(drawerDuration / 4)
		w := state.browser.lastShownW
		partlyClosing = partlyClosing || (w > 0 && w < fullW)
	}
	if !partlyClosing || state.browser.lastShownW != 0 {
		t.Fatalf("Hide browser did not slide smoothly to 0: partly=%v final=%v (full=%v)",
			partlyClosing, state.browser.lastShownW, fullW)
	}

	// Show browser again -> panel smoothly slides back open to fullW.
	signal.Set(state.browser.open, true)
	partlyOpening := false
	for range 8 {
		p.Advance(drawerDuration / 4)
		w := state.browser.lastShownW
		partlyOpening = partlyOpening || (w > 0 && w < fullW)
	}
	if !partlyOpening || state.browser.lastShownW != fullW {
		t.Fatalf("Show browser did not slide smoothly to %v: partly=%v final=%v",
			fullW, partlyOpening, state.browser.lastShownW)
	}
}

func TestSessionBrowserPersistsAcrossTerminalAndChatSwitch(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }

	const sessID = "sess-term-browser"
	link := newFakeLink()
	conn, err := newTermConn(sessID, link, 80, 24, func() {})
	if err != nil {
		t.Fatalf("newTermConn: %v", err)
	}
	m.sessions.setConn(sessID, conn)
	t.Cleanup(func() {
		close(link.in)
		conn.Close()
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{
		Id:      sessID,
		Agent:   "claude",
		Project: "/tmp",
		Caps:    protocol.CapChat,
	}})
	signal.Set(m.layout.Selected, sessID)
	// Start explicitly in Terminal mode.
	m.setChatMode(sessID, false)

	nav, err := callAgentBrowserJSON(t, m, protocol.BrowserActionRequest{
		Op:        "navigate",
		SessionID: sessID,
		URL:       "https://example.com",
	})
	if err != nil {
		t.Fatalf("navigate: %v", err)
	}
	state := m.chatState(sessID)
	wt := m.layout.webTab(nav.TabID)

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, sessionView(m, sessID, 1, takesKeys))
	}, ggui.Sz(1200, 620))
	t.Cleanup(func() {
		p.Close()
		m.shutdown()
	})
	p.Frame()

	// 1. In Terminal mode, both the inline browser panel and the browser toggle chip are shown.
	semTerm := p.Semantics().String()
	for _, want := range []string{`textfield "Address"`, `button "Hide browser"`} {
		if !strings.Contains(semTerm, want) {
			t.Fatalf("terminal mode missing %q:\n%s", want, semTerm)
		}
	}
	if state.browser.lastShownW < minBrowserPanelWidth {
		t.Fatalf("expected inline browser visible in terminal mode, got shownW=%v", state.browser.lastShownW)
	}

	// 2. Switch Terminal -> Chat -> Terminal: inline browser stays open with the same live controller.
	m.setChatMode(sessID, true)
	p.Frame()
	if !strings.Contains(p.Semantics().String(), `textfield "Address"`) {
		t.Fatalf("chat mode lost inline browser panel:\n%s", p.Semantics().String())
	}

	m.setChatMode(sessID, false)
	p.Frame()
	if !strings.Contains(p.Semantics().String(), `textfield "Address"`) {
		t.Fatalf("returning to terminal mode lost inline browser panel:\n%s", p.Semantics().String())
	}
	if wt.Ctrl.Closed() {
		t.Fatal("switching between terminal and chat closed WebViewController")
	}

	// 3. Pop out and dock back while in Terminal mode: must stay in Terminal mode!
	m.popoutSessionBrowserTab(sessID, nav.TabID)
	p.Frame()
	m.dockWebTabToSession(nav.TabID)
	p.Frame()
	if m.chatOn(sessID) {
		t.Fatal("dockWebTabToSession forced Chat mode instead of preserving Terminal mode")
	}
	if !signal.Peek(state.browser.open) || !strings.Contains(p.Semantics().String(), `textfield "Address"`) {
		t.Fatalf("docking back into terminal mode did not restore browser panel:\n%s", p.Semantics().String())
	}
}
