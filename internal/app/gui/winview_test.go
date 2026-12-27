package gui

import (
	"fmt"
	"image/color"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
)

// oldWindowMain is the window's main area as view.go built it before the
// layout document, kept to hold the default document to it.
func oldWindowMain(m *model) ggui.Widget {
	tabs := []string{filesTab, agentsTab, gitTab}
	tab := ggui.Map(m.chrome.DetailTab, func(s string) int { return slices.Index(tabs, s) })
	details := func() ggui.Widget {
		pages := []ggui.Widget{filesPanel(m), projectAgentsPanel(m), makoViews[gitTab].Build(m, nil, blockPlace{Solo: false}).Body}
		return widget.Box(widget.Column(
			panelTabs(tab, func(i int) { signal.Set(m.chrome.DetailTab, tabs[i]) }, T("Files"), T("Agents"), T("Source Control")),
			hline(),
			widget.Expanded(ggui.Remount(tab, func(_ ggui.Build, i int) ggui.Widget { return pages[min(max(i, 0), len(pages)-1)] })),
		).Stretch()).Fill(skin.Surface0)
	}
	panelEdge := widget.Pointer(widget.Box(widget.Row(vline(), widget.Spacer()).Stretch()).Width(panelEdgeWidth).Fill(skin.Surface0)).
		Cursor(ggui.CursorShapeEWResize)
	return widget.Row(
		surface.Widget(newDrawer(ggui.Component(func(ggui.Build) ggui.Widget {
			tint := spaceTint(m)
			line := widget.Row(widget.Spacer(), vline()).Stretch()
			edge := ggui.View(tint, func(c color.NRGBA) ggui.Widget {
				return widget.Box(line).Width(panelEdgeWidth).Fill(skin.Sidebar).Gradient(spaceWash(c))
			})
			return widget.Row(widget.Expanded(sidebarIn(m, tint)), widget.Pointer(edge).Cursor(ggui.CursorShapeEWResize)).Stretch()
		}), m.chrome.SidebarOpen, ggui.Map(m.chrome.SidebarWidth, func(w float64) float64 { return w + panelEdgeWidth }), false)),
		widget.Expanded(widget.Box(widget.Column(workspaceHeader(m), hline(), widget.Expanded(layoutView(m))).Stretch()).Fill(skin.Surface0)),
		surface.Widget(newDrawer(widget.Row(panelEdge, widget.Expanded(details())).Stretch(), m.chrome.DetailsOpen,
			ggui.Map(m.chrome.DetailsWidth, func(w float64) float64 { return w + panelEdgeWidth }), true)),
	).Stretch()
}

// windowProbe draws the main area of a window of its own, with no daemon,
// as main builds it, after setting it up as change says.
func windowProbe(t *testing.T, main func(*model) ggui.Widget, change func(*model)) (*model, *ggui.Probe) {
	t.Helper()
	i18n.Set("en")
	m := newModel(config.Default(), "")
	if change != nil {
		change(m)
	}
	p := ggui.ProbeBuilder(func() ggui.Widget {
		watchForge(m)
		return ggui.Provide(ggui.ReducedMotionKey, true, main(m))
	}, ggui.Sz(1280, 800))
	t.Cleanup(p.Close)
	for range 3 {
		p.Frame()
	}
	return m, p
}

// drawn is what a probe drew, as far as a test without a screen can read
// it: the tree of what it shows, and every region painted to take input,
// with where it is. The pixels themselves are compared by rendering the
// window with mako-gui -render-dir before and after a change.
func drawn(p *ggui.Probe) string {
	var b strings.Builder
	for line := range strings.SplitSeq(p.Semantics().String(), "\n") {
		if strings.TrimSpace(line) == `menu "Context menu" collapsed` {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	for _, f := range p.FindAll("") {
		if f.Role == ggui.RoleMenu && f.Label == "Context menu" {
			continue
		}
		fmt.Fprintf(&b, "%s %q %v\n", f.Role, f.Label, f.Rect)
	}
	return b.String()
}

// The default document draws the window as it was drawn before there was
// a document, as far as drawn tells: as it starts, with the panels
// resized, another tab shown, and the panels closed.
func TestTheDefaultDocumentDrawsTheWindowAsBefore(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	for _, c := range []struct {
		name   string
		change func(*model)
	}{
		{"as it starts", nil},
		{"resized", func(m *model) { signal.Set(m.chrome.SidebarWidth, 321); signal.Set(m.chrome.DetailsWidth, 440) }},
		{"the git tab", func(m *model) { signal.Set(m.chrome.DetailTab, gitTab) }},
		{"closed", func(m *model) { signal.Set(m.chrome.SidebarOpen, false); signal.Set(m.chrome.DetailsOpen, false) }},
	} {
		_, before := windowProbe(t, oldWindowMain, c.change)
		_, after := windowProbe(t, windowView, c.change)
		if a, b := drawn(before), drawn(after); a != b {
			t.Errorf("%s: drawn\n%s\nwhere before it was\n%s", c.name, b, a)
		}
	}
}

// withLayout has the window draw src, as the document of the space shown.
func withLayout(t *testing.T, src string) func(*model) {
	t.Helper()
	if _, err := layoutdoc.Parse([]byte(src), builtinBlocks()); err != nil {
		t.Fatal(err)
	}
	return func(m *model) {
		m.setWindowLayout(layoutdoc.DefaultName, []byte(src))
		m.showWindowLayout(winSource{body: src})
	}
}

func findNode(t *testing.T, p *ggui.Probe, role ggui.Role, label string) ggui.Rect {
	t.Helper()
	n, ok := p.Semantics().Find(role, label)
	if !ok {
		t.Fatalf("no %v %q:\n%s", role, label, p.Semantics().String())
	}
	return n.Rect
}

// A document with the right panel left of the panes draws it there, its
// edge on the side toward the panes.
func TestARightPanelMovedLeftIsDrawnThere(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	_, p := windowProbe(t, windowView, withLayout(t, `{"version":1,"root":{"id":"window","row":[
		{"id":"sidebar","block":"mako.sidebar","size":272,"collapsible":true},
		{"id":"details","stack":["mako.files","mako.git"],"size":320,"collapsible":true},
		{"id":"workspace","column":[{"id":"header","block":"mako.header"},{"panes":"main","grow":1}],"grow":1}]}}`))
	files := findNode(t, p, ggui.RoleButton, "Files")
	toggle := findNode(t, p, ggui.RoleButton, "Toggle sidebar")
	if files.Origin.X < 272 || files.Origin.X > 272+20 || toggle.Origin.X < 272+320 {
		t.Fatalf("files' tab at %v, the header's toggle at %v", files, toggle)
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, "Agents"); ok {
		t.Fatal("a tab the document left out is drawn")
	}
}

// A block moved from the right panel to the foot of the workspace is drawn
// there, and shown and polled as the panel's tab was: revealing it opens
// it.
func TestABlockMovedUnderThePanesIsDrawnThere(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m, p := windowProbe(t, windowView, withLayout(t, `{"version":1,"root":{"id":"window","row":[
		{"id":"sidebar","block":"mako.sidebar","size":272,"collapsible":true},
		{"id":"workspace","column":[
			{"id":"header","block":"mako.header"},
			{"panes":"main","grow":1},
			{"id":"bottom","block":"mako.git","size":200,"collapsible":true}],"grow":1},
		{"id":"details","stack":["mako.files","mako.agents"],"size":320,"collapsible":true}]}}`))
	git := findNode(t, p, ggui.RoleText, "Open a session to see its changes.")
	if git.Origin.Y < 800-200 || git.Origin.X < 272 || git.Origin.X > 1280-324 {
		t.Fatalf("the git block at %v", git)
	}
	if !signal.Untrack(func() bool { return m.blockShown(gitTab) }) || signal.Untrack(func() bool { return m.blockShown(agentsTab) }) {
		t.Fatal("the git block is not shown, or the agents' is")
	}
	bottom := m.nodeState(m.layout.peekWinDoc().Node("bottom"))
	signal.Set(bottom.open, false)
	signal.Set(m.chrome.DetailsOpen, false)
	if signal.Untrack(func() bool { return m.blockShown(gitTab) }) {
		t.Fatal("the git block is shown closed")
	}
	m.revealBlock(gitTab)
	if !signal.Peek(bottom.open) || signal.Peek(m.chrome.DetailsOpen) {
		t.Fatal("revealing the git block opened the wrong panel")
	}
}

// A block the registry does not hold is drawn as missing, in its place,
// and named on its tab.
func TestABlockNotRegisteredIsDrawnMissing(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	_, p := windowProbe(t, windowView, withLayout(t, `{"version":1,"root":{"id":"window","row":[
		{"id":"workspace","column":[{"panes":"main","grow":1},{"id":"ci","block":"plugin:ci-status/ci","size":150}],"grow":1},
		{"id":"details","stack":["mako.files","plugin:notes/board"],"size":320,"active":1}]}}`))
	if n := strings.Count(p.Semantics().String(), `text "Missing block"`); n != 2 {
		t.Fatalf("%d blocks drawn missing, want 2:\n%s", n, p.Semantics().String())
	}
	findNode(t, p, ggui.RoleText, "plugin:ci-status/ci")
	findNode(t, p, ggui.RoleButton, "plugin:notes/board")
}

// The default document's right panel is shown, and its tabs picked, as the
// model's own state of it says, as before there was a document.
func TestTheRightPanelFollowsTheModelsState(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	if signal.Peek(m.chrome.DetailTab) != filesTab {
		t.Fatalf("the panel starts on %q", signal.Peek(m.chrome.DetailTab))
	}
	for _, open := range []bool{true, false} {
		for _, tab := range []string{filesTab, gitTab, agentsTab} {
			signal.Set(m.chrome.DetailsOpen, open)
			signal.Set(m.chrome.DetailTab, tab)
			for _, b := range []string{filesTab, gitTab, agentsTab} {
				got := signal.Untrack(func() bool { return m.blockShown(b) })
				if want := open && tab == b; got != want {
					t.Errorf("open %v on %s: %s shown %v", open, tab, b, got)
				}
			}
		}
	}
	signal.Set(m.chrome.DetailsOpen, false)
	m.revealBlock(agentsTab)
	if !signal.Peek(m.chrome.DetailsOpen) || signal.Peek(m.chrome.DetailTab) != agentsTab {
		t.Fatal("revealing the agents' tab did not open the panel on it")
	}
}

func TestSwapSidebars(t *testing.T) {
	t.Run("shallow clone swaps left and right without mutating original", func(t *testing.T) {
		orig := layoutdoc.Default()
		origSidebar := orig.Root.Children[0]
		origWorkspace := orig.Root.Children[1]
		origDetails := orig.Root.Children[2]

		swapped := swapSidebars(orig)
		if swapped == orig {
			t.Fatal("expected a shallow-cloned Doc, got original pointer")
		}
		if swapped.Root == orig.Root {
			t.Fatal("expected a shallow-cloned Root node, got original pointer")
		}
		if swapped.Version != orig.Version || swapped.Compact != orig.Compact {
			t.Fatalf("metadata not preserved: got version=%d compact=%v", swapped.Version, swapped.Compact)
		}
		if len(swapped.Root.Children) != 3 {
			t.Fatalf("got %d children, want 3", len(swapped.Root.Children))
		}
		if swapped.Root.Children[0] != origDetails || swapped.Root.Children[1] != origWorkspace || swapped.Root.Children[2] != origSidebar {
			t.Fatalf("swapped order = [%s, %s, %s], want [%s, %s, %s] (sharing child pointers)",
				swapped.Root.Children[0].ID, swapped.Root.Children[1].ID, swapped.Root.Children[2].ID,
				origDetails.ID, origWorkspace.ID, origSidebar.ID)
		}
		// Original WinDoc must not be mutated.
		if orig.Root.Children[0] != origSidebar || orig.Root.Children[1] != origWorkspace || orig.Root.Children[2] != origDetails {
			t.Fatal("original doc children were mutated")
		}
		// Round-trip restores the original order and child pointers.
		roundTrip := swapSidebars(swapped)
		if roundTrip.Root.Children[0] != origSidebar || roundTrip.Root.Children[1] != origWorkspace || roundTrip.Root.Children[2] != origDetails {
			t.Fatalf("round-trip order = [%s, %s, %s], want [%s, %s, %s]",
				roundTrip.Root.Children[0].ID, roundTrip.Root.Children[1].ID, roundTrip.Root.Children[2].ID,
				origSidebar.ID, origWorkspace.ID, origDetails.ID)
		}
	})

	t.Run("edge cases return document unchanged", func(t *testing.T) {
		if got := swapSidebars(nil); got != nil {
			t.Fatalf("swapSidebars(nil) = %v, want nil", got)
		}
		cases := []struct {
			name string
			doc  *layoutdoc.Doc
		}{
			{"nil root", &layoutdoc.Doc{Version: 1}},
			{"column root", &layoutdoc.Doc{Version: 1, Root: &layoutdoc.Node{
				Kind: layoutdoc.KindColumn,
				ID:   "window",
				Children: []*layoutdoc.Node{
					{Kind: layoutdoc.KindBlock, ID: layoutdoc.SidebarNode, Block: layoutdoc.BlockSidebar, Size: 272},
					{Kind: layoutdoc.KindStack, ID: layoutdoc.DetailsNode, Size: 320},
				},
			}}},
			{"only sidebar", &layoutdoc.Doc{Version: 1, Root: &layoutdoc.Node{
				Kind: layoutdoc.KindRow,
				ID:   "window",
				Children: []*layoutdoc.Node{
					{Kind: layoutdoc.KindBlock, ID: layoutdoc.SidebarNode, Block: layoutdoc.BlockSidebar, Size: 272},
					{Kind: layoutdoc.KindPanes, ID: layoutdoc.MainPanes, Panes: layoutdoc.MainPanes, Grow: 1},
				},
			}}},
			{"only details", &layoutdoc.Doc{Version: 1, Root: &layoutdoc.Node{
				Kind: layoutdoc.KindRow,
				ID:   "window",
				Children: []*layoutdoc.Node{
					{Kind: layoutdoc.KindPanes, ID: layoutdoc.MainPanes, Panes: layoutdoc.MainPanes, Grow: 1},
					{Kind: layoutdoc.KindStack, ID: layoutdoc.DetailsNode, Size: 320},
				},
			}}},
			{"missing both sidebars", &layoutdoc.Doc{Version: 1, Root: &layoutdoc.Node{
				Kind: layoutdoc.KindRow,
				ID:   "window",
				Children: []*layoutdoc.Node{
					{Kind: layoutdoc.KindPanes, ID: layoutdoc.MainPanes, Panes: layoutdoc.MainPanes, Grow: 1},
				},
			}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := swapSidebars(tc.doc); got != tc.doc {
					t.Fatalf("expected original doc pointer back unchanged, got new doc")
				}
			})
		}
	})

	t.Run("ShownDoc stays stable on unrelated pref writes and preserves WinDoc", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		m := newModel(config.Default(), "")
		orig := m.layout.peekWinDoc()
		if got := signal.Peek(m.layout.ShownDoc); got != orig {
			t.Fatal("unswapped ShownDoc should be the WinDoc pointer itself")
		}
		signal.Update(m.Prefs, func(p prefs) prefs { p.SwapSidebars = true; return p })
		swapped := signal.Peek(m.layout.ShownDoc)
		if swapped == orig {
			t.Fatal("swapped ShownDoc should differ from WinDoc")
		}
		if m.layout.peekWinDoc() != orig || orig.Root.Children[0].ID != layoutdoc.SidebarNode || orig.Root.Children[2].ID != layoutdoc.DetailsNode {
			t.Fatal("enabling SwapSidebars mutated WinDoc")
		}
		// Unrelated pref change must not remount windowView with a fresh Doc pointer.
		signal.Update(m.Prefs, func(p prefs) prefs { p.PaneGlow = !p.PaneGlow; return p })
		if got := signal.Peek(m.layout.ShownDoc); got != swapped {
			t.Fatal("unrelated pref change produced a new ShownDoc pointer")
		}
		// Toggling back off returns the exact WinDoc pointer.
		signal.Update(m.Prefs, func(p prefs) prefs { p.SwapSidebars = false; return p })
		if got := signal.Peek(m.layout.ShownDoc); got != orig {
			t.Fatal("disabling SwapSidebars did not restore WinDoc pointer")
		}
	})
}

func TestSwappingTheSidebarsDrawsThemInEachOthersPlaces(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m, p := windowProbe(t, windowView, nil)

	// Default: sidebar on the left, details on the right, toggles in order.
	settingsBefore := findNode(t, p, ggui.RoleButton, "Settings")
	filesBefore := findNode(t, p, ggui.RoleButton, "Files")
	toggleSidebarBefore := findNode(t, p, ggui.RoleButton, "Toggle sidebar")
	toggleDetailsBefore := findNode(t, p, ggui.RoleButton, "Toggle details")

	if settingsBefore.Origin.X >= sidebarWidth {
		t.Fatalf("unswapped sidebar Settings button at %v, expected left edge (< %d)", settingsBefore, sidebarWidth)
	}
	if filesBefore.Origin.X <= 1280-detailsWidth-panelEdgeWidth {
		t.Fatalf("unswapped details Files tab at %v, expected right edge (> %d)", filesBefore, 1280-detailsWidth-panelEdgeWidth)
	}
	if toggleSidebarBefore.Origin.X >= toggleDetailsBefore.Origin.X {
		t.Fatalf("unswapped header toggles out of order: sidebar=%v details=%v", toggleSidebarBefore, toggleDetailsBefore)
	}

	// Swap sidebars on: details moves to left edge, sidebar moves to right edge.
	signal.Update(m.Prefs, func(p prefs) prefs { p.SwapSidebars = true; return p })
	for range 3 {
		p.Frame()
	}

	settingsSwapped := findNode(t, p, ggui.RoleButton, "Settings")
	filesSwapped := findNode(t, p, ggui.RoleButton, "Files")
	toggleSidebarSwapped := findNode(t, p, ggui.RoleButton, "Toggle sidebar")
	toggleDetailsSwapped := findNode(t, p, ggui.RoleButton, "Toggle details")

	if filesSwapped.Origin.X >= detailsWidth {
		t.Fatalf("swapped details Files tab at %v, expected left edge (< %d)", filesSwapped, detailsWidth)
	}
	if settingsSwapped.Origin.X <= 1280-sidebarWidth-panelEdgeWidth {
		t.Fatalf("swapped sidebar Settings button at %v, expected right edge (> %d)", settingsSwapped, 1280-sidebarWidth-panelEdgeWidth)
	}
	if toggleDetailsSwapped.Origin.X >= toggleSidebarSwapped.Origin.X {
		t.Fatalf("swapped header toggles did not swap: details=%v sidebar=%v", toggleDetailsSwapped, toggleSidebarSwapped)
	}
	// Canonical WinDoc order stays untouched.
	win := m.layout.peekWinDoc()
	if win.Root.Children[0].ID != layoutdoc.SidebarNode || win.Root.Children[2].ID != layoutdoc.DetailsNode {
		t.Fatalf("WinDoc order mutated while swapped: [%s, ..., %s]", win.Root.Children[0].ID, win.Root.Children[2].ID)
	}

	// Closing the leading (details) panel hides Files while keeping sidebar on the right.
	signal.Set(m.chrome.DetailsOpen, false)
	for range 3 {
		p.Frame()
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, "Files"); ok {
		t.Fatal("closing details panel while swapped left Files tab visible")
	}
	if settingsClosed := findNode(t, p, ggui.RoleButton, "Settings"); settingsClosed.Origin.X <= 1280-sidebarWidth-panelEdgeWidth {
		t.Fatalf("sidebar moved off right edge when details closed: %v", settingsClosed)
	}
	signal.Set(m.chrome.DetailsOpen, true)

	// Swap sidebars back off: both panels return to their original places.
	signal.Update(m.Prefs, func(p prefs) prefs { p.SwapSidebars = false; return p })
	for range 3 {
		p.Frame()
	}
	settingsAfter := findNode(t, p, ggui.RoleButton, "Settings")
	filesAfter := findNode(t, p, ggui.RoleButton, "Files")
	if settingsAfter.Origin.X != settingsBefore.Origin.X || filesAfter.Origin.X != filesBefore.Origin.X {
		t.Fatalf("unswapping did not restore positions: settings %v -> %v, files %v -> %v",
			settingsBefore, settingsAfter, filesBefore, filesAfter)
	}
}

func TestUnderTitlebarIncludesDividerWhenRoomPositive(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	room := ggui.State[float64](trafficLightsRoom)
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return underTitlebarRoom(m, room, widget.Box(widget.Text("Panel body")).Fill(skin.Surface0))
	}, ggui.Sz(320, 400))
	defer p.Close()
	for range 2 {
		p.Frame()
	}
	bodyWithRoom := findNode(t, p, ggui.RoleText, "Panel body")
	if bodyWithRoom.Origin.Y < headerHeight+1 {
		t.Fatalf("panel body Y=%v with titlebar room, want >= %d (headerHeight + hline)", bodyWithRoom.Origin.Y, headerHeight+1)
	}

	signal.Set(room, 0)
	for range 2 {
		p.Frame()
	}
	bodyNoRoom := findNode(t, p, ggui.RoleText, "Panel body")
	if bodyNoRoom.Origin.Y != 0 {
		t.Fatalf("panel body Y=%v without titlebar room, want 0", bodyNoRoom.Origin.Y)
	}
}

func TestCompactWorkspaceSwitchesPanelsAndRestoresWidths(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m, p := windowProbe(t, windowView, nil)
	resize := func(w float64) {
		p.Resize(ggui.Sz(w, 480))
		for range 3 {
			p.Frame()
		}
	}
	visible := func(label string, want bool) {
		t.Helper()
		if _, ok := p.FindRole(ggui.RoleButton, label); ok != want {
			t.Fatalf("%s visible = %v, want %v", label, ok, want)
		}
	}
	before := findNode(t, p, ggui.RoleButton, "Files")
	m.openNew("", "")
	resize(720)
	visible("Settings", true)
	visible("Files", false)
	m.chrome.toggleDetails()
	resize(720)
	visible("Settings", false)
	visible("Files", true)
	files := findNode(t, p, ggui.RoleButton, "Files")
	start := findNode(t, p, ggui.RoleButton, "Start session")
	if start.Size.W < 28 || start.Origin.X+start.Size.W > files.Origin.X {
		t.Fatalf("start button %v beside Files %v", start, files)
	}
	m.chrome.toggleSidebar()
	resize(720)
	visible("Settings", true)
	visible("Files", false)
	m.revealBlock(layoutdoc.BlockFiles)
	resize(720)
	visible("Files", true)
	resize(1280)
	visible("Settings", true)
	if got := findNode(t, p, ggui.RoleButton, "Files"); got != before {
		t.Fatalf("Files moved on restore: %v -> %v", before, got)
	}
}

func TestVerticalSplitResizeBoundsAndWindowShrink(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")

	splitLayout := `{"version":1,"root":{"id":"window","row":[
		{"id":"workspace","column":[{"panes":"main","grow":1}],"grow":1},
		{"id":"details","column":[
			{"id":"details-top","stack":["mako.files"],"grow":1},
			{"id":"details-bottom","stack":["mako.agents"],"size":250}
		],"size":360,"collapsible":true}]}}`

	m, p := windowProbe(t, windowView, func(m *model) {
		withLayout(t, splitLayout)(m)
	})
	p.Resize(ggui.Sz(1280, 600))
	for range 3 {
		p.Frame()
	}

	bottomNode := m.layout.peekWinDoc().Node("details-bottom")
	bottomState := m.nodeState(bottomNode)
	if got := signal.Peek(bottomState.size); got != 250 {
		t.Fatalf("initial bottom size = %v, want 250", got)
	}

	// Grab the horizontal resize edge of details-bottom (sits right above its 250px body).
	edgeX := 1280.0 - 180.0
	edgeY := 600.0 - 250.0 - panelEdgeWidth/2
	p.Press(ggui.Pt(edgeX, edgeY))
	// Drag far past the top of the window to test upper bound clamping.
	p.Move(ggui.Pt(edgeX, -500))
	p.Release(ggui.Pt(edgeX, -500))
	for range 3 {
		p.Frame()
	}

	wantMax := 600.0 - minPanelSize - panelEdgeWidth
	if got := signal.Peek(bottomState.size); got != wantMax {
		t.Fatalf("clamped bottom size = %v, want %v (must leave minPanelSize for top stack)", got, wantMax)
	}
	if kept := signal.Peek(m.Prefs).LayoutSizes["details-bottom"]; kept != wantMax {
		t.Fatalf("saved LayoutSizes[details-bottom] = %v, want %v", kept, wantMax)
	}
	// Top stack's solo dock header remains visible above the divider.
	filesTitle := findNode(t, p, ggui.RoleText, "Files")
	if filesTitle.Origin.Y < 0 || filesTitle.Origin.Y >= minPanelSize {
		t.Fatalf("top stack Files title at Y=%v after max drag, expected inside [0, %v)", filesTitle.Origin.Y, minPanelSize)
	}

	// Shrinking the window below the saved height clamps the rendered drawer so
	// details-top retains minPanelSize without clobbering the saved preference.
	p.Resize(ggui.Sz(1280, 260))
	for range 3 {
		p.Frame()
	}
	agentsTitle := findNode(t, p, ggui.RoleText, "Agents")
	if agentsTitle.Origin.Y < minPanelSize {
		t.Fatalf("shrunk window crushed top stack: Agents title at Y=%v, want >= %v", agentsTitle.Origin.Y, minPanelSize)
	}
	if kept := signal.Peek(m.Prefs).LayoutSizes["details-bottom"]; kept != wantMax {
		t.Fatalf("window shrink overwrote saved LayoutSizes[details-bottom] to %v, want %v", kept, wantMax)
	}

	// Pressing and holding the constrained divider across frames without moving
	// must NOT mutate or overwrite the saved size (ggui sends zero-move PointerDrag).
	shrunkEdgeY := agentsTitle.Origin.Y - panelEdgeWidth/2
	p.Press(ggui.Pt(edgeX, shrunkEdgeY))
	for range 3 {
		p.Frame()
	}
	p.Release(ggui.Pt(edgeX, shrunkEdgeY))
	p.Frame()
	if kept := signal.Peek(m.Prefs).LayoutSizes["details-bottom"]; kept != wantMax {
		t.Fatalf("zero-move hold on constrained divider overwrote saved size to %v, want %v", kept, wantMax)
	}
}

func TestVerticalThreeWayConstrainedResizeNoJump(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")

	threeWay := `{"version":1,"root":{"id":"window","row":[
		{"id":"workspace","column":[{"panes":"main","grow":1}],"grow":1},
		{"id":"details","column":[
			{"id":"details-top","stack":["mako.files"],"grow":1},
			{"id":"details-mid","stack":["mako.git"],"size":300},
			{"id":"details-bottom","stack":["mako.agents"],"size":300}
		],"size":360,"collapsible":true}]}}`

	m, p := windowProbe(t, windowView, func(m *model) {
		withLayout(t, threeWay)(m)
	})
	// Height 484 leaves 484 - 80 = 404px for both 304px drawers -> each capped to 202px (body 198px).
	p.Resize(ggui.Sz(1280, 484))
	for range 3 {
		p.Frame()
	}
	agentsBefore := findNode(t, p, ggui.RoleText, "Agents")
	// Bottom drawer starts at 484 - 202 = 282, plus 4px edge, plus vertical centering in headerHeight (~297).
	if agentsBefore.Origin.Y < 286 || agentsBefore.Origin.Y > 310 {
		t.Fatalf("unexpected initial constrained Agents Y=%v (expected inside bottom solo header ~297)", agentsBefore.Origin.Y)
	}

	// Drag details-bottom's divider down by 10px: bottom should shrink by ~10px
	// without jumping proportionally, and dragging back up 10px should restore it.
	edgeX := 1280.0 - 180.0
	edgeY := 484.0 - 202.0 + panelEdgeWidth/2
	p.Press(ggui.Pt(edgeX, edgeY))
	p.Move(ggui.Pt(edgeX, edgeY+10))
	for range 2 {
		p.Frame()
	}
	agentsShrunk := findNode(t, p, ggui.RoleText, "Agents")
	delta := agentsShrunk.Origin.Y - agentsBefore.Origin.Y
	if delta < 8 || delta > 12 {
		t.Fatalf("constrained 3-way drag jumped: Agents Y moved by %v (from %v to %v), want ~10px",
			delta, agentsBefore.Origin.Y, agentsShrunk.Origin.Y)
	}

	p.Move(ggui.Pt(edgeX, edgeY))
	p.Release(ggui.Pt(edgeX, edgeY))
	for range 2 {
		p.Frame()
	}
	agentsRestored := findNode(t, p, ggui.RoleText, "Agents")
	if diff := agentsRestored.Origin.Y - agentsBefore.Origin.Y; diff < -2 || diff > 2 {
		t.Fatalf("dragging back did not restore position: %v vs %v", agentsRestored.Origin.Y, agentsBefore.Origin.Y)
	}
	_ = m
}

func TestClosingCappedVerticalDrawerDoesNotExpand(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")

	collapsibleSplit := `{"version":1,"root":{"id":"window","row":[
		{"id":"workspace","column":[{"panes":"main","grow":1}],"grow":1},
		{"id":"details","column":[
			{"id":"details-top","stack":["mako.files"],"grow":1},
			{"id":"details-bottom","stack":["mako.agents"],"size":500,"collapsible":true}
		],"size":360,"collapsible":true}]}}`

	m, p := windowProbe(t, windowView, func(m *model) {
		withLayout(t, collapsibleSplit)(m)
	})
	p.Resize(ggui.Sz(1280, 260))
	for range 3 {
		p.Frame()
	}
	agentsOpen := findNode(t, p, ggui.RoleText, "Agents")
	if agentsOpen.Origin.Y < minPanelSize {
		t.Fatalf("open capped drawer crushed top stack: Agents Y=%v", agentsOpen.Origin.Y)
	}

	// Start closing the capped vertical drawer: it must never expand above
	// minPanelSize (crushing details-top) while animating shut.
	bottomState := m.nodeState(m.layout.peekWinDoc().Node("details-bottom"))
	signal.Set(bottomState.open, false)
	for range 5 {
		p.Frame()
		if n, ok := p.Semantics().Find(ggui.RoleText, "Agents"); ok {
			if n.Rect.Origin.Y < minPanelSize {
				t.Fatalf("closing capped drawer expanded into top stack: Agents Y=%v, want >= %v", n.Rect.Origin.Y, minPanelSize)
			}
		}
	}
}
