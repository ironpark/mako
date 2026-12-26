package gui

import (
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/blockview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func sidebarAndTabPlugin(state string) *protocol.PluginInfo {
	return &protocol.PluginInfo{
		Id:        "acme-tools",
		Version:   "1.0.0",
		Publisher: "acme",
		State:     state,
		Blocks: []*protocol.PluginBlock{
			{
				Name:  "plugin:acme-tools/explorer",
				Title: "Explorer",
				Icon:  "compass",
				Slots: []string{"sidebar"},
			},
			{
				Name:  "plugin:acme-tools/inspector",
				Title: "Inspector",
				Icon:  "microscope",
				Slots: []string{"tab"},
				Scope: protocol.ScopeProject,
			},
		},
	}
}

// Left sidebar plugin menu stays invisible when no active plugin contributes
// a "sidebar" block, appears as navigation menu items once one does, fills the
// central workspace area when activated (keeping Projects/Agents in the
// sidebar), returns to the workspace on close/showTab/setScope, and falls back
// when the plugin is disabled or removed.
func TestSidebarPluginPagesLifecycle(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	active := m.chrome.SidebarPage

	// 0 sidebar plugins -> menu renders empty.
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return sidebarPluginMenu(m, active)
	}, ggui.Sz(272, 120))
	defer p.Close()
	p.Frame()
	if strings.Contains(p.Semantics().String(), "Explorer") {
		t.Fatalf("sidebar menu rendered with zero sidebar plugins:\n%s", p.Semantics().String())
	}

	// Enable plugin with a "sidebar" block -> sidebar menu lists Explorer.
	m.setPlugins([]*protocol.PluginInfo{sidebarAndTabPlugin(protocol.PluginRunning)})
	for range 3 {
		p.Frame()
	}
	sem := p.Semantics().String()
	if !strings.Contains(sem, "Explorer") {
		t.Fatalf("sidebar menu missing Explorer:\n%s", sem)
	}

	// Clicking Explorer in the sidebar menu activates it in the central area;
	// clicking it again toggles back to the workspace panes.
	if btn, ok := p.Semantics().Find(ggui.RoleButton, "Explorer"); ok {
		p.Click(ggui.Pt(btn.Rect.Origin.X+btn.Rect.Size.W/2, btn.Rect.Origin.Y+btn.Rect.Size.H/2))
		p.Frame()
		if got := signal.Peek(m.chrome.SidebarPage); got != "plugin:acme-tools/explorer" {
			t.Fatalf("clicking Explorer set SidebarPage = %q, want plugin:acme-tools/explorer", got)
		}
		p.Click(ggui.Pt(btn.Rect.Origin.X+btn.Rect.Size.W/2, btn.Rect.Origin.Y+btn.Rect.Size.H/2))
		p.Frame()
		if got := signal.Peek(m.chrome.SidebarPage); got != "" {
			t.Fatalf("toggling Explorer off left SidebarPage = %q, want empty", got)
		}
	} else {
		t.Fatalf("Explorer button not found in sidebar menu:\n%s", sem)
	}

	// Opening the sidebar view from Settings exits Settings and sets SidebarPage.
	signal.Set(m.settings.Page, "settings")
	m.openSidebarPage("plugin:acme-tools/explorer")
	if signal.Peek(m.settings.Page) != "workspace" || signal.Peek(m.chrome.SidebarPage) != "plugin:acme-tools/explorer" {
		t.Fatalf("openSidebarPage state: page=%q sidebarPage=%q", signal.Peek(m.settings.Page), signal.Peek(m.chrome.SidebarPage))
	}

	// Render the central header bar + mainPluginPageView and verify provenance & back button.
	list := signal.Peek(m.plugins.List)
	pages := sidebarPluginBlocks(list)
	if len(pages) != 1 || declaredIcon(list, pages[0].Block) != "compass" {
		t.Fatalf("sidebarPluginBlocks = %+v", pages)
	}
	pHeader := ggui.ProbeBuilder(func() ggui.Widget {
		return pluginMainPageHeaderBar(m, pages[0], m.clearSidebarPage)
	}, ggui.Sz(800, 44))
	defer pHeader.Close()
	for range 3 {
		pHeader.Frame()
	}
	hdrSem := pHeader.Semantics().String()
	if !strings.Contains(hdrSem, "Explorer") || !strings.Contains(hdrSem, "acme-tools") || !strings.Contains(hdrSem, "Back to workspace") {
		t.Fatalf("central header missing title, provenance, or back button:\n%s", hdrSem)
	}

	pCenter := ggui.ProbeBuilder(func() ggui.Widget {
		return workspaceCenterView(m)
	}, ggui.Sz(900, 600))
	defer pCenter.Close()
	for range 3 {
		pCenter.Frame()
	}

	// Navigating to a tab or project scope automatically returns central area to workspace.
	m.showTab("s1")
	if got := signal.Peek(m.chrome.SidebarPage); got != "" {
		t.Fatalf("showTab did not clear SidebarPage: %q", got)
	}
	m.openSidebarPage("plugin:acme-tools/explorer")
	m.setScope(scopeKey{Section: "proj-a"})
	if got := signal.Peek(m.chrome.SidebarPage); got != "" {
		t.Fatalf("setScope did not clear SidebarPage: %q", got)
	}

	// Session open intent from a plugin clears SidebarPage and activates the session.
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s-live", Agent: "claude", Project: "/repo/app", State: protocol.StateRunning}})
	m.openSidebarPage("plugin:acme-tools/explorer")
	m.dispatchPluginOpen(&protocol.PluginOpen{Kind: "session", Key: "s-live"})
	if got := signal.Peek(m.chrome.SidebarPage); got != "" {
		t.Fatalf("session intent did not clear SidebarPage: %q", got)
	}
	if got := m.layout.peekActiveTab(); got != "s-live" {
		t.Fatalf("session intent selected = %q, want s-live", got)
	}

	// Disabling the plugin removes it from sidebarPluginBlocks and hides the menu.
	m.setPlugins([]*protocol.PluginInfo{sidebarAndTabPlugin(protocol.PluginDisabled)})
	if got := sidebarPluginBlocks(signal.Peek(m.plugins.List)); len(got) != 0 {
		t.Fatalf("disabled plugin still listed in sidebarPluginBlocks: %+v", got)
	}
	for range 3 {
		p.Frame()
	}
	if strings.Contains(p.Semantics().String(), "Explorer") {
		t.Fatalf("sidebar menu kept disabled plugin:\n%s", p.Semantics().String())
	}
}

// Multiple sidebar plugin menu items stack compactly inside the full sidebar
// without the first item expanding to fill the column height.
func TestSidebarPluginMenuMultipleItemsCompactLayout(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.setPlugins([]*protocol.PluginInfo{
		{
			Id: "agent-map", Version: "0.1.0", Publisher: "mako-examples", State: protocol.PluginRunning,
			Blocks: []*protocol.PluginBlock{{Name: "plugin:agent-map/map", Title: "Agent Map", Icon: "network", Slots: []string{"sidebar"}}},
		},
		{
			Id: "ui-workbench", Version: "0.1.0", Publisher: "ironpark", State: protocol.PluginReady,
			Blocks: []*protocol.PluginBlock{{Name: "plugin:ui-workbench/explorer", Title: "Workbench", Icon: "flask-conical", Slots: []string{"sidebar", "left", "right"}}},
		},
		{
			Id: "wasm-inspector", Version: "0.1.0", Publisher: "ironpark", State: protocol.PluginReady,
			Blocks: []*protocol.PluginBlock{{Name: "plugin:wasm-inspector/panel", Title: "Wasm Lab", Icon: "code-xml", Slots: []string{"sidebar", "right"}}},
		},
	})

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return sidebar(m)
	}, ggui.Sz(272, 720))
	defer p.Close()
	for range 3 {
		p.Frame()
	}

	sem := p.Semantics()
	var prevY float64
	for i, label := range []string{"Agent Map", "Workbench", "Wasm Lab"} {
		btn, ok := sem.Find(ggui.RoleButton, label)
		if !ok {
			t.Fatalf("sidebar missing menu item %q:\n%s", label, sem.String())
		}
		if btn.Rect.Size.H <= 14 || btn.Rect.Size.H > 48 {
			t.Fatalf("menu item %q height = %.1f, want compact row (14..48); rect=%+v", label, btn.Rect.Size.H, btn.Rect)
		}
		if i > 0 && btn.Rect.Origin.Y <= prevY {
			t.Fatalf("menu item %q Y=%.1f did not stack below previous Y=%.1f", label, btn.Rect.Origin.Y, prevY)
		}
		if btn.Rect.Origin.Y+btn.Rect.Size.H > 220 {
			t.Fatalf("menu item %q overflowed top nav band: rect=%+v", label, btn.Rect)
		}
		prevY = btn.Rect.Origin.Y
	}
}

// Command palette exposes sidebar view and custom tab actions for blocks
// declaring "sidebar" and "tab" slots.
func TestPluginPaletteIncludesSidebarAndTabBlocks(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.setPlugins([]*protocol.PluginInfo{sidebarAndTabPlugin(protocol.PluginRunning)})
	cmds := m.commands()
	var hasSidebar, hasTab bool
	for _, c := range cmds {
		if c.Category != "acme-tools" || c.Disabled {
			continue
		}
		if strings.Contains(c.ID, "Explorer") && strings.Contains(c.ID, "view") {
			hasSidebar = true
		}
		if strings.Contains(c.ID, "Inspector") && strings.Contains(c.ID, "tab") {
			hasTab = true
		}
	}
	if !hasSidebar || !hasTab {
		t.Fatalf("palette missing sidebar=%v tab=%v", hasSidebar, hasTab)
	}
}

// Custom plugin tabs support multi-instance keys, preview replacement vs. keep,
// close_tab intents, project grouping via folder scope, and tab classification.
func TestCustomPluginTabLifecycleAndIntents(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.setPlugins([]*protocol.PluginInfo{sidebarAndTabPlugin(protocol.PluginRunning)})

	// Open two non-preview instances via plugin open intent.
	m.dispatchPluginOpen(&protocol.PluginOpen{
		Kind:   "tab",
		Block:  "plugin:acme-tools/inspector",
		Key:    "item-1",
		Title:  "Item 1",
		Icon:   "microscope",
		Params: `{"id":1}`,
		Scope:  protocol.FolderScope("local", "/repo/app"),
	})
	m.dispatchPluginOpen(&protocol.PluginOpen{
		Kind:   "tab",
		Block:  "plugin:acme-tools/inspector",
		Key:    "item-2",
		Title:  "Item 2",
		Params: `{"id":2}`,
	})

	id1 := pluginTabID("plugin:acme-tools/inspector", "item-1")
	id2 := pluginTabID("plugin:acme-tools/inspector", "item-2")
	tabs := m.layout.peekTabs()
	ptabs := signal.Peek(m.layout.PluginTabs)
	if len(tabs) != 2 || tabs[0] != id1 || tabs[1] != id2 {
		t.Fatalf("tabs = %v, want [%s %s]", tabs, id1, id2)
	}
	if ptabs[id1].Params != `{"id":1}` || ptabs[id2].Params != `{"id":2}` {
		t.Fatalf("params mismatch: %+v", ptabs)
	}
	if ptabs[id1].Root.Path != "/repo/app" {
		t.Fatalf("folder scope did not populate Root.Path: %+v", ptabs[id1].Root)
	}
	if isSessionTab(id1) || keptTab(id1) || !m.isOpenTransient(id1) {
		t.Fatalf("tab classification wrong for %s", id1)
	}
	if ptabs[id1].Preview {
		t.Fatal("non-preview plugin tab should not have Preview=true")
	}
	groups := []sessionGroup{
		{Key: "proj-a", Roots: []fileRoot{{Path: "/repo/app"}}},
		{Key: "proj-b", Roots: []fileRoot{{Path: "/repo/other"}}},
	}
	if sec, _ := tabPlace(id1, groups, tabMeta{Plugins: ptabs}); sec != 0 {
		t.Fatalf("tabPlace(folder-scoped) = %d, want 0", sec)
	}
	projTab := pluginTabID("plugin:acme-tools/inspector", "proj-b-item")
	ptabsWithProj := map[string]pluginTab{
		projTab: {Block: "plugin:acme-tools/inspector", Key: "proj-b-item", Scope: protocol.ScopeProject + ":proj-b"},
	}
	if sec, _ := tabPlace(projTab, groups, tabMeta{Plugins: ptabsWithProj}); sec != 1 {
		t.Fatalf("tabPlace(project-scoped) = %d, want 1", sec)
	}

	// Open a preview tab, then open another preview tab: the second replaces the first.
	m.dispatchPluginOpen(&protocol.PluginOpen{
		Kind:    "tab",
		Block:   "plugin:acme-tools/inspector",
		Key:     "prev-a",
		Title:   "Preview A",
		Preview: true,
	})
	idA := pluginTabID("plugin:acme-tools/inspector", "prev-a")
	if !signal.Peek(m.layout.PluginTabs)[idA].Preview {
		t.Fatal("preview plugin tab should have Preview=true")
	}
	m.dispatchPluginOpen(&protocol.PluginOpen{
		Kind:    "tab",
		Block:   "plugin:acme-tools/inspector",
		Key:     "prev-b",
		Title:   "Preview B",
		Preview: true,
	})
	idB := pluginTabID("plugin:acme-tools/inspector", "prev-b")
	ptabs = signal.Peek(m.layout.PluginTabs)
	if _, stillA := ptabs[idA]; stillA {
		t.Fatal("preview A was not replaced by preview B")
	}
	if _, hasB := ptabs[idB]; !hasB {
		t.Fatal("preview B missing")
	}

	// Pin preview B -> next preview C opens beside it instead of replacing.
	m.keepPluginTab(idB)
	m.dispatchPluginOpen(&protocol.PluginOpen{
		Kind:    "tab",
		Block:   "plugin:acme-tools/inspector",
		Key:     "prev-c",
		Title:   "Preview C",
		Preview: true,
	})
	idC := pluginTabID("plugin:acme-tools/inspector", "prev-c")
	ptabs = signal.Peek(m.layout.PluginTabs)
	if _, hasB := ptabs[idB]; !hasB {
		t.Fatal("kept tab B was replaced")
	}
	if _, hasC := ptabs[idC]; !hasC {
		t.Fatal("preview tab C missing")
	}

	// Close via close_tab intent.
	m.dispatchPluginOpen(&protocol.PluginOpen{
		Kind:  "close_tab",
		Block: "plugin:acme-tools/inspector",
		Key:   "item-1",
	})
	if _, still1 := signal.Peek(m.layout.PluginTabs)[id1]; still1 {
		t.Fatal("close_tab intent did not close item-1")
	}
}

// Smoke & interaction test for all 9 new revision-49 UI components and
// upgraded existing components (code syntax/copy, search/password inputs,
// card header, sortable striped table, progress ring, underline tabs).
func TestPluginTreeDrawsRev49Components(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	tree := &protocol.UiNode{Kind: "column", Gap: 8, Children: []*protocol.UiNode{
		{Id: "/h", Kind: "text", Text: "Deploy Overview", Variant: "heading"},
		{Id: "/m", Kind: "text", Text: "sha256:abcdef", Variant: "mono"},
		{Id: "/cap", Kind: "text", Text: "Synced just now", Variant: "caption"},
		{Id: "/al", Kind: "alert", Text: "Heads up", Placeholder: "Canary rollout active", Tone: "warning", Variant: "soft", Icon: "alert-triangle", Change: true},
		{Id: "/crd", Kind: "card", Text: "Metrics", Icon: "activity", Badges: []*protocol.UiBadge{{Text: "live", Tone: "success"}}, Children: []*protocol.UiNode{
			{Id: "/st", Kind: "stat", Text: "Latency", Value: "42 ms", Placeholder: "-8% vs baseline", Icon: "gauge", Tone: "success"},
		}},
		{Id: "/em", Kind: "empty", Text: "Nothing queued", Placeholder: "All background jobs finished", Icon: "check-circle"},
		{Id: "/df", Kind: "diff", DiffFrom: "old.go", DiffTo: "new.go", Language: "go", Variant: "unified", Change: true, DiffLines: []*protocol.UiDiffLine{
			{Op: "@", Text: "@@ -1,2 +1,2 @@"},
			{Op: " ", Text: "package main", OldLine: 1, NewLine: 1},
			{Op: "-", Text: "x := 1", OldLine: 2},
			{Op: "+", Text: "x := 2", NewLine: 2},
		}},
		{Id: "/rd", Kind: "radio", Value: "fast", Options: []string{"fast", "safe"}, Direction: "horizontal", Change: true},
		{Id: "/sl", Kind: "slider", Text: "Workers", Value: "4", Min: 1, Max: 16, Step: 1, Change: true},
		{Id: "/kb", Kind: "kbd", Options: []string{"Cmd", "Shift", "P"}},
		{Id: "/sk", Kind: "skeleton", Variant: "text"},
		{Id: "/spRow", Kind: "row", Children: []*protocol.UiNode{
			{Id: "/spL", Kind: "text", Text: "LeftSide"},
			{Id: "/sp", Kind: "spacer"},
			{Id: "/spR", Kind: "text", Text: "RightSide"},
		}},
		{Id: "/srch", Kind: "input", Value: "query", Variant: "search", Icon: "search", Placeholder: "Find…", Change: true},
		{Id: "/pw", Kind: "input", Value: "secret", Variant: "password", Placeholder: "API key", Change: true},
		{Id: "/ta", Kind: "textarea", Value: "SELECT 1", Variant: "mono", Change: true},
		{Id: "/tb", Kind: "tabs", Value: "Summary", Options: []string{"Summary", "Events"}, Variant: "underline", Change: true},
		{Id: "/pr", Kind: "progress", Progress: 0.65, Variant: "ring", Text: "65%"},
		{Id: "/cd", Kind: "code", Text: "package main\nfunc main() {}", Language: "go", MaxHeight: 160},
		{Id: "/tbl", Kind: "table", Labels: []string{"Service", "Latency"}, Value: "Latency:asc", Variant: "striped", Change: true, Children: []*protocol.UiNode{
			{Id: "/tbl/r1", Kind: "row", Children: []*protocol.UiNode{
				{Id: "/tbl/r1/a", Kind: "text", Text: "gateway", Grow: 1},
				{Id: "/tbl/r1/b", Kind: "text", Text: "18ms"},
			}},
		}},
	}}

	m := newModel(config.Default(), "")
	type ev struct{ node, kind, value string }
	var events []ev
	form := blockview.NewForm()
	p := ggui.ProbeBuilder(func() ggui.Widget {
		form.Redraw()
		v := blockview.NewTreeView(guiBlockHost{m: m}, "plugin:acme-tools/inspector", "", form, tree)
		v.SetOnEvent(func(_, node, kind, value string, _ map[string]string) {
			events = append(events, ev{node, kind, value})
		})
		return v.Node(tree, false)
	}, ggui.Sz(560, 1800))
	defer p.Close()
	for range 3 {
		p.Frame()
	}

	sem := p.Semantics().String()
	for _, want := range []string{
		"Deploy Overview", "sha256:abcdef", "Synced just now",
		"Heads up", "Canary rollout active",
		"Metrics", "Latency", "42 ms",
		"Nothing queued", "All background jobs finished",
		"old.go", "new.go", "x := 2",
		"fast", "safe", "Workers",
		"LeftSide", "RightSide",
		"Summary", "Events", "65%",
		"go", "Service", "gateway",
	} {
		if !strings.Contains(sem, want) {
			t.Errorf("rendered tree missing %q in:\n%s", want, sem)
		}
	}

	// Clicking a sortable table column header emits a change event toggling sort direction.
	if btn, ok := p.Semantics().Find(ggui.RoleButton, "Sort by Service"); ok {
		p.Click(ggui.Pt(btn.Rect.Origin.X+btn.Rect.Size.W/2, btn.Rect.Origin.Y+btn.Rect.Size.H/2))
		p.Frame()
		foundSort := false
		for _, e := range events {
			if e.node == "/tbl" && e.kind == protocol.UiChange && e.value == "Service" {
				foundSort = true
			}
		}
		if !foundSort {
			t.Errorf("clicking Service header did not fire sort event; got %+v", events)
		}
	} else {
		t.Errorf("sortable table header button 'Sort by Service' not found in semantics")
	}
}

func TestWorkspaceCenterViewAndSpaceWindowCrossfade(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.setPlugins([]*protocol.PluginInfo{sidebarAndTabPlugin(protocol.PluginRunning)})

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return workspaceCenterView(m)
	}, ggui.Sz(900, 600))
	defer p.Close()
	for range 2 {
		p.Frame()
	}

	m.openSidebarPage("plugin:acme-tools/explorer")
	p.Frame()
	// Mid-crossfade both views may still be mounted briefly, then after switchDuration Explorer settles.
	p.Advance(switchDuration / 2)
	p.Advance(switchDuration)
	if got := signal.Peek(m.chrome.SidebarPage); got != "plugin:acme-tools/explorer" {
		t.Fatalf("SidebarPage = %q, want plugin:acme-tools/explorer", got)
	}
	m.clearSidebarPage()
	p.Advance(switchDuration + 10*time.Millisecond)
	if got := signal.Peek(m.chrome.SidebarPage); got != "" {
		t.Fatalf("SidebarPage after clear = %q, want empty", got)
	}

	sw := m.openSpaceWindow(allSpaceID)
	if sw == nil {
		t.Fatal("openSpaceWindow returned nil")
	}
	pSpace := ggui.ProbeBuilder(func() ggui.Widget {
		return spaceWindowView(m, sw)
	}, ggui.Sz(900, 600))
	defer pSpace.Close()
	pSpace.Frame()
	signal.Set(sw.sidebarPage, "plugin:acme-tools/explorer")
	pSpace.Advance(switchDuration + 10*time.Millisecond)
	signal.Set(sw.sidebarPage, "")
	pSpace.Advance(switchDuration + 10*time.Millisecond)
}

// asidePlugin is a plugin whose sidebar view names a second block as its
// aside.
func asidePlugin() *protocol.PluginInfo {
	return &protocol.PluginInfo{
		Id:        "fleet",
		Version:   "1.0.0",
		Publisher: "acme",
		State:     protocol.PluginRunning,
		Blocks: []*protocol.PluginBlock{
			{Name: "plugin:fleet/map", Title: "Fleet Map", Icon: "network", Slots: []string{"sidebar"}, Aside: "plugin:fleet/detail"},
			{Name: "plugin:fleet/detail", Title: "Fleet Detail", Icon: "panel-right", Slots: []string{"right"}},
		},
	}
}

// While a sidebar view with an aside is open, the window's right panel
// shows the aside in place of what it holds, at the panel's own width and
// under its own toggle; closing the view gives the panel back as it was.
func TestASidebarViewsAsideStandsInTheRightPanel(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m, p := windowProbe(t, windowView, func(m *model) {
		m.setPlugins([]*protocol.PluginInfo{asidePlugin(), sidebarAndTabPlugin(protocol.PluginRunning)})
		signal.Set(m.chrome.DetailTab, gitTab)
	})
	settle := func() {
		for range 3 {
			p.Frame()
		}
	}
	own := findNode(t, p, ggui.RoleButton, "Files")
	if _, ok := p.Semantics().Find(ggui.RoleText, "Fleet Detail"); ok {
		t.Fatalf("the aside is drawn with its view closed:\n%s", p.Semantics().String())
	}
	if !signal.Untrack(func() bool { return m.blockShown(gitTab) }) {
		t.Fatal("the panel's own tab is not shown to begin with")
	}

	m.openSidebarPage("plugin:fleet/map")
	settle()
	aside := findNode(t, p, ggui.RoleText, "Fleet Detail")
	if _, ok := p.Semantics().Find(ggui.RoleButton, "Files"); ok {
		t.Fatalf("the panel's own tabs are drawn under the aside:\n%s", p.Semantics().String())
	}
	if aside.Origin.X < own.Origin.X-1 || aside.Origin.X > own.Origin.X+signal.Peek(m.chrome.DetailsWidth) {
		t.Fatalf("the aside is at %v, the right panel's tabs having been at %v", aside, own)
	}
	if signal.Untrack(func() bool { return m.blockShown(gitTab) }) {
		t.Fatal("a tab under the aside counts as shown")
	}

	// The panel is still the user's to close.
	signal.Set(m.chrome.DetailsOpen, false)
	settle()
	if _, ok := p.Semantics().Find(ggui.RoleText, "Fleet Detail"); ok {
		t.Fatalf("the aside is drawn with the right panel closed:\n%s", p.Semantics().String())
	}
	signal.Set(m.chrome.DetailsOpen, true)
	settle()
	findNode(t, p, ggui.RoleText, "Fleet Detail")

	// A view without an aside leaves the panel alone, and so does none.
	m.openSidebarPage("plugin:acme-tools/explorer")
	settle()
	findNode(t, p, ggui.RoleButton, "Files")
	m.openSidebarPage("plugin:fleet/map")
	settle()
	m.clearSidebarPage()
	settle()
	if back := findNode(t, p, ggui.RoleButton, "Files"); back != own {
		t.Fatalf("the panel's tabs came back at %v, having been at %v", back, own)
	}
	if signal.Peek(m.chrome.DetailTab) != gitTab || !signal.Untrack(func() bool { return m.blockShown(gitTab) }) {
		t.Fatalf("the panel came back on %q", signal.Peek(m.chrome.DetailTab))
	}
}

// A window with no right panel for the aside to stand in shows it in a
// column of the view itself: a layout that has none, and a Space window.
func TestASidebarViewsAsideWithoutARightPanel(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	withAside := func(m *model) {
		m.setPlugins([]*protocol.PluginInfo{asidePlugin()})
		m.openSidebarPage("plugin:fleet/map")
	}
	_, p := windowProbe(t, windowView, func(m *model) {
		withLayout(t, `{"version":1,"root":{"id":"window","row":[
			{"id":"sidebar","block":"mako.sidebar","size":272,"collapsible":true},
			{"id":"workspace","column":[{"id":"header","block":"mako.header"},{"panes":"main","grow":1}],"grow":1}]}}`)(m)
		withAside(m)
	})
	if at := findNode(t, p, ggui.RoleText, "Fleet Detail"); at.Origin.X < 1280-asideColumnWidth-1 {
		t.Fatalf("the aside is at %v, not in a column at the view's right", at)
	}

	m := newModel(config.Default(), "")
	withAside(m)
	pg, ok := findSidebarPage(sidebarPluginBlocks(signal.Peek(m.plugins.List)), "plugin:fleet/map")
	if !ok {
		t.Fatal("the view is not a sidebar page")
	}
	sw := &spaceWindowState{}
	ps := ggui.ProbeBuilder(func() ggui.Widget { return mainPluginPageViewIn(m, pg, sw) }, ggui.Sz(900, 600))
	defer ps.Close()
	for range 3 {
		ps.Frame()
	}
	if at := findNode(t, ps, ggui.RoleText, "Fleet Detail"); at.Origin.X < 900-asideColumnWidth-1 {
		t.Fatalf("a Space window draws the aside at %v, not in a column at the view's right", at)
	}
}
