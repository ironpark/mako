package gui

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// dragRow drags the sidebar's row of agent id to a point, in steps.
func dragRow(t *testing.T, p *ggui.Probe, from, to ggui.Point) {
	t.Helper()
	p.Press(from)
	for i := 1; i <= 10; i++ {
		p.Move(ggui.Pt(from.X+(to.X-from.X)*float64(i)/10, from.Y+(to.Y-from.Y)*float64(i)/10))
		p.Frame()
	}
	p.Release(to)
	p.Frame()
	p.Advance(2 * agentEaseTime) // the rows settle
	p.Frame()
}

// sidebarRowAt is the middle of the row named name in the sidebar, which
// is left of the tabs.
func sidebarRowAt(t *testing.T, p *ggui.Probe, name string) ggui.Point {
	t.Helper()
	for _, f := range p.FindAll(ggui.RoleButton) {
		if f.Label == name && f.Rect.Origin.X < 200 && f.Rect.Origin.Y > 100 {
			return f.Center()
		}
	}
	t.Fatalf("no sidebar row %s:\n%s", name, p.Semantics().String())
	return ggui.Point{}
}

// An agent dragged in the sidebar keeps its place whatever is active, and
// the tabs and the numbers follow; one new takes no other's number.
func TestAgentsDragIntoOrderWithTheirTabs(t *testing.T) {
	const ant, bee, cat, dog = "ant000000", "bee000000", "cat000000", "dog000000"
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("ant", "bee", "cat"))
	m.setAgentView(func(p *prefs) { p.AgentSort = agentSortName })
	p := newShortcutsProbe(t, m)
	for _, id := range []string{ant, bee, cat} {
		m.selectSession(id)
		p.Frame()
	}
	tabs := func() []string { return m.layout.peekTabs() }

	dragRow(t, p, sidebarRowAt(t, p, "cat"), sidebarRowAt(t, p, "ant").Add(ggui.Pt(0, -14)))
	if got := signal.Peek(m.Prefs); got.AgentSort != agentSortManual || !slices.Equal(got.AgentOrder, []string{cat, ant, bee}) {
		t.Fatalf("sorted by %s: %v", got.AgentSort, got.AgentOrder)
	}
	if got := tabs(); !slices.Equal(got, []string{cat, ant, bee}) {
		t.Fatalf("tabs %v", got)
	}
	m.selectSession(bee) // the number of the agent showing would hide it
	p.Frame()
	for i, want := range []string{cat, ant, bee} {
		p.Key([]string{"cmd+1", "cmd+2", "cmd+3"}[i])
		p.Frame()
		if got := m.layout.peekActiveTab(); got != want {
			t.Fatalf("cmd+%d went to %s, want %s", i+1, got, want)
		}
	}

	// Downward, and a tab reopened returns to its place.
	dragRow(t, p, sidebarRowAt(t, p, "cat"), sidebarRowAt(t, p, "bee").Add(ggui.Pt(0, 14)))
	if got := tabs(); !slices.Equal(got, []string{ant, bee, cat}) {
		t.Fatalf("tabs after dragging down %v", got)
	}
	m.editLayout(func(root *layoutNode) int { root.remove(ant); return 0 })
	m.selectSession(ant)
	if got := tabs(); !slices.Equal(got, []string{ant, bee, cat}) {
		t.Fatalf("tabs after reopening %v", got)
	}

	// One closed, then brought back after another drag, has its place still.
	signal.Set(m.sessions.Sessions, slotSessions("ant", "cat"))
	m.arrangeAgents([]string{ant, cat})
	signal.Set(m.sessions.Sessions, slotSessions("dog", "ant", "bee", "cat"))
	p.Frame()
	p.Key("cmd+4")
	p.Frame()
	if got := tabs(); !slices.Equal(got, []string{ant, bee, cat, dog}) || m.layout.peekActiveTab() != dog {
		t.Fatalf("a new agent: tabs %v, cmd+4 went to %s", got, m.layout.peekActiveTab())
	}
}

// A row dragged out of the sidebar still splits a pane, and changes no
// order.
func TestAgentDraggedToPaneKeepsOrder(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("ant", "bee"))
	m.setAgentView(func(p *prefs) { p.AgentSort = agentSortName })
	p := newShortcutsProbe(t, m)
	m.selectSession("bee000000")
	m.selectSession("ant000000")
	for range 3 {
		p.Frame()
	}
	var pane ggui.Point
	for _, f := range p.FindAll(ggui.RoleButton) {
		if f.Label == "bee" && f.Rect.Origin.X > 200 {
			pane = ggui.Pt(f.Rect.Origin.X+20, 400)
		}
	}
	dragRow(t, p, sidebarRowAt(t, p, "bee"), pane)
	if got := len(m.layout.peekTree().groups()); got != 2 {
		t.Fatalf("%d panes after dropping a row on a pane's edge", got)
	}
	if got := signal.Peek(m.Prefs); got.AgentSort != agentSortName || len(got.AgentOrder) != 0 {
		t.Fatalf("dropping on a pane sorted by %s: %v", got.AgentSort, got.AgentOrder)
	}
	if signal.Peek(m.layout.Dragging) {
		t.Fatal("the drag did not end")
	}
}

// Rows as tall as each other still go last, dragged past the end.
func TestAgentDragsToTheEnd(t *testing.T) {
	for _, names := range [][]string{{"ant", "bee"}, {"ant", "bee", "cat"}} {
		m := newShortcutsTestModel(t)
		signal.Set(m.sessions.Sessions, slotSessions(names...))
		m.setAgentView(func(p *prefs) { p.AgentSort = agentSortName })
		p := newShortcutsProbe(t, m)
		dragRow(t, p, sidebarRowAt(t, p, "ant"), sidebarRowAt(t, p, names[len(names)-1]).Add(ggui.Pt(0, 30)))
		want := sessionIDs(slotSessions(append(slices.Clone(names[1:]), "ant")...))
		if got := signal.Peek(m.Prefs).AgentOrder; !slices.Equal(got, want) {
			t.Fatalf("ant dragged to the end of %v: %v", names, got)
		}
	}
}

// tabTo moves focus with Tab to what is named name in the sidebar.
func tabTo(t *testing.T, p *ggui.Probe, name string) {
	t.Helper()
	for range 40 {
		p.Key("tab")
		p.Frame()
		if n, ok := p.Semantics().Focused(); ok && n.Name == name && n.Rect.Origin.X < 200 {
			return
		}
	}
	t.Fatalf("Tab does not reach %s", name)
}

// Focus goes with the row the keyboard moves, so that it moves on — including
// after opening and dismissing its context menu via Shift+F10 and Escape.
func TestAgentKeepsMovingByKeyboard(t *testing.T) {
	t.Run("row", func(t *testing.T) { testAgentKeepsMoving(t, false) })
	t.Run("after_context_menu", func(t *testing.T) { testAgentKeepsMoving(t, true) })
}

func testAgentKeepsMoving(t *testing.T, openMenuFirst bool) {
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("ant", "bee", "cat"))
	m.setAgentView(func(p *prefs) { p.AgentSort = agentSortName })
	p := newShortcutsProbe(t, m)
	tabTo(t, p, "ant")
	if openMenuFirst {
		p.Type(ggui.Mods{Shift: true}, ggui.KeyF10)
		p.Frame()
		p.Type(ggui.Mods{}, ggui.KeyEscape)
		p.Frame()
	}
	for _, step := range []struct {
		chord string
		want  []string
	}{
		{"alt+down", []string{"bee", "ant", "cat"}},
		{"alt+down", []string{"bee", "cat", "ant"}},
		{"alt+down", []string{"bee", "cat", "ant"}},
		{"alt+up", []string{"bee", "ant", "cat"}},
	} {
		p.Key(step.chord)
		p.Frame()
		p.Advance(2 * agentEaseTime)
		p.Frame()
		if got, want := signal.Peek(m.Prefs).AgentOrder, sessionIDs(slotSessions(step.want...)); !slices.Equal(got, want) {
			t.Fatalf("%s: %v, want %v", step.chord, got, want)
		}
	}
}

// The keys move the row in focus alone, not one scrolled under what is, and
// the list scrolls to follow it.
func TestAgentMovedByKeyboardStaysInView(t *testing.T) {
	m := newShortcutsTestModel(t)
	var names []string
	for i := range 12 {
		names = append(names, fmt.Sprintf("row%02d", i))
	}
	order := ggui.State(slices.Clone(names))
	drag := agentDrags{}.of("")
	p := ggui.ProbeBuilder(func() ggui.Widget {
		list := ggui.Reactive(func() ggui.Widget {
			ids := signal.Get(order)
			var rows []ggui.Widget
			for _, id := range ids {
				rows = append(rows, ui.Button(id, func(ggui.UI) {}).Key(agentRowKey{drag: drag, id: id}))
			}
			return agentOrderRows(m, drag, ids, rows, func(string) bool { return true }, func(ids []string) { signal.Set(order, ids) }, nil)
		})
		return widget.Column(
			widget.Box(ui.Button("above", func(ggui.UI) {})).Height(120),
			widget.Expanded(skin.Scroll(list)),
		).Stretch()
	}, ggui.Sz(240, 260))
	t.Cleanup(p.Close)
	settle := func() {
		p.Frame()
		p.Advance(2 * agentEaseTime)
		p.Frame()
	}
	settle()
	click := func(name string) {
		t.Helper()
		f, ok := p.FindRole(ggui.RoleButton, name)
		if !ok {
			t.Fatalf("no %s", name)
		}
		p.Click(f.Center())
		p.Frame()
	}

	click("row00")
	for range len(names) - 1 {
		p.Key("alt+down")
		settle()
	}
	if got := signal.Peek(order); got[len(got)-1] != "row00" {
		t.Fatalf("row00 stopped short: %v", got)
	}
	f, ok := p.FindRole(ggui.RoleButton, "row00")
	if !ok || f.Rect.Origin.Y < 120 || f.Rect.Origin.Y+f.Rect.Size.H > 261 {
		t.Fatalf("row00 out of view at %v", f.Rect)
	}

	// Scrolled to the end, the first rows lie under the button above.
	click("above")
	was := signal.Peek(order)
	p.Key("alt+down", "alt+up", "alt+up")
	settle()
	if got := signal.Peek(order); !slices.Equal(got, was) {
		t.Fatalf("keys pressed above the list moved %v to %v", was, got)
	}
}

// The tabs are in the sidebar's order from when it is picked, whatever
// order they open in, a session started again or a pin changed.
func TestTabsFollowTheUsersOrder(t *testing.T) {
	const ant, bee, cat, dog = "ant000000", "bee000000", "cat000000", "dog000000"
	m := newShortcutsTestModel(t)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	started := func(late string) []*protocol.SessionInfo {
		all := slotSessions("ant", "bee", "cat", "dog")
		for i, s := range all {
			s.StartedAt = timestamppb.New(at.Add(time.Duration(i) * time.Minute))
			if s.GetId() == late {
				s.StartedAt = timestamppb.New(at.Add(time.Hour))
			}
		}
		return all
	}
	signal.Set(m.sessions.Sessions, started(""))
	m.setAgentView(func(p *prefs) { p.AgentSort = agentSortName })
	p := newShortcutsProbe(t, m)
	check := func(when string, want ...string) {
		t.Helper()
		p.Frame()
		if got := m.layout.peekTabs(); !slices.Equal(got, want) {
			t.Fatalf("%s: tabs %v, want %v", when, got, want)
		}
		st := newSidebarState(m)
		listed := signal.Untrack(func() []string { return m.listAgents(st, m.spaces().Space, signal.Get(st.view)).ids() })
		listed = slices.DeleteFunc(listed, func(id string) bool { return !slices.Contains(want, id) })
		if !slices.Equal(listed, want) {
			t.Fatalf("%s: the sidebar has %v, the tabs %v", when, listed, want)
		}
	}
	m.selectSession(bee)
	m.selectSession(ant)
	p.Tap(Tf("Sort: %s", T(agentSortLabels[agentSortName])))
	p.Frame()
	p.Tap(T(agentSortLabels[agentSortManual]))
	check("picking the order", ant, bee)

	p.Key("cmd+4")
	p.Frame()
	p.Key("cmd+3")
	check("opening the fourth, then the third", ant, bee, cat, dog)

	// Two come while the order is the user's, and the first starts again.
	const elk, fox = "elk000000", "fox000000"
	come := func(late string) []*protocol.SessionInfo {
		all := append(started(late), slotSessions("elk", "fox")...)
		for i, s := range all[4:] {
			s.StartedAt = timestamppb.New(at.Add(time.Duration(10+i) * time.Minute))
			if s.GetId() == late {
				s.StartedAt = timestamppb.New(at.Add(time.Hour))
			}
		}
		return all
	}
	signal.Set(m.sessions.Sessions, come(""))
	p.Frame()
	signal.Set(m.sessions.Sessions, come(elk))
	p.Frame()
	m.selectSession(fox)
	m.selectSession(elk)
	check("elk started again", ant, bee, cat, dog, elk, fox)
	signal.Set(m.sessions.Sessions, started(ant))
	m.editLayout(func(root *layoutNode) int { root.remove(elk); root.remove(fox); return 0 })
	check("ant started again", ant, bee, cat, dog)

	m.togglePin(cat)
	check("pinning cat", cat, ant, bee, dog)
	m.togglePin(cat)
	check("unpinning cat", ant, bee, cat, dog)
}

// A Space window lists the agents in the main window's groups, and a row
// dragged there stays in its own.
func TestSpaceWindowDragStaysInItsGroup(t *testing.T) {
	const ant, bee, cat = "ant000000", "bee000000", "cat000000"
	lang := i18n.Current()
	t.Cleanup(func() { i18n.Set(lang) }) // the window sets the system's
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("ant", "bee", "cat"))
	m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup = agentSortName, agentGroupNone })
	signal.Set(m.Spaces, spaceList{Pinned: []string{cat}, Spaces: []space{{ID: "sp-drag", Name: "Drag", Projects: []string{dirKey("n1", "/w/app")}}}})
	sw := m.openSpaceWindow("sp-drag")
	if sw == nil {
		t.Fatal("openSpaceWindow returned nil")
	}
	p := ggui.ProbeBuilder(func() ggui.Widget { return spaceWindowRoot(m, sw) }, ggui.Sz(960, 640))
	t.Cleanup(p.Close)
	for range 3 {
		p.Frame()
	}
	dragRow(t, p, sidebarRowAt(t, p, "bee"), sidebarRowAt(t, p, "cat").Add(ggui.Pt(0, -10)))
	if got := signal.Peek(m.Prefs).AgentOrder; !slices.Equal(got, []string{cat, bee, ant}) && len(got) != 0 {
		t.Fatalf("bee dragged over the pinned cat: %v", got)
	}
	dragRow(t, p, sidebarRowAt(t, p, "ant"), sidebarRowAt(t, p, "bee").Add(ggui.Pt(0, 30)))
	if got := signal.Peek(m.Prefs).AgentOrder; !slices.Equal(got, []string{cat, bee, ant}) {
		t.Fatalf("ant dragged under bee: %v", got)
	}
}

// The order keeps the places of undoable and recently departed agents even
// when positioned ahead of older dead entries, and forgets the oldest-departed
// ones beyond maxClosedSessions.
func TestAgentOrderForgetsAgentsLongGone(t *testing.T) {
	var saved, departed []string
	saved = append(saved, "ant000000", "bee000000", "cat000000")
	for i := range maxClosedSessions + 10 {
		id := fmt.Sprintf("gone%02d", i)
		saved = append(saved, id)
		departed = append(departed, id)
	}
	// ant was closed most recently (undoable) and bee just went offline,
	// both sitting at the front of saved ahead of 60 older dead IDs.
	departed = append(departed, "ant000000", "bee000000")
	keep := map[string]bool{"ant000000": true}
	live := slotSessions("cat", "new")

	got := withNewAgents(saved, live, keep, departed)
	// ant is kept (undoable), bee is kept (recently departed), cat is live,
	// gone00..gone10 (11 oldest-departed) are pruned, gone11..gone59 + bee = 50 evictable absent.
	want := append([]string{"ant000000", "bee000000", "cat000000"}, saved[3+11:]...)
	want = append(want, "new000000")
	if !slices.Equal(got, want) {
		t.Fatalf("kept %v, want %v", got, want)
	}
	if again := withNewAgents(got, live, keep, departed); !slices.Equal(again, got) {
		t.Fatalf("with none new, %v became %v", got, again)
	}
}
