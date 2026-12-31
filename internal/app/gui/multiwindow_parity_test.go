package gui

import (
	"encoding/json"
	"image"
	"testing"
	"time"

	"github.com/ggstaxx/ggfx"
	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func setEnglishLocale(t *testing.T, m *model) {
	t.Helper()
	prev := i18n.Current()
	i18n.Set("en")
	if m != nil {
		signal.Update(m.Prefs, func(p prefs) prefs { p.Language = "en"; return p })
	}
	t.Cleanup(func() { i18n.Set(prev) })
}

func clickNamed(t *testing.T, p *ggui.Probe, name string) {
	t.Helper()
	r, ok := p.Find(name)
	if !ok {
		t.Fatalf("could not find %q to click", name)
	}
	p.Click(r.Center())
}

// TestMultiWindowImageViewerScoping verifies that image previews open in the
// window that requested them (main, Space window, or detached pane), never
// leak into other windows, and close cleanly on owner-scoped close or window close.
func TestMultiWindowImageViewerScoping(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "n1"}, "")
	setEnglishLocale(t, m)
	signal.Set(m.Spaces, spaceList{
		Spaces: []space{
			{ID: "sp1", Name: "Alpha"},
			{ID: "sp2", Name: "Beta"},
		},
	})
	signal.Update(m.Prefs, func(p prefs) prefs { p.ShownSpace = "sp1"; return p })
	m.ws.layoutKey = layoutKey("sp1", "")
	m.showTab("s1")
	m.splitTab("s2", 1, dropRight)

	sw := m.openSpaceWindow("sp2")
	if sw == nil {
		t.Fatal("openSpaceWindow returned nil")
	}
	groups := m.layout.peekTree().groups()
	pane := paneRef{Key: m.ws.layoutKey, GroupID: groups[1].ID}
	paneOwner := paneWindowOwner(pane)
	m.popoutPane(pane)

	mainProbe := ggui.ProbeBuilder(func() ggui.Widget { return m.themed(imageViewer(m)) }, ggui.Sz(1280, 900))
	defer mainProbe.Close()
	spaceProbe := ggui.ProbeBuilder(func() ggui.Widget { return m.themed(spaceWindowView(m, sw)) }, ggui.Sz(1280, 900))
	defer spaceProbe.Close()
	paneProbe := ggui.ProbeBuilder(func() ggui.Widget { return m.themed(detachedPaneWindow(m, pane, nil)) }, ggui.Sz(1000, 760))
	defer paneProbe.Close()

	frameAll := func() {
		mainProbe.Settle(time.Second)
		spaceProbe.Settle(time.Second)
		paneProbe.Settle(time.Second)
	}

	img := ggfx.NewImageFromImage(image.NewRGBA(image.Rect(0, 0, 32, 24)))

	// 1) Open image in the Space window: visible only there.
	m.showImageIn(sw.spaceID, "space-shot.png", img)
	frameAll()
	if _, ok := spaceProbe.FindText("space-shot.png"); !ok {
		t.Fatalf("expected image viewer in Space window:\n%s", spaceProbe.Semantics())
	}
	if _, ok := mainProbe.FindText("space-shot.png"); ok {
		t.Fatal("Space window image viewer must not appear in main window")
	}
	if _, ok := paneProbe.FindText("space-shot.png"); ok {
		t.Fatal("Space window image viewer must not appear in detached pane")
	}

	// Main-window closeViewerFor("") must not dismiss the Space window's image.
	if m.closeViewerFor("") {
		t.Fatal("closeViewerFor(\"\") closed Space window image viewer")
	}
	if signal.Peek(m.files.Viewer) == nil {
		t.Fatal("Space window image viewer should still be open")
	}
	if !m.closeViewerFor(sw.spaceID) {
		t.Fatal("closeViewerFor(spaceID) should close Space window image viewer")
	}
	frameAll()
	if _, ok := spaceProbe.FindText("space-shot.png"); ok {
		t.Fatal("Space window image viewer did not close")
	}

	// 2) Open image in detached pane: visible only there, cleaned up on returnPane.
	m.showImageIn(paneOwner, "pane-shot.png", img)
	frameAll()
	if _, ok := paneProbe.FindText("pane-shot.png"); !ok {
		t.Fatalf("expected image viewer in detached pane window:\n%s", paneProbe.Semantics())
	}
	if _, ok := mainProbe.FindText("pane-shot.png"); ok {
		t.Fatal("detached pane image viewer must not appear in main window")
	}
	if _, ok := spaceProbe.FindText("pane-shot.png"); ok {
		t.Fatal("detached pane image viewer must not appear in Space window")
	}
	m.returnPane(pane)
	if signal.Peek(m.files.Viewer) != nil {
		t.Fatal("returning detached pane should close its image viewer")
	}

	// 3) Closing a Space window cleans up an open image viewer owned by it.
	m.showImageIn(sw.spaceID, "closing-shot.png", img)
	m.closeSpaceWindow(sw.spaceID)
	if signal.Peek(m.files.Viewer) != nil {
		t.Fatal("closing Space window should close its image viewer")
	}
}

// TestSpaceWindowDetailsPanelFilesPluginsAndAside verifies that a Space window
// renders its Space's right details panel (Files scoped to its project, Source
// Control, Agents, third-party plugins, agent show_ui blocks, and sidebar page
// asides) independently of the main window.
func TestSpaceWindowDetailsPanelFilesPluginsAndAside(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "n1"}, "")
	setEnglishLocale(t, m)

	// Register a third-party right-panel plugin and a sidebar page with an aside.
	notesPlugin := &protocol.PluginInfo{
		Id:        "notes",
		Version:   "1.0.0",
		Publisher: "acme",
		State:     protocol.PluginRunning,
		Blocks: []*protocol.PluginBlock{
			{Name: "plugin:notes/panel", Title: "Notes", Slots: []string{"panel"}},
		},
	}
	m.setPlugins([]*protocol.PluginInfo{notesPlugin, asidePlugin()})

	signal.Set(m.Spaces, spaceList{
		Spaces: []space{
			{ID: "sp1", Name: "Alpha", Projects: []string{"n1\x00/work/alpha"}},
			{ID: "sp2", Name: "Beta", Projects: []string{"n1\x00/work/beta"}},
		},
		WindowLayouts: map[string]json.RawMessage{
			"default": json.RawMessage(`{"version":1,"root":{"id":"window","row":[
				{"id":"sidebar","block":"mako.sidebar","size":272,"collapsible":true},
				{"id":"workspace","column":[{"id":"header","block":"mako.header"},{"panes":"main","grow":1}],"grow":1},
				{"id":"details","stack":["mako.files","mako.git","mako.agents","plugin:notes/panel"],"size":320,"collapsible":true}
			]}}`),
		},
	})
	signal.Update(m.Prefs, func(p prefs) prefs { p.ShownSpace = "sp1"; return p })
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s1", NodeId: "n1", Project: "/work/alpha", Agent: "claude", State: protocol.StateRunning},
		{Id: "s2", NodeId: "n1", Project: "/work/beta", Agent: "claude", State: protocol.StateRunning},
	})
	m.ws.layoutKey = layoutKey("sp1", "")
	m.showTab("s1")
	signal.Set(m.chrome.DetailTab, filesTab)
	signal.Set(m.chrome.DetailsOpen, true)

	// Seed directory listings for both projects so the Files trees render without a daemon.
	signal.Set(m.files.Dirs, map[string]dirListing{
		dirKey("n1", "/work/alpha"): {Entries: []*protocol.DirEntry{{Name: "alpha.go"}}},
		dirKey("n1", "/work/beta"):  {Entries: []*protocol.DirEntry{{Name: "beta.go"}}},
	})

	sw := m.openSpaceWindow("sp2")
	if sw == nil {
		t.Fatal("openSpaceWindow returned nil")
	}
	m.spaceWindowSelectSession(sw, "s2")

	p := ggui.ProbeBuilder(func() ggui.Widget { return m.themed(spaceWindowView(m, sw)) }, ggui.Sz(1280, 900))
	defer p.Close()
	settle := func() {
		for range 4 {
			p.Frame()
		}
	}
	settle()

	// 1) Right panel renders Files (scoped to Beta), Source Control, Agents, and Notes plugin tab.
	for _, label := range []string{"Files", "Source Control", "Agents", "Notes"} {
		if _, ok := p.Find(label); !ok {
			t.Fatalf("expected right-panel tab %q in Space window", label)
		}
	}
	if _, ok := p.Find("beta.go"); !ok {
		t.Fatal("expected Space window Files panel to show beta.go")
	}
	if _, ok := p.Find("alpha.go"); ok {
		t.Fatal("Space window Files panel must not show main window's alpha.go")
	}

	// 2) Clicking a file in Space window's Files panel opens it in Space window, not main window.
	clickNamed(t, p, "beta.go")
	settle()
	wantDoc := docTabID("n1", "/work/beta/beta.go")
	if got := m.peekSpaceWindowActiveTab(sw); got != wantDoc {
		t.Fatalf("Space window active tab = %q, want %q", got, wantDoc)
	}
	if got := m.layout.peekActiveTab(); got != "s1" {
		t.Fatalf("main window active tab changed to %q, want s1", got)
	}

	// 3) Switching right-panel tab in Space window is independent of main window's DetailTab.
	clickNamed(t, p, "Agents")
	settle()
	if got := signal.Peek(m.chrome.DetailTab); got != filesTab {
		t.Fatalf("main window DetailTab changed to %q, want %q", got, filesTab)
	}
	if !signal.Untrack(func() bool { return m.blockShownIn(sw, agentsTab) }) {
		t.Fatal("blockShownIn(sw, agentsTab) = false after clicking Agents tab")
	}
	if signal.Untrack(func() bool { return m.blockShown(agentsTab) }) {
		t.Fatal("main window blockShown(agentsTab) should still be false")
	}

	// 4) Agent show_ui blocks also appear in Space window's right details panel.
	m.setAgentBlocks([]*protocol.AgentBlock{
		{Name: "agent:s2/status", SessionId: "s2", Agent: "claude", Title: "Build Status"},
	})
	settle()
	if _, ok := p.Find("Build Status"); !ok {
		t.Fatal("expected agent show_ui block tab \"Build Status\" in Space window right panel")
	}

	// 5) Opening a sidebar page with an aside renders the aside in sw's right panel,
	// and closing the page restores the details tabs.
	signal.Set(sw.sidebarPage, "plugin:fleet/map")
	settle()
	if _, ok := p.FindText("Fleet Detail"); !ok {
		t.Fatalf("expected sidebar page aside \"Fleet Detail\" in Space window right panel:\n%s", p.Semantics())
	}
	if _, ok := p.Find("Source Control"); ok {
		t.Fatal("details stack tabs should be replaced while sidebar page aside is active")
	}
	signal.Set(sw.sidebarPage, "")
	settle()
	if _, ok := p.Find("Source Control"); !ok {
		t.Fatal("details stack tabs should return after closing sidebar page")
	}

	// 6) Toggle details button hides and re-shows the right panel in sw.
	clickNamed(t, p, "Toggle details")
	settle()
	if signal.Peek(sw.detailsOpenState()) {
		t.Fatal("detailsOpen should be false after clicking Toggle details")
	}
	if _, ok := p.Find("Source Control"); ok {
		t.Fatal("right details panel should be hidden when detailsOpen is false")
	}
	clickNamed(t, p, "Toggle details")
	settle()
	if !signal.Peek(sw.detailsOpenState()) {
		t.Fatal("detailsOpen should be true after second click")
	}
	if _, ok := p.Find("Source Control"); !ok {
		t.Fatal("right details panel should reappear after second click")
	}
}

// TestMultiWindowOwnerScopedDialogs verifies that rewind, goal, file, and
// project search dialogs open strictly in their owning secondary window and
// clean up when that window closes.
func TestMultiWindowOwnerScopedDialogs(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "n1"}, "")
	setEnglishLocale(t, m)
	signal.Set(m.Spaces, spaceList{
		Spaces: []space{
			{ID: "sp1", Name: "Alpha"},
			{ID: "sp2", Name: "Beta"},
		},
	})
	signal.Update(m.Prefs, func(p prefs) prefs { p.ShownSpace = "sp1"; return p })
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s1", NodeId: "n1", Project: "/work/alpha", Agent: "claude", State: protocol.StateRunning},
		{Id: "s2", NodeId: "n1", Project: "/work/beta", Agent: "claude", State: protocol.StateRunning},
	})
	m.ws.layoutKey = layoutKey("sp1", "")
	m.showTab("s1")
	m.splitTab("s2", 1, dropRight)

	sw := m.openSpaceWindow("sp2")
	groups := m.layout.peekTree().groups()
	pane := paneRef{Key: m.ws.layoutKey, GroupID: groups[1].ID}
	paneOwner := paneWindowOwner(pane)
	m.popoutPane(pane)

	mainProbe := ggui.ProbeBuilder(func() ggui.Widget {
		return m.themed(build(m))
	}, ggui.Sz(1280, 900))
	defer mainProbe.Close()
	spaceProbe := ggui.ProbeBuilder(func() ggui.Widget { return m.themed(spaceWindowView(m, sw)) }, ggui.Sz(1280, 900))
	defer spaceProbe.Close()
	paneProbe := ggui.ProbeBuilder(func() ggui.Widget { return m.themed(detachedPaneWindow(m, pane, nil)) }, ggui.Sz(1000, 760))
	defer paneProbe.Close()

	frameAll := func() {
		mainProbe.Settle(time.Second)
		spaceProbe.Settle(time.Second)
		paneProbe.Settle(time.Second)
	}

	// File create dialog scoped to Space window.
	m.askFileIn(sw.spaceID, protocol.FileCreate, dirItem("n1", "/work/beta"))
	frameAll()
	if _, ok := spaceProbe.FindText("New file"); !ok {
		t.Fatalf("expected New file dialog in Space window:\n%s", spaceProbe.Semantics())
	}
	if _, ok := mainProbe.FindText("New file"); ok {
		t.Fatal("Space window New file dialog must not appear in main window")
	}

	// Project search dialog scoped to Space window.
	m.openSearchIn(sw.spaceID)
	frameAll()
	if _, ok := spaceProbe.FindText("Search the project"); !ok {
		t.Fatalf("expected Search the project dialog in Space window:\n%s", spaceProbe.Semantics())
	}
	if _, ok := mainProbe.FindText("Search the project"); ok {
		t.Fatal("Space window Search dialog must not appear in main window")
	}

	// Goal dialog scoped to detached pane window.
	m.overlays.openGoalIn(paneOwner, "s2", "Ship feature")
	frameAll()
	if _, ok := paneProbe.FindText("Edit goal"); !ok {
		t.Fatalf("expected Edit goal dialog in detached pane window:\n%s", paneProbe.Semantics())
	}
	if _, ok := mainProbe.FindText("Edit goal"); ok {
		t.Fatal("detached pane Edit goal dialog must not appear in main window")
	}

	// Rewind dialog scoped to detached pane window.
	info, _ := m.session("s2")
	m.openRewindDialog("s2", info, &protocol.ChatMessage{Id: "m1", Role: "user", Text: "hello"}, 0, true)
	signal.Set(m.overlays.Rewind.WindowID, paneOwner)
	frameAll()
	if _, ok := paneProbe.FindText("Rewind from here"); !ok {
		t.Fatalf("expected Rewind dialog in detached pane window:\n%s", paneProbe.Semantics())
	}
	if _, ok := mainProbe.FindText("Rewind from here"); ok {
		t.Fatal("detached pane Rewind dialog must not appear in main window")
	}

	// Closing windows cleans up every owned dialog.
	m.returnPane(pane)
	if signal.Peek(m.overlays.GoalOpen) {
		t.Fatal("returnPane should close owned goal dialog")
	}
	if signal.Peek(m.overlays.Rewind.Open) {
		t.Fatal("returnPane should close owned rewind dialog")
	}

	m.closeSpaceWindow(sw.spaceID)
	if signal.Peek(m.files.Ops.NameOpen) {
		t.Fatal("closeSpaceWindow should close owned file dialog")
	}
	if signal.Peek(m.overlays.SearchOpen) {
		t.Fatal("closeSpaceWindow should close owned search dialog")
	}
}
