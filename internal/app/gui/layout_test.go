package gui

import (
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
)

func paneTabs(m *model) [][]string {
	var out [][]string
	for _, g := range m.layout.peekTree().groups() {
		out = append(out, g.Tabs)
	}
	return out
}

func samePanes(got [][]string, want ...[]string) bool {
	return slices.EqualFunc(got, want, func(a, b []string) bool { return slices.Equal(a, b) })
}

func TestTabsSplitMoveAndCloseTheirPanes(t *testing.T) {
	m := newModel(&config.Config{NodeID: "n1"}, "")
	for _, id := range []string{"a", "b", "c"} {
		m.showTab(id)
	}
	if got := paneTabs(m); !samePanes(got, []string{"a", "b", "c"}) || m.layout.peekActiveTab() != "c" {
		t.Fatalf("panes %q, selected %q", got, m.layout.peekActiveTab())
	}

	first := m.layout.peekFocusGroup()
	m.splitTab("c", first, dropRight)
	if got := paneTabs(m); !samePanes(got, []string{"a", "b"}, []string{"c"}) {
		t.Fatalf("after splitting c right: %q", got)
	}
	if m.layout.peekActiveTab() != "c" || m.layout.peekFocusGroup() == first {
		t.Fatal("the new pane is not the current one")
	}
	if root := m.layout.peekTree(); root.Vertical || root.First.Group.ID != first {
		t.Fatalf("c's pane is not beside the first: %s", layoutShape(root))
	}

	m.splitTab("a", first, dropTop)
	if got := paneTabs(m); !samePanes(got, []string{"a"}, []string{"b"}, []string{"c"}) {
		t.Fatalf("after splitting a above: %q", got)
	}

	// Moving b out empties its pane, which closes.
	right := m.layout.peekTree().groupOf("c").ID
	m.moveTab("b", right, 0)
	if got := paneTabs(m); !samePanes(got, []string{"a"}, []string{"b", "c"}) {
		t.Fatalf("after moving b before c: %q", got)
	}
	m.moveTab("b", right, 2) // after c, counted before the move
	if got := paneTabs(m); !samePanes(got, []string{"a"}, []string{"c", "b"}) {
		t.Fatalf("after moving b after c: %q", got)
	}

	// A pane's only tab cannot be split from itself.
	only := m.layout.peekTree().groupOf("a").ID
	m.splitTab("a", only, dropLeft)
	if got := paneTabs(m); !samePanes(got, []string{"a"}, []string{"c", "b"}) {
		t.Fatalf("splitting a pane's only tab changed the panes: %q", got)
	}

	m.closeTab("a")
	if got := paneTabs(m); !samePanes(got, []string{"c", "b"}) || m.layout.peekTree().Group == nil {
		t.Fatalf("after closing a: %q", got)
	}
	if !slices.Equal(m.layout.peekTabs(), []string{"c", "b"}) {
		t.Fatalf("tabs %q", m.layout.peekTabs())
	}
	m.closeTab("c")
	m.closeTab("b")
	if got := paneTabs(m); !samePanes(got, nil) && !samePanes(got, []string{}) || m.layout.peekActiveTab() != "" {
		t.Fatalf("after closing every tab: %q, selected %q", got, m.layout.peekActiveTab())
	}
}

// A tab dragged to the right edge of its pane splits it there, and one
// dragged onto another pane's tab bar moves there.
func TestDraggingATabArrangesThePanes(t *testing.T) {
	m := newModel(&config.Config{NodeID: "n1"}, "")
	// No sessions are listed, so nothing dials a daemon; the tabs are
	// named by their titles.
	signal.Set(m.sessions.Titles, map[string]string{"s1": "first", "s2": "second"})
	signal.Set(m.chrome.SidebarOpen, false)
	signal.Set(m.chrome.DetailsOpen, false)
	m.showTab("s1")
	m.showTab("s2")
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	defer p.Close()

	drag := func(label string, to ggui.Point) {
		t.Helper()
		f, ok := p.Find(label)
		if !ok {
			t.Fatalf("no %q", label)
		}
		from := f.Center()
		p.Press(from)
		p.Move(ggui.Pt(from.X+12, from.Y+6))
		p.Move(to)
		p.Move(to)
		p.Release(to)
		p.Frame()
		if signal.Peek(m.layout.Dragging) {
			t.Fatal("the drag did not end")
		}
	}

	drag("second", ggui.Pt(990, 400))
	if got := paneTabs(m); !samePanes(got, []string{"s1"}, []string{"s2"}) {
		t.Fatalf("after dragging second to the right edge: %q", got)
	}
	if m.layout.peekActiveTab() != "s2" {
		t.Fatalf("selected %q", m.layout.peekActiveTab())
	}

	// Dropped on the left pane's tab bar, past its tabs, it goes back.
	first, _ := p.Find("first")
	drag("second", ggui.Pt(first.Rect.Origin.X+first.Rect.Size.W+60, first.Center().Y))
	if got := paneTabs(m); !samePanes(got, []string{"s1", "s2"}) {
		t.Fatalf("after dragging second back: %q", got)
	}
}

// A tab dragged over another opens the gap it would drop into, before or
// after that tab by the half it is over, and the gap closes with the drop.
func TestDraggingATabOpensItsDropGap(t *testing.T) {
	m := newModel(&config.Config{NodeID: "n1"}, "")
	signal.Set(m.sessions.Titles, map[string]string{"s1": "first", "s2": "second"})
	signal.Set(m.chrome.SidebarOpen, false)
	signal.Set(m.chrome.DetailsOpen, false)
	m.showTab("s1")
	m.showTab("s2")
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	defer p.Close()

	second, _ := p.Find("second")
	first, _ := p.Find("first")
	from := second.Center()
	p.Press(from)
	p.Move(ggui.Pt(from.X-12, from.Y))
	over := ggui.Pt(first.Rect.Origin.X+8, first.Center().Y) // first's left half
	p.Move(over)
	p.Move(over)
	group := m.layout.peekFocusGroup()
	if h := signal.Peek(m.layout.TabHint); h != (tabHint{Group: group, Index: 0}) {
		t.Fatalf("over first's left half the gap is %+v, want before it", h)
	}
	p.Release(over)
	p.Frame()
	if got := paneTabs(m); !samePanes(got, []string{"s2", "s1"}) {
		t.Fatalf("after the drop: %q", got)
	}
	if h := signal.Peek(m.layout.TabHint); h != (tabHint{}) {
		t.Fatalf("the gap %+v stayed open after the drop", h)
	}
}

// A side panel slides: part way open between the frames of its motion.
func TestSidePanelsSlide(t *testing.T) {
	open := ggui.State(false)
	width := ggui.State[float64](300)
	var d *drawer
	p := ggui.ProbeBuilder(func() ggui.Widget {
		d = newDrawer(widget.EmptyBox().Fill(skin.Surface1), open, width, false)
		return widget.Row(surface.Widget(d), widget.Expanded(widget.EmptyBox())).Stretch()
	}, ggui.Sz(800, 400))
	defer p.Close()
	p.Frame()
	if d.w != 0 {
		t.Fatalf("closed panel is %v wide", d.w)
	}
	signal.Set(open, true)
	partly := false
	for range 8 {
		p.Advance(drawerDuration / 4)
		partly = partly || (d.w > 0 && d.w < 300)
	}
	if !partly || d.w != 300 {
		t.Fatalf("the panel opened to %v without a frame part way open: %v", d.w, partly)
	}
	// Dragged wider, it follows.
	signal.Set(width, 420)
	p.Frame()
	if d.w != 420 {
		t.Fatalf("the panel is %v wide after a resize to 420", d.w)
	}
}

// Tidying keeps agents, shells running a command and files with unsaved
// changes, and takes the rest.
func TestTidyable(t *testing.T) {
	sessions := []*protocol.SessionInfo{
		{Id: "agent", Agent: "claude", State: protocol.StateRunning, Idle: true},
		{Id: "busy", Agent: "shell", State: protocol.StateRunning},
		{Id: "idle", Agent: "shell", State: protocol.StateRunning, Idle: true},
		{Id: "exited", Agent: "shell", State: protocol.StateExited},
		{Id: "dead-agent", Agent: "codex", State: protocol.StateExited},
	}
	clean, dirty := docTabID("n", "/a"), docTabID("n", "/b")
	docs := map[string]docInfo{clean: {}, dirty: {Dirty: true}}
	for id, want := range map[string]bool{
		"agent": false, "busy": false, "idle": true, "exited": true, "dead-agent": false, "unknown": false,
		clean: true, dirty: false, diffPrefix + "x": true,
	} {
		if got := tidyable(id, sessions, docs); got != want {
			t.Errorf("tidyable(%q) = %v, want %v", id, got, want)
		}
	}
}

// A tab's close button is there all the while, in the accessibility tree
// and the Tab order, and shows as the pointer comes over the tab, which a
// click on it then closes.
func TestTabCloseIsThereAndClosesTheTab(t *testing.T) {
	m := newModel(&config.Config{NodeID: "n1"}, "")
	signal.Set(m.sessions.Titles, map[string]string{"s1": "first", "s2": "second"})
	signal.Set(m.chrome.SidebarOpen, false)
	signal.Set(m.chrome.DetailsOpen, false)
	m.showTab("s1")
	m.showTab("s2")
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	defer p.Close()
	if _, ok := p.Semantics().Find(ggui.RoleButton, Tf("Close %s", "first")); !ok {
		t.Fatal("the hidden close button is not in the accessibility tree")
	}
	first, _ := p.Find("first")
	p.Move(first.Center())
	x, ok := p.Find(Tf("Close %s", "first"))
	if !ok {
		t.Fatal("no close button")
	}
	p.Move(x.Center())
	p.Click(x.Center())
	if signal.Peek(m.overlays.Confirmation).Title == "" && slices.Contains(m.layout.peekTabs(), "s1") {
		t.Fatal("the close button did not close the tab, or ask to")
	}
}

// Holding Ctrl while clicking a tab's close button closes the tab without
// opening a confirmation dialog, while a normal click still asks when needed.
func TestCtrlClickTabCloseSkipsConfirmation(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "n1"}, "")
	signal.Update(m.Prefs, func(p prefs) prefs { p.ConfirmKill = true; p.Language = "en"; return p })
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s1", NodeId: "n1", Agent: "claude", Project: "/tmp", State: protocol.StateRunning},
		{Id: "s2", NodeId: "n1", Agent: "claude", Project: "/tmp", State: protocol.StateRunning},
	})
	signal.Set(m.sessions.Titles, map[string]string{"s1": "first", "s2": "second"})
	docID := docTabID("n1", "/tmp/dirty.go")
	signal.Set(m.layout.Docs, map[string]docInfo{
		docID: {Node: "n1", Path: "/tmp/dirty.go", Root: fileRoot{Node: "n1", Path: "/tmp"}, Dirty: true},
	})
	m.layout.docs[docID] = &document{text: ggui.State("edited"), saved: "orig", preview: ggui.State(false)}
	signal.Set(m.chrome.SidebarOpen, false)
	signal.Set(m.chrome.DetailsOpen, false)
	m.selectSession("s1")
	m.showTab("s2")
	m.showTab(docID)

	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	defer p.Close()
	p.Frame()

	clickClose := func(tabLabel, closeLabel string, mods ggui.Mods) {
		t.Helper()
		f, ok := p.Find(tabLabel)
		if !ok {
			t.Fatalf("no tab %q:\n%s", tabLabel, p.Semantics().String())
		}
		p.Move(f.Center())
		x, ok := p.Find(closeLabel)
		if !ok {
			t.Fatalf("no close button %q", closeLabel)
		}
		p.Move(x.Center())
		p.ClickWith(x.Center(), mods)
		p.Frame()
	}

	// Normal click on a running session tab asks for confirmation.
	clickClose("first", Tf("Close %s", "first"), ggui.Mods{})
	if signal.Peek(m.overlays.Confirmation).Title == "" {
		t.Fatal("normal click on running session tab did not open confirmation")
	}
	if !slices.Contains(m.layout.peekTabs(), "s1") {
		t.Fatal("normal click closed s1 before confirmation")
	}
	signal.Set(m.overlays.Confirmation, confirmation{})
	p.Frame()

	// Ctrl+click on the tab body (selecting it) followed by a normal click on
	// its close button must still ask for confirmation.
	first, _ := p.Find("first")
	p.ClickWith(first.Center(), ggui.Mods{Ctrl: true})
	p.Frame()
	clickClose("first", Tf("Close %s", "first"), ggui.Mods{})
	if signal.Peek(m.overlays.Confirmation).Title == "" {
		t.Fatal("normal close click after Ctrl+click on tab body skipped confirmation")
	}
	signal.Set(m.overlays.Confirmation, confirmation{})
	p.Frame()

	// Ctrl+click on the session tab's close button closes it immediately
	// without opening a confirmation dialog.
	clickClose("first", Tf("Close %s", "first"), ggui.Mods{Ctrl: true})
	if got := signal.Peek(m.overlays.Confirmation).Title; got != "" {
		t.Fatalf("Ctrl+click on session close button opened confirmation %q", got)
	}
	if slices.Contains(m.layout.peekTabs(), "s1") {
		t.Fatal("Ctrl+click on session close button did not close s1")
	}

	// Normal click on a dirty file tab asks for confirmation.
	clickClose("dirty.go", Tf("Close %s", "dirty.go"), ggui.Mods{})
	if signal.Peek(m.overlays.Confirmation).Title == "" {
		t.Fatal("normal click on dirty doc tab did not open confirmation")
	}
	if !slices.Contains(m.layout.peekTabs(), docID) {
		t.Fatal("normal click closed dirty doc tab before confirmation")
	}
	signal.Set(m.overlays.Confirmation, confirmation{})
	p.Frame()

	// Ctrl+click on the dirty file tab's close button closes it immediately
	// without opening a confirmation dialog.
	clickClose("dirty.go", Tf("Close %s", "dirty.go"), ggui.Mods{Ctrl: true})
	if got := signal.Peek(m.overlays.Confirmation).Title; got != "" {
		t.Fatalf("Ctrl+click on dirty doc close button opened confirmation %q", got)
	}
	if slices.Contains(m.layout.peekTabs(), docID) {
		t.Fatal("Ctrl+click on dirty doc close button did not close dirty.go")
	}
}

func TestSplitAndMoveTabsPreserveActiveAndGuardSelfSplit(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "n1"}, "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "a1", NodeId: "n1", Agent: "claude", Project: "/w/api"},
		{Id: "a2", NodeId: "n1", Agent: "claude", Project: "/w/api"},
		{Id: "w1", NodeId: "n1", Agent: "codex", Project: "/w/web"},
		{Id: "w2", NodeId: "n1", Agent: "codex", Project: "/w/web"},
	})
	for _, id := range []string{"a1", "a2", "w1", "w2"} {
		m.showTab(id)
	}
	// Make a2 active in the focused pane before splitting off api tabs.
	m.showTab("a2")
	pane1 := m.layout.peekFocusGroup()
	m.splitTabs([]string{"a1", "a2"}, pane1, dropRight)
	if got := paneTabs(m); !samePanes(got, []string{"w1", "w2"}, []string{"a1", "a2"}) {
		t.Fatalf("after splitTabs = %q", got)
	}
	if m.layout.peekActiveTab() != "a2" {
		t.Fatalf("expected active moved tab a2 selected, got %q", m.layout.peekActiveTab())
	}

	// Self-split guard: splitting web's tabs from a pane that only has web's tabs is a no-op.
	webPane := m.layout.peekTree().groupOf("w1").ID
	m.splitTabs([]string{"w1", "w2"}, webPane, dropBottom)
	if got := paneTabs(m); !samePanes(got, []string{"w1", "w2"}, []string{"a1", "a2"}) {
		t.Fatalf("self-split guard failed = %q", got)
	}

	// Moving a1, a2 back into webPane closes the second pane.
	m.moveTabs([]string{"a1", "a2"}, webPane, 2)
	if got := paneTabs(m); !samePanes(got, []string{"w1", "w2", "a1", "a2"}) {
		t.Fatalf("after moveTabs = %q", got)
	}
}

func TestDraggingProjectChipMovesSubprojectTabsAndPreservesClickToFold(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "n1"}, "")
	signal.Set(m.Spaces, spaceList{
		Projects: []project{{
			ID: "mono", Name: "mono",
			Roots: []projectRoot{
				{Locations: []fileRoot{{Node: "n1", Path: "/w/mono/api"}}},
				{Locations: []fileRoot{{Node: "n1", Path: "/w/mono/web"}}},
			},
		}},
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "a1", NodeId: "n1", Agent: "claude", Project: "/w/mono/api", State: protocol.StateRunning},
		{Id: "a2", NodeId: "n1", Agent: "claude", Project: "/w/mono/api", State: protocol.StateRunning},
		{Id: "w1", NodeId: "n1", Agent: "codex", Project: "/w/mono/web", State: protocol.StateRunning},
	})
	signal.Set(m.sessions.Titles, map[string]string{"a1": "api-1", "a2": "api-2", "w1": "web-1"})
	signal.Set(m.chrome.SidebarOpen, false)
	signal.Set(m.chrome.DetailsOpen, false)
	for _, id := range []string{"a1", "a2", "w1"} {
		m.showTab(id)
	}
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	defer p.Close()
	p.Frame()

	// Clicking the sub-project chip still folds/unfolds it.
	foldBtn, ok := p.Find(Tf("Fold %s", "api"))
	if !ok {
		t.Fatalf("missing Fold api chip:\n%s", p.Semantics().String())
	}
	p.Click(foldBtn.Center())
	p.Frame()
	if _, ok := p.Find(Tf("Unfold %s", "api")); !ok {
		t.Fatalf("clicking chip did not fold api:\n%s", p.Semantics().String())
	}
	unfoldBtn, _ := p.Find(Tf("Unfold %s", "api"))
	p.Click(unfoldBtn.Center())
	p.Frame()

	// Dragging the api sub-project chip to the right edge moves BOTH a1 and a2 at once.
	chip, ok := p.Find(Tf("Fold %s", "api"))
	if !ok {
		t.Fatalf("missing Fold api chip after unfold")
	}
	from := chip.Center()
	to := ggui.Pt(990, 400)
	p.Press(from)
	p.Move(ggui.Pt(from.X+12, from.Y+8))
	p.Move(to)
	p.Move(to)
	p.Release(to)
	p.Frame()
	if got := paneTabs(m); !samePanes(got, []string{"w1"}, []string{"a1", "a2"}) {
		t.Fatalf("after dragging api chip to right edge: %q", got)
	}
	// Sub-project chips remain visible even when each pane holds only one sub-project.
	if _, ok := p.Find(Tf("Fold %s", "web")); !ok {
		t.Fatalf("web sub-project chip disappeared when alone in its pane:\n%s", p.Semantics().String())
	}
	if _, ok := p.Find(Tf("Fold %s", "api")); !ok {
		t.Fatalf("api sub-project chip disappeared when alone in its pane:\n%s", p.Semantics().String())
	}
}

func TestDraggedTabIsRemovedFromTabBarDuringDrag(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "n1"}, "")
	signal.Set(m.sessions.Titles, map[string]string{"s1": "first", "s2": "second", "s3": "third"})
	signal.Set(m.chrome.SidebarOpen, false)
	signal.Set(m.chrome.DetailsOpen, false)
	for _, id := range []string{"s1", "s2", "s3"} {
		m.showTab(id)
	}
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	defer p.Close()
	p.Frame()

	second, ok := p.Find("second")
	if !ok {
		t.Fatal("missing second tab")
	}
	first, _ := p.Find("first")
	from := second.Center()
	p.Press(from)
	p.Move(ggui.Pt(from.X-12, from.Y))
	p.Frame()

	// While dragging, the dragged tab itself is absent from the tab bar.
	if !signal.Peek(m.layout.Dragging) {
		t.Fatal("expected drag to be active")
	}
	if _, found := p.Find("second"); found {
		t.Fatalf("dragged tab 'second' should not appear inside tab bar while dragging:\n%s", p.Semantics().String())
	}
	if _, found := p.Find("first"); !found {
		t.Fatal("remaining tab 'first' disappeared during drag")
	}
	if _, found := p.Find("third"); !found {
		t.Fatal("remaining tab 'third' disappeared during drag")
	}

	// Dropping onto first's left half reorders cleanly and restores the tab.
	over := ggui.Pt(first.Rect.Origin.X+8, first.Center().Y)
	p.Move(over)
	p.Move(over)
	p.Release(over)
	p.Frame()
	if got := paneTabs(m); !samePanes(got, []string{"s2", "s1", "s3"}) {
		t.Fatalf("after drop: %q", got)
	}
	if _, found := p.Find("second"); !found {
		t.Fatal("dropped tab 'second' did not reappear in tab bar")
	}
}

func TestProjectChipHoldHidesAllTabsAndDragLiftsWholeGroup(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "n1"}, "")
	signal.Set(m.Spaces, spaceList{
		Projects: []project{{
			ID: "mono", Name: "mono",
			Roots: []projectRoot{
				{Locations: []fileRoot{{Node: "n1", Path: "/w/mono/api"}}},
				{Locations: []fileRoot{{Node: "n1", Path: "/w/mono/web"}}},
			},
		}},
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "a1", NodeId: "n1", Agent: "claude", Project: "/w/mono/api", State: protocol.StateRunning},
		{Id: "a2", NodeId: "n1", Agent: "claude", Project: "/w/mono/api", State: protocol.StateRunning},
		{Id: "w1", NodeId: "n1", Agent: "codex", Project: "/w/mono/web", State: protocol.StateRunning},
	})
	signal.Set(m.sessions.Titles, map[string]string{"a1": "api-1", "a2": "api-2", "w1": "web-1"})
	signal.Set(m.chrome.SidebarOpen, false)
	signal.Set(m.chrome.DetailsOpen, false)
	for _, id := range []string{"a1", "a2", "w1"} {
		m.showTab(id)
	}
	// Make a1 (inside api) active to verify holding api chip hides even the active tab.
	m.showTab("a1")

	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	defer p.Close()
	p.Frame()

	chip, ok := p.Find(Tf("Fold %s", "api"))
	if !ok {
		t.Fatalf("missing Fold api chip:\n%s", p.Semantics().String())
	}

	// Pressing and holding the project chip hides ALL tabs of that project (including active a1).
	from := chip.Center()
	p.Press(from)
	p.Advance(tabEaseDuration * 2)
	if signal.Peek(m.layout.ChipHeld) == "" {
		t.Fatal("expected ChipHeld to be set while holding project chip")
	}
	if _, found := p.Find("api-1"); found {
		t.Fatalf("active tab api-1 should be hidden while holding api chip:\n%s", p.Semantics().String())
	}
	if _, found := p.Find("api-2"); found {
		t.Fatalf("tab api-2 should be hidden while holding api chip:\n%s", p.Semantics().String())
	}
	if _, found := p.Find("web-1"); !found {
		t.Fatal("unrelated tab web-1 should remain visible while holding api chip")
	}
	if _, found := p.Find(Tf("Fold %s", "api")); !found {
		t.Fatal("api chip itself should remain visible while held before drag")
	}

	// Dragging from the held state lifts the chip and its tabs out of the tab bar like a regular tab.
	p.Move(ggui.Pt(from.X+12, from.Y))
	p.Frame()
	if !signal.Peek(m.layout.Dragging) {
		t.Fatal("expected dragging state after moving held chip")
	}
	if _, found := p.Find(Tf("Fold %s", "api")); found {
		t.Fatalf("dragged api chip should not remain inside tab bar during drag:\n%s", p.Semantics().String())
	}
	if _, found := p.Find("api-1"); found {
		t.Fatal("api-1 should not appear in tab bar during chip drag")
	}
	if _, found := p.Find("api-2"); found {
		t.Fatal("api-2 should not appear in tab bar during chip drag")
	}

	// Drop onto web-1's right half (at its shifted position) to move the api group after web.
	webTab, ok := p.Find("web-1")
	if !ok {
		t.Fatal("missing web-1 tab during chip drag")
	}
	over := ggui.Pt(webTab.Rect.Origin.X+webTab.Rect.Size.W-6, webTab.Center().Y)
	p.Move(over)
	p.Move(over)
	if h := signal.Peek(m.layout.TabHint); h != (tabHint{Group: m.layout.peekFocusGroup(), Index: 3}) {
		t.Fatalf("expected drop hint at end (index 3) over web-1's right half, got %+v", h)
	}
	p.Release(over)
	p.Frame()
	if got := paneTabs(m); !samePanes(got, []string{"w1", "a1", "a2"}) {
		t.Fatalf("after dropping api chip after web-1: %q", got)
	}
	if signal.Peek(m.layout.Dragging) || signal.Peek(m.layout.ChipHeld) != "" {
		t.Fatalf("drag/hold state not cleared after drop: dragging=%v held=%q", signal.Peek(m.layout.Dragging), signal.Peek(m.layout.ChipHeld))
	}
}

func TestPaneZoomToggleUnzoomsOnFocusAndSplitAndKeepsFocusLocal(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{NodeID: "n1"}, "")
	m.ws.layoutKey = layoutKey(allSpaceID, "")
	signal.Set(m.sessions.Titles, map[string]string{"s1": "first", "s2": "second", "s3": "third"})
	signal.Set(m.chrome.SidebarOpen, false)
	signal.Set(m.chrome.DetailsOpen, false)
	m.showTab("s1")
	m.showTab("s2")
	pane1 := m.layout.peekFocusGroup()
	m.splitTab("s2", pane1, dropRight)
	pane2 := m.layout.peekFocusGroup()

	// Simulate an earlier CLI focus command having persisted Focused on root:
	// subsequent GUI focus clicks must stay local and not rewrite docNow().
	seeded := m.layout.peekTree().clone()
	seeded.Focused = pane2
	m.setLayoutFocus(seeded, pane2)
	docBeforeClick := string(m.docNow())
	m.focusGroup(pane1)
	if m.layout.peekFocusGroup() != pane1 {
		t.Fatalf("focusGroup(%d) did not update local FocusGroup", pane1)
	}
	if gotDoc := string(m.docNow()); gotDoc != docBeforeClick {
		t.Fatalf("passive GUI focusGroup mutated persisted workspaceDoc:\nbefore: %s\nafter:  %s", docBeforeClick, gotDoc)
	}

	// Probe the UI to verify the pane header Maximize/Restore toggle button works.
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	defer p.Close()
	p.Frame()

	maxBtn, ok := p.Find(T("Maximize pane"))
	if !ok {
		t.Fatalf("expected Maximize pane button when 2 panes are visible")
	}
	p.Click(maxBtn.Center())
	p.Frame()
	if !m.isPaneZoomedInKey(m.ws.layoutKey, pane1) {
		t.Fatalf("expected pane %d to be zoomed after clicking Maximize pane, got Zoomed=%d", pane1, m.layout.peekTree().Zoomed)
	}
	if m.layout.peekTree().Focused != pane1 || m.layout.peekTree().Zoomed != pane1 {
		t.Fatalf("expected maximizing pane %d after CLI Focused=%d to realign Focused=%d Zoomed=%d, got Focused=%d Zoomed=%d",
			pane1, pane2, pane1, pane1, m.layout.peekTree().Focused, m.layout.peekTree().Zoomed)
	}
	delta, derr := workspace.Diff(nil, nil, m.docNow())
	if derr != nil {
		t.Fatalf("workspace.Diff(docNow): %v", derr)
	}
	normKey := m.ws.layoutKey
	if !strings.Contains(normKey, "|") {
		normKey += "|"
	}
	entry := delta.GetLayouts()[normKey]
	if entry == nil {
		t.Fatalf("missing layout entry %q in workspace.Diff(docNow)", normKey)
	}
	parsedTree, perr := workspace.ParsePaneTree(entry.GetDoc())
	if perr != nil {
		t.Fatalf("workspace.ParsePaneTree(docNow entry): %v", perr)
	}
	if parsedTree.Zoomed != pane1 || parsedTree.Focused != pane1 {
		t.Fatalf("ParsePaneTree round-trip of docNow() got Focused=%d Zoomed=%d, want (%d, %d)",
			parsedTree.Focused, parsedTree.Zoomed, pane1, pane1)
	}
	vis := visibleLayoutNode(m.layout.peekTree(), signal.Peek(m.layout.DetachedPanes), m.ws.layoutKey)
	if vis == nil || vis.Group == nil || vis.Group.ID != pane1 {
		t.Fatalf("visibleLayoutNode while zoomed = %+v, want single leaf %d", vis, pane1)
	}
	if _, ok := p.Find(T("Restore pane")); !ok {
		t.Fatalf("expected Restore pane button on zoomed pane header")
	}

	// Activating a session in pane 2 (e.g. from sidebar) must exit zoom so pane 2 is visible.
	m.showTab("s2")
	p.Frame()
	if m.layout.peekTree().Zoomed != 0 || m.layout.peekFocusGroup() != pane2 {
		t.Fatalf("showTab(s2) while pane 1 zoomed left Zoomed=%d FocusGroup=%d, want (0, %d)", m.layout.peekTree().Zoomed, m.layout.peekFocusGroup(), pane2)
	}
	visAfterFocus := visibleLayoutNode(m.layout.peekTree(), signal.Peek(m.layout.DetachedPanes), m.ws.layoutKey)
	if visAfterFocus == nil || len(visAfterFocus.groups()) != 2 {
		t.Fatalf("expected both panes visible after focusing pane 2, got %+v", visAfterFocus)
	}

	// Splitting while zoomed must also exit zoom.
	m.showTab("s3")
	m.togglePaneZoomInKey(m.ws.layoutKey, pane2)
	if !m.isCurrentPaneZoomed() {
		t.Fatalf("expected pane %d zoomed before split", pane2)
	}
	m.splitTab("s3", pane2, dropBottom)
	if m.layout.peekTree().Zoomed != 0 {
		t.Fatalf("expected splitTab while zoomed to clear Zoomed, got %d", m.layout.peekTree().Zoomed)
	}
}
