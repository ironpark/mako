package gui

import (
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestStackTabReorderAndVerticalSplitAndMerge(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	dispose := testScope(func() { followWindowLayout(m) })
	t.Cleanup(dispose)

	// Start with default details stack: [mako.files, mako.git, mako.agents].
	doc := m.layout.peekWinDoc()
	det := doc.Node(layoutdoc.DetailsNode)
	if det == nil || det.Kind != layoutdoc.KindStack || len(det.Children) != 3 {
		t.Fatalf("unexpected initial details node: %+v", det)
	}

	// 1. Reorder: drag mako.agents (index 2) before mako.files (index 0).
	m.moveStackBlock(layoutdoc.DetailsNode, agentsTab, layoutdoc.DetailsNode, 0)
	doc = m.layout.peekWinDoc()
	det = doc.Node(layoutdoc.DetailsNode)
	if det.Kind != layoutdoc.KindStack || det.Children[0].Block != agentsTab || det.Children[1].Block != filesTab {
		t.Fatalf("reorder failed: got %+v", det.Children)
	}
	if signal.Peek(m.chrome.DetailTab) != agentsTab {
		t.Fatalf("expected active tab %q after reorder, got %q", agentsTab, signal.Peek(m.chrome.DetailTab))
	}

	// 2. Vertical split: drag mako.git to the bottom of details.
	m.splitStackBlock(layoutdoc.DetailsNode, gitTab, layoutdoc.DetailsNode, false)
	doc = m.layout.peekWinDoc()
	det = doc.Node(layoutdoc.DetailsNode)
	if det == nil || det.Kind != layoutdoc.KindColumn || !det.Collapsible || det.Size != layoutdoc.DefaultDetailsSize {
		t.Fatalf("expected details to become collapsible column, got %+v", det)
	}
	if len(det.Children) != 2 {
		t.Fatalf("expected 2 split stacks in details column, got %d", len(det.Children))
	}
	top, bottom := det.Children[0], det.Children[1]
	if top.Kind != layoutdoc.KindStack || bottom.Kind != layoutdoc.KindStack {
		t.Fatalf("expected two stacks, got %s and %s", top.Kind, bottom.Kind)
	}
	if top.Grow <= 0 || bottom.Size <= 0 {
		t.Fatalf("expected top grow>0 (%v) and bottom size>0 (%v) for horizontal divider", top.Grow, bottom.Size)
	}
	if len(top.Children) != 2 || len(bottom.Children) != 1 || bottom.Children[0].Block != gitTab {
		t.Fatalf("unexpected split contents: top=%d bottom=%+v", len(top.Children), bottom.Children)
	}
	// Both the surviving active tab on top and git on bottom are shown at the same time.
	if !signal.Untrack(func() bool { return m.blockShown(gitTab) }) {
		t.Fatal("git tab in bottom split stack should be shown")
	}
	if !signal.Untrack(func() bool { return m.blockShown(agentsTab) }) {
		t.Fatal("agents tab in top split stack should remain shown")
	}

	// 3. Cross-stack move: move mako.agents into the bottom stack.
	m.moveStackBlock(top.ID, agentsTab, bottom.ID, 1)
	doc = m.layout.peekWinDoc()
	det = doc.Node(layoutdoc.DetailsNode)
	top, bottom = det.Children[0], det.Children[1]
	if len(top.Children) != 1 || len(bottom.Children) != 2 || bottom.Children[1].Block != agentsTab {
		t.Fatalf("cross-stack move failed: top=%d bottom=%d", len(top.Children), len(bottom.Children))
	}

	// 4. Merging all tabs back collapses the split column back into a single details stack.
	m.moveStackBlock(bottom.ID, gitTab, top.ID, -1)
	doc = m.layout.peekWinDoc()
	det = doc.Node(layoutdoc.DetailsNode)
	top, bottom = det.Children[0], det.Children[1]
	m.moveStackBlock(bottom.ID, agentsTab, top.ID, -1)

	doc = m.layout.peekWinDoc()
	det = doc.Node(layoutdoc.DetailsNode)
	if det == nil || det.Kind != layoutdoc.KindStack || !det.Collapsible || len(det.Children) != 3 {
		t.Fatalf("expected split column to collapse back to single details stack, got %+v", det)
	}
}

func TestSplitTopAndPlacePluginBlockIntoSplitDetails(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	dispose := testScope(func() { followWindowLayout(m) })
	t.Cleanup(dispose)

	// Split mako.agents to the top of details.
	m.splitStackBlock(layoutdoc.DetailsNode, agentsTab, layoutdoc.DetailsNode, true)
	doc := m.layout.peekWinDoc()
	det := doc.Node(layoutdoc.DetailsNode)
	if det == nil || det.Kind != layoutdoc.KindColumn || len(det.Children) != 2 {
		t.Fatalf("expected split column, got %+v", det)
	}
	if det.Children[0].Children[0].Block != agentsTab {
		t.Fatalf("expected agents in top stack, got %+v", det.Children[0].Children)
	}

	// Splitting a single-tab stack onto itself must be a no-op.
	m.splitStackBlock(det.Children[0].ID, agentsTab, det.Children[0].ID, false)
	if len(m.layout.peekWinDoc().Node(layoutdoc.DetailsNode).Children) != 2 {
		t.Fatal("splitting a 1-tab stack with itself should be a no-op")
	}

	// Placing a plugin block in "right-stack" still works when details is split,
	// and removing it cleanly preserves or collapses the layout.
	m.placePluginBlock("plugin:okf/vault", "right-stack")
	doc = m.layout.peekWinDoc()
	if doc.BlockPath("plugin:okf/vault") == nil {
		t.Fatal("expected plugin:okf/vault placed inside split details")
	}
	m.removePluginBlock("plugin:okf/vault")
	if m.layout.peekWinDoc().BlockPath("plugin:okf/vault") != nil {
		t.Fatal("expected plugin:okf/vault removed")
	}
}

func TestSelfTabDropDoesNotTeleportToEnd(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")

	m, p := windowProbe(t, windowView, nil)
	dispose := testScope(func() { followWindowLayout(m) })
	t.Cleanup(dispose)

	filesBtn, ok := p.Semantics().Find(ggui.RoleButton, "Files")
	if !ok {
		t.Fatalf("missing Files tab button:\n%s", p.Semantics())
	}
	// Drag Files past the drag threshold while releasing still inside the Files tab.
	start := ggui.Pt(filesBtn.Rect.Origin.X+6, filesBtn.Rect.Origin.Y+filesBtn.Rect.Size.H/2)
	end := ggui.Pt(filesBtn.Rect.Origin.X+filesBtn.Rect.Size.W-6, start.Y)
	p.Press(start)
	p.Move(end)
	p.Frame()
	if !signal.Peek(m.layout.StackDragging) {
		t.Fatal("expected StackDragging to be true during active tab drag")
	}
	p.Release(end)
	for range 3 {
		p.Frame()
	}

	det := m.layout.peekWinDoc().Node(layoutdoc.DetailsNode)
	if det == nil || len(det.Children) < 3 || det.Children[0].Block != filesTab {
		t.Fatalf("self-drop reordered Files tab: %+v", det)
	}
	if signal.Peek(m.layout.StackDragging) {
		t.Fatal("StackDragging remained true after self-tab drop")
	}

	// Positive drag reorder through the same pointer path: drag Files onto the
	// right half of the last tab (Source Control) and verify Files moves to the end.
	filesBtn, ok = p.Semantics().Find(ggui.RoleButton, "Files")
	if !ok {
		t.Fatalf("missing Files tab button after self-drop:\n%s", p.Semantics())
	}
	lastBtn, ok := p.Semantics().Find(ggui.RoleButton, "Source Control")
	if !ok {
		t.Fatalf("missing Source Control tab button:\n%s", p.Semantics())
	}
	dragFrom := ggui.Pt(filesBtn.Rect.Origin.X+filesBtn.Rect.Size.W/2, filesBtn.Rect.Origin.Y+filesBtn.Rect.Size.H/2)
	dragTo := ggui.Pt(lastBtn.Rect.Origin.X+lastBtn.Rect.Size.W-4, lastBtn.Rect.Origin.Y+lastBtn.Rect.Size.H/2)
	p.Press(dragFrom)
	p.Move(dragTo)
	p.Frame()
	if !signal.Peek(m.layout.StackDragging) {
		t.Fatal("expected StackDragging to be true during reorder drag")
	}
	p.Release(dragTo)
	for range 3 {
		p.Frame()
	}
	det = m.layout.peekWinDoc().Node(layoutdoc.DetailsNode)
	if det == nil || len(det.Children) < 3 || det.Children[len(det.Children)-1].Block != filesTab {
		t.Fatalf("expected Files reordered to end of details stack, got %+v", det)
	}
	if signal.Peek(m.layout.StackDragging) {
		t.Fatal("StackDragging remained true after reorder drop")
	}
}

func TestLabelUpdateMidDragKeepsDropZonesAndClearsOnRelease(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")

	m, p := windowProbe(t, windowView, func(m *model) {
		m.layout.blocks.replaceOf("plugin:", []blockDef{{
			Name:  "plugin:demo/card",
			Title: "DemoV1",
			Build: func(*model, map[string]any, blockPlace) blockView { return blockView{Body: missingBlock("demo")} },
		}})
		m.placePluginBlock("plugin:demo/card", "right-stack")
	})
	dispose := testScope(func() { followWindowLayout(m) })
	t.Cleanup(dispose)

	tabBtn, ok := p.Semantics().Find(ggui.RoleButton, "DemoV1")
	if !ok {
		t.Fatalf("missing plugin tab button:\n%s", p.Semantics())
	}
	start := ggui.Pt(tabBtn.Rect.Origin.X+8, tabBtn.Rect.Origin.Y+tabBtn.Rect.Size.H/2)
	moved := ggui.Pt(start.X+20, start.Y+40)
	p.Press(start)
	p.Move(moved)
	p.Frame()
	if !signal.Peek(m.layout.StackDragging) {
		t.Fatal("expected StackDragging true before label update")
	}

	// Trigger a registry-driven title update mid-drag so stackTabs rebuilds.
	m.layout.blocks.replaceOf("plugin:", []blockDef{{
		Name:  "plugin:demo/card",
		Title: "DemoV2",
		Build: func(*model, map[string]any, blockPlace) blockView { return blockView{Body: missingBlock("demo")} },
	}})
	p.Frame()
	if !signal.Peek(m.layout.StackDragging) {
		t.Fatal("mid-drag label update cleared StackDragging and dropped body drop zones")
	}

	// Releasing the pointer invokes DragEnded on ggui's retained source.
	p.Release(moved)
	for range 2 {
		p.Frame()
	}
	if signal.Peek(m.layout.StackDragging) {
		t.Fatal("StackDragging stayed true after pointer release")
	}
}

func TestStackTabsContextMenuKeyboardAndEmptySpace(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")

	m, p := windowProbe(t, windowView, nil)
	dispose := testScope(func() { followWindowLayout(m) })
	t.Cleanup(dispose)

	// Accessibility / keyboard invocation (ActionPress sends localAt=(0, content.H))
	// must open the context menu for the selected tab instead of silently failing.
	menuNode, ok := p.Semantics().Find(ggui.RoleMenu, "Context menu")
	if !ok {
		t.Fatalf("expected tab strip ContextMenu semantics node:\n%s", p.Semantics())
	}
	p.PerformAction(menuNode.ID, ggui.SemanticsAction{Kind: ggui.ActionPress})
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleMenuItem, "Move to split below"); !ok {
		t.Fatalf("keyboard/a11y tab context menu did not open:\n%s", p.Semantics())
	}
	// Collapse menu again before verifying empty-strip right-click stays silent.
	p.PerformAction(menuNode.ID, ggui.SemanticsAction{Kind: ggui.ActionCollapse})
	p.Frame()

	// Right-clicking empty space at the far right edge of the tab strip suppresses the menu.
	emptyAt := ggui.Pt(menuNode.Rect.Origin.X+menuNode.Rect.Size.W-2, menuNode.Rect.Origin.Y+menuNode.Rect.Size.H/2)
	p.ClickButton(emptyAt, ggui.MouseButtonRight)
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleMenuItem, "Move to split below"); ok {
		t.Fatalf("right-click on empty strip space unexpectedly opened menu:\n%s", p.Semantics())
	}
}

func TestSplitSoloAdjacentIsNoopAndHalvesSizedTarget(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	dispose := testScope(func() { followWindowLayout(m) })
	t.Cleanup(dispose)

	// Split git below details: top=[files, agents] (Grow=1), bottom=[git] (Size=320).
	m.splitStackBlock(layoutdoc.DetailsNode, gitTab, layoutdoc.DetailsNode, false)
	det := m.layout.peekWinDoc().Node(layoutdoc.DetailsNode)
	top, bottom := det.Children[0], det.Children[1]
	bottomID := bottom.ID

	// Splitting solo bottom directly below top (where it already sits) must be a no-op.
	m.splitStackBlock(bottom.ID, gitTab, top.ID, false)
	detAfterNoop := m.layout.peekWinDoc().Node(layoutdoc.DetailsNode)
	if len(detAfterNoop.Children) != 2 || detAfterNoop.Children[1].ID != bottomID || detAfterNoop.Children[1].Size != 320 {
		t.Fatalf("adjacent solo split should be a no-op, got %+v", detAfterNoop.Children)
	}

	// Simulate user having resized bottom to 400px (persisted in Prefs.LayoutSizes).
	st := m.nodeState(bottom)
	signal.Set(st.size, 400)
	signal.Update(m.Prefs, func(p prefs) prefs { st.keep(&p, 400); return p })

	// Splitting an already-sized target in a column halves its live height (400 -> 200 + 200)
	// and clears the stale 400px LayoutSizes override so both halves reflect 200px.
	m.splitStackBlock(top.ID, agentsTab, bottom.ID, false)
	det3 := m.layout.peekWinDoc().Node(layoutdoc.DetailsNode)
	if len(det3.Children) != 3 {
		t.Fatalf("expected 3 split stacks, got %d", len(det3.Children))
	}
	mid, bot := det3.Children[1], det3.Children[2]
	if mid.Size != 200 || bot.Size != 200 {
		t.Fatalf("expected halved sizes (200, 200), got (%v, %v)", mid.Size, bot.Size)
	}
	if got := signal.Peek(m.nodeState(mid).size); got != 200 {
		t.Fatalf("expected mid live nodeState size 200, got %v", got)
	}
	if _, stale := signal.Peek(m.Prefs).LayoutSizes[bottomID]; stale {
		t.Fatalf("stale LayoutSizes override for %q was not cleared", bottomID)
	}

	// Save a custom size on the split IDs, merge everything back into a single
	// details stack, then split again: the reused generated ID must not inherit
	// the old saved size from the deleted split.
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.LayoutSizes = map[string]float64{bottomID: 555}
		return p
	})
	m.moveStackBlock(bot.ID, agentsTab, det3.Children[0].ID, -1)
	det2 := m.layout.peekWinDoc().Node(layoutdoc.DetailsNode)
	m.moveStackBlock(det2.Children[1].ID, gitTab, det2.Children[0].ID, -1)
	if _, stale := signal.Peek(m.Prefs).LayoutSizes[bottomID]; stale {
		t.Fatalf("merging split back did not prune LayoutSizes[%q]", bottomID)
	}
	m.splitStackBlock(layoutdoc.DetailsNode, gitTab, layoutdoc.DetailsNode, false)
	reSplit := m.layout.peekWinDoc().Node(layoutdoc.DetailsNode).Children[1]
	if got := signal.Peek(m.nodeState(reSplit).size); got != 320 {
		t.Fatalf("reused split ID inherited stale size %v, want 320", got)
	}
}

func TestSpaceWindowStackIsolation(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	dispose := testScope(func() { followWindowLayout(m) })
	t.Cleanup(dispose)

	signal.Update(m.Spaces, func(l spaceList) spaceList {
		l.Spaces = []space{{ID: "work", Name: "Work", Layout: "work-layout"}}
		return l
	})
	sw := &spaceWindowState{spaceID: "work"}

	// Drag state is isolated per window.
	m.setStackDraggingIn(sw, true)
	if !signal.Peek(sw.stackDraggingState()) {
		t.Fatal("expected Space window stackDragging to be true")
	}
	if signal.Peek(m.layout.StackDragging) {
		t.Fatal("Space window drag leaked into main window StackDragging")
	}
	m.setStackDraggingIn(sw, false)

	// Collapsing a Space window panel toggles sw.detailsOpen without touching main DetailsOpen.
	mainOpenBefore := signal.Peek(m.chrome.DetailsOpen)
	m.collapseNearestCollapsibleIn(sw, filesTab)
	if signal.Peek(sw.detailsOpenState()) {
		t.Fatal("expected Space window details panel to collapse")
	}
	if signal.Peek(m.chrome.DetailsOpen) != mainOpenBefore {
		t.Fatal("Space window collapse mutated main window DetailsOpen")
	}

	// Splitting in a Space window with its own layout updates that Space's doc & sw state
	// without mutating main window's WinDoc or DetailTab.
	mainTabBefore := signal.Peek(m.chrome.DetailTab)
	m.splitStackBlockIn(sw, layoutdoc.DetailsNode, gitTab, layoutdoc.DetailsNode, false)
	if m.layout.peekWinDoc().Node(layoutdoc.DetailsNode).Kind != layoutdoc.KindStack {
		t.Fatal("Space window split mutated main window WinDoc")
	}
	if signal.Peek(m.chrome.DetailTab) != mainTabBefore {
		t.Fatal("Space window split mutated main window DetailTab")
	}
	workDoc := m.spaceWinDocPeek(sw)
	workDet := workDoc.Node(layoutdoc.DetailsNode)
	if workDet == nil || workDet.Kind != layoutdoc.KindColumn || len(workDet.Children) != 2 {
		t.Fatalf("expected Space window details split into column, got %+v", workDet)
	}
	if !signal.Peek(sw.detailsOpenState()) {
		t.Fatal("expected revealBlock in Space window to reopen sw.detailsOpen")
	}
	// Space window nodeState is isolated from main window winStates and scopes
	// Prefs.LayoutSizes by layout name so work-layout never collides with default.
	swBottom := m.nodeStateIn(sw, "work-layout", workDet.Children[1])
	if _, leaked := m.layout.winStates[workDet.Children[1].ID]; leaked {
		t.Fatal("Space window nodeState leaked into main window winStates")
	}
	if signal.Peek(swBottom.size) != 320 {
		t.Fatalf("expected Space window bottom stack size 320, got %v", signal.Peek(swBottom.size))
	}
	signal.Update(m.Prefs, func(p prefs) prefs { swBottom.keep(&p, 240); return p })
	if signal.Peek(m.Prefs).LayoutSizes["work-layout:"+workDet.Children[1].ID] != 240 {
		t.Fatalf("expected layout-scoped size key, got %v", signal.Peek(m.Prefs).LayoutSizes)
	}
	if _, leaked := signal.Peek(m.Prefs).LayoutSizes[workDet.Children[1].ID]; leaked {
		t.Fatalf("Space layout size leaked into default bare key: %v", signal.Peek(m.Prefs).LayoutSizes)
	}

	// Merge split back in Space window: active tab signal stays unified across
	// KindStack -> KindColumn -> KindStack transitions (no split active state).
	m.moveStackBlockIn(sw, workDet.Children[1].ID, gitTab, workDet.Children[0].ID, -1)
	mergedDoc := m.spaceWinDocPeek(sw)
	mergedDet := mergedDoc.Node(layoutdoc.DetailsNode)
	if mergedDet == nil || mergedDet.Kind != layoutdoc.KindStack {
		t.Fatalf("expected merged details stack, got %+v", mergedDet)
	}
	if got := signal.Peek(m.nodeStateIn(sw, "work-layout", mergedDet).active); got != gitTab {
		t.Fatalf("merged Space stack active = %q, want %q", got, gitTab)
	}
	if !signal.Untrack(func() bool { return m.blockShownIn(sw, gitTab) }) {
		t.Fatal("blockShownIn(sw, gitTab) disagreed with merged active tab")
	}
	if signal.Untrack(func() bool { return m.blockShownIn(sw, filesTab) }) {
		t.Fatal("blockShownIn(sw, filesTab) should be false while gitTab is active")
	}
}

func TestSpaceWindowSharedLayoutAndStageAndAgentBlockIsolation(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")

	m := newModel(config.Default(), "")
	dispose := testScope(func() { followWindowLayout(m) })
	t.Cleanup(dispose)

	signal.Update(m.Spaces, func(l spaceList) spaceList {
		l.Spaces = []space{
			{ID: "shared", Name: "Shared"}, // uses default layout alongside main window
			{ID: "work", Name: "Work", Layout: "work-layout"},
		}
		return l
	})
	swShared := &spaceWindowState{spaceID: "shared"}
	swWork := &spaceWindowState{spaceID: "work"}

	// 1. Shared layout active-tab isolation: start with two split stacks in default.
	// Select different tabs in top stack in Main vs Space, then reorder bottom
	// stack from Space -> Main's top stack selection must stay unchanged.
	sharedLayout := `{"version":1,"root":{"id":"window","row":[
		{"id":"workspace","column":[{"panes":"main","grow":1}],"grow":1},
		{"id":"details","column":[
			{"id":"details-top","stack":["mako.files","mako.agents"],"grow":1},
			{"id":"details-bottom","stack":["mako.git","mako.browser"],"size":240}
		],"size":360,"collapsible":true}]}}`
	withLayout(t, sharedLayout)(m)
	mainTop := m.layout.peekWinDoc().Node("details-top")
	signal.Set(m.nodeState(mainTop).active, filesTab)
	swTop := m.spaceWinDocPeek(swShared).Node("details-top")
	signal.Set(m.nodeStateIn(swShared, layoutdoc.DefaultName, swTop).active, agentsTab)

	m.moveStackBlockIn(swShared, "details-bottom", layoutdoc.BlockBrowser, "details-bottom", 0)
	if got := signal.Peek(m.nodeState(m.layout.peekWinDoc().Node("details-top")).active); got != filesTab {
		t.Fatalf("Space edit on shared layout leaked active tab to Main top stack: got %q, want %q", got, filesTab)
	}
	if got := signal.Peek(m.nodeStateIn(swShared, layoutdoc.DefaultName, m.spaceWinDocPeek(swShared).Node("details-top")).active); got != agentsTab {
		t.Fatalf("Space top stack lost its own active tab: got %q, want %q", got, agentsTab)
	}

	// 2. Unapproved staged layout must NEVER be persisted by a Space-window edit.
	stagedJSON := `{"version":1,"root":{"id":"window","row":[
		{"id":"workspace","column":[{"panes":"main","grow":1}],"grow":1},
		{"id":"details","stack":["mako.files","mako.git","mako.agents","mako.avatar"],"size":360,"collapsible":true}]}}`
	m.layout.setStage(&protocol.LayoutStage{
		Id:       "stage-1",
		Document: "work-layout",
		Doc:      []byte(stagedJSON),
		Phase:    protocol.LayoutKeep,
	})
	m.moveStackBlockIn(swWork, layoutdoc.DetailsNode, agentsTab, layoutdoc.DetailsNode, 0)
	savedWork := m.savedLayoutDoc("work-layout")
	if savedWork.BlockPath(layoutdoc.BlockAvatar) != nil {
		t.Fatal("Space-window edit persisted unapproved staged layout block mako.avatar")
	}
	m.layout.clearStage()

	// 3. Agent-block split in a Space window persists in that layout's arrangement
	// and renders in spaceWinDocIn without clobbering the main layout's arrangement.
	m.setAgentBlocks([]*protocol.AgentBlock{agentFormBlock()})
	m.splitStackBlockIn(swWork, layoutdoc.DetailsNode, agentForm, layoutdoc.DetailsNode, false)
	workAfter := m.spaceWinDocPeek(swWork)
	workDet := workAfter.Node(layoutdoc.DetailsNode)
	if workDet == nil || workDet.Kind != layoutdoc.KindColumn || len(workDet.Children) != 2 || workDet.Children[1].Children[0].Block != agentForm {
		t.Fatalf("Space-window agent block split was discarded: %+v", workDet)
	}
	if m.savedLayoutDoc("work-layout").BlockPath(agentForm) != nil {
		t.Fatal("agent block should remain overlay-only, not saved in WindowLayouts")
	}
}
