package gui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/webproxy"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestTabKindTableInvariants(t *testing.T) {
	cases := []struct {
		id        string
		kind      tabKind
		session   bool
		persisted bool
		transient bool
	}{
		{"", tabKindNone, false, false, false},
		{"sess-123", tabKindSession, true, true, false},
		{docTabID("n1", "/repo/a.go"), tabKindDoc, false, true, false},
		{diffTabID("n1", "/repo", "uncommitted", "a.go"), tabKindDiff, false, false, true},
		{launchPrefix + "1", tabKindLaunch, false, false, true},
		{pluginTabID("plugin:acme/panel", "k"), tabKindPlugin, false, false, true},
		{webTabPrefix + "abc123", tabKindWeb, false, false, true},
	}
	for _, tc := range cases {
		if got := tabKindOf(tc.id); got != tc.kind {
			t.Errorf("tabKindOf(%q) = %v, want %v", tc.id, got, tc.kind)
		}
		if got := isSessionTab(tc.id); got != tc.session {
			t.Errorf("isSessionTab(%q) = %v, want %v", tc.id, got, tc.session)
		}
		if got := keptTab(tc.id); got != tc.persisted {
			t.Errorf("keptTab(%q) = %v, want %v", tc.id, got, tc.persisted)
		}
		if got := tabSpecOf(tc.id).transient; got != tc.transient {
			t.Errorf("tabSpecOf(%q).transient = %v, want %v", tc.id, got, tc.transient)
		}
	}
}

func TestBrowserBlockNoPropsAndCRDTNonPollution(t *testing.T) {
	schema, ok := layoutdoc.BuiltinCatalog().BlockProps(layoutdoc.BlockBrowser)
	if !ok {
		t.Fatalf("%s missing from layoutdoc.BuiltinCatalog", layoutdoc.BlockBrowser)
	}
	if err := layoutdoc.CheckProps(schema, nil); err != nil {
		t.Fatalf("CheckProps(nil) failed: %v", err)
	}
	// Any URL or node prop must be rejected so WindowLayouts CRDT is never polluted.
	if err := layoutdoc.CheckProps(schema, map[string]any{"url": "http://localhost:3000"}); err == nil {
		t.Fatal("mako.browser accepted url prop; must enforce NoProps()")
	}
	if err := layoutdoc.CheckProps(schema, map[string]any{"node": "remote-1"}); err == nil {
		t.Fatal("mako.browser accepted node prop; must enforce NoProps()")
	}

	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(func() { m.shutdown() })
	m.post = func(fn func()) { fn() }

	if _, ok := m.layout.blocks.BlockProps(layoutdoc.BlockBrowser); !ok {
		t.Fatalf("%s not registered in builtinBlocks()", layoutdoc.BlockBrowser)
	}

	// Open a browser tab and verify keptLayout strips it so WorkspaceState CRDT stays clean.
	webID := m.openWebTab(webTabOptions{URL: "http://localhost:3000", Kind: webTabNormal})
	if webID == "" || !isWebTab(webID) {
		t.Fatalf("openWebTab returned %q", webID)
	}
	if !m.isOpenTransient(webID) {
		t.Fatalf("web tab %q should be open transient", webID)
	}
	if !m.bringBack(webID) {
		t.Fatalf("bringBack(%q) = false for open web tab", webID)
	}
	kept := m.keptLayout(m.layout.peekTree())
	for _, g := range kept.groups() {
		if slices.Contains(g.Tabs, webID) {
			t.Fatalf("browser tab %q leaked into keptLayout (CRDT)", webID)
		}
	}
	// Browser tabs are not tidied by Clean tabs.
	if tidyable(webID, nil, nil) {
		t.Fatalf("browser tab %q should not be tidyable", webID)
	}
}

func TestWebTabOwnershipSurvivesSecondaryWindowDocking(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(func() { m.shutdown() })
	m.post = func(fn func()) { fn() }

	id := m.openWebTab(webTabOptions{URL: "https://example.com", Kind: webTabNormal})
	wt := m.layout.webTab(id)
	if wt == nil || wt.Ctrl == nil {
		t.Fatalf("expected live webTab controller for %q", id)
	}

	// Simulate detaching the pane into a secondary window owned by sw, then docking it back.
	ref := paneRef{Key: m.ws.layoutKey, GroupID: m.layout.peekFocusGroup()}
	sw := &spaceWindowState{spaceID: "space-test"}
	setKeys(m.layout.DetachedPanes, true, ref)
	m.layout.paneOwners[ref] = sw

	m.dockOwnedPanes(sw)
	if wt.Ctrl.Closed() {
		t.Fatal("dockOwnedPanes must NOT call Ctrl.Close() on logical webTab")
	}
	if m.layout.webTab(id) == nil {
		t.Fatal("dockOwnedPanes removed logical webTab")
	}

	// Only permanent logical tab closure calls Ctrl.Close().
	m.closeWebTab(id)
	if !wt.Ctrl.Closed() {
		t.Fatal("closeWebTab must call Ctrl.Close()")
	}
	if m.layout.webTab(id) != nil {
		t.Fatal("closeWebTab did not remove webTab from layout.webTabs")
	}
	if _, ok := m.layout.webTabInfo(id); ok {
		t.Fatal("closeWebTab did not remove webTabInfo from layout.WebTabs")
	}
}

func TestWebTabDiscardPolicyAndOpenerProtection(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(func() { m.shutdown() })
	m.post = func(fn func()) { fn() }

	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	m.web.now = func() time.Time { return now }

	// Open 8 tabs (7 background + 1 active): oldest non-visible tabs must be suspended down to webTabMaxActive (6).
	var ids []string
	for i := range 8 {
		now = now.Add(time.Second)
		id := m.openWebTab(webTabOptions{
			URL:        "https://example.com/" + string(rune('a'+i)),
			Kind:       webTabNormal,
			Background: i < 7,
			NoPersist:  true,
		})
		ids = append(ids, id)
	}

	activeCount := 0
	for _, id := range ids {
		wt := m.layout.webTab(id)
		if !wt.Ctrl.Suspended() {
			activeCount++
		}
	}
	if activeCount > webTabMaxActive {
		t.Fatalf("active web tabs = %d, want <= %d", activeCount, webTabMaxActive)
	}
	if !m.layout.webTab(ids[0]).Ctrl.Suspended() {
		t.Fatal("oldest inactive tab should have been suspended")
	}

	// A tab with an active window.opener / open child popup must NEVER be suspended, even after idle timeout.
	protectedID := ids[len(ids)-2]
	protected := m.layout.webTab(protectedID)
	protected.Ctrl.SetHasOpener(true)
	now = now.Add(webTabIdleDiscard + time.Minute)
	m.enforceWebTabDiscard(now)

	if protected.Ctrl.Suspended() {
		t.Fatal("tab with HasOpener() was suspended despite opener protection")
	}
	// Active visible tab must also remain unsuspended.
	if m.layout.webTab(ids[len(ids)-1]).Ctrl.Suspended() {
		t.Fatal("visible active tab was suspended")
	}
}

func TestBrowserTabsLocalPersistenceStripsSecretsAndSkipsRestricted(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)

	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }
	m.restoreBrowserTabs()

	normalID := m.openWebTab(webTabOptions{
		URL:  "https://alice:hunter2@example.com/app?page=3&access_token=secret_tok&api_key=k99#id_token=jwt_val",
		Kind: webTabNormal,
	})
	_ = m.openWebTab(webTabOptions{
		URL:          "http://localhost:3000/verify",
		Kind:         webTabAgentVerify,
		OwnerSession: "sess-agent",
	})
	_ = m.openWebTab(webTabOptions{
		URL:          "http://localhost:3001/artifact",
		Kind:         webTabArtifact,
		OwnerSession: "sess-art",
	})
	if normalID == "" {
		t.Fatal("expected normal web tab to open")
	}
	m.saveBrowserTabsSync()
	m.shutdown()

	raw, err := os.ReadFile(filepath.Join(dir, browserTabsFile))
	if err != nil {
		t.Fatalf("browser-tabs.json not written: %v", err)
	}
	text := string(raw)
	for _, secret := range []string{"alice", "hunter2", "secret_tok", "k99", "jwt_val", "/verify", "/artifact"} {
		if strings.Contains(text, secret) {
			t.Fatalf("browser-tabs.json leaked forbidden string %q:\n%s", secret, text)
		}
	}
	var st persistedBrowserState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Tabs) != 1 || st.Tabs[0].URL != "https://example.com/app?page=3" {
		t.Fatalf("persisted tabs = %+v, want single sanitized normal tab", st.Tabs)
	}

	// Restore in a fresh model and verify only the sanitized normal tab comes back.
	m2 := newModel(config.Default(), "")
	t.Cleanup(func() { m2.shutdown() })
	m2.post = func(fn func()) { fn() }
	m2.restoreBrowserTabs()
	if len(m2.layout.webTabs) != 1 {
		t.Fatalf("restored %d web tabs, want 1", len(m2.layout.webTabs))
	}
	for _, wt := range m2.layout.webTabs {
		if wt.Info.Kind != webTabNormal || wt.Info.RawURL != "https://example.com/app?page=3" {
			t.Fatalf("unexpected restored webTab: %+v", wt.Info)
		}
	}
}

func TestOpenWebPolicyAndFailClosedRemoteLoopback(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(func() { m.shutdown() })
	m.post = func(fn func()) { fn() }

	var external []string
	m.openExternalURL = func(raw string) error {
		external = append(external, raw)
		return nil
	}
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		{Id: "local-node", Name: "Mac", Source: "self", Revision: protocol.Revision},
		{Id: "remote-online", Name: "DevBox", Trusted: true, TrustsUs: true, Revision: protocol.Revision},
		// remote-offline is absent from connected nodes (offline)
	})
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local-node", Name: "Mac"}})

	// 1. Default policy ("loopback-only"): local loopback opens in-app; external URL opens externally.
	m.openWeb("local-node", "http://localhost:5173/app")
	if len(m.layout.webTabs) != 1 {
		t.Fatalf("expected local loopback to open in-app tab, got %d tabs", len(m.layout.webTabs))
	}
	if len(external) != 0 {
		t.Fatalf("local loopback unexpectedly opened externally: %v", external)
	}

	m.openWeb("local-node", "https://example.com/docs")
	if len(external) != 1 || external[0] != "https://example.com/docs" {
		t.Fatalf("external = %v, want [https://example.com/docs]", external)
	}

	// 2. Remote OFFLINE loopback MUST fail closed: NO external fallback, NO new tab!
	prevTabs := len(m.layout.webTabs)
	m.openWeb("remote-offline", "http://localhost:3000/secret")
	if len(external) != 1 {
		t.Fatalf("FAIL-CLOSED VIOLATION: unreachable remote loopback fell back to openExternal: %v", external)
	}
	if len(m.layout.webTabs) != prevTabs {
		t.Fatalf("unreachable remote loopback should not open a tab")
	}

	// 3. Remote ONLINE loopback opens in-app using synthetic n-<slug>.localhost authority.
	m.openWeb("remote-online", "http://localhost:3000/hello")
	if len(m.layout.webTabs) != prevTabs+1 {
		t.Fatalf("expected online remote loopback to open in-app tab")
	}
	foundSynthetic := false
	wantHost := webproxy.SyntheticHost("remote-online") + ":3000"
	for _, wt := range m.layout.webTabs {
		if wt.Info.OriginNode == "remote-online" && strings.Contains(wt.Info.RawURL, wantHost) {
			foundSynthetic = true
		}
	}
	if !foundSynthetic {
		t.Fatalf("remote loopback tab did not map to synthetic host %q", wantHost)
	}

	// 4. OpenLinksIn == "external": local loopback opens externally.
	signal.Update(m.Prefs, func(p prefs) prefs { p.OpenLinksIn = openLinksExternal; return p })
	m.openWeb("local-node", "http://localhost:4000")
	if len(external) != 2 || external[1] != "http://localhost:4000" {
		t.Fatalf("external policy got %v", external)
	}

	// 5. OpenLinksIn == "in-app": non-loopback opens in-app.
	signal.Update(m.Prefs, func(p prefs) prefs { p.OpenLinksIn = openLinksInApp; return p })
	beforeInApp := len(m.layout.webTabs)
	m.openWeb("local-node", "https://go.dev")
	if len(m.layout.webTabs) != beforeInApp+1 {
		t.Fatalf("in-app policy did not open https://go.dev in a tab")
	}
}

func TestWebTabChromeAndCertPromptInProbe(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	m := newModel(config.Default(), "")
	m.post = func(fn func()) { fn() }

	normalID := m.openWebTab(webTabOptions{URL: "http://localhost:8080", Kind: webTabNormal})
	wt := m.layout.webTab(normalID)

	p := ggui.NewProbe(webTabView(m, normalID), ggui.Sz(900, 600))
	t.Cleanup(func() {
		p.Close()
		m.shutdown()
	})
	p.Frame()

	sem := p.Semantics().String()
	for _, want := range []string{`button "Back" disabled`, `button "Forward" disabled`} {
		if !strings.Contains(sem, want) {
			t.Fatalf("normal browser tab semantics missing %q:\n%s", want, sem)
		}
	}
	for _, name := range []string{"Reload", "Address", "Developer Tools", "Open in external browser"} {
		if _, ok := p.Find(name); !ok {
			t.Fatalf("normal browser tab missing control %q:\n%s", name, sem)
		}
	}

	// Render mako.browser layout block in a probe and confirm it mounts cleanly.
	bv := browserPanelView(m, blockPlace{})
	pBlock := ggui.NewProbe(bv.Body, ggui.Sz(640, 480))
	defer pBlock.Close()
	pBlock.Frame()
	if _, ok := pBlock.Find("Address"); !ok {
		t.Fatalf("mako.browser block missing Address field:\n%s", pBlock.Semantics().String())
	}

	// Trigger a self-signed certificate challenge banner and accept it once.
	decided := make(chan bool, 1)
	signal.Set(wt.CertPrompt, &certChallenge{
		Host: "n-dev.localhost",
		Err:  "x509: certificate signed by unknown authority",
		respond: func(allow bool) {
			signal.Set(wt.CertPrompt, nil)
			decided <- allow
		},
	})
	p.Frame()
	btn, ok := p.Find("Continue once")
	if !ok {
		t.Fatalf("cert warning banner missing 'Continue once' button:\n%s", p.Semantics().String())
	}
	p.Click(btn.Center())
	p.Frame()
	select {
	case ok := <-decided:
		if !ok {
			t.Fatal("expected Continue once to allow cert")
		}
	default:
		t.Fatal("Continue once did not invoke cert callback")
	}

	// Restricted agent-verify tab must NOT expose "Open in external browser".
	verifyID := m.openWebTab(webTabOptions{URL: "http://localhost:8080", Kind: webTabAgentVerify})
	p2 := ggui.NewProbe(webTabView(m, verifyID), ggui.Sz(900, 600))
	defer p2.Close()
	p2.Frame()
	if _, ok := p2.Find("Open in external browser"); ok {
		t.Fatal("restricted agent-verify tab must NOT show 'Open in external browser'")
	}
}
