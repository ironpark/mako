package gui

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestDetachedPanePreservesPersistedLayout verifies the core invariant:
// detaching and returning split panes never mutates m.Layout or workspaceDocNow.
func TestDetachedPanePreservesPersistedLayout(t *testing.T) {
	m := newModel(&config.Config{NodeID: "n1"}, "")
	m.ws.layoutKey = layoutKey(allSpaceID, "")
	m.showTab("s1")
	m.splitTab("s2", 1, dropRight)
	m.setRatio(m.layout.peekTree().ID, 0.35)

	groups := m.layout.peekTree().groups()
	if len(groups) != 2 {
		t.Fatalf("got %d panes, want 2", len(groups))
	}
	p1 := paneRef{Key: m.ws.layoutKey, GroupID: groups[0].ID}
	p2 := paneRef{Key: m.ws.layoutKey, GroupID: groups[1].ID}

	wantDoc, _ := json.Marshal(m.workspaceDocNow())
	wantLayout, _ := json.Marshal(m.layout.peekTree())

	// Pop out pane 2: persisted data must stay byte-for-byte identical,
	// while the view-only filter collapses the split to pane 1.
	m.popoutPane(p2)
	if !m.isPaneDetached(p2) {
		t.Fatal("pane 2 should be marked detached")
	}
	if got, _ := json.Marshal(m.workspaceDocNow()); !bytes.Equal(got, wantDoc) {
		t.Fatalf("workspaceDocNow mutated on popoutPane:\ngot:  %s\nwant: %s", got, wantDoc)
	}
	if got, _ := json.Marshal(m.layout.peekTree()); !bytes.Equal(got, wantLayout) {
		t.Fatalf("m.Layout mutated on popoutPane:\ngot:  %s\nwant: %s", got, wantLayout)
	}
	vis := visibleLayoutNode(m.layout.peekTree(), signal.Peek(m.layout.DetachedPanes), m.ws.layoutKey)
	if vis == nil || vis.Group == nil || vis.Group.ID != p1.GroupID {
		t.Fatalf("visibleLayoutNode after detaching p2 = %+v, want single leaf p1 (%d)", vis, p1.GroupID)
	}

	// Pop out pane 1 as well: visible tree becomes nil, persisted data still untouched.
	m.popoutPane(p1)
	if visAll := visibleLayoutNode(m.layout.peekTree(), signal.Peek(m.layout.DetachedPanes), m.ws.layoutKey); visAll != nil {
		t.Fatalf("visibleLayoutNode when all panes detached = %+v, want nil", visAll)
	}
	if got, _ := json.Marshal(m.workspaceDocNow()); !bytes.Equal(got, wantDoc) {
		t.Fatalf("workspaceDocNow mutated when all panes detached:\ngot:  %s\nwant: %s", got, wantDoc)
	}

	// Return both panes: exact original split & divider ratio come back.
	m.returnPane(p2)
	m.returnPane(p1)
	visRestored := visibleLayoutNode(m.layout.peekTree(), signal.Peek(m.layout.DetachedPanes), m.ws.layoutKey)
	if visRestored == nil || visRestored.Group != nil || visRestored.Ratio != 0.35 || len(visRestored.groups()) != 2 {
		t.Fatalf("restored visibleLayoutNode = %+v, want original 2-pane split at ratio 0.35", visRestored)
	}
	if got, _ := json.Marshal(m.workspaceDocNow()); !bytes.Equal(got, wantDoc) {
		t.Fatalf("workspaceDocNow changed after returning panes:\ngot:  %s\nwant: %s", got, wantDoc)
	}
}

// TestDetachedPaneViewAndReturn verifies rendering of the main window,
// detached pane window (even after the main window switches layout keys),
// the all-detached placeholder, and restoration on dock/close.
func TestDetachedPaneViewAndReturn(t *testing.T) {
	m := newModel(&config.Config{NodeID: "n1"}, "")
	m.ws.layoutKey = layoutKey(allSpaceID, "")
	signal.Set(m.chrome.SidebarOpen, false)
	signal.Set(m.chrome.DetailsOpen, false)
	signal.Set(m.sessions.Titles, map[string]string{"s1": "alpha", "s2": "beta", "s3": "gamma"})
	m.showTab("s1")
	m.splitTab("s2", 1, dropRight)
	m.moveTab("s3", m.layout.peekTree().groups()[1].ID, 1)

	groups := m.layout.peekTree().groups()
	key := m.ws.layoutKey
	p1 := paneRef{Key: key, GroupID: groups[0].ID}
	p2 := paneRef{Key: key, GroupID: groups[1].ID}

	mainProbe := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 600))
	defer mainProbe.Close()
	if _, ok := mainProbe.Find("alpha"); !ok {
		t.Fatal("expected alpha in main window")
	}
	if _, ok := mainProbe.Find("beta"); !ok {
		t.Fatal("expected beta in main window")
	}

	// Pop out pane 2: main window hides beta/gamma while detached pane window shows them.
	m.popoutPane(p2)
	mainProbe.Frame()
	if _, ok := mainProbe.Find("alpha"); !ok {
		t.Fatal("alpha should remain in main window")
	}
	if _, ok := mainProbe.Find("beta"); ok {
		t.Fatal("beta should be hidden from main window while pane 2 is detached")
	}

	paneProbe := ggui.ProbeBuilder(func() ggui.Widget {
		return detachedPaneWindow(m, p2, func() { m.dockPane(p2) })
	}, ggui.Sz(800, 500))
	defer paneProbe.Close()
	if _, ok := paneProbe.Find("beta"); !ok {
		t.Fatal("expected beta in detached pane window")
	}
	if _, ok := paneProbe.Find(T("Return to main window")); !ok {
		t.Fatal("expected Return to main window button in detached pane window")
	}

	// Switch the main window to a different layout key; the detached pane window
	// must continue rendering and editing its own layout key independently.
	otherKey := layoutKey("other-space", "")
	m.showLayout(otherKey)
	paneProbe.Frame()
	if _, ok := paneProbe.Find("beta"); !ok {
		t.Fatal("detached pane window lost beta after main window switched layouts")
	}
	m.activateTabInKey(p2.Key, p2.GroupID, "s2")
	if got := m.peekLayoutForKey(p2.Key).group(p2.GroupID).Active; got != "s2" {
		t.Fatalf("detached pane active tab = %q, want s2", got)
	}
	if m.ws.layoutKey != otherKey {
		t.Fatalf("activateTabInKey hijacked main window layoutKey to %q", m.ws.layoutKey)
	}

	// Switch main window back and detach pane 1 too: placeholder should appear.
	m.showLayout(key)
	m.popoutPane(p1)
	mainProbe.Frame()
	if _, ok := mainProbe.Find(T("Return all panes")); !ok {
		t.Fatal("expected Return all panes button when every pane is detached")
	}

	// Docking all panes restores both alpha and beta to the main window.
	m.returnAllPanes(key)
	mainProbe.Frame()
	if _, ok := mainProbe.Find("alpha"); !ok {
		t.Fatal("alpha did not return to main window")
	}
	if _, ok := mainProbe.Find("beta"); !ok {
		t.Fatal("beta did not return to main window")
	}
}

// TestSpaceWindowIndependentFromMainWindow verifies opening a Space in its own
// window renders that Space's projects & sessions and edits its layout without
// altering the main window's active space or selection.
func TestSpaceWindowIndependentFromMainWindow(t *testing.T) {
	m := newModel(&config.Config{NodeID: "n1"}, "")
	signal.Set(m.Spaces, spaceList{
		Spaces: []space{
			{ID: "sp-work", Name: "Work", Color: "blue", Owners: []string{"github.com/acme"}},
			{ID: "sp-oss", Name: "OSS", Color: "teal", Owners: []string{"github.com/oss"}},
		},
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s-work", NodeId: "n1", Agent: "claude", Project: "/work/app", Owner: "github.com/acme", State: protocol.StateRunning},
		{Id: "s-oss", NodeId: "n1", Agent: "codex", Project: "/oss/mako", Owner: "github.com/oss", State: protocol.StateRunning},
	})
	signal.Set(m.sessions.Titles, map[string]string{"s-work": "Work agent", "s-oss": "OSS agent"})
	signal.Update(m.Prefs, func(p prefs) prefs { p.ShownSpace = "sp-work"; return p })
	m.ws.layoutKey = layoutKey("sp-work", "")
	m.showTab("s-work")

	sw := m.openSpaceWindow("sp-oss")
	if sw == nil {
		t.Fatal("openSpaceWindow returned nil")
	}
	if !signal.Peek(m.layout.SpaceWindows)["sp-oss"] {
		t.Fatal("sp-oss should be marked open in SpaceWindows")
	}
	// Main window must stay on sp-work.
	if got := m.spacesNow().spaceID(m.spacesNow().Space); got != "sp-work" {
		t.Fatalf("main window space changed to %q, want sp-work", got)
	}
	if got := m.layout.peekActiveTab(); got != "s-work" {
		t.Fatalf("main window selection changed to %q, want s-work", got)
	}

	probe := ggui.ProbeBuilder(func() ggui.Widget { return spaceWindowView(m, sw) }, ggui.Sz(1000, 640))
	defer probe.Close()
	if _, ok := probe.Find("OSS agent"); !ok {
		t.Fatal("expected OSS agent in OSS space window")
	}
	if _, ok := probe.Find("Work agent"); ok {
		t.Fatal("Work agent should not appear in OSS space window")
	}

	// Selecting a session inside the Space window opens it in the Space's layout
	// without disturbing the main window.
	m.spaceWindowSelectSession(sw, "s-oss")
	probe.Frame()
	if got := m.layout.peekActiveTab(); got != "s-work" {
		t.Fatalf("main window selection changed to %q after space window click, want s-work", got)
	}
	if got := m.spaceWindowActiveTab(sw); got != "s-oss" {
		t.Fatalf("space window active tab = %q, want s-oss", got)
	}
	ossKey := sw.peekLayoutKey()
	doc := m.workspaceDocNow()
	if root := doc.Layouts[ossKey]; root == nil || root.groupOf("s-oss") == nil {
		t.Fatalf("workspaceDocNow missing s-oss under key %q: %+v", ossKey, doc.Layouts)
	}

	// Closing the Space window removes it from SpaceWindows while preserving its layout.
	m.closeSpaceWindow("sp-oss")
	if signal.Peek(m.layout.SpaceWindows)["sp-oss"] {
		t.Fatal("sp-oss should be cleared from SpaceWindows after close")
	}
	if root := m.workspaceDocNow().Layouts[ossKey]; root == nil || root.groupOf("s-oss") == nil {
		t.Fatal("closing space window should not discard its saved layout")
	}
}

// A confirmation opens in the window it was asked from: a Space window's
// or a detached pane's own, not the main window behind it, where it would
// wait unseen. One for a window since closed opens in the main window.
func TestMultiWindowConfirmationOpensWhereAsked(t *testing.T) {
	m := newModel(&config.Config{NodeID: "n1"}, "")
	m.ws.layoutKey = layoutKey(allSpaceID, "")
	signal.Set(m.chrome.SidebarOpen, false)
	signal.Set(m.chrome.DetailsOpen, false)
	signal.Set(m.sessions.Titles, map[string]string{"s1": "alpha", "s2": "beta"})
	m.showTab("s1")
	m.splitTab("s2", 1, dropRight)
	pane := paneRef{Key: m.ws.layoutKey, GroupID: m.layout.peekTree().groups()[1].ID}
	paneOwner := paneWindowOwner(pane)
	killTitle := T("Kill this session?")

	// Asked from the main window, it is the main window's.
	m.askKillIn("", "s1")
	if c := signal.Peek(m.overlays.Confirmation); c.Title != killTitle || c.Owner != "" {
		t.Fatalf("from the main window: %+v; want the kill asked there", c)
	}
	signal.Set(m.overlays.Confirmation, confirmation{})

	// Asked from a Space window, it is that window's.
	sw := m.openSpaceWindow(allSpaceID)
	if sw == nil {
		t.Fatal("no Space window")
	}
	m.askKillIn(sw.spaceID, "s1")
	if c := signal.Peek(m.overlays.Confirmation); c.Owner != sw.spaceID {
		t.Fatalf("from a Space window: owner %q; want %q", c.Owner, sw.spaceID)
	}
	signal.Set(m.overlays.Confirmation, confirmation{})

	// Asked from a detached pane's window, it opens there and not in the
	// main window.
	m.popoutPane(pane)
	mainProbe := ggui.ProbeBuilder(func() ggui.Widget { return confirmDialog(m) }, ggui.Sz(800, 500))
	defer mainProbe.Close()
	paneProbe := ggui.ProbeBuilder(func() ggui.Widget {
		return detachedPaneWindow(m, pane, func() { m.dockPane(pane) })
	}, ggui.Sz(800, 500))
	defer paneProbe.Close()
	m.askKillIn(paneOwner, "s2")
	if c := signal.Peek(m.overlays.Confirmation); c.Owner != paneOwner {
		t.Fatalf("from a pane window: owner %q; want %q", c.Owner, paneOwner)
	}
	paneProbe.Settle(time.Second)
	mainProbe.Settle(time.Second)
	if _, ok := paneProbe.Find(killTitle); !ok {
		t.Fatalf("the pane window does not show the question:\n%s", paneProbe.Semantics())
	}
	if _, ok := mainProbe.Find(killTitle); ok {
		t.Fatal("the main window shows the pane window's question")
	}

	// A paste asked of a pane window's terminal asks there too.
	signal.Set(m.overlays.Confirmation, confirmation{})
	m.confirmPasteIn(paneOwner, "a\nb", func() {})
	if c := signal.Peek(m.overlays.Confirmation); c.Owner != paneOwner {
		t.Fatalf("a paste in a pane window: owner %q; want %q", c.Owner, paneOwner)
	}

	// The pane returned, its question goes with its window, and one asked
	// for it later opens in the main window.
	m.dockPane(pane)
	if c := signal.Peek(m.overlays.Confirmation); c.Title != "" {
		t.Fatalf("the pane window's question outlived it: %+v", c)
	}
	m.askKillIn(paneOwner, "s2")
	if c := signal.Peek(m.overlays.Confirmation); c.Owner != "" {
		t.Fatalf("for a closed pane window: owner %q; want the main window", c.Owner)
	}
}

// A pane window's owner key names its pane, whatever its layout key holds.
func FuzzPaneWindowOwner(f *testing.F) {
	f.Add(layoutKey(allSpaceID, ""), 1)
	f.Add("sp#1|project:a#b", -3)
	f.Add("", 0)
	f.Fuzz(func(t *testing.T, key string, id int) {
		ref := paneRef{Key: key, GroupID: id}
		got, ok := paneOfOwner(paneWindowOwner(ref))
		if !ok || got != ref {
			t.Fatalf("paneOfOwner(paneWindowOwner(%+v)) = %+v, %v", ref, got, ok)
		}
	})
}

// close_tab in a Space window closes the tab that window shows, in its own
// layout, as its tab bar would, and asks there to kill a session's; the
// main window's layout and selection are left alone.
func TestMultiWindowCloseTabShortcutActsInItsWindow(t *testing.T) {
	m := newModel(&config.Config{NodeID: "n1"}, "")
	signal.Set(m.Spaces, spaceList{Spaces: []space{{ID: "sp-work", Name: "Work"}, {ID: "sp-oss", Name: "OSS"}}})
	m.ws.layoutKey = layoutKey("sp-work", "")
	m.showTab("s-main")
	sw := m.openSpaceWindow("sp-oss")
	if sw == nil {
		t.Fatal("no Space window")
	}
	key := sw.peekLayoutKey()
	if key == m.ws.layoutKey {
		t.Fatalf("the Space window shows the main window's layout %q", key)
	}
	m.openPluginTabIn(sw, pluginTab{Block: "plugin:demo/graph", PluginID: "demo", Key: "default", Title: "Demo Graph"})
	tab := m.spaceWindowActiveTab(sw)
	if !isPluginTab(tab) {
		t.Fatalf("the Space window shows %q; want the plugin tab", tab)
	}
	mainBefore, _ := json.Marshal(m.layout.peekTree())

	m.closeTabByShortcut(sw.spaceID, sw, key, tab)
	if root := m.peekLayoutForKey(key); root != nil && root.groupOf(tab) != nil {
		t.Fatal("the plugin tab is still in the Space window's layout")
	}
	if got, _ := json.Marshal(m.layout.peekTree()); !bytes.Equal(got, mainBefore) || m.layout.peekActiveTab() != "s-main" {
		t.Fatalf("the main window changed: layout %s, selected %q", got, m.layout.peekActiveTab())
	}

	m.closeTabByShortcut(sw.spaceID, sw, key, "s-oss")
	if c := signal.Peek(m.overlays.Confirmation); c.Title != T("Kill this session?") || c.Owner != sw.spaceID {
		t.Fatalf("closing a session's tab asked %+v; want the kill asked in the Space window", c)
	}
}
